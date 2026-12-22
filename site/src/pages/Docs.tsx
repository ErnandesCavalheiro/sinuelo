import { Fragment } from "react";
import docs from "../../content/docs.md?raw";
import how from "../../content/how-it-works.md?raw";
import { Html, Island, PageHead, Toc } from "../components";
import { Layers } from "../figures";
import { markdown } from "../lib/markdown";
import { agentTabs } from "../lib/snippets";

const figures: Record<string, () => React.JSX.Element> = {
  layers: Layers,
  agent: () => <Island name="Tabs" label="Language" tabs={agentTabs} />,
};

/** A Markdown page; `<!-- name -->` on its own line places a figure. */
function Article({ src }: { src: string }) {
  const { html, headings } = markdown(src, "site/");
  return (
    <div className="wrap doc">
      <Toc items={headings.filter((h) => h.depth === 2)} />
      <article className="prose">
        {html.split(/<!-- (\w+) -->/).map((part, i) => {
          if (i % 2 === 0) return <Html key={i} html={part} />;
          const Figure = figures[part];
          if (!Figure) throw new Error(`no figure called ${part}`);
          return <Fragment key={i}><Figure /></Fragment>;
        })}
      </article>
    </div>
  );
}

export const HowItWorks = () => (
  <>
    <PageHead title={<>Write it down first, <em>then act.</em></>}>
      Sinuelo records what a run is about to do before it does it. When a process dies, the next one reads the record and knows what is safe to repeat.
    </PageHead>
    <Article src={how} />
  </>
);

export const Docs = () => (
  <>
    <PageHead title={<>From clone to <em>first run.</em></>}>
      Start locally without a model key, then define your own agent and take it to production.
    </PageHead>
    <Article src={docs} />
  </>
);
