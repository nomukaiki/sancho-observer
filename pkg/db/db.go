// Package db opens connections to Postgres and ClickHouse from environment configuration.
package db

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/pkg/config"
)

// Postgres connects using SANCHO_POSTGRES_URL.
func Postgres(ctx context.Context) (*pgxpool.Pool, error) {
	url := config.String("SANCHO_POSTGRES_URL", "postgres://sancho:sancho@localhost:5432/sancho?sslmode=disable")
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse SANCHO_POSTGRES_URL: %w", err)
	}
	cfg.MaxConns = int32(config.Int("SANCHO_POSTGRES_MAX_CONNS", 10))
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return pool, nil
}

// ClickHouse connects using SANCHO_CLICKHOUSE_URL, e.g.
// clickhouse://default:password@localhost:9000/sancho
func ClickHouse(ctx context.Context) (driver.Conn, error) {
	url := config.String("SANCHO_CLICKHOUSE_URL", "clickhouse://sancho:sancho@localhost:9000/sancho")
	opts, err := clickhouse.ParseDSN(url)
	if err != nil {
		return nil, fmt.Errorf("parse SANCHO_CLICKHOUSE_URL: %w", err)
	}
	opts.DialTimeout = 10 * time.Second
	opts.MaxOpenConns = config.Int("SANCHO_CLICKHOUSE_MAX_CONNS", 20)
	opts.Compression = &clickhouse.Compression{Method: clickhouse.CompressionLZ4}
	return clickhouse.Open(opts)
}

// WaitFor retries ping until it succeeds or ctx ends; databases often start after services.
func WaitFor(ctx context.Context, name string, ping func(context.Context) error) error {
	var err error
	for i := 0; ; i++ {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = ping(pctx)
		cancel()
		if err == nil {
			return nil
		}
		if i == 0 || i%10 == 0 {
			fmt.Printf("waiting for %s: %v\n", name, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s not reachable: %w", name, err)
		case <-time.After(time.Second):
		}
	}
}
