import { useState } from "react";

import { api, type Agent } from "../api";
import { ago } from "../format";
import { Empty, Json, usePoll, useTick } from "../ui";

export function Agents() {
  const now = useTick(10_000);
  const agents = usePoll(() => api.agents(), [], 10_000);
  const [open, setOpen] = useState<string>();
  // The API lists every version; show the latest of each agent.
  const latest = [...new Map((agents.data ?? []).slice().sort((a, b) => a.version - b.version).map((a) => [a.name, a])).values()].sort((a, b) =>
    a.name.localeCompare(b.name),
  );

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <h1>Agents</h1>
          <p>Registered by your code. Changing an agent's configuration creates a new version; runs keep the version they started with.</p>
        </div>
      </div>
      <div className="card">
        {!agents.data ? (
          <Empty title="Loading…" />
        ) : latest.length === 0 ? (
          <Empty title="No agents yet">They appear when your code registers one, e.g. <code>serve()</code> or <code>run()</code> in an SDK.</Empty>
        ) : (
          <table className="table">
            <thead>
              <tr><th>Agent</th><th>Model</th><th>Tools</th><th className="num">Version</th><th className="num">Updated</th><th /></tr>
            </thead>
            <tbody>
              {latest.map((a) => (
                <AgentRow key={a.id} agent={a} now={now} open={open === a.id} toggle={() => setOpen(open === a.id ? undefined : a.id)} />
              ))}
            </tbody>
          </table>
        )}
      </div>
    </div>
  );
}

function AgentRow({ agent: a, now, open, toggle }: { agent: Agent; now: number; open: boolean; toggle: () => void }) {
  const tools: any[] = a.configuration.tools ?? [];
  return (
    <>
      <tr className="click" onClick={toggle} aria-expanded={open}>
        <td className="cell-main">{a.name}</td>
        <td className="mono nowrap">{a.configuration.model}</td>
        <td>
          {tools.length ? (
            tools.map((t) => (
              <span key={t.name} className={`tag ${t.requires_approval ? "t-you" : ""}`} style={{ marginRight: 4 }} title={t.description}>
                {t.name}
                {t.requires_approval ? " · approval" : ""}
              </span>
            ))
          ) : (
            <span className="dim">none</span>
          )}
        </td>
        <td className="num">v{a.version}</td>
        <td className="num dim">{ago(a.created_at, now)}</td>
        <td className="num">
          <a className="btn small" href={`#/runs?agent=${a.id}`} onClick={(e) => e.stopPropagation()}>Runs →</a>
        </td>
      </tr>
      {open && (
        <tr>
          <td colSpan={6} style={{ background: "var(--sunken)" }}>
            {a.configuration.instructions && (
              <>
                <div className="label">Instructions</div>
                <div className="prose" style={{ marginBottom: 8 }}>{a.configuration.instructions}</div>
              </>
            )}
            <div className="label">Configuration</div>
            <Json value={a.configuration} />
          </td>
        </tr>
      )}
    </>
  );
}
