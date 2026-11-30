-- Configurable dashboards (ADR 0008). Widgets are stored as protojson of
-- sancho.monitor.v1.Widget in display order. Dashboards belong to an organization like
-- MCP servers (ADR 0006); every DashboardService query is scoped by org_id.

CREATE TABLE dashboards (
    id             uuid PRIMARY KEY,
    org_id         uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name           text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    description    text NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    server_id      uuid REFERENCES mcp_servers (id) ON DELETE SET NULL,
    range_seconds  integer NOT NULL DEFAULT 86400 CHECK (range_seconds BETWEEN 60 AND 34560000),
    widgets        jsonb NOT NULL DEFAULT '[]'::jsonb,
    version        bigint NOT NULL DEFAULT 1,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX dashboards_org_id_idx ON dashboards (org_id, lower(name));
