// Command exporter periodically loads Sancho events into BigQuery when the export is
// enabled in the web UI. Safe to run as several replicas (Postgres advisory lock).
//
// Environment:
//
//	SANCHO_POSTGRES_URL, SANCHO_CLICKHOUSE_URL
//	SANCHO_SECRET_KEY        must match the monitor's, to decrypt the service account key
//	SANCHO_EXPORT_CHECK      how often to check whether an export is due (default 30s)
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/exporter"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

func main() {
	log := config.Logger("exporter")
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
	log.Info("started")
	exporter.New(pg, ch, box, log).Run(ctx, config.Duration("SANCHO_EXPORT_CHECK", 30*time.Second))
}
