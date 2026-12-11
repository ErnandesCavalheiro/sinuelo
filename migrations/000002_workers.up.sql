-- Worker registry and wake-up notifications (Phase 2).

-- Workers are runtime infrastructure shared by all tenants.
CREATE TABLE workers (
    id                 TEXT PRIMARY KEY,
    status             TEXT NOT NULL CHECK (status IN ('ACTIVE','STOPPED')),
    hostname           TEXT,
    concurrency        INTEGER NOT NULL,
    active_runs        INTEGER NOT NULL DEFAULT 0,
    started_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_heartbeat_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    stopped_at         TIMESTAMPTZ
);

CREATE INDEX runs_waiting_due ON runs (available_at) WHERE status = 'WAITING';

-- Wake idle workers as soon as a run becomes claimable. Polling stays as fallback.
CREATE FUNCTION notify_run_pending() RETURNS trigger AS $$
BEGIN
    PERFORM pg_notify('sinuelo_runs_pending', '');
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER runs_pending_notify
    AFTER INSERT OR UPDATE OF status ON runs
    FOR EACH ROW WHEN (NEW.status = 'PENDING')
    EXECUTE FUNCTION notify_run_pending();
