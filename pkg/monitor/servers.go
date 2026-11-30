package monitor

import (
	"context"
	"errors"
	"net/url"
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
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// ServerService implements registration of MCP servers and their ingest tokens.
type ServerService struct {
	pg *pgxpool.Pool
	ch driver.Conn
}

var _ monitorv1connect.ServerServiceHandler = (*ServerService)(nil)

func NewServerService(pg *pgxpool.Pool, ch driver.Conn) *ServerService {
	return &ServerService{pg: pg, ch: ch}
}

func validateServerFields(name, rawURL string) (string, string, error) {
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if name == "" || len(name) > 200 {
		return "", "", connect.NewError(connect.CodeInvalidArgument, errors.New("name is required (max 200 characters)"))
	}
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(rawURL) > 2000 {
			return "", "", connect.NewError(connect.CodeInvalidArgument, errors.New("url must be an absolute http(s) URL"))
		}
	}
	return name, rawURL, nil
}

func parseID(field, id string) (uuid.UUID, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New(field+" must be a UUID"))
	}
	return u, nil
}

func (s *ServerService) CreateServer(ctx context.Context, req *connect.Request[monitorv1.CreateServerRequest]) (*connect.Response[monitorv1.CreateServerResponse], error) {
	name, u, err := validateServerFields(req.Msg.GetName(), req.Msg.GetUrl())
	if err != nil {
		return nil, err
	}
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id := uuid.New()
	srv := &monitorv1.McpServer{Id: id.String(), Name: name, Url: u}
	var created time.Time
	if err := tx.QueryRow(ctx, `INSERT INTO mcp_servers (id, name, url) VALUES ($1, $2, $3) RETURNING created_at`, id, name, u).Scan(&created); err != nil {
		return nil, err
	}
	srv.CreateTime = timestamppb.New(created)
	srv.UpdateTime = srv.CreateTime

	tok, secret, err := insertToken(ctx, tx, id, "default")
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.CreateServerResponse{Server: srv, Token: tok, TokenSecret: secret}), nil
}

func insertToken(ctx context.Context, tx pgx.Tx, serverID uuid.UUID, name string) (*monitorv1.IngestToken, string, error) {
	t, err := tokens.New()
	if err != nil {
		return nil, "", err
	}
	id := uuid.New()
	var created time.Time
	if err := tx.QueryRow(ctx,
		`INSERT INTO ingest_tokens (id, server_id, name, public_id, secret_hash) VALUES ($1, $2, $3, $4, $5) RETURNING created_at`,
		id, serverID, name, t.PublicID, t.SecretHash).Scan(&created); err != nil {
		return nil, "", err
	}
	return &monitorv1.IngestToken{
		Id: id.String(), ServerId: serverID.String(), Name: name,
		DisplayPrefix: tokens.DisplayPrefix(t.PublicID), CreateTime: timestamppb.New(created),
	}, t.String(), nil
}

func (s *ServerService) lastEventTimes(ctx context.Context) map[string]time.Time {
	out := map[string]time.Time{}
	rows, err := s.ch.Query(ctx, `SELECT toString(server_id), max(minute) FROM events_1m GROUP BY server_id`)
	if err != nil {
		return out // analytics store down: still list servers
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var t time.Time
		if rows.Scan(&id, &t) == nil {
			out[id] = t
		}
	}
	return out
}

func (s *ServerService) ListServers(ctx context.Context, _ *connect.Request[monitorv1.ListServersRequest]) (*connect.Response[monitorv1.ListServersResponse], error) {
	rows, err := s.pg.Query(ctx, `SELECT id::text, name, url, created_at, updated_at FROM mcp_servers ORDER BY name, created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	last := s.lastEventTimes(ctx)
	res := &monitorv1.ListServersResponse{}
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		if t, ok := last[srv.Id]; ok {
			srv.LastEventTime = timestamppb.New(t)
		}
		res.Servers = append(res.Servers, srv)
	}
	return connect.NewResponse(res), rows.Err()
}

func scanServer(row pgx.Row) (*monitorv1.McpServer, error) {
	var id, name, u string
	var created, updated time.Time
	if err := row.Scan(&id, &name, &u, &created, &updated); err != nil {
		return nil, err
	}
	return &monitorv1.McpServer{Id: id, Name: name, Url: u, CreateTime: timestamppb.New(created), UpdateTime: timestamppb.New(updated)}, nil
}

func (s *ServerService) getServer(ctx context.Context, id uuid.UUID) (*monitorv1.McpServer, error) {
	srv, err := scanServer(s.pg.QueryRow(ctx, `SELECT id::text, name, url, created_at, updated_at FROM mcp_servers WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	return srv, err
}

func (s *ServerService) GetServer(ctx context.Context, req *connect.Request[monitorv1.GetServerRequest]) (*connect.Response[monitorv1.GetServerResponse], error) {
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	srv, err := s.getServer(ctx, id)
	if err != nil {
		return nil, err
	}
	if t, ok := s.lastEventTimes(ctx)[srv.Id]; ok {
		srv.LastEventTime = timestamppb.New(t)
	}
	return connect.NewResponse(&monitorv1.GetServerResponse{Server: srv}), nil
}

func (s *ServerService) UpdateServer(ctx context.Context, req *connect.Request[monitorv1.UpdateServerRequest]) (*connect.Response[monitorv1.UpdateServerResponse], error) {
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	name, u, err := validateServerFields(req.Msg.GetName(), req.Msg.GetUrl())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `UPDATE mcp_servers SET name = $2, url = $3, updated_at = now() WHERE id = $1`, id, name, u)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	srv, err := s.getServer(ctx, id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateServerResponse{Server: srv}), nil
}

func (s *ServerService) DeleteServer(ctx context.Context, req *connect.Request[monitorv1.DeleteServerRequest]) (*connect.Response[monitorv1.DeleteServerResponse], error) {
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `DELETE FROM mcp_servers WHERE id = $1`, id) // tokens cascade
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	return connect.NewResponse(&monitorv1.DeleteServerResponse{}), nil
}

func (s *ServerService) CreateToken(ctx context.Context, req *connect.Request[monitorv1.CreateTokenRequest]) (*connect.Response[monitorv1.CreateTokenResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	if _, err := s.getServer(ctx, sid); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if len(name) > 200 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name too long"))
	}
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tok, secret, err := insertToken(ctx, tx, sid, name)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.CreateTokenResponse{Token: tok, TokenSecret: secret}), nil
}

func (s *ServerService) ListTokens(ctx context.Context, req *connect.Request[monitorv1.ListTokensRequest]) (*connect.Response[monitorv1.ListTokensResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.Query(ctx, `SELECT id::text, server_id::text, name, public_id, created_at, revoked_at
		FROM ingest_tokens WHERE server_id = $1 ORDER BY created_at`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListTokensResponse{}
	for rows.Next() {
		var id, serverID, name, pub string
		var created time.Time
		var revoked *time.Time
		if err := rows.Scan(&id, &serverID, &name, &pub, &created, &revoked); err != nil {
			return nil, err
		}
		t := &monitorv1.IngestToken{Id: id, ServerId: serverID, Name: name, DisplayPrefix: tokens.DisplayPrefix(pub), CreateTime: timestamppb.New(created)}
		if revoked != nil {
			t.RevokeTime = timestamppb.New(*revoked)
		}
		res.Tokens = append(res.Tokens, t)
	}
	return connect.NewResponse(res), rows.Err()
}

func (s *ServerService) RevokeToken(ctx context.Context, req *connect.Request[monitorv1.RevokeTokenRequest]) (*connect.Response[monitorv1.RevokeTokenResponse], error) {
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `UPDATE ingest_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("active token not found"))
	}
	return connect.NewResponse(&monitorv1.RevokeTokenResponse{}), nil
}
