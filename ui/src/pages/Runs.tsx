import { useEffect, useRef, useState } from "react";

import { api, type Run, type RunStatus } from "../api";
import { ago, clock, duration, inputText, money, runDuration, shortId, STATUS } from "../format";
import { Empty, Pill, usePoll, useTick } from "../ui";

const FILTERS: { label: string; status?: RunStatus; hint: string }[] = [
  { label: "All", hint: "every run, newest first" },
  { label: "Running", status: "RUNNING", hint: "a worker is on it right now" },
  { label: "Waiting", status: "WAITING", hint: "sleeping, retrying later, or waiting for a tool worker" },
  { label: "Needs you", status: "SUSPENDED", hint: "paused until a person acts" },
  { label: "Queued", status: "PENDING", hint: "not picked up by a worker yet" },
  { label: "Failed", status: "FAILED", hint: "ended with an error" },
  { label: "Completed", status: "COMPLETED", hint: "ended normally" },
  { label: "Cancelled", status: "CANCELLED", hint: "stopped on request" },
];

export function Runs() {
  const params = new URLSearchParams(location.hash.split("?")[1] ?? "");
  const [status, setStatus] = useState<RunStatus | undefined>((params.get("status") as RunStatus) || undefined);
  const [agentId, setAgentId] = useState(params.get("agent") ?? "");
  const [search, setSearch] = useState("");
  const [more, setMore] = useState<Run[]>([]);
  const [cursor, setCursor] = useState<string>();
  const searchRef = useRef<HTMLInputElement>(null);
  const now = useTick(5000);

  const idQuery = search.replace(/[^0-9a-fA-F]/g, "").toLowerCase();
  const agents = usePoll(() => api.agents(), [], 30_000);
  const runs = usePoll(
    () => api.runs({ status, agent_id: agentId || undefined, id: idQuery.length >= 4 ? idQuery : undefined, limit: 50 }),
    [status, agentId, idQuery],
  );

  // Keep the URL in step so a filtered view can be shared or reloaded.
  useEffect(() => {
    const p = new URLSearchParams();
    if (status) p.set("status", status);
    if (agentId) p.set("agent", agentId);
    history.replaceState(null, "", "#/runs" + (p.size ? "?" + p : ""));
    setMore([]);
    setCursor(undefined);
  }, [status, agentId, idQuery]);

  useEffect(() => {
    const on = (e: KeyboardEvent) => {
      if (e.key === "/" && document.activeElement?.tagName !== "INPUT") {
        e.preventDefault();
        searchRef.current?.focus();
      }
    };
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, []);

  const first = runs.data?.data ?? [];
  const list = [...first, ...more.filter((m) => !first.some((f) => f.id === m.id))];
  const nextCursor = cursor ?? runs.data?.next_cursor;
  const active = FILTERS.find((f) => f.status === status) ?? FILTERS[0]!;

  async function loadMore() {
    const r = await api.runs({ status, agent_id: agentId || undefined, cursor: nextCursor, limit: 50 });
    setMore((m) => [...m, ...r.data]);
    setCursor(r.next_cursor ?? "");
  }

  return (
    <div className="page">
      <div className="page-head">
        <div className="grow">
          <h1>Runs</h1>
          <p>Each run is one task an agent works on. Open one to see its timeline and every event.</p>
        </div>
      </div>

      <div className="row wrap" style={{ marginBottom: 12, gap: 10 }}>
        <div className="seg" role="radiogroup" aria-label="Filter by status">
          {FILTERS.map((f) => (
            <button key={f.label} role="radio" aria-checked={f === active} className={f === active ? "on" : ""} title={f.hint} onClick={() => setStatus(f.status)}>
              {f.status && <span className="sw" style={{ background: `var(--${STATUS[f.status].tone})` }} />}
              {f.label}
            </button>
          ))}
        </div>
        <span className="grow" />
        <select className="input" value={agentId} onChange={(e) => setAgentId(e.target.value)} aria-label="Filter by agent">
          <option value="">All agents</option>
          {[...new Map((agents.data ?? []).map((a) => [a.name, a])).values()].map((a) => (
            <option key={a.id} value={a.id}>
              {a.name}
            </option>
          ))}
        </select>
        <input
          ref={searchRef}
          className="input"
          style={{ width: 220 }}
          placeholder="Find by run id  ( / )"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          aria-label="Find a run by id"
        />
      </div>

      {runs.error ? (
        <div className="error-box">Couldn't load runs: {runs.error.message}</div>
      ) : (
        <div className="card">
          {!runs.data ? (
            <div aria-busy="true">{[0, 1, 2, 3, 4].map((i) => <div key={i} className="skeleton" />)}</div>
          ) : list.length === 0 ? (
            <NoRuns filtered={Boolean(status || agentId || idQuery)} hint={active.hint} />
          ) : (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th style={{ width: 120 }}>Status</th>
                    <th style={{ width: 110 }}>Run</th>
                    <th>Agent</th>
                    <th className="hide-sm">Task</th>
                    <th className="num hide-sm">Steps</th>
                    <th className="num hide-sm">Cost</th>
                    <th className="num hide-sm">Started</th>
                    <th className="num">Duration</th>
                  </tr>
                </thead>
                <tbody>
                  {list.map((r) => (
                    <tr
                      key={r.id}
                      className="click"
                      tabIndex={0}
                      onClick={() => (location.hash = `#/runs/${r.id}`)}
                      onKeyDown={(e) => e.key === "Enter" && (location.hash = `#/runs/${r.id}`)}
                    >
                      <td><Pill status={r.status} /></td>
                      <td>
                        <a href={`#/runs/${r.id}`} className="idlink" tabIndex={-1} onClick={(e) => e.stopPropagation()} title={r.id}>
                          {shortId(r.id)}
                        </a>
                      </td>
                      <td className="nowrap">
                        <span className="cell-main">{r.agent_name}</span> <span className="dim">v{r.agent_version}</span>
                      </td>
                      <td className="hide-sm"><div className="cell-task" title={inputText(r.input)}>{inputText(r.input)}</div></td>
                      <td className="num hide-sm">{r.steps_completed}</td>
                      <td className="num hide-sm">{money(r.cost_usd)}</td>
                      <td className="num nowrap hide-sm" title={new Date(r.created_at).toLocaleString()}>
                        <div>{clock(r.created_at)}</div>
                        <div className="cell-sub">{ago(r.created_at, now)}</div>
                      </td>
                      <td className="num nowrap">{duration(runDuration(r, now))}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
      {nextCursor && list.length >= 50 && (
        <div style={{ textAlign: "center", marginTop: 16 }}>
          <button className="btn" onClick={loadMore}>
            Load older runs
          </button>
        </div>
      )}
    </div>
  );
}

function NoRuns({ filtered, hint }: { filtered: boolean; hint: string }) {
  if (filtered) return <Empty title="No runs match these filters"><p>Showing runs that are: {hint}. Clear the search, or pick another status or agent.</p></Empty>;
  return (
    <Empty title="No runs yet">
      <p style={{ margin: "0 0 4px" }}>Start one from your code, for example:</p>
      <p style={{ margin: 0 }}>
        <code>python examples/hello/hello.py</code>
      </p>
    </Empty>
  );
}
