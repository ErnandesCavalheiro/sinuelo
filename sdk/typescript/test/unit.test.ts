import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { afterEach, describe, expect, it, vi } from "vitest";
import { z } from "zod";

import { Agent, ConfigError, ConnectionFailed, InvalidToolInput, LeaseLost, NotFound, Sinuelo, Unauthorized, Unavailable, httpTool, sleepTool, tool } from "../src/index.js";
import { parseSSE } from "../src/client.js";
import { apiError } from "../src/errors.js";

const getCustomer = tool({
  name: "get_customer",
  description: "Fetch a customer by id.",
  input: z.object({ customerId: z.string().describe("CRM id"), withInvoices: z.boolean().default(false) }),
  idempotent: true,
  run: async ({ customerId, withInvoices }, ctx) => ({ customerId, withInvoices, key: ctx.idempotencyKey }),
});

describe("tool()", () => {
  it("turns the Zod schema into the JSON schema the model sees", () => {
    const cfg = getCustomer.config();
    expect(cfg).toMatchObject({
      name: "get_customer",
      description: "Fetch a customer by id.",
      idempotent: true,
      executor: { type: "worker", queue: "default" },
      input_schema: {
        type: "object",
        properties: { customerId: { type: "string", description: "CRM id" }, withInvoices: { type: "boolean", default: false } },
        required: ["customerId"],
      },
    });
    expect(cfg.input_schema).not.toHaveProperty("$schema");
  });

  it("validates input, applies defaults and passes the context", async () => {
    const ctx = { runId: "r", stepKey: "tool:1:x", idempotencyKey: "r:tool:1:x", attempt: 1, taskId: "t", signal: new AbortController().signal };
    expect(await getCustomer.invoke({ customerId: "42" }, ctx)).toEqual({ customerId: "42", withInvoices: false, key: "r:tool:1:x" });
    await expect(getCustomer.invoke({ customerId: 42 }, ctx)).rejects.toBeInstanceOf(InvalidToolInput);
  });

  it("builds http and sleep tools for the Go worker", () => {
    const h = httpTool({ name: "crm", description: "d", url: "https://crm", input: z.object({ id: z.string() }), headers: { Authorization: "env:CRM" } });
    expect(h.local).toBe(false);
    expect(h.config().executor).toEqual({ type: "http", url: "https://crm", headers: { Authorization: "env:CRM" } });
    expect(sleepTool().config()).toMatchObject({ name: "sleep", idempotent: true, executor: { type: "sleep" } });
  });
});

describe("Agent", () => {
  it("renders the configuration the server expects", () => {
    const a = new Agent({ name: "support", model: "anthropic:claude-opus-5-5", instructions: "be kind", tools: [getCustomer, sleepTool()], maxSteps: 5, effort: "low" });
    expect(a.configuration()).toMatchObject({ model: "anthropic:claude-opus-5-5", instructions: "be kind", effort: "low" });
    expect((a.configuration().tools as unknown[]).length).toBe(2);
    expect(a.limits()).toEqual({ max_steps: 5 });
    expect([...a.localTools().keys()]).toEqual(["get_customer"]);
    // Left out, the runtime decides; 1 keeps calls in order.
    expect(a.configuration()).not.toHaveProperty("max_parallel_tools");
    expect(new Agent({ name: "a", model: "fake:echo", maxParallelTools: 1 }).configuration().max_parallel_tools).toBe(1);
    expect(a.configuration()).not.toHaveProperty("rate_limit_max_wait_seconds");
    expect(new Agent({ name: "a", model: "fake:echo", rateLimitMaxWaitSeconds: 0 }).configuration().rate_limit_max_wait_seconds).toBe(0);
  });
});

describe("credentials", () => {
  const saved = { ...process.env };
  const cwd = process.cwd();
  afterEach(() => {
    process.env = { ...saved };
    process.chdir(cwd);
  });
  function sandbox() {
    delete process.env.SINUELO_API_KEY;
    delete process.env.SINUELO_URL;
    const dir = mkdtempSync(join(tmpdir(), "sinuelo-"));
    process.chdir(dir);
    return dir;
  }

  it("finds what `sinuelo dev` saved, from a subdirectory", () => {
    const dir = sandbox();
    mkdirSync(join(dir, ".sinuelo"));
    writeFileSync(join(dir, ".sinuelo", "dev.json"), JSON.stringify({ url: "http://localhost:9999/", api_key: "sk_dev" }));
    mkdirSync(join(dir, "app", "src"), { recursive: true });
    process.chdir(join(dir, "app", "src"));
    const c = new Sinuelo();
    expect(c.url).toBe("http://localhost:9999");
    expect(c.credentialsFrom).toMatch(/dev\.json$/);
  });

  it("prefers the environment", () => {
    const dir = sandbox();
    mkdirSync(join(dir, ".sinuelo"));
    writeFileSync(join(dir, ".sinuelo", "dev.json"), JSON.stringify({ api_key: "sk_dev" }));
    process.env.SINUELO_API_KEY = "sk_env";
    expect(new Sinuelo().credentialsFrom).toBe("options or environment");
  });

  it("says what to do when there is no key", () => {
    sandbox();
    expect(() => new Sinuelo()).toThrow(ConfigError);
    expect(() => new Sinuelo()).toThrow(/sinuelo dev/);
  });
});

describe("run creation contract", () => {
  it("sends a tenant bearer credential and the idempotency key", async () => {
    const c = new Sinuelo({ apiKey: "tenant-secret", url: "http://sinuelo.test" });
    let seen: Request | undefined;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      seen = new Request(input, init);
      return new Response(JSON.stringify({ id: "run-1", agent_id: "agent-1", agent_version: 1, status: "PENDING", input: { message: "hello" }, cost_usd: 0, steps_completed: 0, created_at: "now" }), { status: 201 });
    });
    try {
      await c.run("support", "hello", { register: false, idempotencyKey: "ticket-42" });
      expect(seen?.headers.get("Authorization")).toBe("Bearer tenant-secret");
      expect(seen?.headers.get("Idempotency-Key")).toBe("ticket-42");
      expect(await seen?.json()).toMatchObject({ agent_name: "support", input: { message: "hello" } });
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe("errors", () => {
  it("are typed by status and code, with hints", () => {
    expect(apiError(401, "unauthorized", "bad key")).toBeInstanceOf(Unauthorized);
    expect(apiError(404, "not_found", "x")).toBeInstanceOf(NotFound);
    expect(apiError(409, "lease_lost", "x")).toBeInstanceOf(LeaseLost);
    expect(apiError(503, "unavailable", "x")).toBeInstanceOf(Unavailable);
    const e = apiError(401, "unauthorized", "bad key");
    expect(e.code).toBe("unauthorized");
    expect(e.message).toMatch(/hint: /);
  });

  it("turns a refused connection into one clear error", async () => {
    const c = new Sinuelo({ apiKey: "sk", url: "http://127.0.0.1:9" });
    const err = await c.runs.get("x").catch((e) => e);
    expect(err).toBeInstanceOf(ConnectionFailed);
    expect(err.message).toMatch(/can't reach Sinuelo at http:\/\/127\.0\.0\.1:9/);
  });

  it("parses the server's error body", async () => {
    const c = new Sinuelo({ apiKey: "sk", url: "http://sinuelo.test" });
    vi.stubGlobal("fetch", async () => new Response(JSON.stringify({ error: { code: "not_found", message: "run not found" } }), { status: 404 }));
    const err = await c.runs.get("x").catch((e) => e);
    vi.unstubAllGlobals();
    expect(err).toBeInstanceOf(NotFound);
    expect(err.detail).toBe("run not found");
  });
});

describe("waiting for a run", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });
  /** Counts status checks of a run that completes `ms` after the first one. */
  async function runEndingAfter(ms: number) {
    vi.useFakeTimers();
    const end = Date.now() + ms;
    const seen: number[] = [];
    vi.stubGlobal("fetch", async () => {
      seen.push(Date.now());
      return new Response(JSON.stringify({ id: "r", status: Date.now() >= end ? "COMPLETED" : "RUNNING" }));
    });
    const run = await new Sinuelo({ apiKey: "sk", url: "http://sinuelo.test" }).runs.get("0".repeat(32));
    return { run, seen, end };
  }

  it("notices a short run soon after it ends", async () => {
    const { run, seen, end } = await runEndingAfter(120);
    const res = run.wait();
    await vi.advanceTimersByTimeAsync(400);
    expect((await res).status).toBe("COMPLETED");
    expect(seen.at(-1)! - end).toBeLessThan(80);
  });

  it("settles at the poll interval on a long run", async () => {
    const { run, seen } = await runEndingAfter(60_000);
    const res = run.wait();
    await vi.advanceTimersByTimeAsync(62_000);
    await res;
    expect(seen.at(-1)! - seen.at(-2)!).toBe(1000);
    expect(seen.length).toBeLessThan(75);
  });

  it("asks once when the server holds the request", async () => {
    const { run } = await runEndingAfter(0);
    const asked: string[] = [];
    vi.stubGlobal("fetch", async (url: string) => {
      asked.push(url);
      await new Promise((r) => setTimeout(r, 12_000));
      return new Response(JSON.stringify({ id: "r", status: "COMPLETED" }));
    });
    const res = run.wait();
    await vi.advanceTimersByTimeAsync(12_000);
    expect((await res).status).toBe("COMPLETED");
    expect(asked).toHaveLength(1);
    expect(asked[0]).toContain("wait_seconds=20&until=end");
  });

  it("asks without holding after a held request drops, and fails if the server is gone", async () => {
    const { run } = await runEndingAfter(0);
    const asked: string[] = [];
    vi.stubGlobal("fetch", async (url: string) => {
      asked.push(url);
      throw new TypeError("fetch failed");
    });
    const res = run.wait().catch((e) => e);
    await vi.advanceTimersByTimeAsync(1000);
    expect(await res).toBeInstanceOf(ConnectionFailed);
    expect(asked.map((u) => u.includes("wait_seconds"))).toEqual([true, false]);
  });

  it("rejects when aborted instead of asking without pause", async () => {
    const { run, seen } = await runEndingAfter(60_000);
    const stop = new AbortController();
    const res = run.wait({ signal: stop.signal }).catch((e) => e);
    await vi.advanceTimersByTimeAsync(100);
    stop.abort(new Error("stop"));
    expect((await res).message).toBe("stop");
    expect(seen.length).toBeLessThan(6);
  });
});

describe("parseSSE", () => {
  it("reassembles events split across chunks", async () => {
    const enc = new TextEncoder();
    const parts = ['id: 1\ndata: {"sequence":1,"type":"RUN_', 'CREATED"}\n\n: keepalive\n\nid: 2\r\ndata: {"sequence":2,"type":"RUN_STARTED"}\r\n\r\n'];
    const body = new ReadableStream<Uint8Array>({
      start(c) {
        for (const p of parts) c.enqueue(enc.encode(p));
        c.close();
      },
    });
    const got = [];
    for await (const ev of parseSSE(body)) got.push(ev.type);
    expect(got).toEqual(["RUN_CREATED", "RUN_STARTED"]);
  });
});
