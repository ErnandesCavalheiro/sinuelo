import type { ComponentProps, ReactNode } from "react";
import { renderToString } from "react-dom/server";
import { component, islands, type IslandName } from "./islands";
import type { Heading } from "./lib/markdown";
import { url } from "./lib/site";

let count = 0;

/** Static HTML now, hydrated by client.tsx. Props must be plain JSON. */
export function Island<N extends IslandName>({ name, ...props }: { name: N } & ComponentProps<(typeof islands)[N]>) {
  const prefix = `i${count++}`;
  const C = component(name);
  return (
    <div data-island={name} data-prefix={prefix} data-props={JSON.stringify(props)}
      dangerouslySetInnerHTML={{ __html: renderToString(<C {...props} />, { identifierPrefix: prefix }) }} />
  );
}

export const Html = ({ html, className }: { html: string; className?: string }) => (
  <div className={className} dangerouslySetInnerHTML={{ __html: html }} />
);

export const A = ({ to, ...rest }: { to: string } & ComponentProps<"a">) => (
  <a href={to.startsWith("/") ? url(to) : to} {...rest} />
);

export const PageHead = ({ title, children }: { title: ReactNode; children: ReactNode }) => (
  <header className="page-head wrap"><h1>{title}</h1><p className="lead">{children}</p></header>
);

export const Toc = ({ items }: { items: Pick<Heading, "id" | "text">[] }) => (
  <nav className="toc" aria-label="On this page">
    {/* The text is already-escaped HTML from the Markdown renderer. */}
    {items.map((h) => <a key={h.id} href={`#${h.id}`} dangerouslySetInnerHTML={{ __html: h.text }} />)}
  </nav>
);

export const Table = ({ head, rows }: { head: string[]; rows: ReactNode[][] }) => (
  <div className="table" tabIndex={0}>
    <table>
      <thead><tr>{head.map((h) => <th key={h} scope="col">{h}</th>)}</tr></thead>
      <tbody>{rows.map((r, i) => <tr key={i}>{r.map((c, j) => <td key={j}>{c}</td>)}</tr>)}</tbody>
    </table>
  </div>
);
