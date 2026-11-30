package monitor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// Dashboard limits.
const (
	MaxWidgets            = 50
	DefaultRangeSeconds   = 86400
	MaxRangeSeconds       = 400 * 86400
	maxWidgetFilters      = 10
	maxWidgetFilterValues = 50
	maxWidgetLimit        = 100
)

// DashboardService stores configurable dashboards (ADR 0008). Every query is scoped to the
// caller's organization (org_id), like ServerService; see tenancy.go.
type DashboardService struct {
	pg *pgxpool.Pool
}

var _ monitorv1connect.DashboardServiceHandler = (*DashboardService)(nil)

func NewDashboardService(pg *pgxpool.Pool) *DashboardService {
	return &DashboardService{pg: pg}
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

func newWidgetID() string {
	return strings.ToLower(rand.Text()[:10])
}

// statsMetrics are the metrics computed from Stats, valid for stat, time series and
// breakdown widgets.
var statsMetrics = []monitorv1.Metric{
	monitorv1.Metric_METRIC_CALLS, monitorv1.Metric_METRIC_ERRORS, monitorv1.Metric_METRIC_ERROR_RATE,
	monitorv1.Metric_METRIC_LATENCY_P50, monitorv1.Metric_METRIC_LATENCY_P95, monitorv1.Metric_METRIC_LATENCY_P99,
	monitorv1.Metric_METRIC_LATENCY_AVG, monitorv1.Metric_METRIC_REQUEST_BYTES, monitorv1.Metric_METRIC_RESPONSE_BYTES,
}

func metricAllowed(t monitorv1.WidgetType, m monitorv1.Metric) bool {
	switch t {
	case monitorv1.WidgetType_WIDGET_TYPE_STAT:
		if m == monitorv1.Metric_METRIC_DISTINCT_CLIENTS || m == monitorv1.Metric_METRIC_DISTINCT_TARGETS || m == monitorv1.Metric_METRIC_TOOL_CALLS {
			return true
		}
	case monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES, monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN:
	default:
		return m == monitorv1.Metric_METRIC_UNSPECIFIED
	}
	for _, s := range statsMetrics {
		if s == m {
			return true
		}
	}
	return false
}

// NormalizeDashboard validates d in place, filling defaults and widget ids. It is exported
// so other front ends (the MCP tools) can report validation errors before saving.
func NormalizeDashboard(d *monitorv1.Dashboard) error {
	d.Name = strings.TrimSpace(d.GetName())
	if d.Name == "" || len(d.Name) > 200 {
		return invalid("dashboard name is required (max 200 characters)")
	}
	d.Description = strings.TrimSpace(d.GetDescription())
	if len(d.Description) > 2000 {
		return invalid("description is too long (max 2000 characters)")
	}
	if d.GetServerId() != "" {
		if _, err := uuid.Parse(d.GetServerId()); err != nil {
			return invalid("server_id must be a UUID")
		}
	}
	if d.GetRangeSeconds() == 0 {
		d.RangeSeconds = DefaultRangeSeconds
	}
	if d.GetRangeSeconds() < 60 || d.GetRangeSeconds() > MaxRangeSeconds {
		return invalid("range_seconds must be between 60 and %d", MaxRangeSeconds)
	}
	if len(d.GetWidgets()) > MaxWidgets {
		return invalid("a dashboard has at most %d widgets", MaxWidgets)
	}
	seen := map[string]bool{}
	for i, w := range d.GetWidgets() {
		if w == nil {
			return invalid("widget %d is empty", i)
		}
		if w.GetId() == "" {
			w.Id = newWidgetID()
		}
		if len(w.GetId()) > 64 || seen[w.GetId()] {
			return invalid("widget %d: id %q is too long or not unique", i, w.GetId())
		}
		seen[w.GetId()] = true
		if err := normalizeWidget(w); err != nil {
			return invalid("widget %q: %s", w.GetId(), err.Error())
		}
		if w.GetServerId() == "" && d.GetServerId() == "" && needsServer(w.GetType()) {
			return invalid("widget %q: set server_id on the widget or the dashboard", w.GetId())
		}
	}
	return nil
}

func needsServer(t monitorv1.WidgetType) bool {
	return t != monitorv1.WidgetType_WIDGET_TYPE_UNSPECIFIED
}

func normalizeWidget(w *monitorv1.Widget) error {
	if _, ok := monitorv1.WidgetType_name[int32(w.GetType())]; !ok || w.GetType() == monitorv1.WidgetType_WIDGET_TYPE_UNSPECIFIED {
		return errors.New("type is required")
	}
	w.Title = strings.TrimSpace(w.GetTitle())
	if len(w.GetTitle()) > 200 {
		return errors.New("title is too long (max 200 characters)")
	}
	switch w.GetType() {
	case monitorv1.WidgetType_WIDGET_TYPE_STAT, monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES, monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN:
		if w.GetMetric() == monitorv1.Metric_METRIC_UNSPECIFIED {
			w.Metric = monitorv1.Metric_METRIC_CALLS
		}
	}
	if !metricAllowed(w.GetType(), w.GetMetric()) {
		return fmt.Errorf("metric %s is not supported by %s widgets", w.GetMetric(), w.GetType())
	}
	if w.GetDimension() != monitorv1.Dimension_DIMENSION_UNSPECIFIED {
		if _, err := dimensionColumn(w.GetDimension()); err != nil {
			return errors.New("unsupported dimension")
		}
		if w.GetType() != monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN && w.GetType() != monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES {
			return errors.New("dimension applies only to breakdown and time series widgets")
		}
	} else if w.GetType() == monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN {
		return errors.New("breakdown widgets need a dimension")
	}
	if len(w.GetFilters()) > maxWidgetFilters {
		return fmt.Errorf("at most %d filters", maxWidgetFilters)
	}
	for _, f := range w.GetFilters() {
		if _, err := dimensionColumn(f.GetDimension()); err != nil {
			return errors.New("unsupported filter dimension")
		}
		if len(f.GetValues()) == 0 || len(f.GetValues()) > maxWidgetFilterValues {
			return fmt.Errorf("each filter needs 1 to %d values", maxWidgetFilterValues)
		}
		for _, v := range f.GetValues() {
			if len(v) > 500 {
				return errors.New("filter value is too long")
			}
		}
	}
	if w.GetLimit() > maxWidgetLimit {
		return fmt.Errorf("limit must be at most %d", maxWidgetLimit)
	}
	if w.GetWidth() == 0 {
		w.Width = 6
	}
	if w.GetWidth() > 12 {
		return errors.New("width must be between 1 and 12")
	}
	if w.GetServerId() != "" {
		if _, err := uuid.Parse(w.GetServerId()); err != nil {
			return errors.New("server_id must be a UUID")
		}
	}
	return nil
}

func marshalWidgets(ws []*monitorv1.Widget) ([]byte, error) {
	raw := make([]json.RawMessage, 0, len(ws))
	for _, w := range ws {
		b, err := protojson.Marshal(w)
		if err != nil {
			return nil, err
		}
		raw = append(raw, b)
	}
	return json.Marshal(raw)
}

func unmarshalWidgets(b []byte) ([]*monitorv1.Widget, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	out := make([]*monitorv1.Widget, 0, len(raw))
	for _, r := range raw {
		w := &monitorv1.Widget{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(r, w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, nil
}

const dashboardColumns = `id, name, description, server_id, range_seconds, widgets, version, created_at, updated_at`

func scanDashboard(row pgx.Row, withWidgets bool) (*monitorv1.Dashboard, error) {
	var (
		id               uuid.UUID
		serverID         *uuid.UUID
		rangeSeconds     int32
		widgets          []byte
		version          int64
		created, updated time.Time
		d                = &monitorv1.Dashboard{}
	)
	if err := row.Scan(&id, &d.Name, &d.Description, &serverID, &rangeSeconds, &widgets, &version, &created, &updated); err != nil {
		return nil, err
	}
	d.Id = id.String()
	if serverID != nil {
		d.ServerId = serverID.String()
	}
	d.RangeSeconds = uint32(rangeSeconds)
	d.Version = uint64(version)
	d.CreateTime = timestamppb.New(created)
	d.UpdateTime = timestamppb.New(updated)
	if withWidgets {
		ws, err := unmarshalWidgets(widgets)
		if err != nil {
			return nil, fmt.Errorf("stored widgets: %w", err)
		}
		d.Widgets = ws
	}
	return d, nil
}

func nullableUUID(s string) *uuid.UUID {
	if s == "" {
		return nil
	}
	u := uuid.MustParse(s) // validated by NormalizeDashboard
	return &u
}

// checkServers rejects references to MCP servers that do not exist in the caller's
// organization (widget server ids are not foreign keys, and the dashboard's server_id
// foreign key does not know about organizations). Servers of other organizations get the
// same error as unknown ones.
func (s *DashboardService) checkServers(ctx context.Context, orgID uuid.UUID, d *monitorv1.Dashboard) error {
	ids := map[string]bool{}
	if d.GetServerId() != "" {
		ids[d.GetServerId()] = true
	}
	for _, w := range d.GetWidgets() {
		if w.GetServerId() != "" {
			ids[w.GetServerId()] = true
		}
	}
	for id := range ids {
		var ok bool
		if err := s.pg.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_servers WHERE id = $1 AND org_id = $2)`, uuid.MustParse(id), orgID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("MCP server %s not found", id))
		}
	}
	return nil
}

func (s *DashboardService) ListDashboards(ctx context.Context, _ *connect.Request[monitorv1.ListDashboardsRequest]) (*connect.Response[monitorv1.ListDashboardsResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.Query(ctx, `SELECT `+dashboardColumns+` FROM dashboards WHERE org_id = $1 ORDER BY lower(name), id LIMIT 1000`, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListDashboardsResponse{}
	for rows.Next() {
		d, err := scanDashboard(rows, false)
		if err != nil {
			return nil, err
		}
		res.Dashboards = append(res.Dashboards, d)
	}
	return connect.NewResponse(res), rows.Err()
}

var errDashboardNotFound = connect.NewError(connect.CodeNotFound, errors.New("dashboard not found"))

// get loads a dashboard of the organization. Dashboards of other organizations are
// reported as not found.
func (s *DashboardService) get(ctx context.Context, orgID uuid.UUID, rawID string) (*monitorv1.Dashboard, error) {
	id, err := parseID("id", rawID)
	if err != nil {
		return nil, err
	}
	d, err := scanDashboard(s.pg.QueryRow(ctx, `SELECT `+dashboardColumns+` FROM dashboards WHERE id = $1 AND org_id = $2`, id, orgID), true)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errDashboardNotFound
	}
	return d, err
}

func (s *DashboardService) GetDashboard(ctx context.Context, req *connect.Request[monitorv1.GetDashboardRequest]) (*connect.Response[monitorv1.GetDashboardResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.get(ctx, p.OrgID, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.GetDashboardResponse{Dashboard: d}), nil
}

func (s *DashboardService) CreateDashboard(ctx context.Context, req *connect.Request[monitorv1.CreateDashboardRequest]) (*connect.Response[monitorv1.CreateDashboardResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	d := req.Msg.GetDashboard()
	if d == nil {
		return nil, invalid("dashboard is required")
	}
	if err := NormalizeDashboard(d); err != nil {
		return nil, err
	}
	if err := s.checkServers(ctx, p.OrgID, d); err != nil {
		return nil, err
	}
	widgets, err := marshalWidgets(d.GetWidgets())
	if err != nil {
		return nil, err
	}
	out, err := scanDashboard(s.pg.QueryRow(ctx, `INSERT INTO dashboards (id, org_id, name, description, server_id, range_seconds, widgets)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+dashboardColumns,
		uuid.New(), p.OrgID, d.GetName(), d.GetDescription(), nullableUUID(d.GetServerId()), int32(d.GetRangeSeconds()), widgets), true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.CreateDashboardResponse{Dashboard: out}), nil
}

func (s *DashboardService) UpdateDashboard(ctx context.Context, req *connect.Request[monitorv1.UpdateDashboardRequest]) (*connect.Response[monitorv1.UpdateDashboardResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	d := req.Msg.GetDashboard()
	if d == nil {
		return nil, invalid("dashboard is required")
	}
	id, err := parseID("dashboard.id", d.GetId())
	if err != nil {
		return nil, err
	}
	if err := NormalizeDashboard(d); err != nil {
		return nil, err
	}
	if err := s.checkServers(ctx, p.OrgID, d); err != nil {
		return nil, err
	}
	widgets, err := marshalWidgets(d.GetWidgets())
	if err != nil {
		return nil, err
	}
	out, err := scanDashboard(s.pg.QueryRow(ctx, `UPDATE dashboards SET name = $3, description = $4, server_id = $5,
			range_seconds = $6, widgets = $7, version = version + 1, updated_at = now()
		WHERE id = $1 AND org_id = $2 AND ($8 = 0 OR version = $8) RETURNING `+dashboardColumns,
		id, p.OrgID, d.GetName(), d.GetDescription(), nullableUUID(d.GetServerId()), int32(d.GetRangeSeconds()), widgets, int64(d.GetVersion())), true)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.get(ctx, p.OrgID, d.GetId()); gerr != nil {
			return nil, gerr
		}
		return nil, connect.NewError(connect.CodeAborted, errors.New("dashboard was changed by someone else; reload it and retry"))
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateDashboardResponse{Dashboard: out}), nil
}

func (s *DashboardService) DeleteDashboard(ctx context.Context, req *connect.Request[monitorv1.DeleteDashboardRequest]) (*connect.Response[monitorv1.DeleteDashboardResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `DELETE FROM dashboards WHERE id = $1 AND org_id = $2`, id, p.OrgID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errDashboardNotFound
	}
	return connect.NewResponse(&monitorv1.DeleteDashboardResponse{}), nil
}
