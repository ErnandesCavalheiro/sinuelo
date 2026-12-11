-- Tool tasks are routed by (agent, tool), not by tool name alone: two agents
-- may each have a `close_account` tool with different code and arguments.
ALTER TABLE tasks ADD COLUMN agent TEXT NOT NULL DEFAULT '';

UPDATE tasks t SET agent = a.name
FROM runs r JOIN agents a ON a.id = r.agent_id
WHERE r.id = t.run_id;
