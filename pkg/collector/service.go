// Package collector implements sancho.collector.v1.CollectorService: it authenticates
// SDK batches by token and writes them to ClickHouse.
package collector

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1/collectorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

const insertEvents = `INSERT INTO events (
	server_id, event_id, timestamp, duration_us, method, target, status, error_code, error_message,
	client_name, client_version, client_title, protocol_version, transport,
	trace_id, span_id, parent_span_id, session_key, jsonrpc_request_id,
	request_bytes, response_bytes,
	sdk_name, sdk_version, sdk_language, server_name, server_version, instance_id,
	attributes, resource_attributes, arguments_json, result_json, payload_truncated,
	retention_days, rollup_retention_days, user_agent, client_inferred,
	user_id, account_id, traits,
	client_capabilities, client_capabilities_known)`

const insertCatalog = `INSERT INTO catalog_snapshots (server_id, hash, time, tools_json, prompts_json, resources_json, retention_days)`

// Verifier resolves an ingest token to the MCP server (and organization) it belongs to. It returns
// ErrInvalidToken for malformed, unknown or revoked tokens; any other error means the
// lookup could not be done and the batch is rejected as retryable (Unavailable).
//
// TokenVerifier is the engine's implementation. Distributions can wrap it to add checks
// such as plan quotas or rate limits before a batch is accepted.
type Verifier interface {
	Verify(ctx context.Context, token string) (Identity, error)
}

var _ Verifier = (*TokenVerifier)(nil)

type Service struct {
	verifier Verifier
	ch       driver.Conn
	log      *slog.Logger
	hints    *clientHints

	companion CompanionConfigs // nil: defaults for every server
}

var _ collectorv1connect.CollectorServiceHandler = (*Service)(nil)

func NewService(v Verifier, ch driver.Conn, log *slog.Logger) *Service {
	return &Service{verifier: v, ch: ch, log: log, hints: newClientHints()}
}

func (s *Service) Export(ctx context.Context, req *connect.Request[collectorv1.ExportRequest]) (*connect.Response[collectorv1.ExportResponse], error) {
	ident, err := s.identify(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	serverID := ident.ServerID
	sid, _ := uuid.Parse(serverID)

	msg := req.Msg
	if len(msg.GetEvents()) > MaxEventsPerBatch {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many events in batch (max 1000)"))
	}
	if len(msg.GetCatalogs()) > MaxCatalogsPerBatch {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many catalogs in batch (max 5)"))
	}

	now := time.Now()
	res := &collectorv1.ExportResponse{}
	rows := make([]Row, 0, len(msg.GetEvents()))
	for _, e := range msg.GetEvents() {
		r, err := ToRow(e, now)
		if err != nil {
			res.RejectedEvents = append(res.RejectedEvents, &collectorv1.RejectedEvent{EventId: e.GetEventId(), Reason: err.Error()})
			continue
		}
		rows = append(rows, r)
	}
	s.hints.resolve(sid, rows)

	insertCtx := asyncInsert(ctx)
	if len(rows) > 0 && ident.Discard {
		if err := s.countIgnored(insertCtx, sid, ident, rows); err != nil {
			s.log.Warn("count ignored events", "err", err, "server_id", serverID)
		}
	} else if len(rows) > 0 {
		if err := s.writeEvents(insertCtx, sid, ident, msg.GetResource(), rows); err != nil {
			s.log.Error("insert events failed", "err", err, "server_id", serverID, "rows", len(rows))
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("storage unavailable, retry later"))
		}
	}
	if len(msg.GetCatalogs()) > 0 {
		if err := s.writeCatalogs(insertCtx, sid, ident, msg.GetCatalogs()); err != nil {
			s.log.Error("insert catalog failed", "err", err, "server_id", serverID)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("storage unavailable, retry later"))
		}
	}
	res.AcceptedEvents = uint32(len(rows))
	s.log.Debug("export", "server_id", serverID, "accepted", len(rows), "rejected", len(res.RejectedEvents))
	return connect.NewResponse(res), nil
}

// identify resolves the batch's bearer token to its MCP server and organization.
func (s *Service) identify(ctx context.Context, h http.Header) (Identity, error) {
	ident, err := s.verifier.Verify(ctx, tokens.FromAuthorization(h.Get("Authorization")))
	if err != nil {
		if errors.Is(err, ErrInvalidToken) {
			return Identity{}, connect.NewError(connect.CodeUnauthenticated, err)
		}
		s.log.Error("token lookup failed", "err", err)
		return Identity{}, connect.NewError(connect.CodeUnavailable, errors.New("token verification unavailable"))
	}
	return ident, nil
}

// asyncInsert lets ClickHouse merge many small SDK batches into larger parts; waiting for
// them keeps the acknowledgement durable.
func asyncInsert(ctx context.Context) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"async_insert":          1,
		"wait_for_async_insert": 1,
	}))
}

func (s *Service) writeEvents(ctx context.Context, serverID uuid.UUID, ident Identity, res *collectorv1.Resource, rows []Row) error {
	batch, err := s.ch.PrepareBatch(ctx, insertEvents)
	if err != nil {
		return err
	}
	resAttrs := Attributes(res.GetAttributes())
	for _, r := range rows {
		if err := batch.Append(
			serverID, r.EventID, r.Timestamp, r.DurationUS, r.Method, r.Target, r.Status, r.ErrorCode, r.ErrorMessage,
			r.ClientName, r.ClientVersion, r.ClientTitle, r.ProtocolVersion, r.Transport,
			r.TraceID, r.SpanID, r.ParentSpanID, r.SessionKey, r.JSONRPCRequestID,
			r.RequestBytes, r.ResponseBytes,
			trunc(res.GetSdkName(), maxShortLen), trunc(res.GetSdkVersion(), maxShortLen), trunc(res.GetSdkLanguage(), maxShortLen),
			trunc(res.GetServerName(), maxShortLen), trunc(res.GetServerVersion(), maxShortLen), trunc(res.GetInstanceId(), maxShortLen),
			r.Attributes, resAttrs, r.ArgumentsJSON, r.ResultJSON, r.PayloadTruncated,
			ident.EventRetentionDays, ident.RollupRetentionDays, r.UserAgent, r.ClientInferred,
			r.UserID, r.AccountID, r.Traits,
			r.ClientCapabilities, r.ClientCapabilitiesKnown,
		); err != nil {
			_ = batch.Abort()
			return err
		}
	}
	return batch.Send()
}

// countIgnored records events accepted but not stored (Identity.Discard), per day.
func (s *Service) countIgnored(ctx context.Context, serverID uuid.UUID, ident Identity, rows []Row) error {
	perDay := map[time.Time]uint64{}
	for _, r := range rows {
		d := r.Timestamp.UTC().Truncate(24 * time.Hour)
		perDay[d]++
	}
	batch, err := s.ch.PrepareBatch(ctx, `INSERT INTO usage_daily (server_id, day, kind, client_name, events, bytes, payload_bytes, ignored_events, retention_days)`)
	if err != nil {
		return err
	}
	for d, n := range perDay {
		if err := batch.Append(serverID, d, "other", "", uint64(0), uint64(0), uint64(0), n, ident.EventRetentionDays); err != nil {
			_ = batch.Abort()
			return err
		}
	}
	return batch.Send()
}

type catalogItem struct {
	Name         string `json:"name"`
	Title        string `json:"title,omitempty"`
	Description  string `json:"description,omitempty"`
	InputSchema  string `json:"input_schema,omitempty"`
	OutputSchema string `json:"output_schema,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	IsTemplate   bool   `json:"is_template,omitempty"`
}

func (s *Service) writeCatalogs(ctx context.Context, serverID uuid.UUID, ident Identity, cats []*collectorv1.CatalogSnapshot) error {
	batch, err := s.ch.PrepareBatch(ctx, insertCatalog)
	if err != nil {
		return err
	}
	for _, c := range cats {
		var tools, prompts, resources []catalogItem
		for _, t := range c.GetTools() {
			tools = append(tools, catalogItem{Name: t.GetName(), Title: t.GetTitle(), Description: t.GetDescription(),
				InputSchema: t.GetInputSchemaJson(), OutputSchema: t.GetOutputSchemaJson()})
		}
		for _, p := range c.GetPrompts() {
			prompts = append(prompts, catalogItem{Name: p.GetName(), Title: p.GetTitle(), Description: p.GetDescription()})
		}
		for _, r := range c.GetResources() {
			resources = append(resources, catalogItem{Name: r.GetUri(), Title: r.GetName(), Description: r.GetDescription(),
				MimeType: r.GetMimeType(), IsTemplate: r.GetIsTemplate()})
		}
		ts := time.Now().UTC()
		if c.GetTimeUnixNano() != 0 {
			ts = time.Unix(0, int64(c.GetTimeUnixNano())).UTC()
		}
		hash := c.GetHash()
		if hash == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("catalog hash is required"))
		}
		if err := batch.Append(serverID, trunc(hash, 128), ts, mustJSON(tools), mustJSON(prompts), mustJSON(resources), ident.RollupRetentionDays); err != nil {
			_ = batch.Abort()
			return err
		}
	}
	return batch.Send()
}

func mustJSON(v any) string {
	if v == nil {
		return "[]"
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return "[]"
	}
	return string(b)
}
