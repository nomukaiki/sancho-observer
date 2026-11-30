// Command monitor serves the Sancho monitoring API (servers, tokens, analytics, live
// stream, settings) used by the web UI.
//
// Environment:
//
//	SANCHO_MONITOR_ADDR      listen address (default :8082)
//	SANCHO_POSTGRES_URL      control-plane database
//	SANCHO_CLICKHOUSE_URL    event store
//	SANCHO_ADMIN_TOKEN       operator bearer token, required for all API calls (strongly
//	                         recommended; unset means open, local development only)
//	SANCHO_SECRET_KEY        key for encrypting stored credentials (BigQuery)
//	SANCHO_LIVE_POLL         live stream poll interval (default 1s)
//	SANCHO_TRUSTED_PROXY_HOPS reverse proxies in front of the web container (default 0)
//
// The operator works in the default organization, or in the one named by the X-Sancho-Org
// header. Distributions that sign users in wrap the handler themselves (docs/open-core.md).
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/httpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

func main() {
	log := config.Logger("monitor")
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

	box, err := secrets.New(os.Getenv("SANCHO_SECRET_KEY"))
	if err != nil && !errors.Is(err, secrets.ErrNoKey) {
		log.Error("secret key", "err", err)
		os.Exit(1)
	}
	if box == nil {
		log.Warn("SANCHO_SECRET_KEY not set: BigQuery credentials cannot be stored")
	}
	adminToken := os.Getenv("SANCHO_ADMIN_TOKEN")
	if adminToken == "" {
		log.Warn("SANCHO_ADMIN_TOKEN not set: the API is unauthenticated")
	}

	auth := &account.AdminAuth{
		Token:            adminToken,
		Store:            account.NewStore(pg, log),
		TrustedProxyHops: config.Int("SANCHO_TRUSTED_PROXY_HOPS", 0),
	}
	api := monitor.NewHandler(monitor.Options{
		Postgres:   pg,
		ClickHouse: ch,
		Secrets:    box,
		LivePoll:   config.Duration("SANCHO_LIVE_POLL", time.Second),
		Logger:     log,
		Middleware: auth.Middleware,
	})

	ready := func(ctx context.Context) error {
		if err := pg.Ping(ctx); err != nil {
			return err
		}
		return ch.Ping(ctx)
	}
	if err := httpserver.Run(ctx, config.String("SANCHO_MONITOR_ADDR", ":8082"), api, ready); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
