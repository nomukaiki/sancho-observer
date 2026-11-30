package exporter

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/secrets"
	"github.com/nomukaiki/sancho-observer/pkg/testdb"
)

func TestExportIsScopedToOrganization(t *testing.T) {
	pg := testdb.Postgres(t)
	ch := testdb.ClickHouse(t)
	ctx := context.Background()
	box, _ := secrets.New("k")
	orgA, orgB, srvA, srvB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sealedA, _ := box.SealScoped(secrets.BigQueryScope(orgA.String()), []byte("key-a"))
	exec := func(sql string, args ...any) {
		if _, err := pg.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO organizations (id, name) VALUES ($1, 'a'), ($2, 'b')`, orgA, orgB)
	exec(`INSERT INTO mcp_servers (id, org_id, name) VALUES ($1, $2, 'a'), ($3, $4, 'b')`, srvA, orgA, srvB, orgB)
	exec(`INSERT INTO org_bigquery_exports (org_id, enabled, project_id, dataset_id, credentials_enc) VALUES ($1, true, 'p', 'd', $2)`, orgA, sealedA)
	exec(`INSERT INTO org_bigquery_exports (org_id, enabled, project_id, dataset_id) VALUES ($1, true, 'p', 'd')`, orgB) // no key: skipped

	now := time.Now().UTC()
	for i, srv := range []uuid.UUID{srvA, srvB, srvB} {
		if err := ch.Exec(ctx, `INSERT INTO events (server_id, event_id, timestamp, method, status, target) VALUES (?, ?, ?, 'tools/call', 'ok', ?)`,
			srv, uuid.New(), now, srv.String()[:8]+string(rune('0'+i))); err != nil {
			t.Fatal(err)
		}
	}
	e := New(pg, ch, box, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cfgs, err := e.loadConfigs(ctx)
	if err != nil || len(cfgs) != 1 || cfgs[0].OrgID != orgA {
		t.Fatalf("configs: %v %v", cfgs, err)
	}
	key, err := e.decrypt(cfgs[0])
	if err != nil || string(key) != "key-a" {
		t.Fatalf("decrypt: %q %v", key, err)
	}
	cfgs[0].OrgID = orgB // ciphertext bound to org A
	if _, err := e.decrypt(cfgs[0]); err == nil {
		t.Fatal("org A's key decrypted as org B")
	}
	cfgs[0].OrgID = orgA

	var b strings.Builder
	if err := e.writeRows(ctx, &b, []string{srvA.String()}, now.Add(-time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.String(), "\n"); n != 1 || strings.Contains(b.String(), srvB.String()) {
		t.Fatalf("exported rows of other organizations: %s", b.String())
	}
	if id := JobID(cfgs[0], now, now.Add(time.Minute)); !strings.Contains(id, orgA.String()) {
		t.Fatalf("job id must include the organization: %s", id)
	}
}
