-- Phase 4: tool tasks executed by external tool workers, and human approvals.

-- One row per dispatch of a tool step to a tool worker. Operational state;
-- the step's history lives in run_events.
CREATE TABLE tasks (
    id                UUID PRIMARY KEY,
    tenant_id         UUID NOT NULL REFERENCES tenants(id),
    run_id            UUID NOT NULL REFERENCES runs(id),
    step_key          TEXT NOT NULL,
    queue             TEXT NOT NULL,
    tool              TEXT NOT NULL,
    input             JSONB NOT NULL,
    idempotency_key   TEXT NOT NULL,
    idempotent        BOOLEAN NOT NULL,
    retry_policy      JSONB NOT NULL,
    status            TEXT NOT NULL CHECK (status IN ('PENDING','RUNNING','COMPLETED','FAILED','CANCELLED')),
    attempt           INTEGER NOT NULL DEFAULT 1,
    needs_start       BOOLEAN NOT NULL DEFAULT FALSE,
    available_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_owner       TEXT,
    lease_expires_at  TIMESTAMPTZ,
    fencing_token     BIGINT NOT NULL DEFAULT 0,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX tasks_claimable ON tasks (tenant_id, available_at) WHERE status = 'PENDING';
CREATE INDEX tasks_expired ON tasks (lease_expires_at) WHERE status = 'RUNNING';
CREATE INDEX tasks_run ON tasks (run_id);

-- Projection of APPROVAL_REQUESTED / APPROVAL_DECIDED events.
CREATE TABLE approvals (
    id           UUID PRIMARY KEY,
    tenant_id    UUID NOT NULL REFERENCES tenants(id),
    run_id       UUID NOT NULL REFERENCES runs(id),
    step_key     TEXT NOT NULL,
    tool         TEXT NOT NULL,
    input        JSONB,
    status       TEXT NOT NULL CHECK (status IN ('PENDING','APPROVED','REJECTED','CANCELLED')),
    comment      TEXT,
    decided_by   TEXT,
    created_at   TIMESTAMPTZ NOT NULL,
    decided_at   TIMESTAMPTZ,
    UNIQUE (run_id, step_key)
);

CREATE INDEX approvals_pending ON approvals (tenant_id, created_at) WHERE status = 'PENDING';
