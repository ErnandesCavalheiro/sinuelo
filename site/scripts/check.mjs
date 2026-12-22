// Checks the built site: every internal link and asset exists, every #anchor
// has its target, and every page has one h1, a title and a description.
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const dist = join(dirname(fileURLToPath(import.meta.url)), "../dist");
const pages = readdirSync(dist, { recursive: true }).filter((f) => f.endsWith(".html"));
const html = Object.fromEntries(pages.map((f) => [f, readFileSync(join(dist, f), "utf8")]));
const base = /<link rel="canonical" href="https?:\/\/[^/]+([^"]*)"/.exec(html["index.html"])[1];
const ids = (page) => new Set([...html[page].matchAll(/ id="([^"]+)"/g)].map((m) => m[1]));
const problems = [];

for (const page of pages) {
  const text = html[page];
  if ((text.match(/<h1[\s>]/g) ?? []).length !== 1) problems.push(`${page}: needs exactly one h1`);
  for (const re of [/<title>[^<]+<\/title>/, /<meta name="description" content="[^"]+"/])
    if (!re.test(text)) problems.push(`${page}: missing ${re.source}`);
  for (const [, link] of text.matchAll(/ (?:href|src)="([^"]*)"/g)) {
    if (/^(https?:|mailto:|data:)/.test(link)) continue;
    const [path, hash] = link.split("#");
    if (path && !path.startsWith(base)) {
      problems.push(`${page}: ${link} is outside ${base}`);
      continue;
    }
    let file = path ? decodeURI(path.slice(base.length)) : page;
    if (path && (file === "" || file.endsWith("/"))) file += "index.html";
    if (!existsSync(join(dist, file)) || statSync(join(dist, file)).isDirectory()) problems.push(`${page}: ${link} does not exist`);
    else if (hash && html[file] && !ids(file).has(hash)) problems.push(`${page}: ${link} has no target`);
  }
}
if (pages.length < 5) problems.push(`only ${pages.length} pages were built`);
for (const p of new Set(problems)) console.error(p);
if (problems.length) process.exit(1);
console.log(`${pages.length} pages ok`);
