// The rows of docs/benchmark.json the site shows, so the page cannot drift
// from the published numbers.
import data from "../../../docs/benchmark.json";

export const environment = data.environment;

const scenarios = [
  { id: "steps", name: "Steps", about: "5 model steps, no tools" },
  { id: "tools", name: "Tools", about: "model → tool, twice, through a tool worker" },
  { id: "approval", name: "Approval", about: "a tool call that waits for a decision" },
];

const row = (scenario: string, workers: number, runs: number) => {
  const r = data.results.find((r) => r.scenario === scenario && r.workers === workers && r.runs === runs);
  if (!r) throw new Error(`docs/benchmark.json: no ${scenario}/${workers}/${runs}`);
  return r;
};

export const throughput = scenarios.map((s) => ({
  ...s,
  bars: [1, 4, 16].map((workers) => ({
    workers,
    small: Math.round(row(s.id, workers, 200).steps_per_sec),
    large: Math.round(row(s.id, workers, 1000).steps_per_sec),
  })),
}));

export const peak = Math.max(...throughput.flatMap((s) => s.bars.map((b) => b.large)));
export const idlePickup = Math.round(row("idle", 1, 20).queue.p50_ms * 10) / 10;

import benchmark from "../../../docs/benchmark.md?raw";

/** The "Long runs" table of docs/benchmark.md. */
export const longRuns = [
  { id: "tiny", name: "Tiny outputs" },
  { id: "4kb", name: "4 KB outputs" },
  { id: "agent", name: "HTTP tool returning 4 KB" },
].map((v) => {
  const n = "([\\d.]+)";
  const m = new RegExp(`^\\| ${v.id} \\| ${n} → ${n} \\| ×${n} \\| ${n} → ${n} \\| ×${n} \\(([^)]+)\\)`, "m").exec(benchmark);
  if (!m) throw new Error(`docs/benchmark.md: no "Long runs" row for ${v.id}`);
  const [, b0, b1, bx, a0, a1, ax, range] = m;
  return { ...v, before: { early: +b0!, late: +b1!, ratio: +bx! }, after: { early: +a0!, late: +a1!, ratio: +ax!, range: range! } };
});

import comparison from "../../../docs/comparison.md?raw";

const setups = ["plain", "langgraph-async", "langgraph-sync", "sinuelo-sdk", "sinuelo-http", "sinuelo-ts"];

/** The medians of one row of docs/comparison.md: plain loop, LangGraph (its default), Python tool worker, HTTP tools, TypeScript tool worker. */
export function compared(section: string, scenario: string, label: string) {
  const at = comparison.indexOf(`\n### ${section}`);
  const part = comparison.slice(at + 1).split(/\n###? /)[0]!;
  const table = part.split(`\n#### ${scenario}\n`)[1]?.split("\n#### ")[0];
  const cells = (l?: string) => l?.split("|").slice(2, -1).map((c) => c.trim());
  const head = cells(table?.split("\n").find((l) => l.startsWith("| |")));
  const row = cells(table?.split("\n").find((l) => l.startsWith(`| ${label} |`)));
  if (at < 0 || !head || !row) throw new Error(`docs/comparison.md: no "${label}" in ${section} / ${scenario}`);
  const value = (setup: string) => {
    const v = row[head.indexOf(setup)]?.split(" ")[0]?.replace(/,/g, "");
    if (v !== undefined && !/^[\d.]+$/.test(v)) throw new Error(`docs/comparison.md: ${label} of ${setup} is "${v}"`);
    return v === undefined ? undefined : +v;
  };
  const [plain, langgraph, , worker, http, ts] = setups.map(value);
  return { plain, langgraph, worker, http, ts };
}

import chaosReport from "../../../docs/chaos-report.md?raw";

const num = (re: RegExp) => {
  const m = re.exec(chaosReport);
  if (!m) throw new Error(`docs/chaos-report.md: no match for ${re}`);
  return +m[1]!;
};
export const chaos = {
  runs: num(/^runs:\s+(\d+)/m),
  kills: num(/server:(\d+)/) + num(/toolworker:(\d+)/) + num(/ worker:(\d+)/),
  restarts: num(/postgres restarts: (\d+)/),
  recoveries: num(/^recoveries:\s+(\d+)/m),
  unknown: num(/^unknown steps:\s+(\d+)/m),
  effects: num(/^effects:\s+(\d+)/m),
  violations: num(/^violations:\s+(\d+)/m),
};
