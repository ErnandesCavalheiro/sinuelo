import logo from "../../docs/brand/logo-light.svg?raw";
import { renderToStaticMarkup } from "react-dom/server";
import { A } from "./components";
import { escape } from "./lib/highlight";
import { markdown } from "./lib/markdown";
import { releases } from "./lib/releases";
import { absolute, REPO, url } from "./lib/site";
import Benchmarks from "./pages/Benchmarks";
import Compare from "./pages/Compare";
import Contribute from "./pages/Contribute";
import { Docs, HowItWorks } from "./pages/Docs";
import Examples from "./pages/Examples";
import Guarantees from "./pages/Guarantees";
import Home from "./pages/Home";
import NotFound from "./pages/NotFound";
import Releases from "./pages/Releases";
import Roadmap from "./pages/Roadmap";

type Page = { title: string; description: string; Body: () => React.JSX.Element };

const pages: Record<string, Page> = {
  "/": { title: "Sinuelo: durable execution for AI agents", description: "Open-source runtime for long-running AI agents. Every step is saved in Postgres, so a run continues after a crash or a deploy without repeating finished work.", Body: Home },
  "/how-it-works/": { title: "How it works", description: "The event journal, leases, recovery and unknown outcomes: how Sinuelo resumes an agent run after a crash.", Body: HowItWorks },
  "/guarantees/": { title: "Guarantees", description: "What Sinuelo guarantees, what it does not, and the chaos test that kills real processes to check it.", Body: Guarantees },
  "/benchmarks/": { title: "Benchmarks", description: "Sinuelo next to a plain loop and LangGraph, its throughput and the cost of a step in a 1000-step run, with the machine, the commands and the cases Sinuelo is slow at.", Body: Benchmarks },
  "/compare/": { title: "When to use it", description: "Sinuelo next to a plain loop, a framework's checkpoints and a general workflow engine, and when each is the better choice.", Body: Compare },
  "/docs/": { title: "Docs", description: "Install Sinuelo from source, define an agent in Python or TypeScript, and run it in production.", Body: Docs },
  "/examples/": { title: "Examples", description: "Short programs that each show one guarantee, most of them without a model key.", Body: Examples },
  "/releases/": { title: "Releases", description: "What changed in each version of the Sinuelo runtime and SDKs, with breaking changes marked.", Body: Releases },
  "/roadmap/": { title: "Roadmap", description: "What is done, what comes next, and the check that closes each item.", Body: Roadmap },
  "/contribute/": { title: "Contribute", description: "Set up the project, run the tests and send a pull request to Sinuelo.", Body: Contribute },
};
const notFound: Page = { title: "Page not found", description: "This page does not exist.", Body: NotFound };

export const paths = Object.keys(pages);
export const base = url("/");

const nav = [["/how-it-works/", "How it works"], ["/guarantees/", "Guarantees"], ["/benchmarks/", "Benchmarks"], ["/docs/", "Docs"], ["/releases/", "Releases"]] as const;

export function render(path: string, { head }: { head: string }): { html: string; status: number } {
  const page = pages[path] ?? notFound;
  const { Body } = page;
  const title = path === "/" ? page.title : `${page.title} · Sinuelo`;
  const links = nav.map(([to, name]) => <A key={to} to={to} aria-current={to === path ? "page" : undefined}>{name}</A>);

  const html = renderToStaticMarkup(
    <html lang="en">
      <head>
        <meta charSet="utf-8" />
        <meta name="viewport" content="width=device-width,initial-scale=1" />
        <title>{title}</title>
        <meta name="description" content={page.description} />
        <meta name="theme-color" content="#e9e8df" />
        {page === notFound ? <meta name="robots" content="noindex" /> : <link rel="canonical" href={absolute(path)} />}
        <meta property="og:type" content="website" />
        <meta property="og:title" content={title} />
        <meta property="og:description" content={page.description} />
        <meta property="og:url" content={absolute(path)} />
        <meta property="og:image" content={absolute("/og.png")} />
        <meta name="twitter:card" content="summary_large_image" />
        <link rel="icon" href={url("/favicon.svg")} type="image/svg+xml" />
        <link rel="alternate" type="application/rss+xml" title="Sinuelo releases" href={url("/releases/feed.xml")} />
        <template id="head" />
      </head>
      <body>
        <a className="skip" href="#main">Skip to content</a>
        <header className="top">
          <div className="wrap">
            <Logo />
            <nav className="links" aria-label="Main">{links}</nav>
            <a className="btn small" href={REPO}>GitHub</a>
            <details className="menu">
              <summary>Menu</summary>
              <nav aria-label="Main, small screens">{links}<A to="/examples/">Examples</A><A to="/roadmap/">Roadmap</A></nav>
            </details>
          </div>
        </header>
        <main id="main"><Body /></main>
        <footer className="foot">
          <div className="wrap">
            <div><Logo /><p>Durable execution for AI agents. Apache-2.0.</p><p>In southern Brazil, a <i>sinuelo</i> is the tame animal that guides the herd. The logo is the bell of a lead animal.</p></div>
            <nav aria-label="Product"><A to="/how-it-works/">How it works</A><A to="/guarantees/">Guarantees</A><A to="/benchmarks/">Benchmarks</A><A to="/compare/">When to use it</A></nav>
            <nav aria-label="Build"><A to="/docs/">Docs</A><A to="/examples/">Examples</A><A to="/releases/">Releases</A><A to="/roadmap/">Roadmap</A></nav>
            <nav aria-label="Project"><a href={REPO}>GitHub</a><A to="/contribute/">Contribute</A><a href={`${REPO}/issues`}>Issues</a><a href={`${REPO}/blob/main/SECURITY.md`}>Report a vulnerability</a></nav>
          </div>
        </footer>
      </body>
    </html>,
  );
  return { html: `<!doctype html>${html.replace(/<template id="head"><\/template>/, () => head)}`, status: page === notFound ? 404 : 200 };
}

const Logo = () => <A to="/" className="logo" aria-label="Sinuelo, home"><span aria-hidden="true" dangerouslySetInnerHTML={{ __html: logo }} /></A>;

export const sitemap = () =>
  `<?xml version="1.0" encoding="UTF-8"?>\n<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">\n${paths.map((p) => `<url><loc>${absolute(p)}</loc></url>`).join("\n")}\n</urlset>\n`;

export const feed = () => {
  const items = releases.filter((r) => r.date).map((r) => {
    const link = absolute(`/releases/#${r.id}`);
    return `<item><title>${escape(r.name)}</title><link>${link}</link><guid>${link}</guid><pubDate>${new Date(`${r.date}T00:00:00Z`).toUTCString()}</pubDate><description>${escape(markdown(r.body).html)}</description></item>`;
  });
  return `<?xml version="1.0" encoding="UTF-8"?>\n<rss version="2.0"><channel><title>Sinuelo releases</title><link>${absolute("/releases/")}</link><description>New versions of the Sinuelo runtime and SDKs</description>\n${items.join("\n")}\n</channel></rss>\n`;
};
