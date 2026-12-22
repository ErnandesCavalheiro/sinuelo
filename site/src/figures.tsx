import { longRuns } from "./lib/bench";

export const Layers = () => (
  <figure className="layers">
    <div><b>Your application</b><span>starts runs, answers approvals, reads results</span></div>
    <i>HTTP API, Python and TypeScript SDKs</i>
    <div className="main"><b>Sinuelo</b><span>API, workers, retries, recovery, web UI: one Go binary</span></div>
    <i>writes every step before and after it runs</i>
    <div><b>PostgreSQL</b><span>journal, queue and state</span></div>
    <figcaption>Models and tools are called from the middle layer. Tools written with the SDKs run in your own processes.</figcaption>
  </figure>
);

/** Early → late cost of a step, before and after the change, on one scale. */
export function LongRuns() {
  const max = 90;
  const x = (ms: number) => `${(ms / max) * 100}%`;
  const row = (v: { early: number; late: number; ratio: number }, kind: "before" | "after", name: string) => (
    <div className={`slope ${kind}`} title={`${name}, ${kind}: ${v.early} ms early, ${v.late} ms late (×${v.ratio})`}>
      <span>{kind === "before" ? "Before" : "Now"}</span>
      <span className="track">
        <i style={{ left: x(Math.min(v.early, v.late)), width: x(Math.abs(v.late - v.early)) }} />
        <u style={{ left: x(v.early) }} /><s style={{ left: x(v.late) }} />
        <b style={{ left: x(Math.max(v.late, v.early)) }}>{v.late} ms</b>
      </span>
    </div>
  );
  return (
    <figure className="chart">
      <div className="chart-head">
        <h3>Time per step in one 1000-step run (p50)</h3>
        <p className="key"><u /> steps 2–50 <s /> last 50 steps</p>
      </div>
      {longRuns.map((v) => (
        <div className="slopes" key={v.id}><h4>{v.name}</h4>{row(v.before, "before", v.name)}{row(v.after, "after", v.name)}</div>
      ))}
      <div className="axis" aria-hidden="true"><span /><span>{[0, 30, 60, 90].map((n) => <b key={n} style={{ left: x(n) }}>{n ? `${n} ms` : 0}</b>)}</span></div>
    </figure>
  );
}
