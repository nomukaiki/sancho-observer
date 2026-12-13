package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store keeps clients, codes and tokens in Postgres (tables from migration 0004_oauth).
// Codes and tokens are stored as SHA-256 hashes, with the organization they act in
// (org_id, authoritative over the identity's copy).
type Store struct {
	pg *pgxpool.Pool
}

func NewStore(pg *pgxpool.Pool) *Store { return &Store{pg: pg} }

// Client is a registered or metadata-document client. All clients are public.
type Client struct {
	ID           string
	Kind         string // "dcr", "cimd" or "native" (Options.NativeClients, never stored)
	Name         string
	ClientURI    string
	RedirectURIs []string
	FetchedAt    time.Time // cimd only
}

func (st *Store) getClient(ctx context.Context, id string) (*Client, error) {
	c := &Client{}
	var fetched *time.Time
	err := st.pg.QueryRow(ctx, `SELECT id, kind, name, client_uri, redirect_uris, fetched_at FROM oauth_clients WHERE id = $1`, id).
		Scan(&c.ID, &c.Kind, &c.Name, &c.ClientURI, &c.RedirectURIs, &fetched)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if fetched != nil {
		c.FetchedAt = *fetched
	}
	return c, err
}

func (st *Store) saveClient(ctx context.Context, c *Client) error {
	var fetched *time.Time
	if !c.FetchedAt.IsZero() {
		fetched = &c.FetchedAt
	}
	_, err := st.pg.Exec(ctx, `INSERT INTO oauth_clients (id, kind, name, client_uri, redirect_uris, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, client_uri = EXCLUDED.client_uri,
			redirect_uris = EXCLUDED.redirect_uris, fetched_at = EXCLUDED.fetched_at`,
		c.ID, c.Kind, c.Name, c.ClientURI, c.RedirectURIs, fetched)
	return err
}

type codeRow struct {
	clientID, redirectURI, challenge, scope, resource string
	identity                                          Identity
}

func (st *Store) createCode(ctx context.Context, code string, c codeRow, ttl time.Duration) error {
	id, err := json.Marshal(c.identity)
	if err != nil {
		return err
	}
	if c.identity.OrgID == uuid.Nil {
		return errors.New("oauth: authorization without organization")
	}
	_, err = st.pg.Exec(ctx, `INSERT INTO oauth_codes (code_hash, client_id, redirect_uri, code_challenge, scope, resource, org_id, identity, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + make_interval(secs => $9))`,
		hashToken(code), c.clientID, c.redirectURI, c.challenge, c.scope, c.resource, c.identity.OrgID, id, ttl.Seconds())
	return err
}

// consumeCode deletes and returns an unexpired code (single use), or nil.
func (st *Store) consumeCode(ctx context.Context, code string) (*codeRow, error) {
	c := &codeRow{}
	var id []byte
	var valid bool
	var org uuid.UUID
	err := st.pg.QueryRow(ctx, `DELETE FROM oauth_codes WHERE code_hash = $1
		RETURNING client_id, redirect_uri, code_challenge, scope, resource, org_id, identity, expires_at > now()`, hashToken(code)).
		Scan(&c.clientID, &c.redirectURI, &c.challenge, &c.scope, &c.resource, &org, &id, &valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, nil
	}
	if err := json.Unmarshal(id, &c.identity); err != nil {
		return nil, err
	}
	c.identity.OrgID = org
	return c, nil
}

type tokenRow struct {
	family                    uuid.UUID
	clientID, scope, resource string
	identity                  Identity
	expiresAt                 time.Time
}

func (t *tokenRow) grant() *Grant {
	return &Grant{Identity: t.identity, ClientID: t.clientID, Scopes: strings.Fields(t.scope), Resource: t.resource, ExpiresAt: t.expiresAt}
}

// issuedTokens is the token endpoint's response material.
type issuedTokens struct {
	access, refresh string
	accessTTL       time.Duration
	scope           string
}

func (st *Store) issue(ctx context.Context, t tokenRow, accessTTL, refreshTTL time.Duration) (*issuedTokens, error) {
	if t.identity.OrgID == uuid.Nil {
		return nil, errors.New("oauth: token without organization")
	}
	id, err := json.Marshal(t.identity)
	if err != nil {
		return nil, err
	}
	out := &issuedTokens{access: newToken("sat_"), refresh: newToken("srt_"), accessTTL: accessTTL, scope: t.scope}
	tx, err := st.pg.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const ins = `INSERT INTO oauth_tokens (token_hash, kind, family_id, client_id, scope, resource, org_id, identity, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + make_interval(secs => $9))`
	if _, err := tx.Exec(ctx, ins, hashToken(out.access), "access", t.family, t.clientID, t.scope, t.resource, t.identity.OrgID, id, accessTTL.Seconds()); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, ins, hashToken(out.refresh), "refresh", t.family, t.clientID, t.scope, t.resource, t.identity.OrgID, id, refreshTTL.Seconds()); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE oauth_clients SET last_used_at = now() WHERE id = $1`, t.clientID); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

const tokenColumns = `family_id, client_id, scope, resource, org_id, identity, expires_at`

func scanToken(row pgx.Row, extra ...any) (*tokenRow, error) {
	t := &tokenRow{}
	var id []byte
	var org uuid.UUID
	err := row.Scan(append([]any{&t.family, &t.clientID, &t.scope, &t.resource, &org, &id, &t.expiresAt}, extra...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(id, &t.identity); err != nil {
		return nil, err
	}
	t.identity.OrgID = org
	return t, nil
}

// lookupAccess returns a valid (unexpired, unrevoked) access token, or nil.
func (st *Store) lookupAccess(ctx context.Context, token string) (*tokenRow, error) {
	return scanToken(st.pg.QueryRow(ctx, `SELECT `+tokenColumns+` FROM oauth_tokens
		WHERE token_hash = $1 AND kind = 'access' AND revoked_at IS NULL AND expires_at > now()`, hashToken(token)))
}

// useRefresh marks a valid refresh token as used and returns it. reused is true when the
// token had already been used: the caller must revoke the family.
func (st *Store) useRefresh(ctx context.Context, token string) (t *tokenRow, reused bool, err error) {
	t, err = scanToken(st.pg.QueryRow(ctx, `UPDATE oauth_tokens SET used_at = now()
		WHERE token_hash = $1 AND kind = 'refresh' AND used_at IS NULL AND revoked_at IS NULL AND expires_at > now()
		RETURNING `+tokenColumns, hashToken(token)))
	if err != nil || t != nil {
		return t, false, err
	}
	// Not usable: was it an already-used (replayed) token?
	t, err = scanToken(st.pg.QueryRow(ctx, `SELECT `+tokenColumns+` FROM oauth_tokens
		WHERE token_hash = $1 AND kind = 'refresh' AND used_at IS NOT NULL`, hashToken(token)))
	return t, t != nil, err
}

func (st *Store) revokeFamily(ctx context.Context, family uuid.UUID) error {
	_, err := st.pg.Exec(ctx, `UPDATE oauth_tokens SET revoked_at = now() WHERE family_id = $1 AND revoked_at IS NULL`, family)
	return err
}

// revoke revokes a token: the whole family for a refresh token, the token alone for an
// access token. clientID must match. Unknown tokens are ignored (RFC 7009).
func (st *Store) revoke(ctx context.Context, token, clientID string) error {
	var family uuid.UUID
	var kind, owner string
	err := st.pg.QueryRow(ctx, `SELECT family_id, kind, client_id FROM oauth_tokens WHERE token_hash = $1`, hashToken(token)).Scan(&family, &kind, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner != clientID {
		return nil
	}
	if kind == "refresh" {
		return st.revokeFamily(ctx, family)
	}
	_, err = st.pg.Exec(ctx, `UPDATE oauth_tokens SET revoked_at = now() WHERE token_hash = $1`, hashToken(token))
	return err
}

// Cleanup deletes expired codes (device codes an hour after they expire), tokens expired for a day, and dynamically registered
// clients that never obtained a token within a day or were unused for 90 days.
func (st *Store) Cleanup(ctx context.Context) error {
	for _, q := range []string{
		`DELETE FROM oauth_codes WHERE expires_at < now()`,
		`DELETE FROM oauth_device_codes WHERE expires_at < now() - interval '1 hour'`,
		`DELETE FROM oauth_tokens WHERE expires_at < now() - interval '1 day'`,
		`DELETE FROM oauth_clients WHERE kind = 'dcr' AND (
			(last_used_at IS NULL AND created_at < now() - interval '1 day') OR last_used_at < now() - interval '90 days')`,
	} {
		if _, err := st.pg.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
