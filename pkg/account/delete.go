package account

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Deleting an organization is a distribution's feature: a self-hosted deployment keeps its
// one organization. These helpers cover the engine's tables (ADR 0025).

// Contents is what an organization holds in the engine's control plane, for a confirmation
// that names what goes with it.
type Contents struct {
	Servers      int
	IngestTokens int // active ones
	Dashboards   int
	Members      int
	// OAuthClients counts the MCP clients and command-line sign-ins with live grants.
	OAuthClients   int
	BigQueryExport bool
	// ServerIDs are the organization's MCP servers: their events are keyed by them in
	// ClickHouse (monitor.PurgeServerData).
	ServerIDs []uuid.UUID
}

// Contents counts what orgID holds.
func (s *Store) Contents(ctx context.Context, orgID uuid.UUID) (*Contents, error) {
	c := &Contents{}
	if err := s.pg.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ingest_tokens t JOIN mcp_servers s ON s.id = t.server_id WHERE s.org_id = $1 AND COALESCE(LEAST(t.expires_at, t.revoked_at) > now(), true)),
		(SELECT count(*) FROM dashboards WHERE org_id = $1),
		(SELECT count(*) FROM memberships WHERE org_id = $1),
		(SELECT count(DISTINCT family_id) FROM oauth_tokens WHERE org_id = $1 AND revoked_at IS NULL AND expires_at > now()),
		EXISTS (SELECT 1 FROM org_bigquery_exports WHERE org_id = $1 AND enabled)`, orgID).
		Scan(&c.IngestTokens, &c.Dashboards, &c.Members, &c.OAuthClients, &c.BigQueryExport); err != nil {
		return nil, err
	}
	rows, err := s.pg.Query(ctx, `SELECT id FROM mcp_servers WHERE org_id = $1 ORDER BY id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		c.ServerIDs = append(c.ServerIDs, id)
	}
	c.Servers = len(c.ServerIDs)
	return c, rows.Err()
}

// ErrDefaultOrganization is returned when deleting the default organization, which holds a
// self-hosted deployment's data and the operator's work.
var ErrDefaultOrganization = errors.New("the default organization cannot be deleted")

// DeleteOrganization deletes orgID in tx and returns its MCP server ids. Every engine table
// of the organization goes with it (servers and their ingest tokens and companion settings,
// dashboards, memberships, invitations, OAuth codes and grants, the BigQuery export);
// users stay. The audit log keeps its entries, which name the organization by id only.
// Events in ClickHouse are keyed by server: remove them with monitor.PurgeServerData after
// the transaction commits.
func (s *Store) DeleteOrganization(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]uuid.UUID, error) {
	if orgID == DefaultOrgID {
		return nil, ErrDefaultOrganization
	}
	rows, err := tx.Query(ctx, `SELECT id FROM mcp_servers WHERE org_id = $1`, orgID)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID); err != nil {
		return nil, err
	}
	return ids, nil
}
