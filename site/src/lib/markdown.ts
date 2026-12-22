import { Marked, type Tokens } from "marked";
import { highlight, type Lang } from "./highlight";
import { blob, REPO, url } from "./site";

export type Heading = { depth: number; text: string; id: string };

export const slug = (s: string) =>
  s.toLowerCase().replace(/<[^>]+>|&\w+;/g, "").replace(/[^\p{L}\p{N}\s-]/gu, "").trim().replace(/\s+/g, "-");

const langs: Record<string, Lang> = { python: "python", ts: "ts", sh: "sh", json: "json" };

export const codeBlock = (code: string, lang: Lang) =>
  `<div class="code"><button class="copy" type="button" data-copy>Copy</button><pre tabindex="0"><code>${highlight(code, lang)}</code></pre></div>`;

/**
 * Renders Markdown from this repository. Relative links are resolved from
 * `from`, the source file's directory, and point at GitHub; links that start
 * with "/" are pages of this site.
 */
export function markdown(src: string, from = ""): { html: string; headings: Heading[] } {
  const headings: Heading[] = [];
  const marked = new Marked({
    renderer: {
      heading({ tokens, depth }: Tokens.Heading) {
        const text = this.parser.parseInline(tokens);
        let id = slug(text);
        while (headings.some((h) => h.id === id)) id += "-2";
        headings.push({ depth, text: text.replace(/<[^>]+>/g, ""), id });
        return `<h${depth} id="${id}">${text}</h${depth}>`;
      },
      code({ text, lang }: Tokens.Code) {
        return codeBlock(text, langs[lang ?? ""] ?? "text");
      },
      table(token: Tokens.Table) {
        const cell = (c: Tokens.TableCell) => this.parser.parseInline(c.tokens);
        const head = token.header.map((c) => `<th scope="col">${cell(c)}</th>`).join("");
        const rows = token.rows.map((r) => `<tr>${r.map((c) => `<td>${cell(c)}</td>`).join("")}</tr>`).join("");
        return `<div class="table" tabindex="0"><table><thead><tr>${head}</tr></thead><tbody>${rows}</tbody></table></div>`;
      },
      link({ href, tokens }: Tokens.Link) {
        return `<a href="${resolve(href, from)}">${this.parser.parseInline(tokens)}</a>`;
      },
    },
  });
  return { html: marked.parse(src, { async: false }), headings };
}

export const inline = (src: string, from = "") => {
  const { html } = markdown(src, from);
  return html.replace(/^<p>|<\/p>\s*$/g, "");
};

function resolve(href: string, from: string): string {
  if (/^(https?:|mailto:|#)/.test(href)) return href;
  if (href.startsWith("/")) return url(href);
  const path = new URL(href, `https://x/${from}`);
  const file = decodeURI(path.pathname.slice(1)) + path.hash;
  return file ? blob(file) : REPO;
}
