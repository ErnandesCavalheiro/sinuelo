-- Runs are claimed oldest-created first, so a run resuming after a tool,
-- an approval or a sleep goes ahead of runs created after it.
CREATE INDEX runs_claimable_created ON runs (created_at, id) WHERE status = 'PENDING';
