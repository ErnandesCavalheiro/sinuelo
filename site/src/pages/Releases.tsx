import { A, Html, PageHead, Table, Toc } from "../components";
import { markdown } from "../lib/markdown";
import { formatDate, latest, releases } from "../lib/releases";
import { REPO, url } from "../lib/site";

const mark = (html: string) => html.replace(/<strong>Breaking:<\/strong>/g, '<strong class="breaking">Breaking</strong>');

const component = (name: string, prefix: string, link: string, install: string) => {
  const v = latest(prefix);
  return [name, v ? <a href={link}>{v.version}</a> : "Not published yet", v ? formatDate(v.date) : "–", v ? <code>{install}</code> : <A to="/docs/#install">From source</A>];
};

export default function Releases() {
  return (
    <>
      <PageHead title={<>What changed, <em>and what it breaks</em></>}>
        The runtime and each SDK have their own version. Before 1.0, a minor version may break compatibility; those changes are marked.
      </PageHead>
      <section className="wrap">
        <Table head={["Component", "Latest", "Released", "Install"]} rows={[
          component("Runtime", "Runtime", `${REPO}/releases`, "go install github.com/ErnandesCavalheiro/sinuelo/cmd/sinuelo@latest"),
          component("TypeScript SDK", "TypeScript SDK", "https://www.npmjs.com/package/sinuelo", "npm install sinuelo zod"),
          component("Python SDK", "Python SDK", "https://pypi.org/project/sinuelo/", "pip install sinuelo"),
        ]} />
        <p className="fine">Follow new versions with the <a href={url("/releases/feed.xml")}>RSS feed</a>, or choose Watch → Custom → Releases on <a href={REPO}>GitHub</a>.</p>
      </section>
      <div className="wrap doc">
        <Toc items={releases.map((r) => ({ id: r.id, text: r.name }))} />
        <div>
          {releases.map((r) => (
            <article className="release prose" key={r.id} id={r.id}>
              <header>
                <h2>{r.name}</h2>
                <p>{r.date ? <time dateTime={r.date}>{formatDate(r.date)}</time> : "On the main branch, in no version yet"}{r.breaking > 0 && <span className="breaking">{r.breaking} breaking {r.breaking === 1 ? "change" : "changes"}</span>}</p>
              </header>
              {/* Ids are dropped: "Added" repeats in every release. */}
              <Html html={mark(markdown(r.body).html.replace(/(<h\d) id="[^"]*"/g, "$1"))} />
            </article>
          ))}
        </div>
      </div>
    </>
  );
}
