export type Lang = "python" | "ts" | "sh" | "json" | "text";

const words = {
  python: "from|import|async|await|def|return|class|with|as|for|in|if|else|True|False|None|raise|print",
  ts: "import|from|const|let|await|async|new|return|for|of|if|else|true|false|export|function",
  sh: "",
  json: "true|false|null",
  text: "",
};
const comment = { python: "#[^\\n]*", ts: "//[^\\n]*", sh: "(?<=^|\\s)#[^\\n]*", json: "(?!)", text: "(?!)" };

export const escape = (s: string) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

/** Enough highlighting for short snippets: comments, strings, keywords, decorators. */
export function highlight(code: string, lang: Lang): string {
  if (lang === "text") return escape(code);
  const re = new RegExp(
    `(?<c>${comment[lang]})|(?<s>"""[\\s\\S]*?"""|"(?:[^"\\\\\\n]|\\\\.)*"|'(?:[^'\\\\\\n]|\\\\.)*')` +
      (words[lang] ? `|(?<k>\\b(?:${words[lang]})\\b|(?<=^|\\n)@\\w+)` : ""),
    "g",
  );
  let out = "";
  let last = 0;
  for (const m of code.matchAll(re)) {
    const kind = Object.entries(m.groups ?? {}).find(([, v]) => v !== undefined)?.[0];
    out += escape(code.slice(last, m.index)) + `<span class="t-${kind}">${escape(m[0])}</span>`;
    last = m.index + m[0].length;
  }
  return out + escape(code.slice(last));
}
