package collector

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// ErrInvalidToken covers malformed, unknown and revoked tokens.
var ErrInvalidToken = errors.New("invalid or revoked token")

// Identity is what an ingest token resolves to. The OTLP endpoint planned in ADR 0002 will
// accept the same tokens (Authorization: Bearer) and resolve them with the same verifier.
type Identity struct {
	ServerID string
	OrgID    string
	// Organization retention, stamped into every stored row (ADR 0007).
	EventRetentionDays  uint16
	RollupRetentionDays uint16
}

// TokenVerifier resolves ingest tokens to MCP server identities. It reads the control-plane
// Postgres directly (read-only) and caches results, so the collector keeps accepting
// data while the monitor service is down.
type TokenVerifier struct {
	pool        *pgxpool.Pool
	positiveTTL time.Duration
	negativeTTL time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	found   bool
	id      Identity
	hash    []byte
	expires time.Time
}

func NewTokenVerifier(pool *pgxpool.Pool, positiveTTL, negativeTTL time.Duration) *TokenVerifier {
	return &TokenVerifier{pool: pool, positiveTTL: positiveTTL, negativeTTL: negativeTTL, cache: map[string]cacheEntry{}}
}

// Verify returns the identity for a full token string.
func (v *TokenVerifier) Verify(ctx context.Context, token string) (Identity, error) {
	pub, secret, err := tokens.Parse(token)
	if err != nil {
		return Identity{}, ErrInvalidToken
	}
	e, err := v.lookup(ctx, pub)
	if err != nil {
		return Identity{}, err
	}
	if !e.found || !tokens.Equal(secret, e.hash) {
		return Identity{}, ErrInvalidToken
	}
	return e.id, nil
}

func (v *TokenVerifier) lookup(ctx context.Context, publicID string) (cacheEntry, error) {
	now := time.Now()
	v.mu.Lock()
	e, ok := v.cache[publicID]
	v.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e, nil
	}

	var id Identity
	var hash []byte
	var ev, ru int32
	// Tokens of disabled organizations are treated as revoked.
	err := v.pool.QueryRow(ctx,
		`SELECT t.server_id::text, s.org_id::text, o.event_retention_days, o.rollup_retention_days, t.secret_hash
		FROM ingest_tokens t
		JOIN mcp_servers s ON s.id = t.server_id
		JOIN organizations o ON o.id = s.org_id
		WHERE t.public_id = $1 AND t.revoked_at IS NULL AND o.disabled_at IS NULL`,
		publicID).Scan(&id.ServerID, &id.OrgID, &ev, &ru, &hash)
	id.EventRetentionDays, id.RollupRetentionDays = clampDays(ev), clampDays(ru)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		e = cacheEntry{found: false, expires: now.Add(v.negativeTTL)}
	case err != nil:
		// Database unavailable: keep serving a stale positive entry rather than dropping data.
		if ok && e.found {
			return e, nil
		}
		return cacheEntry{}, err
	default:
		e = cacheEntry{found: true, id: id, hash: hash, expires: now.Add(v.positiveTTL)}
	}

	v.mu.Lock()
	if len(v.cache) > 100_000 { // bound memory against token-guessing traffic
		v.cache = map[string]cacheEntry{}
	}
	v.cache[publicID] = e
	v.mu.Unlock()
	return e, nil
}

func clampDays(d int32) uint16 {
	switch {
	case d < 1:
		return 1
	case d > 3650:
		return 3650
	}
	return uint16(d)
}
