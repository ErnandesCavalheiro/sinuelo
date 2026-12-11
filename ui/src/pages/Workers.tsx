import { useState } from "react";

import { api } from "../api";
import { ago } from "../format";
import { Empty, usePoll, useTick } from "../ui";

export function Workers() {
  const now = useTick(2000);
  const workers = usePoll(() => api.workers(), [], 3000);
  const [showStopped, setShowStopped] = useState(false);
  const all = workers.data ?? [];
  const stoppedCount = all.filter((w) => w.status !== "ACTIVE").length;
  const list = showStopped ? all : all.filter((w) => w.status === "ACTIVE");
  const health = (w: (typeof list)[number]) => {
    if (w.status !== "ACTIVE") return { label: "Stopped", tone: "muted" };
    const age = now - new Date(w.last_heartbeat_at).getTime();
    return age > 30_000 ? { label: "Not responding", tone: "bad" } : { label: "Healthy", tone: "ok" };
  };
  const active = all.filter((w) => health(w).label === "Healthy");
  const slots = active.reduce((n, w) => n + w.concurrency, 0);
  const busy = active.reduce((n, w) => n + w.active_runs, 0);

  return (
    <div className="page">
      <div className="page-head">
        <div className="grow">
          <h1>Workers</h1>
          <p>
            Go processes that execute runs (<code className="mono">sinuelo worker</code> or <code className="mono">sinuelo dev</code>). A worker that stops
            responding loses its runs to another one; nothing is lost.
          </p>
        </div>
      </div>
      {all.length > 0 && (
        <div className="facts" style={{ marginBottom: 16, maxWidth: 520 }}>
          <div><div className="k">Healthy workers</div><div className="v">{active.length}</div></div>
          <div><div className="k">Runs in progress</div><div className="v">{busy} <span className="dim">/ {slots} slots</span></div></div>
        </div>
      )}
      <div className="card">
        {!workers.data ? (
          <Empty title="Loading…" />
        ) : list.length === 0 ? (
          <Empty title="No workers running">Runs wait in the queue until one starts: <code>sinuelo dev</code> includes one.</Empty>
        ) : (
          <table className="table">
            <thead>
              <tr><th>Worker</th><th>Health</th><th className="num">Busy</th><th className="num">Last heartbeat</th><th className="num">Up since</th></tr>
            </thead>
            <tbody>
              {list.map((w) => {
                const h = health(w);
                return (
                  <tr key={w.id}>
                    <td>
                      <div className="cell-main mono">{w.id}</div>
                      <div className="cell-sub">{w.hostname}</div>
                    </td>
                    <td><span className={`pill t-${h.tone}`}>{h.label}</span></td>
                    <td className="num">{w.status === "ACTIVE" ? `${w.active_runs} / ${w.concurrency}` : "—"}</td>
                    <td className="num dim">{ago(w.last_heartbeat_at, now)}</td>
                    <td className="num dim">{ago(w.started_at, now)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
      {stoppedCount > 0 && (
        <div style={{ textAlign: "center", marginTop: 14 }}>
          <button className="linkish" onClick={() => setShowStopped(!showStopped)}>
            {showStopped ? "Hide stopped workers" : `Show ${stoppedCount} stopped worker${stoppedCount === 1 ? "" : "s"}`}
          </button>
        </div>
      )}
    </div>
  );
}
