// Command migrate applies the Postgres and ClickHouse schemas, then syncs ClickHouse TTLs
// with the retention stored in Postgres. Run it before starting the services; it is
// idempotent.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/migrations"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
)

func main() {
	log := config.Logger("migrate")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, config.Duration("SANCHO_MIGRATE_TIMEOUT", 3*time.Minute))
	defer cancel()
	logf := func(f string, a ...any) { log.Info(sprintf(f, a...)) }

	pg, err := db.Postgres(ctx)
	if err != nil {
		fail(log, "postgres", err)
	}
	defer pg.Close()
	if err := db.WaitFor(ctx, "postgres", pg.Ping); err != nil {
		fail(log, "postgres", err)
	}
	if err := migrations.Postgres(ctx, pg, logf); err != nil {
		fail(log, "postgres migrations", err)
	}

	ch, err := db.ClickHouse(ctx)
	if err != nil {
		fail(log, "clickhouse", err)
	}
	defer ch.Close()
	if err := db.WaitFor(ctx, "clickhouse", ch.Ping); err != nil {
		fail(log, "clickhouse", err)
	}
	if err := migrations.ClickHouse(ctx, ch, logf); err != nil {
		fail(log, "clickhouse migrations", err)
	}

	var ev, ru int32
	if err := pg.QueryRow(ctx, `SELECT event_retention_days, rollup_retention_days FROM storage_settings WHERE id = 1`).Scan(&ev, &ru); err != nil {
		fail(log, "read retention", err)
	}
	if err := monitor.ApplyRetention(ctx, ch, uint32(ev), uint32(ru)); err != nil {
		fail(log, "apply retention", err)
	}
	log.Info("done", "event_retention_days", ev, "rollup_retention_days", ru)
}

func sprintf(f string, a ...any) string { return fmt.Sprintf(f, a...) }

func fail(log *slog.Logger, what string, err error) {
	log.Error(what, "err", err)
	os.Exit(1)
}
