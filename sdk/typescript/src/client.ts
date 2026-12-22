import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";

import { Agent, dropUndefined, type Limits } from "./agent.js";
import { ApiError, ConfigError, ConnectionFailed, NotFound, WaitTimeout, apiError } from "./errors.js";

export type RunStatus = "PENDING" | "RUNNING" | "WAITING" | "SUSPENDED" | "COMPLETED" | "FAILED" | "CANCELLED";
const TERMINAL = new Set<RunStatus>(["COMPLETED", "FAILED", "CANCELLED"]);

export interface ErrorInfo {
  code: string;
  message: string;
  retryable?: boolean;
}

/** A run as the API returns it. */
export interface RunData {
  id: string;
  agent_id: string;
  agent_name?: string;
  agent_version: number;
  status: RunStatus;
  input: unknown;
  output?: unknown;
  error?: ErrorInfo;
  suspend_reason?: string;
  cost_usd: number;
  steps_completed: number;
  created_at: string;
  completed_at?: string;
  [key: string]: unknown;
}

/** A piece of a reply being written, from `replyStream()`. */
export interface ReplyChunk {
  text: string;
  /** Throw away what you have shown so far, then add `text`. */
  reset: boolean;
}

/** A journal event. `sequence` is gapless per run. */
export interface RunEvent {
  sequence: number;
  type: string;
  payload: Record<string, unknown>;
  created_at: string;
  [key: string]: unknown;
}

export interface Step {
  step_key: string;
  type: "LLM_CALL" | "TOOL_CALL";
  name: string;
  status: string;
  attempt: number;
  input?: unknown;
  output?: unknown;
  error?: ErrorInfo;
  [key: string]: unknown;
}

export interface Approval {
  id: string;
  run_id: string;
  step_key: string;
  tool: string;
  input: unknown;
  status: "PENDING" | "APPROVED" | "REJECTED";
  [key: string]: unknown;
}

/** What `wait()` returns once a run has ended. */
export class RunResult {
  constructor(readonly data: RunData) {}
  get id() { return this.data.id; }
  get status() { return this.data.status; }
  get output() { return this.data.output; }
  get error() { return this.data.error; }
  get costUsd() { return this.data.cost_usd; }
  get stepsCompleted() { return this.data.steps_completed; }
  /** The model's final text, when the output has one. */
  get text(): string | undefined {
    const o = this.data.output;
    if (typeof o === "string") return o;
    if (o && typeof o === "object") {
      const r = o as Record<string, unknown>;
      const t = r.text ?? r.message;
      return typeof t === "string" ? t : undefined;
    }
    return undefined;
  }
}

export class Run {
  constructor(
    private readonly client: Sinuelo,
    public data: RunData,
  ) {}

  get id(): string { return this.data.id; }
  get status(): RunStatus { return this.data.status; }
  /** The 8-character id used in logs and the CLI. */
  get shortId(): string { return this.data.id.replace(/-/g, "").slice(-8); }

  async refresh(): Promise<this> {
    this.data = await this.client.request<RunData>("GET", `/v1/runs/${this.id}`);
    return this;
  }

  /**
   * Wait until the run is COMPLETED, FAILED or CANCELLED. A SUSPENDED run
   * (approval, reconciliation, limits) keeps waiting: it needs a person, and
   * this returns once someone acts and the run ends.
   *
   * The server answers as soon as the run ends. `pollMs` is the longest time
   * between checks with an older server, which cannot (default 1000).
   */
  async wait(opts: { pollMs?: number; timeoutMs?: number; signal?: AbortSignal } = {}): Promise<RunResult> {
    await this.until("end", () => TERMINAL.has(this.status), { ...opts, pollMs: opts.pollMs ?? 1000 });
    return new RunResult(this.data);
  }

  /**
   * Refresh until `done()`. The server holds each request and answers as soon
   * as the run gets there; one older than that answers at once, and is asked
   * again after a delay.
   */
  private async until(
    until: "end" | "reply",
    done: () => boolean,
    opts: { pollMs: number; timeoutMs?: number; signal?: AbortSignal },
  ): Promise<void> {
    const delays = pollDelays(opts.pollMs);
    const deadline = opts.timeoutMs === undefined ? Infinity : Date.now() + opts.timeoutMs;
    let hold = HOLD_MS;
    for (;;) {
      opts.signal?.throwIfAborted();
      const wait = Math.min(hold, Math.max(0, deadline - Date.now()));
      const started = Date.now();
      try {
        this.data = await this.client.request<RunData>("GET", `/v1/runs/${this.id}`, {
          query: wait ? { wait_seconds: wait / 1000, until } : undefined,
          waitMs: wait,
          signal: opts.signal,
        });
        hold = HOLD_MS;
        if (done()) return;
      } catch (e) {
        opts.signal?.throwIfAborted();
        if (!wait || e instanceof ApiError) throw e;
        // Dropped while held: a proxy's limit, or the server restarted. Ask
        // once without holding, which fails if the server is gone.
        hold = 0;
      }
      if (Date.now() >= deadline) throw new WaitTimeout(this.id, this.status);
      if (!wait || Date.now() - started < wait / 2) await sleep(delays.next().value, opts.signal);
    }
  }

  /**
   * Journal events as they happen (SSE), until the run ends. Reconnects on drops.
   *
   * With `deltas: true`, also the reply as it is written: `step.delta` frames
   * (`payload.text`; replace the text when `payload.first`, otherwise append)
   * and `step.reset` frames (discard it). They are not journal events, so
   * their `sequence` is 0. A dropped connection also gives a reset.
   */
  async *stream(opts: { after?: number; deltas?: boolean; signal?: AbortSignal } = {}): AsyncGenerator<RunEvent> {
    const query = opts.deltas ? "?deltas=true" : "";
    for await (const { event } of this.frames(query, opts.after ?? 0, opts.signal)) yield event;
  }

  /**
   * The reply to the latest message as it is written, until it is complete (or
   * the run ends).
   *
   * Apply each chunk with `text = chunk.reset ? chunk.text : text + chunk.text`:
   * afterwards `text` is what `reply()` returns. A reset happens when a model
   * call is retried or its worker dies, when the model starts another call
   * (after using a tool), or when the connection drops. Text that could not be
   * streamed arrives whole at the end.
   */
  async *replyStream(opts: { signal?: AbortSignal } = {}): AsyncGenerator<ReplyChunk> {
    let shown = "";
    let final: string | undefined;
    reading: for await (const { event, streamed } of this.frames("?deltas=true&from=turn", 0, opts.signal)) {
      if (!streamed) break; // a server that does not stream replies
      const p = event.payload as { text?: string; first?: boolean; output?: { text?: unknown } };
      switch (event.type) {
        case "step.delta": {
          const reset = Boolean(p.first) && shown !== "";
          shown = p.first ? p.text! : shown + p.text!;
          yield { text: p.text!, reset };
          break;
        }
        case "step.reset":
          if (shown) {
            shown = "";
            yield { text: "", reset: true };
          }
          break;
        case "AGENT_REPLIED":
          final = p.text ?? "";
          break reading;
        case "RUN_COMPLETED":
          if (typeof p.output?.text === "string") final = p.output.text;
          break reading;
        case "RUN_FAILED":
        case "RUN_CANCELLED":
          await this.refresh();
          return; // no reply to this message
      }
    }
    if (opts.signal?.aborted) return;
    if (final === undefined) final = await this.reply({ signal: opts.signal }); // no reply, or no streaming
    else await this.refresh();
    // The journal has the last word on what the reply is.
    if (final !== undefined && final !== shown) {
      const more = final.startsWith(shown);
      yield { text: more ? final.slice(shown.length) : final, reset: !more };
    }
  }

  private async *frames(query: string, after: number, signal?: AbortSignal): AsyncGenerator<{ event: RunEvent; streamed: boolean }> {
    let last = after;
    let step: unknown;
    for (;;) {
      let resp: Response;
      try {
        const headers: Record<string, string> = { Accept: "text/event-stream" };
        if (last) headers["Last-Event-ID"] = String(last);
        resp = await this.client.fetch(`/v1/runs/${this.id}/events${query}`, { headers, signal });
      } catch (e) {
        if (signal?.aborted) return;
        if (!(e instanceof ConnectionFailed)) throw e;
        await sleep(1000, signal);
        continue;
      }
      if (!resp.ok) throw await this.client.errorFrom(resp);
      const streamed = resp.headers.has("Sinuelo-Deltas");
      try {
        for await (const ev of parseSSE(resp.body!)) {
          if (ev.sequence) last = ev.sequence;
          else {
            ev.sequence = 0;
            step = ev.payload.step_key;
          }
          yield { event: ev, streamed };
        }
        return; // the server closes the stream once the run has ended
      } catch (e) {
        if (signal?.aborted) return;
        // Partial text is only good on the connection that sent it.
        if (step !== undefined) {
          const reset = { type: "step.reset", payload: { step_key: step }, sequence: 0, created_at: "" };
          yield { event: reset, streamed };
          step = undefined;
        }
        await sleep(1000, signal); // dropped mid-stream: resume after `last`
      }
    }
  }

  async cancel(reason = ""): Promise<this> {
    this.data = await this.client.request<RunData>("POST", `/v1/runs/${this.id}/cancel`, { body: { reason } });
    return this;
  }

  /** Continue a run suspended by a limit, optionally with new limits. */
  async resume(limits: Limits = {}): Promise<this> {
    const body = Object.keys(limits).length ? { limits } : undefined;
    this.data = await this.client.request<RunData>("POST", `/v1/runs/${this.id}/resume`, { body });
    return this;
  }

  // ---- Conversations (agents with `conversation: true`) ----

  get awaitingMessage(): boolean {
    return this.status === "WAITING" && this.data.suspend_reason === "message";
  }

  /**
   * Wait for the agent's reply: until it waits for the next message or the
   * run ends. A run SUSPENDED for an approval keeps waiting.
   * `pollMs` is as in `wait()` (default 500).
   */
  async reply(opts: { pollMs?: number; timeoutMs?: number; signal?: AbortSignal } = {}): Promise<string | undefined> {
    await this.until("reply", () => this.awaitingMessage || TERMINAL.has(this.status), { ...opts, pollMs: opts.pollMs ?? 500 });
    const out = this.data.output as { text?: string } | null | undefined;
    return typeof out?.text === "string" ? out.text : undefined;
  }

  /** Send the next message. Call it after `reply()`: the agent must be waiting. */
  async send(message: string, opts: { by?: string } = {}): Promise<this> {
    this.data = await this.client.request<RunData>("POST", `/v1/runs/${this.id}/messages`, {
      body: { message, from: opts.by ?? "" },
    });
    return this;
  }

  /** End the conversation: the run completes after the current reply. */
  async end(): Promise<this> {
    this.data = await this.client.request<RunData>("POST", `/v1/runs/${this.id}/end`);
    return this;
  }

  async events(after = 0): Promise<RunEvent[]> {
    return (await this.client.request<{ data: RunEvent[] }>("GET", `/v1/runs/${this.id}/events`, { query: { after } })).data;
  }

  async steps(): Promise<Step[]> {
    return (await this.client.request<{ data: Step[] }>("GET", `/v1/runs/${this.id}/steps`)).data;
  }
}

export interface RunOptions extends Limits {
  /** Calling `run()` again with the same key returns the same run. */
  idempotencyKey?: string;
  /** Register the agent first (default true; same configuration keeps its version). */
  register?: boolean;
}

export interface ClientOptions {
  apiKey?: string;
  /** Defaults to SINUELO_URL, then .sinuelo/dev.json, then http://localhost:8090. */
  url?: string;
  /** Per request, in milliseconds (default 30s). */
  timeoutMs?: number;
}

/**
 * Client for a Sinuelo server.
 *
 * Credentials come from, in order: the options, SINUELO_API_KEY /
 * SINUELO_URL, and the .sinuelo/dev.json that `sinuelo dev` writes (found
 * from the current directory upwards). So locally `new Sinuelo()` just works.
 */
export class Sinuelo {
  readonly url: string;
  /** Where the API key came from, for messages. */
  readonly credentialsFrom: string;
  readonly runs: Runs;
  readonly approvals: Approvals;
  private readonly apiKey: string;
  private readonly timeoutMs: number;

  constructor(opts: ClientOptions = {}) {
    let apiKey = opts.apiKey ?? process.env.SINUELO_API_KEY;
    let url = opts.url ?? process.env.SINUELO_URL;
    let from = "options or environment";
    if (!apiKey) {
      const found = findDevCredentials();
      if (found) {
        apiKey = found.creds.api_key;
        url ??= found.creds.url;
        from = found.path;
      }
    }
    if (!apiKey) {
      throw new ConfigError(
        "no Sinuelo API key",
        "pass { apiKey }, set SINUELO_API_KEY, or run `sinuelo dev` (it saves one to .sinuelo/dev.json)",
      );
    }
    this.apiKey = apiKey;
    this.url = (url ?? "http://localhost:8090").replace(/\/+$/, "");
    this.credentialsFrom = from;
    this.timeoutMs = opts.timeoutMs ?? 30_000;
    this.runs = new Runs(this);
    this.approvals = new Approvals(this);
  }

  // ---- agents & runs ----

  /** Create or update the agent. Same configuration -> same version. */
  async register(agent: Agent): Promise<{ id: string; name: string; version: number }> {
    return this.request("POST", "/v1/agents", { body: { name: agent.name, configuration: agent.configuration() } });
  }

  /** Start a run. A string input becomes `{ message: input }`. */
  async run(agent: Agent | string, input: string | Record<string, unknown>, opts: RunOptions = {}): Promise<Run> {
    const { idempotencyKey, register = true, ...limits } = opts;
    const body: Record<string, unknown> = { input: typeof input === "string" ? { message: input } : input };
    let merged: Limits = dropUndefined(limits);
    if (agent instanceof Agent) {
      if (register) await this.register(agent);
      body.agent_name = agent.name;
      merged = { ...agent.limits(), ...merged };
    } else {
      body.agent_name = agent;
    }
    if (Object.keys(merged).length) body.limits = merged;
    const headers = idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined;
    return new Run(this, await this.request<RunData>("POST", "/v1/runs", { body, headers }));
  }

  /** Register the agents and run their TypeScript tools until stopped (Ctrl+C). */
  async serve(agents: Agent | Agent[], opts: import("./worker.js").WorkerOptions = {}): Promise<void> {
    const { ToolWorker } = await import("./worker.js");
    const worker = new ToolWorker(this, Array.isArray(agents) ? agents : [agents], opts);
    const stop = () => worker.stop();
    process.once("SIGINT", stop);
    process.once("SIGTERM", stop);
    try {
      await worker.run();
    } finally {
      process.off("SIGINT", stop);
      process.off("SIGTERM", stop);
    }
  }

  // ---- HTTP ----

  /** @internal */
  async fetch(path: string, init: RequestInit = {}): Promise<Response> {
    const headers = new Headers(init.headers);
    headers.set("Authorization", `Bearer ${this.apiKey}`);
    headers.set("User-Agent", "sinuelo-typescript/0.1");
    try {
      return await fetch(this.url + path, { ...init, headers });
    } catch (e) {
      if ((e as Error)?.name === "AbortError" || (e as Error)?.name === "TimeoutError") throw e;
      throw new ConnectionFailed(this.url, e);
    }
  }

  /** @internal */
  async errorFrom(resp: Response): Promise<ApiError> {
    const text = await resp.text();
    try {
      const err = JSON.parse(text).error;
      return apiError(resp.status, err.code ?? "error", err.message ?? "");
    } catch {
      return apiError(resp.status, "error", text || resp.statusText);
    }
  }

  /** @internal */
  async request<T>(
    method: string,
    path: string,
    opts: { body?: unknown; query?: Record<string, string | number | undefined>; headers?: Record<string, string>; timeoutMs?: number; waitMs?: number; signal?: AbortSignal } = {},
  ): Promise<T> {
    if (opts.query) {
      const q = new URLSearchParams();
      for (const [k, v] of Object.entries(opts.query)) if (v !== undefined && v !== "") q.set(k, String(v));
      if (q.size) path += "?" + q;
    }
    const headers: Record<string, string> = { ...opts.headers };
    if (opts.body !== undefined) headers["Content-Type"] = "application/json";
    const timeout = AbortSignal.timeout((opts.timeoutMs ?? this.timeoutMs) + (opts.waitMs ?? 0));
    const resp = await this.fetch(path, {
      method,
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      signal: opts.signal ? AbortSignal.any([opts.signal, timeout]) : timeout,
    });
    if (!resp.ok) throw await this.errorFrom(resp);
    if (resp.status === 204) return undefined as T;
    const text = await resp.text();
    return (text ? JSON.parse(text) : undefined) as T;
  }
}

export class Runs {
  constructor(private readonly c: Sinuelo) {}

  /** A run by its id, or by the short id the CLI and UI show (like git). */
  async get(runId: string): Promise<Run> {
    if (runId.replace(/-/g, "").length < 32) {
      const found = (await this.c.request<{ data: RunData[] }>("GET", `/v1/runs?id=${encodeURIComponent(runId)}&limit=2`)).data;
      if (found.length !== 1) {
        const err = new NotFound(404, "not_found", `${found.length || "no"} runs match "${runId}"`);
        err.hint = found.length ? "use more characters of the id" : "`sinuelo runs list` shows recent runs";
        throw err;
      }
      return new Run(this.c, found[0]!);
    }
    return new Run(this.c, await this.c.request<RunData>("GET", `/v1/runs/${runId}`));
  }

  /** Most recent first. */
  async list(filter: { status?: RunStatus; agentId?: string; limit?: number } = {}): Promise<Run[]> {
    const r = await this.c.request<{ data: RunData[] }>("GET", "/v1/runs", {
      query: { status: filter.status, agent_id: filter.agentId, limit: filter.limit },
    });
    return r.data.map((d) => new Run(this.c, d));
  }

  /** Resolve a step whose outcome is UNKNOWN: it happened (`completed`), it did not (`failed`), or run it again (`retry`). */
  async reconcile(
    runId: string,
    stepKey: string,
    outcome: "completed" | "failed" | "retry",
    opts: { output?: unknown; message?: string } = {},
  ): Promise<Run> {
    const body = dropUndefined({ outcome, output: opts.output, message: opts.message || undefined });
    return new Run(this.c, await this.c.request<RunData>("POST", `/v1/runs/${runId}/steps/${encodeURIComponent(stepKey)}/reconcile`, { body }));
  }
}

export class Approvals {
  constructor(private readonly c: Sinuelo) {}

  async list(filter: { status?: "pending" | "approved" | "rejected" | null; runId?: string } = {}): Promise<Approval[]> {
    const status = filter.status === undefined ? "pending" : (filter.status ?? undefined);
    return (await this.c.request<{ data: Approval[] }>("GET", "/v1/approvals", { query: { status, run_id: filter.runId } })).data;
  }

  approve(approval: Approval | string, opts: { comment?: string; by?: string } = {}): Promise<Run> {
    return this.decide(approval, "approve", opts);
  }

  reject(approval: Approval | string, opts: { comment?: string; by?: string } = {}): Promise<Run> {
    return this.decide(approval, "reject", opts);
  }

  private async decide(approval: Approval | string, decision: string, opts: { comment?: string; by?: string }): Promise<Run> {
    let a: Pick<Approval, "id" | "run_id">;
    if (typeof approval === "string") {
      const found = (await this.list({ status: null })).find((x) => x.id === approval);
      if (!found) throw new NotFound(404, "not_found", `approval ${approval} not found`);
      a = found;
    } else {
      a = approval;
    }
    const body = { decision, comment: opts.comment ?? "", decided_by: opts.by ?? "" };
    return new Run(this.c, await this.c.request<RunData>("POST", `/v1/runs/${a.run_id}/approvals/${a.id}`, { body }));
  }
}

/** Where `sinuelo dev` saves local credentials. */
export const DEV_FILE = join(".sinuelo", "dev.json");

/** Find the credentials `sinuelo dev` saved, looking up from `start` (the cwd). */
export function findDevCredentials(start = process.cwd()): { creds: { url?: string; api_key?: string }; path: string } | undefined {
  let dir = resolve(start);
  for (;;) {
    const path = join(dir, DEV_FILE);
    if (existsSync(path)) return { creds: JSON.parse(readFileSync(path, "utf8")), path };
    const parent = dirname(dir);
    if (parent === dir) return undefined;
    dir = parent;
  }
}

/** @internal */
export async function* parseSSE(body: ReadableStream<Uint8Array>): AsyncGenerator<RunEvent> {
  const decoder = new TextDecoder();
  let buf = "";
  let data: string[] = [];
  for await (const chunk of body as unknown as AsyncIterable<Uint8Array>) {
    buf += decoder.decode(chunk, { stream: true });
    let nl: number;
    while ((nl = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, nl).replace(/\r$/, "");
      buf = buf.slice(nl + 1);
      if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""));
      else if (line === "" && data.length) {
        yield JSON.parse(data.join("\n")) as RunEvent;
        data = [];
      }
    }
  }
}

/** How long to ask the server to hold a request that waits for a run. */
const HOLD_MS = 20_000;

/**
 * Delays between status checks when the server does not hold the request:
 * from 50 ms, a quarter longer each time, up to `longest`.
 */
function* pollDelays(longest: number): Generator<number, never> {
  for (let ms = 50; ; ms = Math.min(ms * 1.25, longest)) yield Math.min(ms, longest);
}

/** @internal */
export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal?.aborted) return resolve();
    const t = setTimeout(done, ms);
    signal?.addEventListener("abort", done, { once: true });
    function done() {
      clearTimeout(t);
      signal?.removeEventListener("abort", done);
      resolve();
    }
  });
}
