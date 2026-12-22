import { A, PageHead } from "../components";

const options = [
  { name: "A plain loop", pick: "Runs are short, tools only read, and starting over is cheap.", cost: "You write the persistence, retries and approvals yourself once that stops being true." },
  { name: "Your agent framework's checkpoints", pick: "You already use a framework such as LangGraph and need its graphs, or your own control flow inside the agent.", cost: "Check what it does with a tool call cut off in the middle, and who restarts the run when its process dies." },
  { name: "A general workflow engine", pick: "Agents are one part of larger business processes, or you need schedules, child workflows and a mature ecosystem today. Temporal is the best known.", cost: "You write the agent loop as a workflow and follow the engine's programming model." },
  { name: "Sinuelo", us: true, pick: "The agent is the long-running thing, it changes real systems, and people must approve or resolve some of its actions.", cost: "It is pre-1.0. You use its agent loop, not your own." },
];

export default function Compare() {
  return (
    <>
      <PageHead title={<>When to use it, <em>and when not to</em></>}>
        Most agents do not need a durable runtime on day one. Here is how we would choose.
      </PageHead>
      <section className="wrap options">
        {options.map((o) => (
          <article key={o.name} className={o.us ? "us" : undefined}>
            <h2>{o.name}</h2>
            <div><h3>Pick it when</h3><p>{o.pick}</p></div>
            <div><h3>What to expect</h3><p>{o.cost}</p></div>
          </article>
        ))}
      </section>
      <section className="wrap band split top-aligned">
        <div>
          <h2>Not yet <em>in Sinuelo</em></h2>
          <p>If you need one of these today, choose something else or wait. They are on the <A to="/roadmap/">roadmap</A>, except the last two.</p>
        </div>
        <ul className="ticks">
          <li>Token streaming</li>
          <li>Tool calls that run in parallel</li>
          <li>Schedules and agents that start other agents</li>
          <li>Automatic deletion of old runs</li>
          <li>API keys with limited permissions</li>
          <li>A hosted version: you run it yourself</li>
        </ul>
      </section>
    </>
  );
}
