package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

// SettingsService manages retention and the BigQuery export configuration.
type SettingsService struct {
	pg  *pgxpool.Pool
	ch  driver.Conn
	box *secrets.Box // nil when SANCHO_SECRET_KEY is unset
}

var _ monitorv1connect.SettingsServiceHandler = (*SettingsService)(nil)

func NewSettingsService(pg *pgxpool.Pool, ch driver.Conn, box *secrets.Box) *SettingsService {
	return &SettingsService{pg: pg, ch: ch, box: box}
}

func (s *SettingsService) storage(ctx context.Context) (*monitorv1.StorageSettings, error) {
	var ev, ru int32
	if err := s.pg.QueryRow(ctx, `SELECT event_retention_days, rollup_retention_days FROM storage_settings WHERE id = 1`).Scan(&ev, &ru); err != nil {
		return nil, err
	}
	return &monitorv1.StorageSettings{EventRetentionDays: uint32(ev), RollupRetentionDays: uint32(ru)}, nil
}

func (s *SettingsService) GetStorageSettings(ctx context.Context, _ *connect.Request[monitorv1.GetStorageSettingsRequest]) (*connect.Response[monitorv1.GetStorageSettingsResponse], error) {
	st, err := s.storage(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.GetStorageSettingsResponse{Settings: st}), nil
}

func (s *SettingsService) UpdateStorageSettings(ctx context.Context, req *connect.Request[monitorv1.UpdateStorageSettingsRequest]) (*connect.Response[monitorv1.UpdateStorageSettingsResponse], error) {
	st := req.Msg.GetSettings()
	ev, ru := st.GetEventRetentionDays(), st.GetRollupRetentionDays()
	if ev < 1 || ev > 3650 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("event_retention_days must be 1..3650"))
	}
	if ru == 0 {
		ru = ev
	}
	if ru < ev || ru > 3650 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("rollup_retention_days must be >= event_retention_days and <= 3650"))
	}
	// Apply to the event store first; the stored settings only change if that worked.
	if err := ApplyRetention(ctx, s.ch, ev, ru); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("apply retention: %w", err))
	}
	if _, err := s.pg.Exec(ctx, `UPDATE storage_settings SET event_retention_days = $1, rollup_retention_days = $2, updated_at = now() WHERE id = 1`, ev, ru); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateStorageSettingsResponse{Settings: &monitorv1.StorageSettings{EventRetentionDays: ev, RollupRetentionDays: ru}}), nil
}

// ApplyRetention sets ClickHouse TTLs, skipping tables whose TTL already matches (changing a
// TTL rewrites parts, so it must not run on every start-up). Values are validated integers,
// so formatting them into DDL is safe.
func ApplyRetention(ctx context.Context, ch driver.Conn, eventDays, rollupDays uint32) error {
	targets := []struct {
		table, expr string
	}{
		{"events", fmt.Sprintf("toDateTime(timestamp) + toIntervalDay(%d)", eventDays)},
		{"events_1m", fmt.Sprintf("minute + toIntervalDay(%d)", rollupDays)},
	}
	for _, t := range targets {
		var create string
		if err := ch.QueryRow(ctx, `SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?`, t.table).Scan(&create); err != nil {
			return fmt.Errorf("inspect %s: %w", t.table, err)
		}
		if strings.Contains(create, "TTL "+t.expr) {
			continue
		}
		if err := ch.Exec(ctx, fmt.Sprintf("ALTER TABLE %s MODIFY TTL %s", t.table, t.expr)); err != nil {
			return err
		}
	}
	return nil
}

func (s *SettingsService) bigQuery(ctx context.Context) (*monitorv1.BigQueryExport, error) {
	var (
		e                         monitorv1.BigQueryExport
		interval                  int32
		creds                     []byte
		lastExport, exportedUntil *time.Time
	)
	err := s.pg.QueryRow(ctx, `SELECT enabled, project_id, dataset_id, table_id, interval_seconds, credentials_enc,
		service_account_email, last_export_at, exported_until, last_error FROM bigquery_export WHERE id = 1`).Scan(
		&e.Enabled, &e.ProjectId, &e.DatasetId, &e.TableId, &interval, &creds, &e.ServiceAccountEmail, &lastExport, &exportedUntil, &e.LastError)
	if err != nil {
		return nil, err
	}
	e.IntervalSeconds = uint32(interval)
	e.HasCredentials = len(creds) > 0
	if lastExport != nil {
		e.LastExportTime = timestamppb.New(*lastExport)
	}
	if exportedUntil != nil {
		e.ExportedUntil = timestamppb.New(*exportedUntil)
	}
	return &e, nil
}

func (s *SettingsService) GetBigQueryExport(ctx context.Context, _ *connect.Request[monitorv1.GetBigQueryExportRequest]) (*connect.Response[monitorv1.GetBigQueryExportResponse], error) {
	e, err := s.bigQuery(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.GetBigQueryExportResponse{Export: e}), nil
}

var (
	projectRe = regexp.MustCompile(`^[a-z][a-z0-9.:-]{4,61}[a-z0-9]$`)
	bqIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`) // plus a 1024-char limit, see validIdent
)

func validIdent(s string) bool { return len(s) <= 1024 && bqIdentRe.MatchString(s) }

// ServiceAccountEmail validates a service account key and returns its e-mail.
func ServiceAccountEmail(keyJSON string) (string, error) {
	var k struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal([]byte(keyJSON), &k); err != nil {
		return "", errors.New("service account key is not valid JSON")
	}
	if k.Type != "service_account" || k.ClientEmail == "" || !strings.Contains(k.PrivateKey, "PRIVATE KEY") {
		return "", errors.New("not a service account key (expected type=service_account with client_email and private_key)")
	}
	return k.ClientEmail, nil
}

func (s *SettingsService) UpdateBigQueryExport(ctx context.Context, req *connect.Request[monitorv1.UpdateBigQueryExportRequest]) (*connect.Response[monitorv1.UpdateBigQueryExportResponse], error) {
	in := req.Msg.GetExport()
	invalid := func(msg string) error { return connect.NewError(connect.CodeInvalidArgument, errors.New(msg)) }

	table := in.GetTableId()
	if table == "" {
		table = "mcp_events"
	}
	interval := in.GetIntervalSeconds()
	if interval == 0 {
		interval = 900
	}
	if interval < 60 || interval > 86400 {
		return nil, invalid("interval_seconds must be 60..86400")
	}
	if in.GetProjectId() != "" && !projectRe.MatchString(in.GetProjectId()) {
		return nil, invalid("invalid project_id")
	}
	if in.GetDatasetId() != "" && !validIdent(in.GetDatasetId()) {
		return nil, invalid("invalid dataset_id")
	}
	if !validIdent(table) {
		return nil, invalid("invalid table_id")
	}

	current, err := s.bigQuery(ctx)
	if err != nil {
		return nil, err
	}
	hasCreds := current.GetHasCredentials()
	email := current.GetServiceAccountEmail()
	var sealed []byte
	setCreds := false
	switch {
	case req.Msg.GetClearCredentials():
		setCreds, hasCreds, email = true, false, ""
	case req.Msg.GetServiceAccountKeyJson() != "":
		if s.box == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("set SANCHO_SECRET_KEY on the monitor service to store credentials"))
		}
		email, err = ServiceAccountEmail(req.Msg.GetServiceAccountKeyJson())
		if err != nil {
			return nil, invalid(err.Error())
		}
		sealed, err = s.box.Seal([]byte(req.Msg.GetServiceAccountKeyJson()))
		if err != nil {
			return nil, err
		}
		setCreds, hasCreds = true, true
	}
	if in.GetEnabled() && (!hasCreds || in.GetProjectId() == "" || in.GetDatasetId() == "") {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("enabling export requires project_id, dataset_id and a service account key"))
	}

	if setCreds {
		_, err = s.pg.Exec(ctx, `UPDATE bigquery_export SET enabled = $1, project_id = $2, dataset_id = $3, table_id = $4,
			interval_seconds = $5, credentials_enc = $6, service_account_email = $7, updated_at = now() WHERE id = 1`,
			in.GetEnabled(), in.GetProjectId(), in.GetDatasetId(), table, int32(interval), sealed, email)
	} else {
		_, err = s.pg.Exec(ctx, `UPDATE bigquery_export SET enabled = $1, project_id = $2, dataset_id = $3, table_id = $4,
			interval_seconds = $5, updated_at = now() WHERE id = 1`,
			in.GetEnabled(), in.GetProjectId(), in.GetDatasetId(), table, int32(interval))
	}
	if err != nil {
		return nil, err
	}
	out, err := s.bigQuery(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateBigQueryExportResponse{Export: out}), nil
}
