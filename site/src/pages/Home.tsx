import { A, Html, Island } from "../components";
import { chaos, idlePickup, longRuns } from "../lib/bench";
import { REPO, url } from "../lib/site";
import { agentTabs, quickstart } from "../lib/snippets";

export default function Home() {
  return (
    <>
      <section className="hero wrap">
        <div>
          <h1>Durable execution for AI agents</h1>
          <p className="lead">Sinuelo is an open-source runtime for long-running agents. It saves every step in Postgres, so a run continues after a crash. If a process dies in the middle of a payment, it retries only if you marked the tool as safe to repeat. Otherwise it asks a person.</p>
          <p className="actions"><A className="btn" to="/docs/">Get started</A><a className="btn ghost" href={REPO}>View on GitHub</a></p>
        </div>
        <Island name="CrashDemo" />
      </section>

      <section className="wrap band split">
        <div>
          <h2>When a result is unknown</h2>
          <p>If a call to a tool that is not idempotent is cut off, Sinuelo cannot tell whether it happened. It pauses the run and shows a person the exact call. Once they answer, the agent continues.</p>
          <p><A className="more" to="/how-it-works/">How recovery works</A></p>
        </div>
        <picture>
          <source media="(max-width:640px)" srcSet={url("/needs-you-small.webp")} width="800" height="1794" />
          <img src={url("/needs-you.webp")} width="1920" height="1272" loading="lazy" alt="The Sinuelo web UI asking “Did send_wire happen?”, with the call's arguments and three answers: it happened; it did not, run it again; it did not, don't retry." />
        </picture>
      </section>

      <section className="wrap band">
        <h2>What it does</h2>
        <dl className="features">
          <div><dt>Crash recovery</dt><dd>When a process dies, another worker takes over the run and continues from the last finished step.</dd></div>
          <div><dt>Approvals</dt><dd>Mark a tool and the run pauses before calling it. Approve from the web UI, the terminal or the API.</dd></div>
          <div><dt>Long waits</dt><dd>A run can wait days for an approval, a timer or a message. It holds no process while it waits.</dd></div>
          <div><dt>Limits</dt><dd>Cap steps, cost and time. A run that hits a limit pauses, and you can raise the limit and resume.</dd></div>
          <div><dt>Web UI and CLI</dt><dd>Follow each step live, and act on the runs that need you.</dd></div>
          <div><dt>Metrics and traces</dt><dd>Prometheus and OpenTelemetry, with tokens and cost per step.</dd></div>
        </dl>
      </section>

      <section className="dark">
        <div className="wrap split top-aligned wide">
          <div>
            <h2>Define an agent</h2>
            <p>Tools are ordinary functions in Python or TypeScript. They run in your own process; Sinuelo runs the agent loop and calls them.</p>
            <p>Mark a tool as idempotent if it is safe to call twice with the same key. Only those are retried when a call is cut off.</p>
          </div>
          <Island name="Tabs" label="Language" tabs={agentTabs} />
        </div>
      </section>

      <section className="facts">
        <dl className="wrap">
          <div><dt>guarantees broken in a test with {chaos.runs} runs and {chaos.kills} killed processes</dt><dd>{chaos.violations}</dd></div>
          <div><dt>per step after 950 steps, not counting the model</dt><dd>{longRuns[0]!.after.late} ms</dd></div>
          <div><dt>from creating a run to a worker starting it, when idle</dt><dd>{idlePickup} ms</dd></div>
        </dl>
        <p className="wrap"><A to="/guarantees/">Guarantees and how they are tested</A> <A to="/benchmarks/">Benchmarks, including LangGraph</A></p>
      </section>

      <section className="wrap band split top-aligned">
        <div>
          <h2>Get started</h2>
          <p>The first example needs no model key. You need Go 1.27.4+, Docker and Python 3.11+.</p>
          <p>Sinuelo is pre-1.0 and Apache-2.0. Interfaces may still change between versions. See <A to="/releases/">what is published today</A>, the <A to="/roadmap/">roadmap</A> and <A to="/compare/">when to use it</A>.</p>
        </div>
        <Html html={quickstart} />
      </section>
    </>
  );
}
