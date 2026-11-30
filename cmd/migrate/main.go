// Command migrate applies the Postgres and ClickHouse schemas. Run it before starting the
// services; it is idempotent. When it introduces per-row retention (ClickHouse 0002), it
// stamps existing rows with their organization's stored retention.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/migrations"
	"github.com/nomukaiki/sancho-observer/pkg/retention"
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
	applied, err := migrations.ClickHouse(ctx, ch, logf)
	if err != nil {
		fail(log, "clickhouse migrations", err)
	}
	if slices.Contains(applied, "0002_row_retention") {
		// Rows written before per-row retention got the old defaults (30/400 days). Re-stamp
		// organizations whose stored retention differs (in practice: the default organization
		// of a deployment that had changed its global retention).
		rows, err := pg.Query(ctx, `SELECT id, event_retention_days, rollup_retention_days FROM organizations
			WHERE event_retention_days != 30 OR rollup_retention_days != 400`)
		if err != nil {
			fail(log, "read retention", err)
		}
		type orgRet struct {
			id     uuid.UUID
			ev, ru int32
		}
		var orgs []orgRet
		for rows.Next() {
			var o orgRet
			if err := rows.Scan(&o.id, &o.ev, &o.ru); err != nil {
				fail(log, "read retention", err)
			}
			orgs = append(orgs, o)
		}
		rows.Close()
		for _, o := range orgs {
			ids, err := retention.OrgServerIDs(ctx, pg, o.id)
			if err != nil {
				fail(log, "read servers", err)
			}
			if err := retention.Restamp(ctx, ch, ids, uint16(o.ev), uint16(o.ru)); err != nil {
				fail(log, "restamp retention", err)
			}
			log.Info("re-stamped retention", "org_id", o.id, "event_retention_days", o.ev, "rollup_retention_days", o.ru)
		}
	}
	log.Info("done")
}

func sprintf(f string, a ...any) string { return fmt.Sprintf(f, a...) }

func fail(log *slog.Logger, what string, err error) {
	log.Error(what, "err", err)
	os.Exit(1)
}
