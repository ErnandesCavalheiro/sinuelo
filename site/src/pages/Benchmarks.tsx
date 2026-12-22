import { A, Html, Island, PageHead, Table } from "../components";
import { LongRuns } from "../figures";
import { compared, environment as env, idlePickup, longRuns, peak, throughput } from "../lib/bench";
import { codeBlock, inline } from "../lib/markdown";
import { gaps } from "../lib/roadmap";
import { blob } from "../lib/site";
import { formatDate } from "../lib/releases";

const now = "Current build";
const slow = "50 runs at once with a 1 s model";
const step = compared(now, "steps", "step p95 ms");
const over = compared(now, "steps", "over plain p95");
const fanout = compared(now, "fanout", "step p50 ms");
const cells = (v: ReturnType<typeof compared>, unit = "", scale = 1, digits = 0) =>
  [v.plain, v.langgraph, v.http, v.worker].map((n) =>
    n === undefined ? "not run" : (n / scale).toLocaleString("en-US", { maximumFractionDigits: digits }) + unit);
const versus: string[][] = [
  ["One step, p95", ...cells(step, " ms", 1, 1)],
  ["A 10-step run, start to result", ...cells(compared(now, "steps", "run total p50 ms"), " ms")],
  ["A 100-step run, start to result", ...cells(compared(now, "long", "run total p50 ms"), " ms")],
  ["Five 500 ms tool calls in one reply", ...cells(fanout, " ms")],
  ["50 runs at once, instant model", ...cells(compared(now, "concurrency", "runs/s"), " runs/s", 1, 1)],
  ["50 runs at once, 1 s model, default settings", ...cells(compared(slow, "10 runs per worker (the default)", "runs/s"), " runs/s", 1, 1)],
  ["The same with 100 runs per worker", ...cells(compared(slow, "100 runs per worker", "runs/s"), " runs/s", 1, 1)],
  ["Data stored by a 100-step run", ...cells(compared(now, "long", "DB data B/run"), " KB", 1000)],
];

export default function Benchmarks() {
  return (
    <>
      <PageHead title={<>What durability <em>costs</em></>}>
        Saving every step has a price. These are the numbers for the runtime alone: the model and the tools are fake and answer at once, so everything you see is Sinuelo and Postgres.
      </PageHead>

      <section className="wrap figures">
        <div><b>{longRuns[0]!.after.late} ms</b><span>per step after 950 steps in the same run (p50, tiny outputs)</span></div>
        <div><b>{idlePickup} ms</b><span>from creating a run to a worker starting it, with nothing else running (p50)</span></div>
        <div><b>{peak}/s</b><span>steps per second at best, on one Postgres and one machine</span></div>
      </section>

      <section className="wrap band">
        <h2 id="long-runs">Step 1000 costs <em>about the same as step 10</em></h2>
        <p className="lead">It did not until December 2026. Every write used to read the run's whole history first, so an agent got slower the longer it lived. Now the worker reads only what it has not seen.</p>
        <LongRuns />
        <details><summary>Show the numbers</summary>
          <Table head={["Outputs", "Before: early → late", "Growth", "Now: early → late", "Growth (range over 6 rounds)"]}
            rows={longRuns.map((v) => [v.name, `${v.before.early} → ${v.before.late} ms`, `×${v.before.ratio}`, `${v.after.early} → ${v.after.late} ms`, `×${v.after.ratio} (${v.after.range})`])} />
        </details>
        <p className="fine">2026-12-22, Linux, 4 CPUs shared with other work, Postgres 16.16. Medians. At a few milliseconds a step, one round can be off by a factor of two. Tool workers, approvals and messages still read the whole history: 20–30 ms in a 1000-step run.</p>
      </section>

      <section className="wrap band">
        <h2 id="throughput">Postgres is <em>the ceiling</em></h2>
        <p className="lead">Adding workers helps until the database is busy. From 4 to 16 workers, plain steps gain a little and runs with tools get slower.</p>
        <Island name="Throughput" scenarios={throughput} />
        <details><summary>Show the numbers</summary>
          <Table head={["Scenario", "Workers", "Steps/s, 200 runs", "Steps/s, 1000 runs"]}
            rows={throughput.flatMap((s) => s.bars.map((b) => [s.name, b.workers, b.small, b.large]))} />
        </details>
        <p className="fine">{formatDate(env.date)}, Windows 11, {env.cpus} CPUs, Postgres 17 in Docker with default settings. All runs are created at once. The same case varies by about 20% between rounds. With 200 runs and 16 workers, a few late runs hold the total down.</p>
      </section>

      <section className="wrap band">
        <h2 id="comparison">Next to a plain loop <em>and LangGraph</em></h2>
        <p className="lead">The same agent, the same tools and the same fake model. A plain loop saves nothing and is the fastest at one run at a time. LangGraph saves to Postgres too, and starts and steps short runs faster than Sinuelo. Sinuelo stores less, and gets more runs through when the model answers at once. With a slow model its default settings hold it back.</p>
        <Table head={["What", "Plain loop", "LangGraph", "Sinuelo, HTTP tools", "Sinuelo, Python tool worker"]} rows={versus} />
        <p className="fine">2026-12-22, Linux, 4 CPUs, Postgres 16.16. Medians of 3 rounds. LangGraph 1.3.5 with its Postgres checkpointer and default durability. A worker runs 10 runs at a time by default and a run keeps its place while the model answers, so with a slow model raise <code>SINUELO_WORKER_CONCURRENCY</code>. The plain loop and LangGraph ran in one Python process.</p>
        <p>After <code>kill -9</code>, Sinuelo picked the run up by itself in about 35 seconds. LangGraph continued from its checkpoint once the application called it again. The plain loop started over. The <a href={blob("docs/comparison.md")}>full comparison</a> has the method, every number and the cases we lose.</p>
      </section>

      <section className="wrap band">
        <h2 id="gaps">Where we lose, <em>and what we are changing</em></h2>
        <p className="lead">LangGraph is ahead of us in four places. Each has a known cause and a change on the <A to="/roadmap/">roadmap</A>. We will run the same comparison again after each one and publish the result, better or not.</p>
        <Table head={gaps.head} rows={gaps.rows.map((r) => r.map((c) => <Html html={inline(c, "docs/")} />))} />
      </section>

      <section className="wrap band">
        <h2 id="budget">The budget we <em>hold ourselves to</em></h2>
        <p className="lead">Moving an agent to Sinuelo should not make it slower or more expensive. These are the targets, and where each one stands.</p>
        <Table head={["What", "Target", "Today"]} rows={[
          ["Step 1000 against step 10, p50", "at most ×1.5", `Met at the median without a tool worker: ×${longRuns.map((v) => v.after.ratio).join(", ×")}. Not met with one: ×6.4 in one run`],
          ["Overhead per step at low load, p95", "at most 50 ms", `Met: ${over.http} ms with HTTP tools, ${over.worker} ms with a tool worker`],
          ["Several tool calls in one reply", "as long as the slowest call", "Met: five 2 s calls take 2.07 s over HTTP, 2.25 s with tool workers"],
          ["Time to first token", "at most 100 ms more than the provider", "No token streaming yet"],
          ["Tokens billed at full price", "no more than a direct loop with caching", "Met in a simulation of the cache; not yet confirmed on a real bill"],
        ]} />
      </section>

      <section className="wrap band">
        <h2 id="reproduce">Run it <em>yourself</em></h2>
        <Html html={codeBlock("make bench                      # the full matrix, in bin/benchmark.json\nbin/bench -bin bin/sinuelo -scenarios long   # one 1000-step run per variant", "sh")} />
        <p>The <a href={blob("docs/benchmark.md")}>full report</a> has every case, p99s, connections and locks, and the four problems the first run found. The <a href={blob("docs/benchmark.json")}>raw data</a> is there too.</p>
      </section>
    </>
  );
}
