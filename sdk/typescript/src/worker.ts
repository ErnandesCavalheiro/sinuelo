import { hostname } from "node:os";
import { randomUUID } from "node:crypto";

import type { Agent } from "./agent.js";
import { sleep, type Sinuelo } from "./client.js";
import { ConsoleLogger, humanDuration, short, type Logger } from "./console.js";
import { ApiError, ConnectionFailed, LeaseLost, ToolError } from "./errors.js";
import { InvalidToolInput, type Tool, type ToolContext } from "./tools.js";

export interface WorkerOptions {
  /** Tool calls run at once (default 10). */
  concurrency?: number;
  workerId?: string;
  /** Register the agents on start (default true). */
  register?: boolean;
  /** Seconds between heartbeats while a tool runs (default 10). */
  heartbeatSeconds?: number;
  logger?: Logger;
}

interface Task {
  id: string;
  run_id: string;
  agent: string;
  step_key: string;
  tool: string;
  input: unknown;
  idempotency_key: string;
  attempt: number;
  fencing_token: number;
}

/**
 * Long-polls the server for tool calls and runs them. Outbound HTTP only:
 * the worker needs no open port. Each call is heartbeated while it runs; if
 * this process dies, the server notices the missing heartbeats and treats
 * the call as ambiguous (retried only if the tool is idempotent).
 */
export class ToolWorker {
  readonly workerId: string;
  private readonly tools = new Map<string, Tool<any, any>>(); // "agent\0tool"
  private readonly queues: string[];
  private readonly log: Logger;
  private readonly stopping = new AbortController();

  constructor(
    private readonly client: Sinuelo,
    private readonly agents: Agent[],
    private readonly opts: WorkerOptions = {},
  ) {
    this.workerId = opts.workerId ?? `ts-${hostname()}-${process.pid}-${randomUUID().slice(0, 6)}`;
    // Calls are routed by (agent, tool): two agents may share a tool name
    // with different code, and each call must reach the right one.
    for (const a of agents) for (const [name, t] of a.localTools()) this.tools.set(key(a.name, name), t);
    this.queues = [...new Set([...this.tools.values()].map((t) => t.queue))].sort();
    if (!this.queues.length) this.queues.push("default");
    this.log = opts.logger ?? new ConsoleLogger();
  }

  /** Stop polling; calls already running finish first. */
  stop(): void {
    this.stopping.abort();
  }

  async run(): Promise<void> {
    const versions = new Map<string, number>();
    if (this.opts.register ?? true) {
      for (const a of this.agents) versions.set(a.name, (await this.client.register(a)).version);
    }
    this.banner(versions);
    if (!this.tools.size) {
      this.log.log("warn", "these agents have no TypeScript tools, so there is nothing for this worker to run");
      return;
    }
    const running = new Set<Promise<void>>();
    const limit = this.opts.concurrency ?? 10;
    let downSince = 0;
    while (!this.stopping.signal.aborted) {
      if (running.size >= limit) {
        await Promise.race(running);
        continue;
      }
      // One poll fetches a task for every free slot. Each lease starts at
      // once, so never ask for more than can start now.
      let tasks: Task[];
      try {
        tasks = await this.poll(limit - running.size);
      } catch (e) {
        if (this.stopping.signal.aborted) break;
        if (!downSince) {
          downSince = Date.now();
          this.log.log("warn", `lost the Sinuelo server (${short(firstLine(e))}); retrying every 2s`);
        }
        await sleep(2000, this.stopping.signal);
        continue;
      }
      if (downSince) {
        this.log.log("info", `server is back after ${humanDuration(Date.now() - downSince)}`);
        downSince = 0;
      }
      for (const task of tasks) {
        const p = this.execute(task).finally(() => running.delete(p));
        running.add(p);
      }
    }
    if (running.size) this.log.log("info", `stopping: waiting for ${running.size} running tool call(s)`);
    await Promise.allSettled(running);
    this.log.log("info", "tool worker stopped");
  }

  private banner(versions: Map<string, number>): void {
    const agents = this.agents.map((a) => (versions.has(a.name) ? `${a.name} v${versions.get(a.name)}` : a.name)).join(", ");
    const tools = [...new Set([...this.tools.keys()].map((k) => k.split("\0")[1]))].sort().join(", ") || "none";
    const text = [
      "",
      `sinuelo tool worker · ${this.workerId}`,
      "",
      `  Server   ${this.client.url}  (key from ${this.client.credentialsFrom})`,
      `  Agents   ${agents || "none"}`,
      `  Tools    ${tools} · queues ${this.queues.join(", ")} · ${this.opts.concurrency ?? 10} slots`,
      "",
      "  Ctrl+C stops after the calls in flight finish.",
      "",
    ].join("\n");
    const fields = { worker_id: this.workerId, server: this.client.url, agents, tools, queues: this.queues };
    if (this.log.banner) this.log.banner(text, fields);
    else this.log.log("info", "tool worker started", fields);
  }

  private serves(): Record<string, string[]> {
    const out: Record<string, string[]> = {};
    for (const k of this.tools.keys()) {
      const [agent, tool] = k.split("\0") as [string, string];
      (out[agent] ??= []).push(tool);
    }
    return out;
  }

  private async poll(maxTasks: number): Promise<Task[]> {
    try {
      const body = await this.client.request<{ tasks: Task[] } | Task | undefined>("POST", "/v1/tasks/poll", {
        body: { worker_id: this.workerId, queues: this.queues, serves: this.serves(), wait_seconds: 20, max_tasks: maxTasks },
        timeoutMs: 40_000,
        signal: this.stopping.signal,
      });
      if (!body) return [];
      return "tasks" in body ? body.tasks : [body]; // a server without max_tasks sends one task
    } catch (e) {
      if (this.stopping.signal.aborted) return [];
      throw e;
    }
  }

  private async execute(task: Task): Promise<void> {
    const tool = this.tools.get(key(task.agent, task.tool));
    if (!tool) return; // cannot happen: the server only sends what we serve
    const line = { run: task.run_id, subject: task.tool };
    const lost = new AbortController();
    const ctx: ToolContext = {
      runId: task.run_id,
      stepKey: task.step_key,
      idempotencyKey: task.idempotency_key,
      attempt: task.attempt,
      taskId: task.id,
      signal: lost.signal,
    };
    const started = Date.now();
    const took = () => humanDuration(Date.now() - started);
    this.log.log("debug", "started", { ...line, symbol: "▶", tone: "info", detail: task.attempt > 1 ? `attempt ${task.attempt}` : undefined });
    const hb = this.heartbeat(task, lost);
    try {
      let output: unknown;
      try {
        output = await Promise.race([
          tool.invoke(task.input, ctx),
          new Promise<never>((_, reject) => lost.signal.addEventListener("abort", () => reject(lost.signal.reason), { once: true })),
        ]);
      } catch (e) {
        if (lost.signal.aborted) {
          this.log.log("warn", "lease lost", { ...line, symbol: "!", tone: "warn", detail: "another worker owns this call now; abandoned" });
          return;
        }
        if (e instanceof ToolError) {
          this.log.log("warn", "failed", { ...line, symbol: "✗", tone: "bad", detail: `${e.kind}: ${e.message} · ${took()}` });
          await this.report(task, "fail", {
            kind: e.kind,
            error: { code: e.code, message: e.message },
            retry_after_seconds: e.retryAfterSeconds ?? 0,
          });
          return;
        }
        // Unknown failure: it may have had effects. Bad input never ran.
        const kind = e instanceof InvalidToolInput ? "permanent" : "ambiguous";
        const err = e as Error;
        this.log.log("error", "failed", {
          ...line,
          symbol: "✗",
          tone: "bad",
          detail: `${err?.name ?? "Error"}: ${short(String(err?.message ?? e))} (${kind === "permanent" ? "bad input" : "threw; treated as ambiguous"})`,
          stack: kind === "ambiguous" ? err?.stack : undefined,
        });
        await this.report(task, "fail", { kind, error: { code: err?.name ?? "Error", message: String(err?.message ?? e) } });
        return;
      }
      this.log.log("info", "done", { ...line, symbol: "✓", tone: "ok", detail: took() });
      await this.report(task, "complete", { output: output === undefined ? null : output });
    } finally {
      hb.stop();
    }
  }

  private heartbeat(task: Task, lost: AbortController): { stop(): void } {
    const every = (this.opts.heartbeatSeconds ?? 10) * 1000;
    const timer = setInterval(async () => {
      try {
        await this.client.request("POST", `/v1/tasks/${task.id}/heartbeat`, { body: { fencing_token: task.fencing_token } });
      } catch (e) {
        if (e instanceof LeaseLost) {
          clearInterval(timer);
          lost.abort(e);
        } else {
          this.log.log("warn", `heartbeat failed: ${short(firstLine(e))}`);
        }
      }
    }, every);
    timer.unref?.();
    return { stop: () => clearInterval(timer) };
  }

  /** Report the outcome, retrying through brief outages: the call already happened. */
  private async report(task: Task, what: "complete" | "fail", body: Record<string, unknown>): Promise<void> {
    for (let attempt = 0; attempt < 5; attempt++) {
      try {
        await this.client.request("POST", `/v1/tasks/${task.id}/${what}`, { body: { fencing_token: task.fencing_token, ...body } });
        return;
      } catch (e) {
        if (e instanceof LeaseLost) {
          this.log.log("warn", `lease lost before reporting ${what}`, { run: task.run_id, subject: task.tool, symbol: "!", tone: "warn" });
          return;
        }
        if (e instanceof ApiError && e.status < 500) {
          this.log.log("error", `${what} rejected: ${short(firstLine(e))}`);
          return;
        }
        if (!(e instanceof ApiError) && !(e instanceof ConnectionFailed)) throw e;
        this.log.log("warn", `${what} failed (${short(firstLine(e))}); retrying`);
      }
      await sleep(Math.min(2 ** attempt * 1000, 10_000));
    }
  }
}

function key(agent: string, tool: string): string {
  return `${agent}\0${tool}`;
}

function firstLine(e: unknown): string {
  return String((e as Error)?.message ?? e).split("\n")[0] ?? "";
}
