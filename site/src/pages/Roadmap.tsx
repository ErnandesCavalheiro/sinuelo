import { Html, PageHead } from "../components";
import { inline, markdown } from "../lib/markdown";
import { phases } from "../lib/roadmap";
import { blob, REPO } from "../lib/site";

const strip = (html: string) => html.replace(/(<h\d) id="[^"]*"/g, "$1");

export default function Roadmap() {
  return (
    <>
      <PageHead title={<>In order, <em>with an end</em></>}>
        Each phase uses what the previous one delivered, and each item says what has to be true before we call it done. There are no dates.
      </PageHead>
      {phases.map((p) => (
        <section className="wrap phase" key={p.name}>
          <h2>{p.name}</h2>
          <div>
            {p.items.map((i) => (
              <details key={i.name}>
                <summary><h3>{i.name}</h3><span className={`tag ${i.status === "Planned" ? "" : i.status === "Done" ? "done" : "part"}`}>{i.status}</span></summary>
                <div className="prose">
                  {i.note && <Html className="note" html={inline(i.note, "docs/")} />}
                  <Html html={strip(markdown(i.body, "docs/").html)} />
                  {i.doneWhen && <Html className="note" html={`<strong>Done when:</strong> ${inline(i.doneWhen, "docs/")}`} />}
                </div>
              </details>
            ))}
          </div>
        </section>
      ))}
      <section className="wrap band">
        <p className="lead">Missing something? <a href={`${REPO}/issues`}>Open an issue</a> and say what you are building. The source of this page is <a href={blob("docs/roadmap.md")}>docs/roadmap.md</a>.</p>
      </section>
    </>
  );
}
