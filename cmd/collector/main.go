// Command collector is the Sancho ingest service: SDKs send batches of MCP events here.
//
// Environment:
//
//	SANCHO_COLLECTOR_ADDR   listen address (default :8081)
//	SANCHO_POSTGRES_URL     control-plane database (read-only use: ingest_tokens, companion_configs)
//	SANCHO_CLICKHOUSE_URL   event store
//	SANCHO_MAX_BODY_BYTES   max request size (default 8 MiB)
//	SANCHO_COMPANION_CACHE_TTL  how long companion configurations are cached (default 30s)
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1/collectorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/collector"
	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/httpserver"
)

func main() {
	log := config.Logger("collector")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pg, err := db.Postgres(ctx)
	if err != nil {
		log.Error("postgres", "err", err)
		os.Exit(1)
	}
	defer pg.Close()
	ch, err := db.ClickHouse(ctx)
	if err != nil {
		log.Error("clickhouse", "err", err)
		os.Exit(1)
	}
	defer ch.Close()
	if err := db.WaitFor(ctx, "clickhouse", ch.Ping); err != nil {
		log.Error("startup", "err", err)
		os.Exit(1)
	}

	verifier := collector.NewTokenVerifier(pg,
		config.Duration("SANCHO_TOKEN_CACHE_TTL", 60*time.Second),
		config.Duration("SANCHO_TOKEN_NEGATIVE_CACHE_TTL", 10*time.Second))
	svc := collector.NewService(verifier, ch, log).
		WithCompanionConfigs(collector.NewPostgresCompanionConfigs(pg, config.Duration("SANCHO_COMPANION_CACHE_TTL", 30*time.Second)))

	maxBody := config.Int("SANCHO_MAX_BODY_BYTES", 8<<20)
	mux := http.NewServeMux()
	mux.Handle(collectorv1connect.NewCollectorServiceHandler(svc,
		connect.WithReadMaxBytes(maxBody),
		connect.WithCompressMinBytes(1024),
	))

	ready := func(ctx context.Context) error {
		if err := pg.Ping(ctx); err != nil {
			return err
		}
		return ch.Ping(ctx)
	}
	if err := httpserver.Run(ctx, config.String("SANCHO_COLLECTOR_ADDR", ":8081"), mux, ready); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
