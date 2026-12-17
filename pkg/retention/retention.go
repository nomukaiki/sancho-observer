// Package retention applies per-organization retention to stored data (ADR 0007).
//
// New rows carry their organization's retention from the collector. When an organization
// changes its retention, Restamp rewrites the value in its existing rows with ClickHouse
// mutations, which run in the background; the TTL then removes expired rows on the next
// TTL merge (ClickHouse checks at least every few hours).
package retention

import (
	"context"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OrgServerIDs returns the ids of an organization's MCP servers.
func OrgServerIDs(ctx context.Context, pg *pgxpool.Pool, orgID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := pg.Query(ctx, `SELECT id FROM mcp_servers WHERE org_id = $1`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Restamp sets the retention of the given servers' stored rows. It submits mutations and
// returns without waiting for them.
func Restamp(ctx context.Context, ch driver.Conn, serverIDs []uuid.UUID, eventDays, rollupDays uint16) error {
	if len(serverIDs) == 0 {
		return nil
	}
	ids := make([]string, len(serverIDs))
	for i, id := range serverIDs {
		ids[i] = id.String()
	}
	stmts := []struct {
		sql  string
		args []any
	}{
		{`ALTER TABLE events UPDATE retention_days = ?, rollup_retention_days = ?
			WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND (retention_days != ? OR rollup_retention_days != ?)`,
			[]any{eventDays, rollupDays, ids, eventDays, rollupDays}},
		{`ALTER TABLE events_1m UPDATE retention_days = ? WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND retention_days != ?`,
			[]any{rollupDays, ids, rollupDays}},
		{`ALTER TABLE catalog_snapshots UPDATE retention_days = ? WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND retention_days != ?`,
			[]any{rollupDays, ids, rollupDays}},
		{`ALTER TABLE catalog_versions UPDATE retention_days = ? WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND retention_days != ?`,
			[]any{rollupDays, ids, rollupDays}},
		{`ALTER TABLE feedback UPDATE retention_days = ? WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND retention_days != ?`,
			[]any{eventDays, ids, eventDays}},
		// Storage usage leaves with the events it measures (ADR 0026).
		{`ALTER TABLE usage_daily UPDATE retention_days = ? WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND retention_days != ?`,
			[]any{eventDays, ids, eventDays}},
	}
	for _, s := range stmts {
		if err := ch.Exec(ctx, s.sql, s.args...); err != nil {
			return fmt.Errorf("restamp retention: %w", err)
		}
	}
	return nil
}

// serverTables are the ClickHouse tables keyed by server_id.
var serverTables = []string{"events", "events_1m", "catalog_snapshots", "catalog_versions", "feedback", "usage_daily"}

// Purge deletes everything stored in ClickHouse for the given servers, for example after a
// distribution deleted their organization (account.Store.DeleteOrganization). It submits
// mutations and returns without waiting for them.
func Purge(ctx context.Context, ch driver.Conn, serverIDs []uuid.UUID) error {
	if len(serverIDs) == 0 {
		return nil
	}
	ids := make([]string, len(serverIDs))
	for i, id := range serverIDs {
		ids[i] = id.String()
	}
	for _, t := range serverTables {
		if err := ch.Exec(ctx, `ALTER TABLE `+t+` DELETE WHERE has(arrayMap(x -> toUUID(x), ?), server_id)`, ids); err != nil {
			return fmt.Errorf("purge %s: %w", t, err)
		}
	}
	return nil
}
