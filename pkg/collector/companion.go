package collector

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	"github.com/nomukaiki/sancho-observer/pkg/companion"
)

// CompanionConfigs loads the stored companion configuration of an MCP server (ADR 0016).
// Revision 0 with a nil config means nothing is stored (defaults).
type CompanionConfigs interface {
	CompanionConfig(ctx context.Context, serverID uuid.UUID) (revision uint64, cfg *companionv1.CompanionConfig, err error)
}

// DefaultCompanionPoll is how often SDKs are told to poll for configuration changes.
const DefaultCompanionPoll = 5 * time.Minute

// WithCompanionConfigs sets where GetCompanionConfig reads configurations from. Without it,
// every server gets the defaults (revision 0).
func (s *Service) WithCompanionConfigs(c CompanionConfigs) *Service {
	s.companion = c
	return s
}

// GetCompanionConfig serves the token's server configuration, reduced to what applies to
// the caller's server version (companion.Effective).
func (s *Service) GetCompanionConfig(ctx context.Context, req *connect.Request[collectorv1.GetCompanionConfigRequest]) (*connect.Response[collectorv1.GetCompanionConfigResponse], error) {
	ident, err := s.identify(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	sid, _ := uuid.Parse(ident.ServerID)
	res := &collectorv1.GetCompanionConfigResponse{PollAfterMs: uint32(DefaultCompanionPoll / time.Millisecond)}
	var cfg *companionv1.CompanionConfig
	if s.companion != nil {
		rev, c, err := s.companion.CompanionConfig(ctx, sid)
		if err != nil {
			s.log.Error("companion config lookup failed", "err", err, "server_id", ident.ServerID)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("configuration unavailable, retry later"))
		}
		res.Revision, cfg = rev, c
	}
	if known := req.Msg.GetKnownRevision(); known != 0 && known == res.Revision {
		res.NotModified = true
		return connect.NewResponse(res), nil
	}
	res.Config = companion.Effective(cfg, req.Msg.GetResource().GetServerVersion(), time.Now())
	return connect.NewResponse(res), nil
}

// PostgresCompanionConfigs reads companion_configs from the control-plane database and
// caches each server's row for ttl, so polling SDKs do not reach Postgres every time.
type PostgresCompanionConfigs struct {
	pool *pgxpool.Pool
	ttl  time.Duration

	mu    sync.Mutex
	cache map[uuid.UUID]companionEntry
}

type companionEntry struct {
	rev     uint64
	cfg     *companionv1.CompanionConfig
	expires time.Time
}

func NewPostgresCompanionConfigs(pool *pgxpool.Pool, ttl time.Duration) *PostgresCompanionConfigs {
	return &PostgresCompanionConfigs{pool: pool, ttl: ttl, cache: map[uuid.UUID]companionEntry{}}
}

func (p *PostgresCompanionConfigs) CompanionConfig(ctx context.Context, serverID uuid.UUID) (uint64, *companionv1.CompanionConfig, error) {
	now := time.Now()
	p.mu.Lock()
	e, ok := p.cache[serverID]
	p.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e.rev, e.cfg, nil
	}
	var rev int64
	var raw []byte
	err := p.pool.QueryRow(ctx, `SELECT revision, config FROM companion_configs WHERE server_id = $1`, serverID).Scan(&rev, &raw)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		e = companionEntry{}
	case err != nil:
		return 0, nil, err
	default:
		cfg, err := companion.Unmarshal(raw)
		if err != nil {
			return 0, nil, err
		}
		e = companionEntry{rev: uint64(rev), cfg: cfg}
	}
	e.expires = now.Add(p.ttl)
	p.mu.Lock()
	if len(p.cache) > 10000 {
		clear(p.cache)
	}
	p.cache[serverID] = e
	p.mu.Unlock()
	return e.rev, e.cfg, nil
}
