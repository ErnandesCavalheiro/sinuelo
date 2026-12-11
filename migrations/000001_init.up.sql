-- Sinuelo initial schema. See docs/decisions.md (D2, D3, D4, D10).

CREATE TABLE tenants (
    id          UUID PRIMARY KEY,
    name        TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE api_keys (
    id          UUID PRIMARY KEY,
    tenant_id   UUID NOT NULL REFERENCES tenants(id),
    prefix      TEXT NOT NULL,
    key_hash    BYTEA NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at  TIMESTAMPTZ
);

CREATE TABLE agents (
    id             UUID PRIMARY KEY,
    tenant_id      UUID NOT NULL REFERENCES tenants(id),
    name           TEXT NOT NULL,
    version        INTEGER NOT NULL CHECK (version > 0),
    configuration  JSONB NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, name, version)
);

CREATE TABLE runs (
    id                    UUID PRIMARY KEY,
    tenant_id             UUID NOT NULL REFERENCES tenants(id),
    agent_id              UUID NOT NULL REFERENCES agents(id),
    agent_version         INTEGER NOT NULL,
    agent_snapshot        JSONB NOT NULL,
    parent_run_id         UUID REFERENCES runs(id),
    idempotency_key       TEXT,

    status                TEXT NOT NULL CHECK (status IN
                            ('PENDING','RUNNING','WAITING','SUSPENDED','COMPLETED','FAILED','CANCELLED')),
    suspend_reason        TEXT,
    input                 JSONB NOT NULL,
    output                JSONB,
    error                 JSONB,

    steps_completed       INTEGER NOT NULL DEFAULT 0,
    steps_total           INTEGER NOT NULL DEFAULT 0,
    cost_usd              NUMERIC(14,6) NOT NULL DEFAULT 0,
    max_steps             INTEGER,
    max_cost              NUMERIC(14,6),
    max_duration_seconds  INTEGER,

    -- Queue + lease (D4). The lease lives on the run row.
    available_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_owner           TEXT,
    lease_expires_at      TIMESTAMPTZ,
    fencing_token         BIGINT NOT NULL DEFAULT 0,
    cancel_requested_at   TIMESTAMPTZ,

    last_event_sequence   BIGINT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at            TIMESTAMPTZ,
    completed_at          TIMESTAMPTZ
);

CREATE UNIQUE INDEX runs_idempotency_key ON runs (tenant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX runs_claimable ON runs (available_at) WHERE status = 'PENDING';
CREATE INDEX runs_expired_leases ON runs (lease_expires_at) WHERE status = 'RUNNING';
CREATE INDEX runs_tenant_created ON runs (tenant_id, id DESC);

CREATE TABLE steps (
    id               UUID PRIMARY KEY,
    tenant_id        UUID NOT NULL REFERENCES tenants(id),
    run_id           UUID NOT NULL REFERENCES runs(id),
    step_key         TEXT NOT NULL,
    sequence         INTEGER NOT NULL,
    type             TEXT NOT NULL CHECK (type IN ('LLM_CALL','TOOL_CALL','APPROVAL','TIMER','INTERNAL')),
    name             TEXT NOT NULL,
    status           TEXT NOT NULL CHECK (status IN
                       ('PENDING','READY','RUNNING','RETRYING','COMPLETED','FAILED','CANCELLED','UNKNOWN')),
    input            JSONB,
    output           JSONB,
    error            JSONB,
    attempt          INTEGER NOT NULL DEFAULT 0,
    idempotency_key  TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at       TIMESTAMPTZ,
    completed_at     TIMESTAMPTZ,
    UNIQUE (run_id, step_key),
    UNIQUE (run_id, idempotency_key)
);

CREATE TABLE run_events (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   UUID NOT NULL REFERENCES tenants(id),
    run_id      UUID NOT NULL REFERENCES runs(id),
    sequence    BIGINT NOT NULL CHECK (sequence > 0),
    event_type  TEXT NOT NULL,
    payload     JSONB NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (run_id, sequence)
);

-- Journal is append-only.
CREATE FUNCTION run_events_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'run_events is append-only';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER run_events_no_update
    BEFORE UPDATE OR DELETE ON run_events
    FOR EACH ROW EXECUTE FUNCTION run_events_immutable();
