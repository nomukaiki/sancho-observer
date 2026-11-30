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

// TokenVerifier resolves ingest tokens to MCP server ids. It reads the control-plane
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
	found    bool
	serverID string
	hash     []byte
	expires  time.Time
}

func NewTokenVerifier(pool *pgxpool.Pool, positiveTTL, negativeTTL time.Duration) *TokenVerifier {
	return &TokenVerifier{pool: pool, positiveTTL: positiveTTL, negativeTTL: negativeTTL, cache: map[string]cacheEntry{}}
}

// Verify returns the server id for a full token string.
func (v *TokenVerifier) Verify(ctx context.Context, token string) (string, error) {
	pub, secret, err := tokens.Parse(token)
	if err != nil {
		return "", ErrInvalidToken
	}
	e, err := v.lookup(ctx, pub)
	if err != nil {
		return "", err
	}
	if !e.found || !tokens.Equal(secret, e.hash) {
		return "", ErrInvalidToken
	}
	return e.serverID, nil
}

func (v *TokenVerifier) lookup(ctx context.Context, publicID string) (cacheEntry, error) {
	now := time.Now()
	v.mu.Lock()
	e, ok := v.cache[publicID]
	v.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e, nil
	}

	var serverID string
	var hash []byte
	err := v.pool.QueryRow(ctx,
		`SELECT server_id::text, secret_hash FROM ingest_tokens WHERE public_id = $1 AND revoked_at IS NULL`,
		publicID).Scan(&serverID, &hash)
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
		e = cacheEntry{found: true, serverID: serverID, hash: hash, expires: now.Add(v.positiveTTL)}
	}

	v.mu.Lock()
	if len(v.cache) > 100_000 { // bound memory against token-guessing traffic
		v.cache = map[string]cacheEntry{}
	}
	v.cache[publicID] = e
	v.mu.Unlock()
	return e, nil
}
