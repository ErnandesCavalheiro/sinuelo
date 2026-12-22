import roadmap from "../../../docs/roadmap.md?raw";

export type Item = { name: string; status: "Done" | "Partly done" | "In progress" | "Planned"; note?: string; body: string; doneWhen?: string };
export type Phase = { name: string; items: Item[] };

/** docs/roadmap.md: `## Phase N — Name`, `### Item`, and an optional **Status…** line. */
export const phases: Phase[] = roadmap
  .split(/^## /m)
  .filter((s) => s.startsWith("Phase "))
  .map((s) => {
    const [title = "", ...items] = s.replace(/^---\s*$/gm, "").split(/^### /m);
    return { name: title.split("\n")[0]!.replace(/^Phase \d+ — /, ""), items: items.map(item) };
  });
if (phases.length < 3) throw new Error("docs/roadmap.md: phases not found");

function item(src: string): Item {
  const [name = "", ...rest] = src.split("\n");
  const paragraphs = rest.join("\n").trim().split(/\n\n+/);
  const take = (start: string) => {
    const i = paragraphs.findIndex((p) => p.startsWith(start));
    return i < 0 ? undefined : paragraphs.splice(i, 1)[0];
  };
  const note = take("**Status");
  const doneWhen = take("**Done when:**")?.replace("**Done when:** ", "");
  const status = !note ? "Planned" : /^\*\*Status[^:]*: done/.test(note) ? "Done" : /^\*\*Status[^:]*: in progress/.test(note) ? "In progress" : "Partly done";
  return { name: name.trim().replaceAll("`", ""), status, note, body: paragraphs.join("\n\n"), doneWhen };
}

/** The table of "Closing the gaps the comparison found", also shown on the benchmarks page. */
const table = roadmap.split("\n### Closing the gaps the comparison found\n")[1]?.split("\n### ")[0]
  ?.split("\n").filter((l) => l.startsWith("|")).map((l) => l.split("|").slice(1, -1).map((c) => c.trim()));
if (!table || table.length < 3) throw new Error("docs/roadmap.md: no table of gaps");
export const gaps = { head: table[0]!, rows: table.slice(2) };
