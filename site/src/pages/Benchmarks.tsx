import { A, Html, Island, PageHead, Table } from "../components";
import { LongRuns } from "../figures";
import { compared, environment as env, idlePickup, longRuns, peak, throughput } from "../lib/bench";
import { codeBlock, inline } from "../lib/markdown";
import { gaps } from "../lib/roadmap";
import { blob } from "../lib/site";
import { formatDate } from "../lib/releases";

const now = "Current build";
const step = compared(now, "steps", "step p95 ms");
const over = compared(now, "steps", "over plain p95");
const fanout = compared(now, "fanout", "step p50 ms");
const cells = (v: ReturnType<typeof compared>, unit = "", scale = 1, digits = 0) =>
  [v.plain, v.langgraph, v.http, v.worker, v.ts].map((n) =>
    n === undefined ? "not run" : (n / scale).toLocaleString("en-US", { maximumFractionDigits: digits }) + unit);
const versus: string[][] = [
  ["One step, p95", ...cells(step, " ms", 1, 1)],
  ["A 10-step run, start to result", ...cells(compared(now, "steps", "run total p50 ms"), " ms")],
  ["A 100-step run, start to result", ...cells(compared(now, "long", "run total p50 ms"), " ms")],
  ["A 1000-step run, start to result", ...cells(compared("Runs of 1000 steps", "long", "run total p50 ms"), " s", 1000)],
  ["Five 500 ms tool calls in one reply", ...cells(fanout, " ms")],
  ["50 runs at once, instant model", ...cells(compared(now, "concurrency", "runs/s"), " runs/s", 1, 1)],
  ["50 runs at once, 1 s model", ...cells(compared(now, "concurrency-delay", "runs/s"), " runs/s", 1, 1)],
  ["Data stored by a 100-step run", ...cells(compared(now, "long", "DB data B/run"), " KB", 1000)],
];

export default function Benchmarks() {
  return (
    <>
      <PageHead title="Benchmarks">
        What Sinuelo adds to a run. The model and the tools are fake and answer at once unless a table says otherwise, so the time measured is the runtime and Postgres.
      </PageHead>

      <section className="wrap figures">
        <div><b>{longRuns[0]!.after.late} ms</b><span>per step after 950 steps in the same run (p50, tiny outputs)</span></div>
        <div><b>{idlePickup} ms</b><span>from creating a run to a worker starting it, with nothing else running (p50)</span></div>
        <div><b>{peak}/s</b><span>steps per second at best, on one Postgres and one machine</span></div>
      </section>

      <section className="wrap band">
        <h2 id="long-runs">Cost of a step in a long run</h2>
        <p className="lead">Step 1000 costs about the same as step 10. Until December 2026 every write read the whole history of the run first, so long runs got slower.</p>
        <LongRuns />
        <details><summary>Show the numbers</summary>
          <Table head={["Outputs", "Before: early → late", "Growth", "Now: early → late", "Growth (range over 6 rounds)"]}
            rows={longRuns.map((v) => [v.name, `${v.before.early} → ${v.before.late} ms`, `×${v.before.ratio}`, `${v.after.early} → ${v.after.late} ms`, `×${v.after.ratio} (${v.after.range})`])} />
        </details>
        <p className="fine">2026-12-22, Linux, 4 CPUs shared with other work, Postgres 16.16. Medians. At a few milliseconds a step, one round can be off by a factor of two. Tool workers, approvals and messages still read the whole history: 20–30 ms in a 1000-step run.</p>
      </section>

      <section className="wrap band">
        <h2 id="throughput">Throughput</h2>
        <p className="lead">Postgres is the limit. Adding workers helps until the database is busy. From 4 to 16 workers, plain steps gain a little and runs with tools get slower.</p>
        <Island name="Throughput" scenarios={throughput} />
        <details><summary>Show the numbers</summary>
          <Table head={["Scenario", "Workers", "Steps/s, 200 runs", "Steps/s, 1000 runs"]}
            rows={throughput.flatMap((s) => s.bars.map((b) => [s.name, b.workers, b.small, b.large]))} />
        </details>
        <p className="fine">{formatDate(env.date)}, Windows 11, {env.cpus} CPUs, Postgres 17 in Docker with default settings. All runs are created at once. The same case varies by about 20% between rounds. With 200 runs and 16 workers, a few late runs hold the total down.</p>
      </section>

      <section className="wrap band">
        <h2 id="comparison">Compared with a plain loop and LangGraph</h2>
        <p className="lead">The same agent, the same tools and the same fake model. A plain loop saves nothing and is the fastest at one run at a time. LangGraph saves to Postgres too, and starts and steps short runs faster than Sinuelo. Sinuelo stores less, and gets more runs through when the model answers at once. With a slow model the three are about the same. In a 1000-step run, Sinuelo with a Python tool worker takes about half the time LangGraph does; before the last change it took longer. A tool in a worker, in either SDK, takes about twice as long per step as one behind HTTP: each call hands the run over to the worker and back.</p>
        <Table head={["What", "Plain loop", "LangGraph", "Sinuelo, HTTP tools", "Sinuelo, Python tool worker", "Sinuelo, TypeScript tool worker"]} rows={versus} />
        <p className="fine">2026-12-22, Linux, 4 CPUs, Postgres 16.16. Medians of 5 rounds, or 3 for the 1000-step run. All columns were measured in the same session. The machine's speed changes from day to day, so compare the columns with each other, not with an earlier version of this page. LangGraph 1.3.5 with its Postgres checkpointer and default durability. Default settings on both sides. The plain loop and LangGraph ran in one Python process.</p>
        <p>After <code>kill -9</code>, Sinuelo picked the run up by itself in about 35 seconds. LangGraph continued from its checkpoint once the application called it again. The plain loop started over. The <a href={blob("docs/comparison.md")}>full comparison</a> has the method, every number and the cases we lose.</p>
      </section>

      <section className="wrap band">
        <h2 id="gaps">Where Sinuelo was slower, and what we are changing</h2>
        <p className="lead">The first comparison found LangGraph ahead of us in four places. Two are changed, one is changed in part, and one is next on the <A to="/roadmap/">roadmap</A>. We run the same comparison after each change and publish the result, better or not.</p>
        <Table head={gaps.head} rows={gaps.rows.map((r) => r.map((c) => <Html html={inline(c, "docs/")} />))} />
      </section>

      <section className="wrap band">
        <h2 id="budget">Performance targets</h2>
        <p className="lead">Moving an agent to Sinuelo should not make it slower or more expensive. These are the targets, and where each one stands.</p>
        <Table head={["What", "Target", "Today"]} rows={[
          ["Step 1000 against step 10, p50", "at most ×1.5", `Met at the median without a tool worker: ×${longRuns.map((v) => v.after.ratio).join(", ×")}. With one, ×2, which includes sending a request that grows`],
          ["Overhead per step at low load, p95", "at most 50 ms", `Met: ${over.http} ms with HTTP tools, ${over.worker} ms with a Python tool worker, ${over.ts} ms with a TypeScript one`],
          ["Several tool calls in one reply", "as long as the slowest call", "Met: five 2 s calls take 2.07 s over HTTP, 2.25 s with tool workers"],
          ["Time to first token, p95", "at most 100 ms more than the provider", "Met one run at a time: 9 to 14 ms added. Not always with 20 or 50 started at once: 83 to 168 ms. Against a stub of the provider"],
          ["Tokens billed at full price", "no more than a direct loop with caching", "Met in a simulation of the cache; not yet confirmed on a real bill"],
        ]} />
      </section>

      <section className="wrap band">
        <h2 id="reproduce">Reproduce it</h2>
        <Html html={codeBlock("make bench                      # the full matrix, in bin/benchmark.json\nbin/bench -bin bin/sinuelo -scenarios long   # one 1000-step run per variant", "sh")} />
        <p>The <a href={blob("docs/benchmark.md")}>full report</a> has every case, p99s, connections and locks, and the four problems the first run found. The <a href={blob("docs/benchmark.json")}>raw data</a> is there too.</p>
      </section>
    </>
  );
}
