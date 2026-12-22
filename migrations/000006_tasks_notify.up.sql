-- Wake long-polling tool workers as soon as a task becomes claimable, as
-- runs_pending_notify does for Go workers. The payload names the tenant,
-- agent and tool, so the API wakes one poll that can take the task.
-- Polling stays as fallback.
CREATE FUNCTION notify_task_pending() RETURNS trigger AS $$
BEGIN
    PERFORM pg_notify('sinuelo_tasks_pending',
        json_build_object('tenant', NEW.tenant_id, 'agent', NEW.agent, 'tool', NEW.tool)::text);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER tasks_pending_notify
    AFTER INSERT OR UPDATE OF status ON tasks
    FOR EACH ROW WHEN (NEW.status = 'PENDING')
    EXECUTE FUNCTION notify_task_pending();
