import changelog from "../../../CHANGELOG.md?raw";
import { slug } from "./markdown";

export type Release = {
  id: string;
  /** "Unreleased", "Runtime 0.2.0", "TypeScript SDK 0.1.0" */
  name: string;
  date?: string;
  body: string;
  breaking: number;
};

/** Every `## ` section of CHANGELOG.md, newest first, as written there. */
export const releases: Release[] = changelog
  .replace(/^\[[^\]]+\]: .*$/gm, "")
  .split(/^## /m)
  .slice(1)
  .map((section) => {
    const [title = "", ...rest] = section.split("\n");
    const m = /^\[?([^\]]+?)\]?(?:\s+-\s+(\d{4}-\d\d-\d\d))?$/.exec(title.trim());
    if (!m) throw new Error(`CHANGELOG.md: cannot read the heading "${title}"`);
    const name = /^\d/.test(m[1]!) ? `Runtime ${m[1]}` : m[1]!;
    const body = rest.join("\n").trim();
    return { id: slug(name.replace(/\./g, "-")), name, date: m[2], body, breaking: body.split("**Breaking:**").length - 1 };
  });
if (!releases.length) throw new Error("CHANGELOG.md has no releases");

/** Latest dated release of a component, by the name its headings start with. */
export const latest = (component: string) => {
  const r = releases.find((r) => r.date && r.name.startsWith(component));
  return r && { version: r.name.slice(component.length + 1), date: r.date! };
};

export const formatDate = (iso: string) =>
  new Date(`${iso}T00:00:00Z`).toLocaleDateString("en-US", { dateStyle: "medium", timeZone: "UTC" });
