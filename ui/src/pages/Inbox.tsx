import { api } from "../api";
import { ago, inputText, shortId, SUSPEND } from "../format";
import { Empty, usePoll, useTick } from "../ui";
import { ApprovalCard } from "./Run";

/** Everything paused until a person acts, oldest first. */
export function Inbox() {
  const now = useTick(5000);
  const approvals = usePoll(() => api.approvals({ status: "pending" }), [], 3000);
  const suspended = usePoll(async () => (await api.runs({ status: "SUSPENDED", limit: 200 })).data, [], 3000);

  const pending = [...(approvals.data ?? [])].sort((a, b) => a.created_at.localeCompare(b.created_at));
  const approvalRuns = new Set(pending.map((a) => a.run_id));
  const others = (suspended.data ?? []).filter((r) => !approvalRuns.has(r.id) || r.suspend_reason !== "approval_required").reverse();
  const loading = !approvals.data || !suspended.data;
  const reload = () => {
    approvals.reload();
    suspended.reload();
  };

  return (
    <div className="page stack">
      <div className="page-head" style={{ marginBottom: 0 }}>
        <div>
          <h1>Needs you</h1>
          <p>Runs paused until a person decides. Nothing here moves on its own.</p>
        </div>
      </div>

      {loading ? (
        <Empty title="Loading…" />
      ) : pending.length + others.length === 0 ? (
        <div className="card">
          <Empty title="All clear">No run is waiting for a person. Approvals, “did it happen?” questions and limit stops show up here.</Empty>
        </div>
      ) : (
        <>
          {pending.length > 0 && (
            <section className="stack" style={{ gap: 12 }}>
              <h2 style={{ margin: 0, fontSize: 15 }}>Approvals <span className="dim">{pending.length}</span></h2>
              {pending.map((a) => (
                <ApprovalCard key={a.id} approval={a} onDone={reload} showRun />
              ))}
            </section>
          )}
          {others.length > 0 && (
            <section>
              <h2 style={{ margin: "0 0 12px", fontSize: 15 }}>Other paused runs <span className="dim">{others.length}</span></h2>
              <div className="card">
                <table className="table">
                  <tbody>
                    {others.map((r) => (
                      <tr key={r.id} className="click" onClick={() => (location.hash = `#/runs/${r.id}`)}>
                        <td style={{ width: 110 }}>
                          <a className="idlink" href={`#/runs/${r.id}`}>{shortId(r.id)}</a>
                        </td>
                        <td>
                          <div className="cell-main">{r.agent_name}: {SUSPEND[r.suspend_reason ?? ""] ?? r.suspend_reason}</div>
                          <div className="cell-sub">{inputText(r.input)}</div>
                        </td>
                        <td className="num dim nowrap">{ago(r.created_at, now)}</td>
                        <td className="num" style={{ width: 120 }}>
                          <a className="btn small primary" href={`#/runs/${r.id}`}>Resolve</a>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
          )}
        </>
      )}
    </div>
  );
}
