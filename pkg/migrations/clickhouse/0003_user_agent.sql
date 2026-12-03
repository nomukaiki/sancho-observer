-- Client identification from the HTTP User-Agent (ADR 0011). `user_agent` is the raw header the
-- SDK recorded; `client_inferred` marks rows whose client_name/client_version the collector
-- filled in from it because the request carried no clientInfo.
ALTER TABLE events ADD COLUMN IF NOT EXISTS user_agent LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS client_inferred Bool DEFAULT false;
