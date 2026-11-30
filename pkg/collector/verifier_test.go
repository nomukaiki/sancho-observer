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
