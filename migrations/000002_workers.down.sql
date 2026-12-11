DROP TRIGGER IF EXISTS runs_pending_notify ON runs;
DROP FUNCTION IF EXISTS notify_run_pending();
DROP INDEX IF EXISTS runs_waiting_due;
DROP TABLE IF EXISTS workers;
