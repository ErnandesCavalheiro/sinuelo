import readme from "../../../examples/README.md?raw";
import { Html, PageHead } from "../components";
import { codeBlock, inline } from "../lib/markdown";
import { blob } from "../lib/site";

const examples = [...readme.matchAll(/^\| \[([^\]]+)\]\(([^)]+)\) \| (.+?) \| (.+?) \|$/gm)].map(([, name, file, needs, shows]) => ({ name: name!, file: file!, needs: needs!, shows: shows! }));
if (examples.length < 5) throw new Error("examples/README.md: table not found");

const cap = (s: string) => s[0]!.toUpperCase() + s.slice(1);

export default function Examples() {
  return (
    <>
      <PageHead title={<>One program, <em>one promise</em></>}>
        Each example is short and shows one thing. Most use a scripted model, so they cost nothing; the journal, the workers, the tools and the crashes are real.
      </PageHead>
      <section className="wrap examples">
        {examples.map((e) => (
          <a key={e.name} href={blob(`examples/${e.file}`)}>
            <h2>{e.name}</h2>
            <Html html={inline(cap(e.shows))} />
            <Html className="needs" html={e.needs === "nothing" ? "No model key" : `Needs ${inline(e.needs)}`} />
          </a>
        ))}
      </section>
      <section className="wrap band">
        <h2>Start with <em>the payment</em></h2>
        <p className="lead">With <code>sinuelo dev</code> running, this is the run shown on the home page. Run it three times; it dies in the first two.</p>
        <Html html={codeBlock(".venv/bin/python examples/payments/payments.py --crash   # dies after charging the card\n.venv/bin/python examples/payments/payments.py --crash   # no second charge; dies after the wire\n.venv/bin/python examples/payments/payments.py           # the run asks you what happened", "sh")} />
      </section>
    </>
  );
}
