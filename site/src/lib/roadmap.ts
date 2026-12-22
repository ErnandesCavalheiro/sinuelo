import roadmap from "../../../docs/roadmap.md?raw";

export type Item = { name: string; status: "Done" | "Partly done" | "Planned"; note?: string; body: string; doneWhen?: string };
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
  const status = !note ? "Planned" : /^\*\*Status[^:]*: done/.test(note) ? "Done" : "Partly done";
  return { name: name.trim().replaceAll("`", ""), status, note, body: paragraphs.join("\n\n"), doneWhen };
}
