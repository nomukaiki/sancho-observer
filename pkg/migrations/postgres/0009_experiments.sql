-- Improvement experiments (ADR 0023): a hypothesis about one change to an MCP server, the
-- survey campaign that tests it, and how it ended. The spec and the self-assessment are
-- protojson of sancho.monitor.v1.ExperimentSpec / SelfAssessment.

CREATE TABLE experiments (
    id                 uuid PRIMARY KEY,
    server_id          uuid NOT NULL REFERENCES mcp_servers (id) ON DELETE CASCADE,
    campaign_id        text NOT NULL,
    spec               jsonb NOT NULL,
    baseline_version   text NOT NULL DEFAULT '',
    candidate_version  text NOT NULL DEFAULT '',
    change_summary     text NOT NULL DEFAULT '',
    status             text NOT NULL CHECK (status IN ('draft', 'running', 'concluded', 'abandoned')),
    outcome            text NOT NULL DEFAULT '',
    measured_verdict   text NOT NULL DEFAULT '',
    conclusion_note    text NOT NULL DEFAULT '',
    self_assessment    jsonb,
    -- The ExperimentResult (protojson) when the experiment was concluded: raw events expire,
    -- so research and later views read this snapshot.
    result_snapshot    jsonb,
    created_by         text NOT NULL DEFAULT '',
    created_by_agent   boolean NOT NULL DEFAULT false,
    started_by         text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL DEFAULT now(),
    started_at         timestamptz,
    ends_at            timestamptz,
    concluded_at       timestamptz,
    UNIQUE (server_id, campaign_id)
);

CREATE INDEX experiments_server_created ON experiments (server_id, created_at DESC);

-- Who may plan and start experiments through OAuth clients (agents). No row: draft_only.
CREATE TABLE experiment_settings (
    server_id     uuid PRIMARY KEY REFERENCES mcp_servers (id) ON DELETE CASCADE,
    agent_access  text NOT NULL CHECK (agent_access IN ('off', 'draft_only', 'on')),
    updated_by    text NOT NULL DEFAULT '',
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- Research sharing (ADR 0023 section 9): whether an organization's experiments feed the
-- operator's anonymized research dataset and offer improving questions to the survey
-- library. No row: the deployment's default (monitor.Options.ResearchSharingDefault).
CREATE TABLE org_research_settings (
    org_id      uuid PRIMARY KEY REFERENCES organizations (id) ON DELETE CASCADE,
    sharing     boolean NOT NULL,
    updated_by  text NOT NULL DEFAULT '',
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- The survey library: questions from concluded experiments whose measured verdict was
-- "improved" (pending until an operator approves them, possibly reworded), for agents that do
-- not know which questions to ask. Built-in starter questions live in code (pkg/research).
CREATE TABLE survey_library (
    id                    uuid PRIMARY KEY,
    source_experiment_id  uuid REFERENCES experiments (id) ON DELETE SET NULL,
    question_key          text NOT NULL,
    question_text         text NOT NULL,
    answer_type           text NOT NULL CHECK (answer_type IN ('yes_no', 'choice', 'text')),
    choices               text[] NOT NULL DEFAULT '{}',
    category              text NOT NULL DEFAULT '',
    -- How the question's experiment moved its primary metric, e.g. {"metric":"answer_share","difference":0.31,"n":80}.
    evidence              jsonb NOT NULL DEFAULT '{}'::jsonb,
    status                text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected')),
    reviewed_by           text NOT NULL DEFAULT '',
    reviewed_at           timestamptz,
    created_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source_experiment_id, question_key)
);

CREATE INDEX survey_library_status ON survey_library (status, created_at DESC);
