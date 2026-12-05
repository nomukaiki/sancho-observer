-- Agent surveys (ADR 0016): who answered, how, about which version, and the structured answers.
-- `source` is '' for rows written before this migration (feedback() from server code).
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS source LowCardinality(String) DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS outcome LowCardinality(String) DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS campaign_id LowCardinality(String) DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS answer_keys Array(LowCardinality(String)) DEFAULT [];
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS answer_choices Array(String) DEFAULT [];
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS answer_texts Array(String) DEFAULT [];
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS used_instead Array(String) DEFAULT [];
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS catalog_hash String DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS tool_hash String DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS client_name LowCardinality(String) DEFAULT '';
ALTER TABLE feedback ADD COLUMN IF NOT EXISTS client_version LowCardinality(String) DEFAULT '';
