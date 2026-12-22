import { A, Html, Island, PageHead, Table } from "../components";
import { LongRuns } from "../figures";
import { environment as env, idlePickup, longRuns, peak, throughput } from "../lib/bench";
import { codeBlock } from "../lib/markdown";
import { blob } from "../lib/site";
import { formatDate } from "../lib/releases";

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
        <h2 id="budget">The budget we <em>hold ourselves to</em></h2>
        <p className="lead">Moving an agent to Sinuelo should not make it slower or more expensive. These are the targets, and where each one stands.</p>
        <Table head={["What", "Target", "Today"]} rows={[
          ["Step 1000 against step 10, p50", "at most ×1.5", `Met at the median: ×${longRuns.map((v) => v.after.ratio).join(", ×")}`],
          ["Overhead per step at low load, p95", "at most 50 ms", "Not measured yet"],
          ["Several tool calls in one reply", "as long as the slowest call", "Met: five 2 s calls take 2.07 s over HTTP, 2.25 s with tool workers"],
          ["Time to first token", "at most 100 ms more than the provider", "No token streaming yet"],
          ["Tokens billed at full price", "no more than a direct loop with caching", "Caching is in; not yet confirmed on a real bill"],
        ]} />
        <p>A comparison with a plain loop and with other frameworks, on the same machine and with the code published, is on the <A to="/roadmap/">roadmap</A>. Until it exists, we make no claim about being faster than anyone.</p>
      </section>

      <section className="wrap band">
        <h2 id="reproduce">Run it <em>yourself</em></h2>
        <Html html={codeBlock("make bench                      # the full matrix, in bin/benchmark.json\nbin/bench -bin bin/sinuelo -scenarios long   # one 1000-step run per variant", "sh")} />
        <p>The <a href={blob("docs/benchmark.md")}>full report</a> has every case, p99s, connections and locks, and the four problems the first run found. The <a href={blob("docs/benchmark.json")}>raw data</a> is there too.</p>
      </section>
    </>
  );
}
