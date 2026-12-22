import { A, Html, Island } from "../components";
import { chaos, longRuns } from "../lib/bench";
import { phases } from "../lib/roadmap";
import { REPO, url } from "../lib/site";
import { agentTabs, quickstart } from "../lib/snippets";

const next = phases.flatMap((p) => p.items).filter((i) => i.status === "Planned").slice(0, 4);

export default function Home() {
  return (
    <>
      <section className="hero wrap">
        <div>
          <h1>Keep the work. <em>Survive the failure.</em></h1>
          <p className="lead">Sinuelo runs AI agents that touch money and real systems. It saves every step in Postgres, picks up after a crash, and never blindly repeats an action it cannot prove is safe.</p>
          <p className="actions"><A className="btn" to="/docs/">Get started</A><a className="btn ghost" href={REPO}>View on GitHub</a></p>
        </div>
        <Island name="CrashDemo" />
      </section>

      <section className="facts">
        <dl className="wrap">
          <div><dt>guarantees broken in {chaos.runs} runs, with {chaos.kills} processes killed</dt><dd>{chaos.violations}</dd></div>
          <div><dt>per step after 950 steps, not counting the model</dt><dd>{longRuns[0]!.after.late} ms</dd></div>
          <div><dt>dependency to run: Postgres</dt><dd>1</dd></div>
        </dl>
        <p className="wrap"><A to="/guarantees/">How the chaos test works</A> <A to="/benchmarks/">How this was measured</A></p>
      </section>

      <section className="wrap band">
        <h2>An agent fails <em>in the middle of things</em></h2>
        <div className="three">
          <article><h3>Did the charge go through?</h3><p>The process died right after calling the payment API. Retry, and you may charge twice. Give up, and you may never charge.</p></article>
          <article><h3>Twenty steps, gone</h3><p>A deploy restarts the server. Every model call you already paid for is thrown away, and the agent starts over.</p></article>
          <article><h3>Someone has to say yes</h3><p>An approval takes until tomorrow. A process that sits waiting for it will not live that long.</p></article>
        </div>
      </section>

      <section className="wrap band split">
        <div>
          <h2>When nobody knows, <em>it asks</em></h2>
          <p>Some systems have no idempotency keys. If a call to one of them is cut off, no software can tell whether it happened.</p>
          <p>Sinuelo stops that run, keeps everything else moving, and puts the question in front of a person with the exact call that was made. The answer goes into the run's history and the agent continues.</p>
          <p><A className="more" to="/how-it-works/">How recovery works</A></p>
        </div>
        <img src={url("/needs-you.webp")} width="1770" height="908" loading="lazy" alt="The Sinuelo web UI asking “Did send_wire happen?”, with the call's arguments and three answers: it happened; it did not, run it again; it did not, don't retry." />
      </section>

      <section className="dark">
        <div className="wrap split top-aligned wide">
          <div>
            <h2>Your tools, <em>your process</em></h2>
            <p>Write tools as ordinary functions in Python or TypeScript. Sinuelo runs the agent loop and calls them where they already live, next to your code and your secrets.</p>
            <p>One word per tool decides what happens after a crash.</p>
          </div>
          <Island name="Tabs" label="Language" tabs={agentTabs} />
        </div>
      </section>

      <section className="wrap band">
        <h2>What you get <em>besides survival</em></h2>
        <dl className="features">
          <div><dt>Approvals</dt><dd>Mark a tool and the run pauses before it executes. Approve from the web, the terminal, the API or your own chat.</dd></div>
          <div><dt>Long waits</dt><dd>Sleeps, approvals and conversations hold no process. Restart everything; they still wake up.</dd></div>
          <div><dt>Limits</dt><dd>Cap steps, cost and time. A run that hits a limit pauses, and you can raise it and resume.</dd></div>
          <div><dt>Web UI and CLI</dt><dd>See every step of every run live, and act on the ones that need you.</dd></div>
          <div><dt>Metrics and traces</dt><dd>Prometheus and OpenTelemetry, with tokens and cost per step. One trace per run, across every worker it touched.</dd></div>
          <div><dt>Python and TypeScript</dt><dd>The same API in both. One agent can use tools from both at once.</dd></div>
        </dl>
      </section>

      <section className="wrap band split top-aligned">
        <div>
          <h2>Start it, <em>then kill it</em></h2>
          <p>The first example needs no model key. Stop the server while it runs, start it again, and watch the run carry on.</p>
          <p>Needs Go 1.27.4+, Docker and Python 3.11+. Packaged releases are coming; see <A to="/releases/">what is published today</A>.</p>
        </div>
        <Html html={quickstart} />
      </section>

      <section className="wrap band split top-aligned">
        <div>
          <h2>It is early, <em>and open</em></h2>
          <p>Sinuelo is pre-1.0 and Apache-2.0. The guarantees are tested on every change to the runtime; the interfaces may still change between versions.</p>
          <p className="actions"><A className="btn" to="/contribute/">Contribute</A><A className="btn ghost" to="/compare/">Is it right for you?</A></p>
        </div>
        <div className="next">
          <h3>Next on the roadmap</h3>
          <ul>{next.map((i) => <li key={i.name}>{i.name}</li>)}</ul>
          <A className="more" to="/roadmap/">The whole roadmap</A>
        </div>
      </section>
    </>
  );
}
