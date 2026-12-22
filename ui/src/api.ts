// The UI's own client for the public HTTP API. Deliberately independent of
// the SDKs: the UI is part of the runtime, the SDKs are for users' code.

export type RunStatus = "PENDING" | "RUNNING" | "WAITING" | "SUSPENDED" | "COMPLETED" | "FAILED" | "CANCELLED";
export const ACTIVE: RunStatus[] = ["PENDING", "RUNNING", "WAITING", "SUSPENDED"];

export interface ErrorInfo { code: string; message: string; retryable?: boolean }

export interface Run {
  id: string;
  agent_id: string;
  agent_name: string;
  agent_version: number;
  status: RunStatus;
  suspend_reason?: string;
  input: unknown;
  output?: unknown;
  error?: ErrorInfo;
  steps_completed: number;
  steps_total: number;
  cost_usd: number;
  limits: { max_steps?: number; max_cost?: number; max_duration_seconds?: number };
  cancel_requested: boolean;
  created_at: string;
  started_at?: string;
  completed_at?: string;
}

export interface Step {
  step_key: string;
  sequence: number;
  type: "LLM_CALL" | "TOOL_CALL";
  name: string;
  status: "SCHEDULED" | "READY" | "RUNNING" | "RETRYING" | "COMPLETED" | "FAILED" | "UNKNOWN" | "CANCELLED";
  input?: unknown;
  output?: unknown;
  error?: ErrorInfo;
  attempt: number;
  idempotency_key: string;
  created_at: string;
  started_at?: string;
  completed_at?: string;
}

export interface RunEvent { sequence: number; type: string; payload: Record<string, any>; created_at: string }

export interface Approval {
  id: string;
  run_id: string;
  step_key: string;
  tool: string;
  input?: unknown;
  status: "PENDING" | "APPROVED" | "REJECTED";
  comment?: string;
  decided_by?: string;
  created_at: string;
  decided_at?: string;
}

export interface Agent { id: string; name: string; version: number; configuration: Record<string, any>; created_at: string }

export interface Worker {
  id: string;
  status: string;
  hostname: string;
  concurrency: number;
  active_runs: number;
  started_at: string;
  last_heartbeat_at: string;
  stopped_at?: string;
}

export class ApiError extends Error {
  constructor(readonly status: number, readonly code: string, message: string) {
    super(message);
  }
}

const KEY = "sinuelo.apiKey";

export const auth = {
  get key(): string | null { return localStorage.getItem(KEY); },
  set(key: string) { localStorage.setItem(KEY, key); },
  clear() { localStorage.removeItem(KEY); },
  /** In `sinuelo dev`, the server hands the local key to pages opened from the same machine. */
  async fromDev(): Promise<boolean> {
    try {
      const r = await fetch("/ui/config.json");
      if (!r.ok) return false;
      const cfg = await r.json();
      if (cfg.api_key) {
        this.set(cfg.api_key);
        return true;
      }
    } catch {}
    return false;
  },
};

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { Authorization: `Bearer ${auth.key ?? ""}` };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  let r: Response;
  try {
    r = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch {
    throw new ApiError(0, "offline", "Can't reach the Sinuelo server.");
  }
  if (!r.ok) {
    let code = "error", message = r.statusText;
    try {
      const e = (await r.json()).error;
      code = e.code;
      message = e.message;
    } catch {}
    if (r.status === 401) window.dispatchEvent(new Event("sinuelo:unauthorized"));
    throw new ApiError(r.status, code, message);
  }
  if (r.status === 204) return undefined as T;
  return r.json();
}

const q = (params: Record<string, string | number | undefined>) => {
  const s = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== undefined && v !== "") s.set(k, String(v));
  return s.size ? "?" + s : "";
};

export const api = {
  runs: (p: { status?: string; agent_id?: string; id?: string; cursor?: string; limit?: number } = {}) =>
    request<{ data: Run[]; next_cursor?: string }>("GET", "/v1/runs" + q(p)),
  run: (id: string) => request<Run>("GET", `/v1/runs/${id}`),
  steps: (id: string) => request<{ data: Step[] }>("GET", `/v1/runs/${id}/steps`).then((r) => r.data),
  events: (id: string) => request<{ data: RunEvent[] }>("GET", `/v1/runs/${id}/events`).then((r) => r.data),
  cancel: (id: string, reason: string) => request<Run>("POST", `/v1/runs/${id}/cancel`, { reason }),
  resume: (id: string, limits?: Record<string, number>) => request<Run>("POST", `/v1/runs/${id}/resume`, limits ? { limits } : undefined),
  approvals: (p: { status?: string; run_id?: string } = {}) => request<{ data: Approval[] }>("GET", "/v1/approvals" + q(p)).then((r) => r.data),
  decide: (a: Approval, decision: "approve" | "reject", comment: string, by: string) =>
    request<Run>("POST", `/v1/runs/${a.run_id}/approvals/${a.id}`, { decision, comment, decided_by: by }),
  reconcile: (runId: string, stepKey: string, outcome: "completed" | "failed" | "retry", output?: unknown, message?: string) =>
    request<Run>("POST", `/v1/runs/${runId}/steps/${encodeURIComponent(stepKey)}/reconcile`, { outcome, output, message }),
  sendMessage: (id: string, message: string, from: string) => request<Run>("POST", `/v1/runs/${id}/messages`, { message, from }),
  endConversation: (id: string) => request<Run>("POST", `/v1/runs/${id}/end`),
  agents: () => request<{ data: Agent[] }>("GET", "/v1/agents").then((r) => r.data),
  workers: () => request<{ data: Worker[] }>("GET", "/v1/workers").then((r) => r.data),
};

/**
 * Follow a run's journal live (SSE over fetch, so the API key travels in a
 * header, never in the URL). Reconnects from the last event. Returns a stop function.
 *
 * onReply gets the text of the model reply being written, "" when it must be
 * discarded: none of it is in the journal until the step completes.
 */
export function follow(runId: string, after: number, onEvent: (e: RunEvent) => void, onEnd: () => void, onReply: (text: string) => void): () => void {
  const ctrl = new AbortController();
  let last = after;
  let reply = "";
  const show = (text: string) => {
    if (text !== reply) onReply((reply = text));
  };
  (async () => {
    while (!ctrl.signal.aborted) {
      try {
        const r = await fetch(`/v1/runs/${runId}/events?deltas=true`, {
          headers: { Authorization: `Bearer ${auth.key ?? ""}`, Accept: "text/event-stream", "Last-Event-ID": String(last) },
          signal: ctrl.signal,
        });
        if (!r.ok || !r.body) throw new Error(String(r.status));
        const reader = r.body.getReader();
        const dec = new TextDecoder();
        let buf = "", data: string[] = [];
        for (;;) {
          const { done, value } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          let nl;
          while ((nl = buf.indexOf("\n")) >= 0) {
            const line = buf.slice(0, nl).replace(/\r$/, "");
            buf = buf.slice(nl + 1);
            if (line.startsWith("data:")) data.push(line.slice(5).trimStart());
            else if (line === "" && data.length) {
              const ev = JSON.parse(data.join("\n")) as RunEvent;
              data = [];
              if (ev.type === "step.delta") show(ev.payload.first ? ev.payload.text : reply + ev.payload.text);
              else if (ev.type === "step.reset") show("");
              else {
                last = ev.sequence;
                if (ev.type === "STEP_COMPLETED") show("");
                onEvent(ev);
              }
            }
          }
        }
        onEnd(); // the server closes the stream when the run has ended
        return;
      } catch {
        if (ctrl.signal.aborted) return;
        show(""); // partial text is only good on the connection that sent it
        await new Promise((res) => setTimeout(res, 1500));
      }
    }
  })();
  return () => ctrl.abort();
}
