// Writes one HTML file per page into dist/, plus the sitemap and the feed.
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const dist = join(root, "dist");
const { render, paths, sitemap, feed, base } = await import(join(root, ".ssr/render.js"));

const entry = JSON.parse(readFileSync(join(dist, ".vite/manifest.json"), "utf8"))["src/client.tsx"];
const head = [
  ...(entry.css ?? []).map((f) => `<link rel="stylesheet" href="${base}${f}">`),
  `<script type="module" src="${base}${entry.file}"></script>`,
].join("\n");

const write = (file, text) => {
  mkdirSync(dirname(join(dist, file)), { recursive: true });
  writeFileSync(join(dist, file), text);
};
for (const path of paths) write(join(path, "index.html"), render(path, { head }).html);
write("404.html", render("/404", { head }).html);
write("sitemap.xml", sitemap());
write("releases/feed.xml", feed());
rmSync(join(dist, ".vite"), { recursive: true });
console.log(`prerendered ${paths.length} pages`);
