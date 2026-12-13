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
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// ServerService implements registration of MCP servers and their ingest tokens. Every query
// is scoped to the caller's organization (org_id); see tenancy.go.
type ServerService struct {
	pg     *pgxpool.Pool
	ch     driver.Conn
	store  *account.Store
	limits Limits // nil: no quotas
}

var _ monitorv1connect.ServerServiceHandler = (*ServerService)(nil)

func NewServerService(pg *pgxpool.Pool, ch driver.Conn, store *account.Store, limits Limits) *ServerService {
	return &ServerService{pg: pg, ch: ch, store: store, limits: limits}
}

// checkLimits lets Options.Limits refuse creating one more token (and, if newServer, one
// more server). It runs inside the creating transaction after locking the organization
// row, so concurrent creations cannot overshoot.
func (s *ServerService) checkLimits(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, newServer bool) error {
	if s.limits == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, orgID); err != nil {
		return err
	}
	return s.limits.CheckCreate(ctx, tx, orgID, newServer)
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
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	name, u, err := validateServerFields(req.Msg.GetName(), req.Msg.GetUrl())
	if err != nil {
		return nil, err
	}
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.checkLimits(ctx, tx, p.OrgID, true); err != nil {
		return nil, err
	}
	withToken := !req.Msg.GetWithoutToken()
	id := uuid.New()
	srv := &monitorv1.McpServer{Id: id.String(), Name: name, Url: u}
	var created time.Time
	if err := tx.QueryRow(ctx, `INSERT INTO mcp_servers (id, org_id, name, url) VALUES ($1, $2, $3, $4) RETURNING created_at`, id, p.OrgID, name, u).Scan(&created); err != nil {
		return nil, err
	}
	srv.CreateTime = timestamppb.New(created)
	srv.UpdateTime = srv.CreateTime

	var tok *monitorv1.IngestToken
	var secret string
	if withToken {
		if tok, secret, err = insertToken(ctx, tx, id, "default", nil); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.store.Record(ctx, "server.create", "server", id.String(), map[string]string{"name": name})
	if tok != nil {
		s.store.Record(ctx, "token.create", "token", tok.Id, map[string]string{"server_id": id.String(), "prefix": tok.DisplayPrefix, "name": tok.Name})
	}
	return connect.NewResponse(&monitorv1.CreateServerResponse{Server: srv, Token: tok, TokenSecret: secret}), nil
}

// maxRevokeDelay bounds scheduled revocations (rotation grace periods).
const maxRevokeDelay = 30 * 24 * time.Hour

func insertToken(ctx context.Context, tx pgx.Tx, serverID uuid.UUID, name string, expires *time.Time) (*monitorv1.IngestToken, string, error) {
	t, err := tokens.New()
	if err != nil {
		return nil, "", err
	}
	id := uuid.New()
	var created time.Time
	if err := tx.QueryRow(ctx,
		`INSERT INTO ingest_tokens (id, server_id, name, public_id, secret_hash, expires_at) VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		id, serverID, name, t.PublicID, t.SecretHash, expires).Scan(&created); err != nil {
		return nil, "", err
	}
	tok := &monitorv1.IngestToken{
		Id: id.String(), ServerId: serverID.String(), Name: name,
		DisplayPrefix: tokens.DisplayPrefix(t.PublicID), CreateTime: timestamppb.New(created),
	}
	if expires != nil {
		tok.ExpireTime = timestamppb.New(*expires)
	}
	return tok, t.String(), nil
}

// lastEventTimes returns the latest rollup minute per server, for the given servers only.
func (s *ServerService) lastEventTimes(ctx context.Context, ids []string) map[string]time.Time {
	out := map[string]time.Time{}
	if len(ids) == 0 || s.ch == nil {
		return out
	}
	rows, err := s.ch.Query(ctx, `SELECT toString(server_id), max(minute) FROM events_1m
		WHERE has(arrayMap(x -> toUUID(x), ?), server_id) GROUP BY server_id`, ids)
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
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.Query(ctx, `SELECT id::text, name, url, created_at, updated_at FROM mcp_servers WHERE org_id = $1 ORDER BY name, created_at`, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListServersResponse{}
	var ids []string
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		res.Servers = append(res.Servers, srv)
		ids = append(ids, srv.Id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	last := s.lastEventTimes(ctx, ids)
	for _, srv := range res.Servers {
		if t, ok := last[srv.Id]; ok {
			srv.LastEventTime = timestamppb.New(t)
		}
	}
	return connect.NewResponse(res), nil
}

func scanServer(row pgx.Row) (*monitorv1.McpServer, error) {
	var id, name, u string
	var created, updated time.Time
	if err := row.Scan(&id, &name, &u, &created, &updated); err != nil {
		return nil, err
	}
	return &monitorv1.McpServer{Id: id, Name: name, Url: u, CreateTime: timestamppb.New(created), UpdateTime: timestamppb.New(updated)}, nil
}

// getServer loads a server of the caller's organization; servers of other organizations
// are not found.
func (s *ServerService) getServer(ctx context.Context, orgID, id uuid.UUID) (*monitorv1.McpServer, error) {
	srv, err := scanServer(s.pg.QueryRow(ctx, `SELECT id::text, name, url, created_at, updated_at FROM mcp_servers WHERE id = $1 AND org_id = $2`, id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errServerNotFound
	}
	return srv, err
}

func (s *ServerService) GetServer(ctx context.Context, req *connect.Request[monitorv1.GetServerRequest]) (*connect.Response[monitorv1.GetServerResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	srv, err := s.getServer(ctx, p.OrgID, id)
	if err != nil {
		return nil, err
	}
	if t, ok := s.lastEventTimes(ctx, []string{srv.Id})[srv.Id]; ok {
		srv.LastEventTime = timestamppb.New(t)
	}
	return connect.NewResponse(&monitorv1.GetServerResponse{Server: srv}), nil
}

func (s *ServerService) UpdateServer(ctx context.Context, req *connect.Request[monitorv1.UpdateServerRequest]) (*connect.Response[monitorv1.UpdateServerResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	name, u, err := validateServerFields(req.Msg.GetName(), req.Msg.GetUrl())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `UPDATE mcp_servers SET name = $3, url = $4, updated_at = now() WHERE id = $1 AND org_id = $2`, id, p.OrgID, name, u)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errServerNotFound
	}
	s.store.Record(ctx, "server.update", "server", id.String(), map[string]string{"name": name, "url": u})
	srv, err := s.getServer(ctx, p.OrgID, id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateServerResponse{Server: srv}), nil
}

func (s *ServerService) DeleteServer(ctx context.Context, req *connect.Request[monitorv1.DeleteServerRequest]) (*connect.Response[monitorv1.DeleteServerResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	tag, err := s.pg.Exec(ctx, `DELETE FROM mcp_servers WHERE id = $1 AND org_id = $2`, id, p.OrgID) // tokens cascade
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errServerNotFound
	}
	s.store.Record(ctx, "server.delete", "server", id.String(), nil)
	return connect.NewResponse(&monitorv1.DeleteServerResponse{}), nil
}

func (s *ServerService) CreateToken(ctx context.Context, req *connect.Request[monitorv1.CreateTokenRequest]) (*connect.Response[monitorv1.CreateTokenResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	if _, err := s.getServer(ctx, p.OrgID, sid); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if len(name) > 200 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name too long"))
	}
	var expires *time.Time
	if req.Msg.ExpireTime != nil {
		if err := req.Msg.GetExpireTime().CheckValid(); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expire_time is not a valid time"))
		}
		t := req.Msg.GetExpireTime().AsTime()
		if !t.After(time.Now()) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expire_time must be in the future"))
		}
		expires = &t
	}
	tx, err := s.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.checkLimits(ctx, tx, p.OrgID, false); err != nil {
		return nil, err
	}
	tok, secret, err := insertToken(ctx, tx, sid, name, expires)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	details := map[string]string{"server_id": sid.String(), "prefix": tok.DisplayPrefix, "name": name}
	if expires != nil {
		details["expires_at"] = expires.UTC().Format(time.RFC3339)
	}
	s.store.Record(ctx, "token.create", "token", tok.Id, details)
	return connect.NewResponse(&monitorv1.CreateTokenResponse{Token: tok, TokenSecret: secret}), nil
}

func (s *ServerService) ListTokens(ctx context.Context, req *connect.Request[monitorv1.ListTokensRequest]) (*connect.Response[monitorv1.ListTokensResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	if _, err := s.getServer(ctx, p.OrgID, sid); err != nil {
		return nil, err
	}
	rows, err := s.pg.Query(ctx, `SELECT t.id::text, t.server_id::text, t.name, t.public_id, t.created_at, t.revoked_at, t.expires_at, t.last_used_at
		FROM ingest_tokens t JOIN mcp_servers s ON s.id = t.server_id
		WHERE t.server_id = $1 AND s.org_id = $2 ORDER BY t.created_at`, sid, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListTokensResponse{}
	for rows.Next() {
		var id, serverID, name, pub string
		var created time.Time
		var revoked, expires, used *time.Time
		if err := rows.Scan(&id, &serverID, &name, &pub, &created, &revoked, &expires, &used); err != nil {
			return nil, err
		}
		t := &monitorv1.IngestToken{Id: id, ServerId: serverID, Name: name, DisplayPrefix: tokens.DisplayPrefix(pub), CreateTime: timestamppb.New(created)}
		if revoked != nil {
			t.RevokeTime = timestamppb.New(*revoked)
		}
		if expires != nil {
			t.ExpireTime = timestamppb.New(*expires)
		}
		if used != nil {
			t.LastUseTime = timestamppb.New(*used)
		}
		res.Tokens = append(res.Tokens, t)
	}
	return connect.NewResponse(res), rows.Err()
}

func (s *ServerService) RevokeToken(ctx context.Context, req *connect.Request[monitorv1.RevokeTokenRequest]) (*connect.Response[monitorv1.RevokeTokenResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("id", req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	at := time.Now()
	if req.Msg.RevokeTime != nil {
		if err := req.Msg.GetRevokeTime().CheckValid(); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("revoke_time is not a valid time"))
		}
		if t := req.Msg.GetRevokeTime().AsTime(); t.After(at) {
			if t.Sub(at) > maxRevokeDelay {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("revoke_time must be at most 30 days ahead"))
			}
			at = t
		}
	}
	// An active token, or one whose scheduled revocation is later than the new time.
	var prefix string
	err = s.pg.QueryRow(ctx, `UPDATE ingest_tokens t SET revoked_at = $3 FROM mcp_servers s
		WHERE t.id = $1 AND (t.revoked_at IS NULL OR t.revoked_at > $3) AND s.id = t.server_id AND s.org_id = $2
		RETURNING t.public_id`, id, p.OrgID, at).Scan(&prefix)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("active token not found"))
	}
	if err != nil {
		return nil, err
	}
	details := map[string]string{"prefix": tokens.DisplayPrefix(prefix)}
	if req.Msg.RevokeTime != nil {
		details["revoke_at"] = at.UTC().Format(time.RFC3339)
	}
	s.store.Record(ctx, "token.revoke", "token", id.String(), details)
	return connect.NewResponse(&monitorv1.RevokeTokenResponse{}), nil
}
