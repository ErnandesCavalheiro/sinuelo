import contributing from "../../../CONTRIBUTING.md?raw";
import { Html, PageHead, Toc } from "../components";
import { markdown } from "../lib/markdown";
import { REPO } from "../lib/site";

export default function Contribute() {
  const { html, headings } = markdown(contributing.replace(/^# .*\n/, ""));
  return (
    <>
      <PageHead title={<>Break it, <em>then tell us</em></>}>
        The most useful thing you can bring is a failure we did not think of. Bug reports, docs and code are welcome too.
      </PageHead>
      <section className="wrap three">
        <article><h3>Break the runtime</h3><p>Add a fault to the chaos test, or a check it is missing. A failing case is a contribution.</p></article>
        <article><h3>Run it on your machine</h3><p>Try the quickstart and the benchmark, and report what was confusing or slower than we say.</p></article>
        <article><h3>Challenge a decision</h3><p><a href={`${REPO}/issues`}>Open an issue</a> about the API, a guarantee or a trade-off, before writing the code.</p></article>
      </section>
      <div className="wrap doc"><Toc items={headings.filter((h) => h.depth === 2)} /><Html className="prose" html={html} /></div>
    </>
  );
}
