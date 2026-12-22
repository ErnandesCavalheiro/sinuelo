import type { Run, RunEvent, RunStatus, Step } from "./api";

export const shortId = (id: string) => id.replace(/-/g, "").slice(-8);

export function duration(ms: number): string {
  if (ms < 0) ms = 0;
  if (ms < 1000) return `${Math.round(ms)}ms`;
  const s = ms / 1000;
  if (s < 60) return `${s < 10 ? s.toFixed(1) : Math.round(s)}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(Math.round(s % 60)).padStart(2, "0")}s`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h ${String(m % 60).padStart(2, "0")}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

export function ago(iso: string, now = Date.now()): string {
  const ms = now - new Date(iso).getTime();
  if (ms < 5000) return "just now";
  return duration(ms).split(" ")[0] + " ago";
}

export function until(iso: string, now = Date.now()): string {
  const ms = new Date(iso).getTime() - now;
  return ms <= 0 ? "any moment" : "in " + duration(ms).split(" ").slice(0, 2).join(" ");
}

export const clock = (iso: string) =>
  new Date(iso).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

export function money(usd: number): string {
  if (!usd) return "$0";
  if (usd < 0.01) return "$" + usd.toFixed(4);
  return "$" + usd.toFixed(2);
}

export const tokens = (n: number) => (n >= 1000 ? (n / 1000).toFixed(n >= 10000 ? 0 : 1) + "k" : String(n));

export function runDuration(r: Run, now = Date.now()): number {
  const start = new Date(r.created_at).getTime();
  const end = r.completed_at ? new Date(r.completed_at).getTime() : now;
  return end - start;
}

/** The input as a person would say it: the message when there is one. */
export function inputText(input: unknown): string {
  if (input && typeof input === "object" && "message" in input && typeof (input as any).message === "string") return (input as any).message;
  return JSON.stringify(input);
}

export function outputText(output: unknown): string | undefined {
  if (typeof output === "string") return output;
  if (output && typeof output === "object") {
    const o = output as Record<string, unknown>;
    if (typeof o.text === "string") return o.text;
    if (typeof o.message === "string") return o.message;
  }
  return undefined;
}

export const STATUS: Record<RunStatus, { label: string; tone: string }> = {
  PENDING: { label: "Queued", tone: "muted" },
  RUNNING: { label: "Running", tone: "run" },
  WAITING: { label: "Waiting", tone: "wait" },
  SUSPENDED: { label: "Needs you", tone: "you" },
  COMPLETED: { label: "Completed", tone: "ok" },
  FAILED: { label: "Failed", tone: "bad" },
  CANCELLED: { label: "Cancelled", tone: "muted" },
};

export const STEP_STATUS: Record<Step["status"], { label: string; tone: string }> = {
  SCHEDULED: { label: "Scheduled", tone: "muted" },
  READY: { label: "Ready", tone: "muted" },
  RUNNING: { label: "Running", tone: "run" },
  RETRYING: { label: "Retrying", tone: "wait" },
  COMPLETED: { label: "Done", tone: "ok" },
  FAILED: { label: "Failed", tone: "bad" },
  UNKNOWN: { label: "Outcome unknown", tone: "you" },
  CANCELLED: { label: "Cancelled", tone: "muted" },
};

export const SUSPEND: Record<string, string> = {
  approval_required: "waiting for someone to approve a tool call",
  reconciliation_required: "a tool call may or may not have happened; someone must say which",
  "limit_exceeded:max_steps": "stopped at its step limit",
  "limit_exceeded:max_cost": "stopped at its cost limit",
  "limit_exceeded:max_duration": "stopped at its time limit",
  worker_error: "workers keep failing to run it",
};

export function stepLabel(s: Step): string {
  return s.type === "LLM_CALL" ? "Model" : s.name;
}

/** One sentence on what a run is doing right now, from its latest events. */
export function nowSentence(run: Run, events: RunEvent[], steps: Step[]): string {
  const last = (type: string) => [...events].reverse().find((e) => e.type === type);
  switch (run.status) {
    case "PENDING":
      return "Queued: waiting for a worker to pick it up.";
    case "RUNNING": {
      const running = steps.filter((x) => x.status === "RUNNING");
      if (running.length > 1) return `Running ${running.length} tool calls: ${running.map((x) => x.name).join(", ")}.`;
      const s = running[0];
      if (!s) return "Running.";
      return s.type === "LLM_CALL" ? "Waiting for the model to answer." : `Running ${s.name}.`;
    }
    case "WAITING": {
      const w = last("RUN_WAITING");
      const reason: string = w?.payload.reason ?? "";
      const at = w?.payload.until as string | undefined;
      if (reason === "message") return "Replied; waiting for the next message.";
      if (reason.startsWith("tool:")) {
        const s = steps.find((x) => x.step_key === reason.slice(5));
        return `Waiting for a tool worker to run ${s?.name ?? "a tool"}.` + (s && s.attempt > 1 ? ` Attempt ${s.attempt}.` : "");
      }
      if (reason === "tools") {
        const out = steps.filter((x) => x.status === "RUNNING" || x.status === "RETRYING");
        return `Waiting for tool workers to finish ${out.length} calls: ${out.map((x) => x.name).join(", ")}.`;
      }
      if (reason.startsWith("retry:")) return `A step failed; retrying ${at ? until(at) : "soon"}.`;
      if (reason === "worker_error") return `A worker hit an error; trying again ${at ? until(at) : "soon"}.`;
      if (reason === "database_unavailable") return `The worker lost the database; trying again ${at ? until(at) : "soon"}.`;
      if (at) return `Sleeping; wakes up ${until(at)} (${clock(at)}).`;
      return "Waiting.";
    }
    case "SUSPENDED":
      return "Paused: " + (SUSPEND[run.suspend_reason ?? ""] ?? run.suspend_reason ?? "needs attention") + ".";
    case "COMPLETED":
      return `Completed in ${duration(runDuration(run))}.`;
    case "FAILED":
      return `Failed: ${run.error?.message ?? "unknown error"}`;
    case "CANCELLED":
      return "Cancelled.";
  }
}
