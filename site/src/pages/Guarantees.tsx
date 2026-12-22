import chaosReport from "../../../docs/chaos-report.md?raw";
import { Html, PageHead } from "../components";
import { chaos } from "../lib/bench";
import { codeBlock } from "../lib/markdown";
import { blob } from "../lib/site";

const report = /```\n([\s\S]+?)\n```/.exec(chaosReport)![1]!;

export default function Guarantees() {
  return (
    <>
      <PageHead title={<>Promises <em>with edges</em></>}>
        No runtime can make an outside system do something exactly once. This is what Sinuelo does promise, where that stops, and how we try to break it.
      </PageHead>
      <section className="wrap two">
        <div className="panel yes">
          <h2>It guarantees</h2>
          <ul>
            <li>A finished step is never lost and never runs again.</li>
            <li>Only the worker that holds the run can write to it.</li>
            <li>A tool that is not idempotent is never retried when its outcome is unknown. The run pauses and asks.</li>
            <li>Retries repeat one step, not the whole run.</li>
            <li>A run stops at the limits you set.</li>
          </ul>
        </div>
        <div className="panel">
          <h2>It does not</h2>
          <ul>
            <li>Make your tools exactly-once. An idempotent tool may be called more than once with the same key; it has to honour that key.</li>
            <li>Avoid paying twice for a model call that a crash interrupted. The call is repeated.</li>
            <li>Make the model repeatable. Finished steps keep their answer, but new ones may differ.</li>
            <li>Know that a tool is idempotent. You say so, and if you are wrong, effects can happen twice.</li>
          </ul>
        </div>
      </section>
      <section className="dark">
        <div className="wrap">
          <h2>We kill it <em>on purpose</em></h2>
          <p className="lead">The chaos test starts a server, three workers and two tool workers as separate processes, and gives them random agents. Then it kills processes with no warning, restarts Postgres, and makes the outside world fail after the effect already happened.</p>
          <div className="figures">
            <div><b>{chaos.runs}</b><span>runs, all finished</span></div>
            <div><b>{chaos.kills}</b><span>processes killed</span></div>
            <div><b>{chaos.restarts}</b><span>Postgres restarts</span></div>
            <div><b>{chaos.recoveries}</b><span>runs taken over by another worker</span></div>
            <div><b>{chaos.unknown}</b><span>unknown outcomes, none repeated</span></div>
            <div className="hit"><b>{chaos.violations}</b><span>violations</span></div>
          </div>
          <details><summary>Show the report</summary><Html html={codeBlock(report, "text")} /></details>
        </div>
      </section>
      <section className="wrap band split top-aligned">
        <div>
          <h2>Who tests <em>the test?</em></h2>
          <p>A checker that always says zero is worthless. So there is a sabotage mode: it lies to the runtime, declaring unsafe tools as idempotent, and the checker must catch the damage. In a 60-second run it found 6 duplicated effects and failed, as it should.</p>
          <p>A 60-second session runs on every pull request that touches the runtime, and a 10-minute one with Postgres restarts is scheduled every night.</p>
          <p><a className="more" href={blob("docs/chaos-report.md")}>How to read the report</a></p>
        </div>
        <Html html={codeBlock("make chaos            # 3 minutes, 150 runs\nmake chaos-demo       # 30 seconds, to watch it\nmake chaos-sabotage   # must fail", "sh")} />
      </section>
    </>
  );
}
