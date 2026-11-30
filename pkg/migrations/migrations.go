// Package migrations applies the embedded SQL schema to Postgres and ClickHouse.
//
// Files are applied in lexical order and recorded in a schema_migrations table in each
// database. ClickHouse files may hold several statements, each ending with ";" at the end
// of a line; they are sent one by one because ClickHouse rejects multi-statement queries.
//
// Distributions built on the engine add their own schema with a Set: its files are
// recorded as "<namespace>/<version>" so they never collide with engine versions. Apply
// the engine's migrations (Postgres, ClickHouse) first, then the extension sets.
package migrations

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed postgres/*.sql clickhouse/*.sql
var files embed.FS

type migration struct {
	version string
	sql     string
}

// Set is a group of migrations outside the engine, e.g. a hosted distribution's tables.
// Postgres and ClickHouse hold NNNN_name.sql files at their root; either may be nil.
type Set struct {
	Namespace  string // required, e.g. "cloud"; must not contain "/"
	Postgres   fs.FS
	ClickHouse fs.FS
}

func (s Set) validate() error {
	if s.Namespace == "" || strings.Contains(s.Namespace, "/") {
		return fmt.Errorf("migrations: invalid namespace %q", s.Namespace)
	}
	return nil
}

func engineFS(dir string) fs.FS {
	sub, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // embedded directory always exists
	}
	return sub
}

// load reads *.sql files at the root of fsys, sorted by name. Versions get prefix
// prepended ("" for the engine's own files, which keeps existing records valid).
func load(fsys fs.FS, prefix string) ([]migration, error) {
	if fsys == nil {
		return nil, nil
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: prefix + strings.TrimSuffix(e.Name(), ".sql"), sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// Postgres applies the engine's pending Postgres migrations, each in its own transaction.
func Postgres(ctx context.Context, pool *pgxpool.Pool, logf func(string, ...any)) error {
	ms, err := load(engineFS("postgres"), "")
	if err != nil {
		return err
	}
	return applyPostgres(ctx, pool, ms, logf)
}

// PostgresSet applies a Set's pending Postgres migrations. Run it after Postgres.
func PostgresSet(ctx context.Context, pool *pgxpool.Pool, set Set, logf func(string, ...any)) error {
	if err := set.validate(); err != nil {
		return err
	}
	ms, err := load(set.Postgres, set.Namespace+"/")
	if err != nil {
		return err
	}
	return applyPostgres(ctx, pool, ms, logf)
}

func applyPostgres(ctx context.Context, pool *pgxpool.Pool, ms []migration, logf func(string, ...any)) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for _, m := range ms {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, m.version).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("postgres migration %s: %w", m.version, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, m.version); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		logf("postgres: applied %s", m.version)
	}
	return nil
}

// ClickHouse applies the engine's pending ClickHouse migrations and returns the versions it
// applied. Statements use IF NOT EXISTS so a partially applied file can be re-run.
func ClickHouse(ctx context.Context, conn driver.Conn, logf func(string, ...any)) ([]string, error) {
	ms, err := load(engineFS("clickhouse"), "")
	if err != nil {
		return nil, err
	}
	return applyClickHouse(ctx, conn, ms, logf)
}

// ClickHouseSet applies a Set's pending ClickHouse migrations and returns the versions it
// applied (prefixed with the namespace). Run it after ClickHouse.
func ClickHouseSet(ctx context.Context, conn driver.Conn, set Set, logf func(string, ...any)) ([]string, error) {
	if err := set.validate(); err != nil {
		return nil, err
	}
	ms, err := load(set.ClickHouse, set.Namespace+"/")
	if err != nil {
		return nil, err
	}
	return applyClickHouse(ctx, conn, ms, logf)
}

func applyClickHouse(ctx context.Context, conn driver.Conn, ms []migration, logf func(string, ...any)) ([]string, error) {
	var applied []string
	if err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version String, applied_at DateTime DEFAULT now()) ENGINE = MergeTree ORDER BY version`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	for _, m := range ms {
		var n uint64
		if err := conn.QueryRow(ctx, `SELECT count() FROM schema_migrations WHERE version = ?`, m.version).Scan(&n); err != nil {
			return applied, err
		}
		if n > 0 {
			continue
		}
		for _, stmt := range SplitStatements(m.sql) {
			if err := conn.Exec(ctx, stmt); err != nil {
				return applied, fmt.Errorf("clickhouse migration %s: %w\n%s", m.version, err, stmt)
			}
		}
		if err := conn.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, m.version); err != nil {
			return applied, err
		}
		applied = append(applied, m.version)
		logf("clickhouse: applied %s", m.version)
	}
	return applied, nil
}

// SplitStatements splits a SQL file on semicolons that end a line, dropping
// comment-only and empty chunks. Statements must not contain ";" at a line end
// inside string literals.
func SplitStatements(sql string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteString("\n")
		if strings.HasSuffix(trimmed, ";") {
			s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(cur.String()), ";"))
			if s != "" {
				out = append(out, s)
			}
			cur.Reset()
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}
