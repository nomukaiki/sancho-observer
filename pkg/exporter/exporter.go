// Package exporter copies events from ClickHouse to BigQuery with periodic load jobs.
//
// Each organization configures its own export (org_bigquery_exports). The exporter iterates
// the enabled organizations and exports only the events of that organization's MCP servers,
// with that organization's (separately encrypted) credentials.
//
// Windows are cut on events.ingested_at (so late-arriving events are exported too) and
// checkpointed per organization (org_bigquery_exports.exported_until). Each window uses a
// deterministic BigQuery job id, so a crash between the load and the checkpoint cannot
// load the same window twice. Load jobs are free; streaming inserts are not.
package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

// advisoryLockID guards against concurrent exporter replicas.
const advisoryLockID = 0x5A4C4E43484F // "SANCHO"

type Config struct {
	OrgID         uuid.UUID
	ServerIDs     []string // the organization's MCP servers at the start of the cycle
	Enabled       bool
	ProjectID     string
	DatasetID     string
	TableID       string
	Interval      time.Duration
	Credentials   []byte
	CredVersion   int16
	LastExportAt  *time.Time
	ExportedUntil *time.Time
}

type Exporter struct {
	pg        *pgxpool.Pool
	ch        driver.Conn
	box       *secrets.Box
	log       *slog.Logger
	safetyLag time.Duration // don't export the most recent seconds (async inserts may be in flight)
	maxWindow time.Duration
}

func New(pg *pgxpool.Pool, ch driver.Conn, box *secrets.Box, log *slog.Logger) *Exporter {
	return &Exporter{pg: pg, ch: ch, box: box, log: log, safetyLag: 30 * time.Second, maxWindow: 6 * time.Hour}
}

// Run checks the configuration every checkEvery and exports when due.
func (e *Exporter) Run(ctx context.Context, checkEvery time.Duration) {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		if err := e.runOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			e.log.Error("export cycle failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// loadConfigs returns the enabled exports with stored credentials, one per organization.
func (e *Exporter) loadConfigs(ctx context.Context) ([]*Config, error) {
	rows, err := e.pg.Query(ctx, `SELECT b.org_id, b.enabled, b.project_id, b.dataset_id, b.table_id, b.interval_seconds,
		b.credentials_enc, b.credentials_version, b.last_export_at, b.exported_until
		FROM org_bigquery_exports b JOIN organizations o ON o.id = b.org_id
		WHERE b.enabled AND b.credentials_enc IS NOT NULL AND o.disabled_at IS NULL ORDER BY b.org_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Config
	for rows.Next() {
		var c Config
		var interval int32
		if err := rows.Scan(&c.OrgID, &c.Enabled, &c.ProjectID, &c.DatasetID, &c.TableID, &interval, &c.Credentials, &c.CredVersion,
			&c.LastExportAt, &c.ExportedUntil); err != nil {
			return nil, err
		}
		c.Interval = time.Duration(interval) * time.Second
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (e *Exporter) runOnce(ctx context.Context) error {
	conn, err := e.pg.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, advisoryLockID).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil // another replica is exporting
	}
	defer func() { _, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, advisoryLockID) }()

	cfgs, err := e.loadConfigs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, cfg := range cfgs {
		if err := e.exportOrg(ctx, cfg); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.log.Error("export failed", "org_id", cfg.OrgID, "err", err)
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d organization exports failed", len(errs), len(cfgs))
	}
	return nil
}

// decrypt opens the stored key: version 2 is bound to the organization, version 1 is the
// single-tenant format (deployment key, migrated into the default organization).
func (e *Exporter) decrypt(cfg *Config) ([]byte, error) {
	if cfg.CredVersion == 1 {
		return e.box.Open(cfg.Credentials)
	}
	return e.box.OpenScoped(secrets.BigQueryScope(cfg.OrgID.String()), cfg.Credentials)
}

func (e *Exporter) exportOrg(ctx context.Context, cfg *Config) error {
	now := time.Now().UTC()
	if cfg.LastExportAt != nil && now.Sub(*cfg.LastExportAt) < cfg.Interval {
		// Not due, unless we are catching up on a backlog.
		if cfg.ExportedUntil == nil || now.Sub(*cfg.ExportedUntil) < cfg.Interval+e.maxWindow {
			return nil
		}
	}
	if e.box == nil {
		return e.recordError(ctx, cfg, errors.New("SANCHO_SECRET_KEY is not set on the exporter"))
	}
	keyJSON, err := e.decrypt(cfg)
	if err != nil {
		return e.recordError(ctx, cfg, fmt.Errorf("decrypt credentials (SANCHO_SECRET_KEY differs from the monitor's?): %w", err))
	}
	rows, err := e.pg.Query(ctx, `SELECT id::text FROM mcp_servers WHERE org_id = $1`, cfg.OrgID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		cfg.ServerIDs = append(cfg.ServerIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	from, err := e.windowStart(ctx, cfg)
	if err != nil {
		return err
	}
	to := now.Add(-e.safetyLag)
	if to.Sub(from) > e.maxWindow {
		to = from.Add(e.maxWindow)
	}
	if !to.After(from) {
		return nil
	}
	n, err := e.exportWindow(ctx, cfg, keyJSON, from, to)
	if err != nil {
		return e.recordError(ctx, cfg, err)
	}
	_, err = e.pg.Exec(ctx, `UPDATE org_bigquery_exports SET exported_until = $2, last_export_at = now(), last_error = '' WHERE org_id = $1`, cfg.OrgID, to)
	e.log.Info("exported window", "org_id", cfg.OrgID, "from", from, "to", to, "rows", n)
	return err
}

// orgFilter restricts events to the organization's servers.
const orgFilter = `has(arrayMap(x -> toUUID(x), ?), server_id)`

func (e *Exporter) windowStart(ctx context.Context, cfg *Config) (time.Time, error) {
	if cfg.ExportedUntil != nil {
		return cfg.ExportedUntil.UTC(), nil
	}
	var first time.Time
	var n uint64
	if len(cfg.ServerIDs) > 0 {
		if err := e.ch.QueryRow(ctx, `SELECT min(ingested_at), count() FROM events WHERE `+orgFilter, cfg.ServerIDs).Scan(&first, &n); err != nil {
			return time.Time{}, err
		}
	}
	if n == 0 {
		return time.Now().UTC().Add(-e.safetyLag), nil
	}
	return first.UTC().Truncate(time.Millisecond), nil
}

func (e *Exporter) recordError(ctx context.Context, cfg *Config, cause error) error {
	_, err := e.pg.Exec(ctx, `UPDATE org_bigquery_exports SET last_export_at = now(), last_error = $2 WHERE org_id = $1`, cfg.OrgID, truncate(cause.Error(), 2000))
	if err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// Schema of the BigQuery table. Payloads (arguments/results) are never exported.
var Schema = bigquery.Schema{
	{Name: "server_id", Type: bigquery.StringFieldType, Required: true},
	{Name: "event_id", Type: bigquery.StringFieldType, Required: true},
	{Name: "timestamp", Type: bigquery.TimestampFieldType, Required: true},
	{Name: "ingested_at", Type: bigquery.TimestampFieldType, Required: true},
	{Name: "duration_ms", Type: bigquery.FloatFieldType},
	{Name: "method", Type: bigquery.StringFieldType},
	{Name: "target", Type: bigquery.StringFieldType},
	{Name: "status", Type: bigquery.StringFieldType},
	{Name: "error_code", Type: bigquery.IntegerFieldType},
	{Name: "error_message", Type: bigquery.StringFieldType},
	{Name: "client_name", Type: bigquery.StringFieldType},
	{Name: "client_version", Type: bigquery.StringFieldType},
	{Name: "protocol_version", Type: bigquery.StringFieldType},
	{Name: "transport", Type: bigquery.StringFieldType},
	{Name: "trace_id", Type: bigquery.StringFieldType},
	{Name: "session_key", Type: bigquery.StringFieldType},
	{Name: "request_bytes", Type: bigquery.IntegerFieldType},
	{Name: "response_bytes", Type: bigquery.IntegerFieldType},
	{Name: "server_name", Type: bigquery.StringFieldType},
	{Name: "server_version", Type: bigquery.StringFieldType},
	{Name: "sdk_name", Type: bigquery.StringFieldType},
	{Name: "sdk_version", Type: bigquery.StringFieldType},
	{Name: "instance_id", Type: bigquery.StringFieldType},
	{Name: "attributes", Type: bigquery.JSONFieldType},
}

// Row is one NDJSON line of a load job.
type Row struct {
	ServerID        string            `json:"server_id"`
	EventID         string            `json:"event_id"`
	Timestamp       string            `json:"timestamp"`
	IngestedAt      string            `json:"ingested_at"`
	DurationMs      float64           `json:"duration_ms"`
	Method          string            `json:"method"`
	Target          string            `json:"target"`
	Status          string            `json:"status"`
	ErrorCode       *int32            `json:"error_code"`
	ErrorMessage    string            `json:"error_message"`
	ClientName      string            `json:"client_name"`
	ClientVersion   string            `json:"client_version"`
	ProtocolVersion string            `json:"protocol_version"`
	Transport       string            `json:"transport"`
	TraceID         string            `json:"trace_id"`
	SessionKey      string            `json:"session_key"`
	RequestBytes    uint32            `json:"request_bytes"`
	ResponseBytes   uint32            `json:"response_bytes"`
	ServerName      string            `json:"server_name"`
	ServerVersion   string            `json:"server_version"`
	SDKName         string            `json:"sdk_name"`
	SDKVersion      string            `json:"sdk_version"`
	InstanceID      string            `json:"instance_id"`
	Attributes      map[string]string `json:"attributes"`
}

func (e *Exporter) exportWindow(ctx context.Context, cfg *Config, keyJSON []byte, from, to time.Time) (int, error) {
	if len(cfg.ServerIDs) == 0 {
		return 0, nil
	}
	var count uint64
	if err := e.ch.QueryRow(ctx, `SELECT count() FROM events WHERE `+orgFilter+` AND ingested_at >= fromUnixTimestamp64Milli(?, 'UTC') AND ingested_at < fromUnixTimestamp64Milli(?, 'UTC')`,
		cfg.ServerIDs, from.UnixMilli(), to.UnixMilli()).Scan(&count); err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}

	bq, err := bigquery.NewClient(ctx, cfg.ProjectID, option.WithAuthCredentialsJSON(option.ServiceAccount, keyJSON))
	if err != nil {
		return 0, fmt.Errorf("bigquery client: %w", err)
	}
	defer bq.Close()
	table := bq.Dataset(cfg.DatasetID).Table(cfg.TableID)
	if err := ensureTable(ctx, table); err != nil {
		return 0, err
	}

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(e.writeRows(ctx, pw, cfg.ServerIDs, from, to)) }()

	src := bigquery.NewReaderSource(pr)
	src.SourceFormat = bigquery.JSON
	src.Schema = Schema
	loader := table.LoaderFrom(src)
	loader.WriteDisposition = bigquery.WriteAppend
	loader.CreateDisposition = bigquery.CreateNever
	loader.JobID = JobID(cfg, from, to)

	job, err := loader.Run(ctx)
	if err != nil {
		_ = pr.CloseWithError(err)
		var gerr *googleapi.Error
		if errors.As(err, &gerr) && gerr.Code == http.StatusConflict {
			// Same window already submitted (e.g. crash before checkpoint): wait for that job.
			job, err = bq.JobFromID(ctx, loader.JobID)
			if err != nil {
				return 0, fmt.Errorf("lookup existing job: %w", err)
			}
		} else {
			return 0, fmt.Errorf("start load job: %w", err)
		}
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return 0, fmt.Errorf("load job: %w", err)
	}
	if err := status.Err(); err != nil {
		return 0, fmt.Errorf("load job failed: %w", err)
	}
	return int(count), nil
}

// JobID is the deterministic load job id of an organization's window.
func JobID(cfg *Config, from, to time.Time) string {
	return fmt.Sprintf("sancho_%s_%s_%s_%d_%d", cfg.OrgID, cfg.DatasetID, cfg.TableID, from.UnixMilli(), to.UnixMilli())
}

func ensureTable(ctx context.Context, t *bigquery.Table) error {
	_, err := t.Metadata(ctx)
	if err == nil {
		return nil
	}
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusNotFound {
		return fmt.Errorf("read table metadata: %w", err)
	}
	err = t.Create(ctx, &bigquery.TableMetadata{
		Schema:           Schema,
		TimePartitioning: &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType, Field: "timestamp"},
		Clustering:       &bigquery.Clustering{Fields: []string{"server_id", "method", "target"}},
		Description:      "MCP request events exported by Sancho",
	})
	if err != nil && !strings.Contains(err.Error(), "Already Exists") {
		return fmt.Errorf("create table: %w", err)
	}
	return nil
}

func (e *Exporter) writeRows(ctx context.Context, w io.Writer, serverIDs []string, from, to time.Time) error {
	rows, err := e.ch.Query(ctx, `SELECT toString(server_id), toString(event_id), timestamp, ingested_at, duration_us, method, target, status,
		error_code, error_message, client_name, client_version, protocol_version, transport, trace_id, session_key,
		request_bytes, response_bytes, server_name, server_version, sdk_name, sdk_version, instance_id, attributes
		FROM events WHERE `+orgFilter+` AND ingested_at >= fromUnixTimestamp64Milli(?, 'UTC') AND ingested_at < fromUnixTimestamp64Milli(?, 'UTC')
		ORDER BY ingested_at`, serverIDs, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(w)
	for rows.Next() {
		var r Row
		var ts, ingested time.Time
		var dur uint64
		if err := rows.Scan(&r.ServerID, &r.EventID, &ts, &ingested, &dur, &r.Method, &r.Target, &r.Status,
			&r.ErrorCode, &r.ErrorMessage, &r.ClientName, &r.ClientVersion, &r.ProtocolVersion, &r.Transport, &r.TraceID, &r.SessionKey,
			&r.RequestBytes, &r.ResponseBytes, &r.ServerName, &r.ServerVersion, &r.SDKName, &r.SDKVersion, &r.InstanceID, &r.Attributes); err != nil {
			return err
		}
		r.Timestamp = ts.UTC().Format(time.RFC3339Nano)
		r.IngestedAt = ingested.UTC().Format(time.RFC3339Nano)
		r.DurationMs = float64(dur) / 1000
		if err := enc.Encode(&r); err != nil {
			return err
		}
	}
	return rows.Err()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
