package migrations

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestSplitStatements(t *testing.T) {
	sql := `-- comment
CREATE TABLE a (x UInt8) ENGINE = Memory;

-- another
CREATE TABLE b
(
    y String
) ENGINE = Memory;
`
	got := SplitStatements(sql)
	if len(got) != 2 {
		t.Fatalf("got %d statements: %q", len(got), got)
	}
	if got[0] != "CREATE TABLE a (x UInt8) ENGINE = Memory" {
		t.Fatalf("unexpected first statement %q", got[0])
	}
}

func TestEmbeddedMigrationsLoad(t *testing.T) {
	for _, dir := range []string{"postgres", "clickhouse"} {
		ms, err := load(engineFS(dir), "")
		if err != nil || len(ms) == 0 {
			t.Fatalf("%s: %v (%d files)", dir, err, len(ms))
		}
	}
	ch, _ := load(engineFS("clickhouse"), "")
	for _, m := range ch {
		if len(SplitStatements(m.sql)) == 0 {
			t.Fatalf("%s has no statements", m.version)
		}
	}
}

func TestSetVersionsAreNamespaced(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_b.sql":   {Data: []byte("SELECT 2;")},
		"0001_a.sql":   {Data: []byte("SELECT 1;")},
		"README.md":    {Data: []byte("ignored")},
		"sub/0003.sql": {Data: []byte("ignored: not at the root")},
	}
	ms, err := load(fsys, "cloud/")
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].version != "cloud/0001_a" || ms[1].version != "cloud/0002_b" {
		t.Fatalf("unexpected migrations: %+v", ms)
	}
	if ms, err := load(nil, "x/"); err != nil || ms != nil {
		t.Fatalf("nil fs: %v %v", ms, err)
	}
}

func TestSetNamespaceValidation(t *testing.T) {
	for _, ns := range []string{"", "a/b"} {
		if err := (Set{Namespace: ns}).validate(); err == nil {
			t.Fatalf("namespace %q accepted", ns)
		}
	}
	if err := (Set{Namespace: "cloud"}).validate(); err != nil {
		t.Fatal(err)
	}
}

// TestRollupViewKeepsColumns guards against a later migration recreating events_1m_mv from an
// older definition and silently dropping rollup columns (ADR 0012: users, accounts).
func TestRollupViewKeepsColumns(t *testing.T) {
	ch, err := load(engineFS("clickhouse"), "")
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for _, m := range ch {
		for _, stmt := range SplitStatements(m.sql) {
			if strings.Contains(stmt, "CREATE MATERIALIZED VIEW IF NOT EXISTS events_1m_mv") {
				last = stmt
			}
		}
	}
	for _, col := range []string{"AS retention_days", "AS users", "AS accounts"} {
		if !strings.Contains(last, col) {
			t.Errorf("latest events_1m_mv definition lacks %q", col)
		}
	}
}
