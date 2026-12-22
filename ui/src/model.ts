// Turns a run's journal into things a person can read: lanes and segments for
// the timeline, labels and one-line summaries for the event history.

import type { RunEvent, Step } from "./api";
import { duration, inputText, money, SUSPEND, tokens } from "./format";

const ms = (iso: string) => new Date(iso).getTime();

/* ------------------------------------------------------------------ */
/* Event vocabulary                                                     */
/* ------------------------------------------------------------------ */

export type Tone = "ok" | "bad" | "run" | "wait" | "you" | "muted";
export type IconName =
  | "plus" | "play" | "check" | "x" | "clock" | "pause" | "retry" | "question" | "hand" | "flag" | "stop" | "send" | "sliders" | "rescue";

export const EVENT: Record<string, { label: string; icon: IconName; tone: Tone }> = {
  RUN_CREATED: { label: "Run created", icon: "plus", tone: "muted" },
  RUN_STARTED: { label: "Picked up by a worker", icon: "play", tone: "run" },
  RUN_WAITING: { label: "Waiting", icon: "clock", tone: "wait" },
  RUN_SUSPENDED: { label: "Paused for a person", icon: "hand", tone: "you" },
  RUN_RESUMED: { label: "Resumed", icon: "play", tone: "run" },
  RUN_RECOVERED: { label: "Recovered after a worker was lost", icon: "rescue", tone: "wait" },
  RUN_COMPLETED: { label: "Run completed", icon: "flag", tone: "ok" },
  RUN_FAILED: { label: "Run failed", icon: "x", tone: "bad" },
  RUN_CANCEL_REQUESTED: { label: "Cancel requested", icon: "stop", tone: "muted" },
  RUN_CANCELLED: { label: "Run cancelled", icon: "stop", tone: "muted" },
  RUN_LIMITS_UPDATED: { label: "Limits changed", icon: "sliders", tone: "muted" },
  STEP_SCHEDULED: { label: "Step scheduled", icon: "plus", tone: "muted" },
  STEP_STARTED: { label: "Step started", icon: "play", tone: "run" },
  STEP_COMPLETED: { label: "Step completed", icon: "check", tone: "ok" },
  STEP_FAILED: { label: "Step failed", icon: "x", tone: "bad" },
  STEP_RETRY_SCHEDULED: { label: "Attempt failed, will retry", icon: "retry", tone: "wait" },
  STEP_UNKNOWN: { label: "Outcome unknown", icon: "question", tone: "you" },
  STEP_DISPATCHED: { label: "Handed over", icon: "send", tone: "wait" },
  STEP_REQUEUED: { label: "Step sent back to the queue", icon: "retry", tone: "wait" },
  APPROVAL_REQUESTED: { label: "Approval requested", icon: "hand", tone: "you" },
  APPROVAL_DECIDED: { label: "Approval decided", icon: "check", tone: "ok" },
  AGENT_REPLIED: { label: "Agent replied", icon: "send", tone: "ok" },
  MESSAGE_RECEIVED: { label: "Message received", icon: "send", tone: "run" },
  CONVERSATION_ENDED: { label: "Conversation ended", icon: "flag", tone: "muted" },
};

export const eventMeta = (type: string) => EVENT[type] ?? { label: type.toLowerCase().replace(/_/g, " "), icon: "plus" as IconName, tone: "muted" as Tone };

/** The tool arguments without the runtime's envelope. */
export function toolArgs(input: unknown): unknown {
  const o = input as any;
  return o && typeof o === "object" && "tool" in o && "input" in o ? o.input : input;
}

/** Text blocks of a model reply, in any of the shapes the runtime stores. */
export function modelText(output: unknown): string | undefined {
  const o = output as any;
  if (!o) return undefined;
  if (typeof o === "string") return o;
  if (typeof o.text === "string") return o.text;
  const content = o.content ?? o.native?.content ?? o.message?.content ?? o.choices?.[0]?.message?.content;
  if (typeof content === "string") return content;
  if (Array.isArray(content)) return content.filter((b: any) => b.type === "text").map((b: any) => b.text).join("\n\n");
  if (typeof o.echo === "string") return o.echo;
  return undefined;
}

/** Tool calls a model asked for, by name. */
export function modelToolCalls(output: unknown): string[] {
  const o = output as any;
  const calls = o?.tool_calls ?? o?.native?.tool_calls;
  if (Array.isArray(calls)) return calls.map((c: any) => c.name ?? c.function?.name ?? "tool").filter(Boolean);
  const content = o?.native?.content ?? o?.content;
  if (Array.isArray(content)) return content.filter((b: any) => b.type === "tool_use").map((b: any) => b.name);
  return [];
}

/** A short, single-line rendering of any value. */
export function brief(v: unknown, max = 140): string {
  if (v === undefined || v === null) return "";
  let s: string;
  if (typeof v === "string") s = v;
  else if (typeof v === "object" && !Array.isArray(v)) {
    s = Object.entries(v as Record<string, unknown>)
      .map(([k, x]) => `${k}: ${typeof x === "object" && x !== null ? JSON.stringify(x) : String(x)}`)
      .join(", ");
  } else s = JSON.stringify(v);
  s = s.replace(/\s+/g, " ").trim();
  return s.length > max ? s.slice(0, max - 1) + "…" : s;
}

export interface StepRef { key: string; name: string; type: string }

export function stepIndex(events: RunEvent[], steps: Step[]): Map<string, StepRef> {
  const m = new Map<string, StepRef>();
  for (const s of steps) m.set(s.step_key, { key: s.step_key, name: s.type === "LLM_CALL" ? `Model (${s.name})` : s.name, type: s.type });
  for (const e of events)
    if (e.type === "STEP_SCHEDULED" && !m.has(e.payload.step_key))
      m.set(e.payload.step_key, { key: e.payload.step_key, name: e.payload.step_type === "LLM_CALL" ? `Model (${e.payload.name})` : e.payload.name, type: e.payload.step_type });
  return m;
}

const waitReason = (reason: string, until?: string, names?: Map<string, StepRef>) => {
  if (reason === "tools") return "for tool workers to finish the calls";
  if (reason.startsWith("tool:")) return `for a tool worker to run ${names?.get(reason.slice(5))?.name ?? "a tool"}`;
  if (reason.startsWith("retry:")) return `to retry ${names?.get(reason.slice(6))?.name ?? "a step"}` + (until ? ` at ${timeOf(ms(until))}` : "");
  if (reason === "worker_error" || reason === "database_unavailable")
    return `to try again${until ? ` at ${timeOf(ms(until))}` : ""}: ${reason === "worker_error" ? "the worker hit an error" : "the worker lost the database"}`;
  if (reason.startsWith("sleep")) return "sleeping" + (until ? ` until ${timeOf(ms(until))}` : "");
  return (reason || "") + (until ? ` until ${timeOf(ms(until))}` : "");
};

/** One plain sentence about an event. */
export function summarize(e: RunEvent, names: Map<string, StepRef>, startAttempt?: number): string {
  const p = e.payload ?? {};
  switch (e.type) {
    case "RUN_CREATED":
      return `Task: ${brief(inputText(p.input), 160)}`;
    case "RUN_STARTED":
      return `Worker ${p.worker_id ?? "?"}`;
    case "AGENT_REPLIED":
      return `“${brief(p.text, 180)}”`;
    case "MESSAGE_RECEIVED":
      return `${p.from ? p.from + ": " : ""}“${brief(p.text, 180)}”`;
    case "CONVERSATION_ENDED":
      return "Completes after the current reply";
    case "RUN_WAITING":
      if (p.reason === "message") return "Waiting for the next message";
      return "Waiting " + waitReason(p.reason ?? "", p.until, names) + (p.error ? ` (${brief(p.error.message, 160)})` : "");
    case "RUN_SUSPENDED":
      return (SUSPEND[p.reason] ? capital(SUSPEND[p.reason]!) : p.reason ?? "") + (p.error ? `: ${brief(p.error.message, 160)}` : "");
    case "RUN_RESUMED":
      return ({ tool_completed: "A tool finished", timer_due: "Timer fired", message: "A message arrived", conversation_ended: "Conversation ended", approval_decided: "Approval decided", reconciled: "Someone reconciled a step", limits_raised: "Limits raised" } as Record<string, string>)[p.reason] ?? p.reason ?? "";
    case "RUN_RECOVERED":
      return `Previous worker ${p.previous_worker ?? "?"} stopped responding${p.reason ? ` (${p.reason})` : ""}; another took over`;
    case "RUN_COMPLETED":
      return brief(modelText(p.output) ?? p.output, 180) || "Finished";
    case "RUN_FAILED":
    case "STEP_FAILED":
      return `${p.error?.code ?? "error"}: ${p.error?.message ?? ""}`;
    case "RUN_CANCEL_REQUESTED":
      return p.reason ? `Reason: ${p.reason}` : "No reason given";
    case "RUN_CANCELLED":
      return p.reason ?? "";
    case "RUN_LIMITS_UPDATED":
      return brief(p.limits);
    case "STEP_SCHEDULED":
      return p.step_type === "LLM_CALL" ? `Ask the model (${p.name})` : `${p.name}(${brief(toolArgs(p.input), 120)})`;
    case "STEP_STARTED":
      return startAttempt && startAttempt > 1 ? `Attempt ${startAttempt}` : "Attempt 1";
    case "STEP_COMPLETED": {
      const u = p.usage;
      const isModel = names.get(p.step_key)?.type === "LLM_CALL";
      let out = isModel ? modelText(p.output) : undefined;
      const calls = isModel ? modelToolCalls(p.output) : [];
      let s = out !== undefined ? `“${brief(out, 110)}”` : brief(p.output, 130);
      if (calls.length) s += (s ? " · " : "") + `asks for ${calls.join(", ")}`;
      if (u) s += ` · ${tokens(u.input_tokens ?? 0)} in / ${tokens(u.output_tokens ?? 0)} out${u.cost_usd ? " · " + money(u.cost_usd) : ""}`;
      return s;
    }
    case "STEP_RETRY_SCHEDULED":
      return `${p.error?.code ?? "error"}: ${brief(p.error?.message, 100)} · retry at ${timeOf(ms(p.retry_at))}`;
    case "STEP_DISPATCHED":
      return p.until ? `Sleeping until ${timeOf(ms(p.until))}` : "Sent to tool workers";
    case "STEP_UNKNOWN":
      return `Interrupted mid-call: ${brief(p.reason, 120)}`;
    case "STEP_REQUEUED":
      return ({ retry: "Worker lost the step; it will run again", retry_due: "Retry is due", reconciled_retry: "Someone said: run it again" } as Record<string, string>)[p.reason] ?? p.reason ?? "";
    case "APPROVAL_REQUESTED":
      return `${p.tool}(${brief(toolArgs(p.input), 120)}) needs a person's OK`;
    case "APPROVAL_DECIDED":
      return `${p.decision === "APPROVED" ? "Approved" : p.decision === "REJECTED" ? "Rejected" : p.decision}${p.decided_by ? ` by ${p.decided_by}` : ""}${p.comment ? `: “${p.comment}”` : ""}`;
  }
  return brief(p);
}

const capital = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

export const timeOf = (t: number) => {
  const d = new Date(t);
  return d.toLocaleTimeString(undefined, { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" }) + "." + String(d.getMilliseconds()).padStart(3, "0");
};

export const rel = (t: number, start: number) => {
  const d = t - start;
  return (d < 0 ? "-" : "+") + duration(Math.abs(d));
};

/* ------------------------------------------------------------------ */
/* Timeline                                                             */
/* ------------------------------------------------------------------ */

export type SegKind =
  | "running" | "ok" | "fail" | "retry" | "unknown" | "queue" | "backoff" | "approval" | "reconcile" | "sleep" | "waiting" | "suspended";

export interface Seg {
  kind: SegKind;
  from: number;
  to: number;
  open: boolean; // still going
  label: string;
  detail?: string;
  attempt?: number;
}

export interface Lane {
  key: string; // "run" or step key
  name: string;
  type: "RUN" | "LLM_CALL" | "TOOL_CALL";
  segs: Seg[];
  attempts: number;
  first: number;
  last: number;
}

export const SEG_LEGEND: { kind: SegKind; label: string }[] = [
  { kind: "ok", label: "Attempt succeeded" },
  { kind: "running", label: "In progress" },
  { kind: "retry", label: "Attempt failed, retried" },
  { kind: "fail", label: "Failed" },
  { kind: "unknown", label: "Interrupted" },
  { kind: "queue", label: "Queued" },
  { kind: "backoff", label: "Waiting / backoff / sleep" },
  { kind: "approval", label: "Waiting for a person" },
];

export function buildLanes(events: RunEvent[], names: Map<string, StepRef>, end: number, live: boolean): Lane[] {
  const lanes = new Map<string, Lane>();
  const open = new Map<string, Seg>(); // lane key -> open segment
  const run: Lane = { key: "run", name: "Run", type: "RUN", segs: [], attempts: 0, first: Infinity, last: 0 };

  const close = (lane: Lane, t: number, patch?: Partial<Seg>) => {
    const s = open.get(lane.key);
    if (!s) return undefined;
    s.to = Math.max(t, s.from);
    s.open = false;
    Object.assign(s, patch);
    open.delete(lane.key);
    lane.last = Math.max(lane.last, s.to);
    return s;
  };
  const start = (lane: Lane, seg: Omit<Seg, "to" | "open">) => {
    const s: Seg = { ...seg, to: seg.from, open: true };
    lane.segs.push(s);
    open.set(lane.key, s);
    lane.first = Math.min(lane.first, s.from);
  };
  const laneFor = (key: string) => {
    let l = lanes.get(key);
    if (!l) {
      const ref = names.get(key);
      l = { key, name: ref?.name ?? key, type: (ref?.type as Lane["type"]) ?? "TOOL_CALL", segs: [], attempts: 0, first: Infinity, last: 0 };
      lanes.set(key, l);
    }
    return l;
  };

  for (const e of events) {
    const t = ms(e.created_at);
    const p = e.payload ?? {};
    switch (e.type) {
      case "RUN_CREATED":
        start(run, { kind: "queue", from: t, label: "Queued for a worker" });
        break;
      case "RUN_STARTED":
        close(run, t);
        start(run, { kind: "running", from: t, label: "Running", detail: `Worker ${p.worker_id}` });
        break;
      case "RUN_RESUMED":
      case "RUN_RECOVERED":
        close(run, t);
        start(run, { kind: "queue", from: t, label: e.type === "RUN_RECOVERED" ? "Recovered, queued" : "Resumed, queued", detail: summarize(e, names) });
        break;
      case "RUN_WAITING": {
        close(run, t);
        const r: string = p.reason ?? "";
        const tool = r.startsWith("tool:") || r === "tools";
        const retry = r.startsWith("retry:") || r === "worker_error" || r === "database_unavailable";
        const kind: SegKind = tool ? "waiting" : retry ? "backoff" : "sleep";
        start(run, { kind, from: t, label: tool ? "Waiting for a tool" : retry ? "Waiting to retry" : "Sleeping", detail: summarize(e, names) });
        break;
      }
      case "RUN_SUSPENDED":
        close(run, t);
        start(run, { kind: "approval", from: t, label: "Paused for a person", detail: summarize(e, names) });
        break;
      case "RUN_COMPLETED":
      case "RUN_FAILED":
      case "RUN_CANCELLED": {
        close(run, t);
        run.last = t;
        break;
      }
      case "STEP_SCHEDULED": {
        const l = laneFor(p.step_key);
        start(l, { kind: "queue", from: t, label: "Scheduled, waiting to start" });
        break;
      }
      case "STEP_STARTED": {
        const l = laneFor(p.step_key);
        close(l, t);
        l.attempts++;
        start(l, { kind: "running", from: t, label: `Attempt ${l.attempts}`, attempt: l.attempts });
        break;
      }
      case "STEP_COMPLETED": {
        const l = laneFor(p.step_key);
        const s = open.get(l.key);
        if (s?.kind === "running") close(l, t, { kind: "ok", label: `Attempt ${s.attempt} succeeded`, detail: summarize(e, names) });
        else if (s?.kind === "sleep") close(l, t, { kind: "sleep", label: "Slept" });
        else {
          close(l, t);
          l.segs.push({ kind: "ok", from: t, to: t, open: false, label: "Marked as done", detail: summarize(e, names) });
          l.last = t;
        }
        break;
      }
      case "STEP_FAILED": {
        const l = laneFor(p.step_key);
        const s = open.get(l.key);
        if (s?.kind === "running") close(l, t, { kind: "fail", label: `Attempt ${s.attempt} failed`, detail: summarize(e, names) });
        else {
          close(l, t);
          l.segs.push({ kind: "fail", from: t, to: t, open: false, label: "Failed", detail: summarize(e, names) });
          l.last = t;
        }
        break;
      }
      case "STEP_RETRY_SCHEDULED": {
        const l = laneFor(p.step_key);
        const s = open.get(l.key);
        close(l, t, s?.kind === "running" ? { kind: "retry", label: `Attempt ${s.attempt} failed`, detail: summarize(e, names) } : undefined);
        start(l, { kind: "backoff", from: t, label: "Backoff before retry", detail: `Retry at ${timeOf(ms(p.retry_at))}` });
        break;
      }
      case "STEP_UNKNOWN": {
        const l = laneFor(p.step_key);
        const s = open.get(l.key);
        close(l, t, s?.kind === "running" ? { kind: "unknown", label: `Attempt ${s.attempt} interrupted`, detail: summarize(e, names) } : undefined);
        start(l, { kind: "approval", from: t, label: "Waiting for someone to say what happened" });
        break;
      }
      case "STEP_DISPATCHED": {
        // A task is still the running attempt; a sleep is its own stretch.
        if (!p.until) break;
        const l = laneFor(p.step_key);
        close(l, t);
        start(l, { kind: "sleep", from: t, label: "Sleeping", detail: summarize(e, names) });
        break;
      }
      case "STEP_REQUEUED": {
        const l = laneFor(p.step_key);
        const s = open.get(l.key);
        close(l, t, s?.kind === "running" ? { kind: "retry", label: `Attempt ${s.attempt} lost`, detail: summarize(e, names) } : undefined);
        start(l, { kind: "queue", from: t, label: "Back in the queue", detail: summarize(e, names) });
        break;
      }
      case "APPROVAL_REQUESTED": {
        const l = laneFor(p.step_key);
        close(l, t);
        start(l, { kind: "approval", from: t, label: "Waiting for approval", detail: summarize(e, names) });
        break;
      }
      case "APPROVAL_DECIDED": {
        const l = laneFor(p.step_key);
        close(l, t, { detail: summarize(e, names) });
        if (p.decision === "APPROVED") start(l, { kind: "queue", from: t, label: "Approved, waiting to start" });
        break;
      }
    }
  }
  // Whatever is still open runs to `end`; it is only "live" if the run is.
  for (const l of [run, ...lanes.values()]) {
    const s = open.get(l.key);
    if (s) {
      s.to = Math.max(end, s.from);
      s.open = live;
      l.last = Math.max(l.last, s.to);
    }
    if (l.first === Infinity) l.first = end;
  }
  return [run, ...lanes.values()];
}

/**
 * Maps time to a 0..1 position. Long stretches where nothing starts or ends
 * (a sleep, a person taking an hour to approve) can be collapsed so the
 * short steps stay readable; collapsed stretches are reported as breaks.
 */
export interface Scale {
  x: (t: number) => number;
  breaks: { from: number; to: number; x0: number; x1: number }[];
  pieces: { from: number; to: number; x0: number; x1: number }[];
}

export function makeScale(start: number, end: number, lanes: Lane[], compress: boolean): Scale {
  const span = Math.max(end - start, 1);
  const pts = new Set<number>([start, end]);
  if (compress) for (const l of lanes) for (const s of l.segs) {
    pts.add(Math.min(Math.max(s.from, start), end));
    pts.add(Math.min(Math.max(s.to, start), end));
  }
  const sorted = [...pts].sort((a, b) => a - b);
  type P = { from: number; to: number; gap: boolean };
  const raw: P[] = [];
  const limit = Math.max(span * 0.15, 1500);
  for (let i = 1; i < sorted.length; i++) {
    const a = sorted[i - 1]!, b = sorted[i]!;
    raw.push({ from: a, to: b, gap: compress && b - a > limit });
  }
  if (!raw.length) raw.push({ from: start, to: end, gap: false });
  const normal = raw.reduce((n, p) => n + (p.gap ? 0 : p.to - p.from), 0);
  const gaps = raw.filter((p) => p.gap).length;
  // Each collapsed stretch gets 6% of the width, but never more than half in total.
  const gapUnits = gaps ? Math.min(0.06, 0.5 / gaps) : 0;
  const normalUnits = 1 - gapUnits * gaps;
  const pieces: Scale["pieces"] = [];
  let x = 0;
  for (const p of raw) {
    const w = p.gap ? gapUnits : normal ? ((p.to - p.from) / normal) * normalUnits : normalUnits / raw.length;
    pieces.push({ from: p.from, to: p.to, x0: x, x1: x + w });
    x += w;
  }
  // Merge adjacent linear pieces so ticks can be laid out per stretch.
  const merged: (Scale["pieces"][number] & { gap: boolean })[] = [];
  raw.forEach((p, i) => {
    const pc = pieces[i]!;
    const last = merged.at(-1);
    if (last && !last.gap && !p.gap) {
      last.to = pc.to;
      last.x1 = pc.x1;
    } else merged.push({ ...pc, gap: p.gap });
  });
  const xf = (t: number) => {
    if (t <= start) return 0;
    if (t >= end) return 1;
    for (const p of merged) if (t <= p.to) return p.to === p.from ? p.x0 : p.x0 + ((t - p.from) / (p.to - p.from)) * (p.x1 - p.x0);
    return 1;
  };
  return {
    x: xf,
    breaks: merged.filter((p) => p.gap).map(({ from, to, x0, x1 }) => ({ from, to, x0, x1 })),
    pieces: merged.filter((p) => !p.gap).map(({ from, to, x0, x1 }) => ({ from, to, x0, x1 })),
  };
}

const NICE = [1, 2, 5, 10, 20, 50, 100, 200, 250, 500, 1e3, 2e3, 5e3, 1e4, 15e3, 3e4, 6e4, 12e4, 3e5, 6e5, 9e5, 18e5, 36e5, 72e5, 216e5, 432e5, 864e5];

/** Tick marks every "nice" interval, at least `minPx` apart. Times are relative to `start`. */
export function ticks(scale: Scale, start: number, widthPx: number, minPx = 84): { t: number; x: number; label: string }[] {
  const out: { t: number; x: number; label: string }[] = [{ t: start, x: 0, label: "0" }];
  for (const p of scale.pieces) {
    const pxPerMs = ((p.x1 - p.x0) * widthPx) / Math.max(p.to - p.from, 1);
    const step = NICE.find((n) => n * pxPerMs >= minPx) ?? NICE.at(-1)!;
    const first = Math.ceil((p.from - start) / step) * step + start;
    for (let t = first; t <= p.to; t += step) {
      const x = scale.x(t);
      if (out.every((o) => Math.abs(o.x - x) * widthPx >= minPx * 0.8)) out.push({ t, x, label: tickLabel(t - start, step) });
    }
  }
  return out;
}

/** "+1.25s" with as many decimals as the tick spacing needs, so labels never repeat. */
function tickLabel(d: number, step: number): string {
  if (d < 1000 && step < 1000) return `+${Math.round(d)}ms`;
  if (step < 1000) return `+${(d / 1000).toFixed(step < 10 ? 3 : step < 100 ? 2 : 1)}s`;
  if (d < 60_000) return `+${Math.round(d / 1000)}s`;
  return "+" + duration(d);
}
