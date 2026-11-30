package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/retention"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

// SettingsService manages retention and the BigQuery export configuration of the caller's
// organization. Reads are open to members; updates require the owner role.
type SettingsService struct {
	pg     *pgxpool.Pool
	ch     driver.Conn
	box    *secrets.Box // nil when SANCHO_SECRET_KEY is unset
	store  *account.Store
	limits Limits // nil: storage-wide bounds only
}

var _ monitorv1connect.SettingsServiceHandler = (*SettingsService)(nil)

func NewSettingsService(pg *pgxpool.Pool, ch driver.Conn, box *secrets.Box, store *account.Store, limits Limits) *SettingsService {
	return &SettingsService{pg: pg, ch: ch, box: box, store: store, limits: limits}
}

// maxRetention returns the organization's retention bounds: Options.Limits if set, capped
// at account.HardMaxRetentionDays.
func (s *SettingsService) maxRetention(ctx context.Context, orgID uuid.UUID) (ev, ru int, err error) {
	ev, ru = account.HardMaxRetentionDays, account.HardMaxRetentionDays
	if s.limits == nil {
		return ev, ru, nil
	}
	le, lr, err := s.limits.MaxRetention(ctx, orgID)
	if err != nil {
		return 0, 0, err
	}
	if le > 0 && le < ev {
		ev = le
	}
	if lr > 0 && lr < ru {
		ru = lr
	}
	return ev, ru, nil
}

func storageProto(o *account.Org, maxEv, maxRu int) *monitorv1.StorageSettings {
	return &monitorv1.StorageSettings{
		EventRetentionDays: uint32(o.EventRetentionDays), RollupRetentionDays: uint32(o.RollupRetentionDays),
		MaxEventRetentionDays: uint32(maxEv), MaxRollupRetentionDays: uint32(maxRu),
	}
}

func (s *SettingsService) GetStorageSettings(ctx context.Context, _ *connect.Request[monitorv1.GetStorageSettingsRequest]) (*connect.Response[monitorv1.GetStorageSettingsResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	o, err := s.store.Org(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	maxEv, maxRu, err := s.maxRetention(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.GetStorageSettingsResponse{Settings: storageProto(o, maxEv, maxRu)}), nil
}

func (s *SettingsService) UpdateStorageSettings(ctx context.Context, req *connect.Request[monitorv1.UpdateStorageSettingsRequest]) (*connect.Response[monitorv1.UpdateStorageSettingsResponse], error) {
	p, err := account.RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
	o, err := s.store.Org(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	maxEv, maxRu, err := s.maxRetention(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	st := req.Msg.GetSettings()
	ev, ru := int(st.GetEventRetentionDays()), int(st.GetRollupRetentionDays())
	if ev < 1 || ev > maxEv {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("event_retention_days must be 1..%d for this organization", maxEv))
	}
	if ru == 0 {
		ru = ev
	}
	if ru < ev || ru > maxRu {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("rollup_retention_days must be >= event_retention_days and <= %d for this organization", maxRu))
	}
	if ev == o.EventRetentionDays && ru == o.RollupRetentionDays {
		return connect.NewResponse(&monitorv1.UpdateStorageSettingsResponse{Settings: storageProto(o, maxEv, maxRu)}), nil
	}
	if _, err := s.pg.Exec(ctx, `UPDATE organizations SET event_retention_days = $2, rollup_retention_days = $3, updated_at = now() WHERE id = $1`, p.OrgID, ev, ru); err != nil {
		return nil, err
	}
	// New rows pick up the change within the collector's token cache TTL; existing rows are
	// re-stamped in the background.
	ids, err := retention.OrgServerIDs(ctx, s.pg, p.OrgID)
	if err != nil {
		return nil, err
	}
	if err := retention.Restamp(ctx, s.ch, ids, uint16(ev), uint16(ru)); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("apply retention to stored events: %w", err))
	}
	s.store.Record(ctx, "settings.retention.update", "organization", p.OrgID.String(), map[string]string{
		"event_retention_days": strconv.Itoa(ev), "rollup_retention_days": strconv.Itoa(ru)})
	o.EventRetentionDays, o.RollupRetentionDays = ev, ru
	return connect.NewResponse(&monitorv1.UpdateStorageSettingsResponse{Settings: storageProto(o, maxEv, maxRu)}), nil
}

func (s *SettingsService) bigQuery(ctx context.Context, orgID uuid.UUID) (*monitorv1.BigQueryExport, error) {
	var (
		e                         monitorv1.BigQueryExport
		interval                  int32
		creds                     []byte
		lastExport, exportedUntil *time.Time
	)
	err := s.pg.QueryRow(ctx, `SELECT enabled, project_id, dataset_id, table_id, interval_seconds, credentials_enc,
		service_account_email, last_export_at, exported_until, last_error FROM org_bigquery_exports WHERE org_id = $1`, orgID).Scan(
		&e.Enabled, &e.ProjectId, &e.DatasetId, &e.TableId, &interval, &creds, &e.ServiceAccountEmail, &lastExport, &exportedUntil, &e.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return &monitorv1.BigQueryExport{TableId: "mcp_events", IntervalSeconds: 900}, nil
	}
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
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	e, err := s.bigQuery(ctx, p.OrgID)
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
	p, err := account.RequireOwner(ctx)
	if err != nil {
		return nil, err
	}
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

	current, err := s.bigQuery(ctx, p.OrgID)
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
		sealed, err = s.box.SealScoped(secrets.BigQueryScope(p.OrgID.String()), []byte(req.Msg.GetServiceAccountKeyJson()))
		if err != nil {
			return nil, err
		}
		setCreds, hasCreds = true, true
	}
	if in.GetEnabled() && (!hasCreds || in.GetProjectId() == "" || in.GetDatasetId() == "") {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("enabling export requires project_id, dataset_id and a service account key"))
	}

	if _, err := s.pg.Exec(ctx, `INSERT INTO org_bigquery_exports (org_id) VALUES ($1) ON CONFLICT DO NOTHING`, p.OrgID); err != nil {
		return nil, err
	}
	if setCreds {
		_, err = s.pg.Exec(ctx, `UPDATE org_bigquery_exports SET enabled = $2, project_id = $3, dataset_id = $4, table_id = $5,
			interval_seconds = $6, credentials_enc = $7, credentials_version = 2, service_account_email = $8, updated_at = now() WHERE org_id = $1`,
			p.OrgID, in.GetEnabled(), in.GetProjectId(), in.GetDatasetId(), table, int32(interval), sealed, email)
	} else {
		_, err = s.pg.Exec(ctx, `UPDATE org_bigquery_exports SET enabled = $2, project_id = $3, dataset_id = $4, table_id = $5,
			interval_seconds = $6, updated_at = now() WHERE org_id = $1`,
			p.OrgID, in.GetEnabled(), in.GetProjectId(), in.GetDatasetId(), table, int32(interval))
	}
	if err != nil {
		return nil, err
	}
	details := map[string]string{"enabled": strconv.FormatBool(in.GetEnabled()), "project_id": in.GetProjectId(), "dataset_id": in.GetDatasetId(), "table_id": table}
	if setCreds {
		details["credentials"] = map[bool]string{true: "replaced", false: "removed"}[hasCreds]
		details["service_account_email"] = email
	}
	s.store.Record(ctx, "settings.bigquery.update", "organization", p.OrgID.String(), details)
	out, err := s.bigQuery(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateBigQueryExportResponse{Export: out}), nil
}
