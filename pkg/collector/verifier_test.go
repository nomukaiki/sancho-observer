package collector

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/testdb"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

func TestVerifierResolvesOrganization(t *testing.T) {
	pg := testdb.Postgres(t)
	ctx := context.Background()
	org, srv := uuid.New(), uuid.New()
	tok, _ := tokens.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id, name, event_retention_days, rollup_retention_days) VALUES ($1, 'o', 7, 60)`, []any{org}},
		{`INSERT INTO mcp_servers (id, org_id, name) VALUES ($1, $2, 's')`, []any{srv, org}},
		{`INSERT INTO ingest_tokens (id, server_id, public_id, secret_hash) VALUES ($1, $2, $3, $4)`, []any{uuid.New(), srv, tok.PublicID, tok.SecretHash}},
	} {
		if _, err := pg.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	v := NewTokenVerifier(pg, 0, 0) // no caching
	id, err := v.Verify(ctx, tok.String())
	if err != nil || id.ServerID != srv.String() || id.OrgID != org.String() || id.EventRetentionDays != 7 || id.RollupRetentionDays != 60 {
		t.Fatalf("%+v %v", id, err)
	}
	if _, err := pg.Exec(ctx, `UPDATE organizations SET disabled_at = now() WHERE id = $1`, org); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if _, err := v.Verify(ctx, tok.String()); err != ErrInvalidToken {
		t.Fatalf("token of a disabled organization accepted: %v", err)
	}
}

func TestVerifierExpiryScheduledRevocationAndLastUse(t *testing.T) {
	pg := testdb.Postgres(t)
	ctx := context.Background()
	org, srv := uuid.New(), uuid.New()
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pg.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO organizations (id, name) VALUES ($1, 'o')`, org)
	mustExec(`INSERT INTO mcp_servers (id, org_id, name) VALUES ($1, $2, 's')`, srv, org)
	token := func(expires, revoked any) tokens.Token {
		tok, _ := tokens.New()
		mustExec(`INSERT INTO ingest_tokens (id, server_id, public_id, secret_hash, expires_at, revoked_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			uuid.New(), srv, tok.PublicID, tok.SecretHash, expires, revoked)
		return tok
	}
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Second)
	v := NewTokenVerifier(pg, time.Minute, 0)
	for name, c := range map[string]struct {
		tok tokens.Token
		ok  bool
	}{
		"expires later":         {token(future, nil), true},
		"expired":               {token(past, nil), false},
		"revocation scheduled":  {token(nil, future), true},
		"revoked":               {token(nil, past), false},
		"expired, revoke later": {token(past, future), false},
	} {
		_, err := v.Verify(ctx, c.tok.String())
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", name, err, c.ok)
		}
	}

	// A cached token stops working at its expiry even before the cache entry expires.
	soon := token(time.Now().Add(300*time.Millisecond), nil)
	if _, err := v.Verify(ctx, soon.String()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if _, err := v.Verify(ctx, soon.String()); err != ErrInvalidToken {
		t.Fatalf("expired cached token accepted: %v", err)
	}

	// Accepted tokens get last_used_at (written in the background).
	used := token(nil, nil)
	if _, err := v.Verify(ctx, used.String()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var at *time.Time
		if err := pg.QueryRow(ctx, `SELECT last_used_at FROM ingest_tokens WHERE public_id = $1`, used.PublicID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if at != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("last_used_at not set")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
