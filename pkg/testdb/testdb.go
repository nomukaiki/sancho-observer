// Package testdb creates throwaway, fully migrated Postgres and ClickHouse databases for
// integration tests. Tests are skipped unless SANCHO_TEST_POSTGRES_URL and
// SANCHO_TEST_CLICKHOUSE_URL point at servers the tests may create databases on, e.g.
//
//	docker compose up -d postgres clickhouse   # with ports published
//	SANCHO_TEST_POSTGRES_URL=postgres://sancho:sancho@localhost:5432/sancho?sslmode=disable \
//	SANCHO_TEST_CLICKHOUSE_URL=clickhouse://sancho:sancho@localhost:9000/sancho go test ./...
package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/pkg/migrations"
)

// Postgres returns a pool on a new, migrated database that is dropped after the test.
func Postgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	base := os.Getenv("SANCHO_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("SANCHO_TEST_POSTGRES_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "sancho_test_" + strings.ReplaceAll(uuid.NewString()[:13], "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	u.Path = "/" + name
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close()
	})
	if err := migrations.Postgres(ctx, pool, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// ClickHouse returns a connection to a new, migrated database that is dropped after the test.
func ClickHouse(t *testing.T) driver.Conn {
	t.Helper()
	base := os.Getenv("SANCHO_TEST_CLICKHOUSE_URL")
	if base == "" {
		t.Skip("SANCHO_TEST_CLICKHOUSE_URL not set")
	}
	ctx := context.Background()
	opts, err := clickhouse.ParseDSN(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := clickhouse.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	name := "sancho_test_" + strings.ReplaceAll(uuid.NewString()[:13], "-", "")
	if err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	opts.Auth.Database = name
	opts.DialTimeout = 10 * time.Second
	conn, err := clickhouse.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = admin.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s SYNC", name))
		_ = admin.Close()
	})
	if _, err := migrations.ClickHouse(ctx, conn, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	return conn
}
