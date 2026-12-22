/**
 * End to end: the real sinuelo binary + Postgres + this SDK, with a fake
 * Anthropic API. Runs when SINUELO_E2E=1 (needs `docker compose up -d` and Go).
 *
 * The fake model is stateless: without a tool_result in the conversation it
 * calls the first tool it was given; with one, it answers with that result.
 */
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { randomUUID } from "node:crypto";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { join, resolve } from "node:path";

import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { z } from "zod";

import { Agent, PermanentToolError, Sinuelo, ToolWorker, mcpTools, tool, type Logger, type Tool } from "../src/index.js";

const ROOT = resolve(import.meta.dirname, "../../..");
const PORT = 8098;
const e2e = process.env.SINUELO_E2E === "1";

let fake: Server;
let proc: ChildProcess;
let key: string;

function fakeAnthropic(): Promise<number> {
  fake = createServer((req, res) => {
    let raw = "";
    req.on("data", (c) => (raw += c));
    req.on("end", () => {
      const body = JSON.parse(raw);
      const last = body.messages.at(-1);
      const results = Array.isArray(last.content) ? last.content.filter((b: any) => b.type === "tool_result") : [];
      let content, stop;
      if (results.length) {
        const r = results[0];
        const text = typeof r.content === "string" ? r.content : r.content.map((c: any) => c.text ?? "").join("");
        content = [{ type: "text", text: `error=${Boolean(r.is_error)} result=${text}` }];
        stop = "end_turn";
      } else {
        const t = body.tools[0];
        content = [{ type: "tool_use", id: "toolu_" + randomUUID().slice(0, 8), name: t.name, input: { customerId: "42" } }];
        stop = "tool_use";
      }
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify({ id: "msg_x", type: "message", role: "assistant", model: body.model, content, stop_reason: stop, stop_sequence: null, usage: { input_tokens: 10, output_tokens: 5 } }));
    });
  });
  return new Promise((ok) => fake.listen(0, "127.0.0.1", () => ok((fake.address() as AddressInfo).port)));
}

beforeAll(async () => {
  if (!e2e) return;
  const fakePort = await fakeAnthropic();
  const exe = join(ROOT, "bin", process.platform === "win32" ? "sinuelo.exe" : "sinuelo");
  execFileSync("go", ["build", "-o", exe, "./cmd/sinuelo"], { cwd: ROOT, stdio: "inherit" });
  const out = execFileSync(exe, ["tenant", "create", "--name", "ts-e2e"], { cwd: ROOT, encoding: "utf8" });
  key = /api_key:\s+(\S+)/.exec(out)![1]!;
  proc = spawn(exe, ["dev"], {
    cwd: ROOT,
    stdio: "ignore",
    env: { ...process.env, SINUELO_HTTP_ADDR: `127.0.0.1:${PORT}`, ANTHROPIC_API_KEY: "test", ANTHROPIC_BASE_URL: `http://127.0.0.1:${fakePort}`, SINUELO_POLL_INTERVAL: "100ms" },
  });
  for (let i = 0; i < 100; i++) {
    try {
      if ((await fetch(`http://127.0.0.1:${PORT}/health`)).ok) return;
    } catch {}
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("sinuelo dev did not start");
}, 120_000);

afterAll(() => {
  proc?.kill();
  fake?.close();
});

const calls: string[] = [];
const quiet: Logger = { log: () => {} };

const getCustomer = tool({
  name: "get_customer",
  description: "Fetch a customer.",
  input: z.object({ customerId: z.string() }),
  idempotent: true,
  run: async ({ customerId }, ctx) => {
    calls.push(ctx.idempotencyKey);
    return { customerId, name: "Carla" };
  },
});

const lookupMissing = tool({
  name: "lookup_missing",
  description: "Always says not found.",
  input: z.object({ customerId: z.string() }),
  run: async ({ customerId }) => {
    throw new PermanentToolError(`customer ${customerId} does not exist`, { code: "not_found" });
  },
});

const wrongArgs = tool({
  name: "wrong_args",
  description: "Expects a number the fake model never sends.",
  input: z.object({ amount: z.number() }),
  run: async () => "never",
});

const closeAccount = tool({
  name: "close_account",
  description: "Close an account.",
  input: z.object({ customerId: z.string() }),
  requiresApproval: true,
  run: ({ customerId }) => {
    calls.push("closed:" + customerId);
    return "closed";
  },
});

const agent = (name: string, t: Tool<any, any>) => new Agent({ name: `${name}-${randomUUID().slice(0, 6)}`, model: "anthropic:claude-opus-5-5", tools: [t], maxSteps: 10 });

async function withWorker<T>(agents: Agent[], body: (s: Sinuelo) => Promise<T>): Promise<T> {
  const s = new Sinuelo({ apiKey: key, url: `http://127.0.0.1:${PORT}` });
  const w = new ToolWorker(s, agents, { heartbeatSeconds: 1, logger: quiet });
  const running = w.run();
  try {
    return await body(s);
  } finally {
    w.stop();
    await running;
  }
}

describe.skipIf(!e2e)("e2e", () => {
  it("runs a TypeScript tool and streams the journal", async () => {
    const a = agent("roundtrip", getCustomer);
    await withWorker([a], async (s) => {
      const run = await s.run(a, "who is customer 42?", { idempotencyKey: "ts-" + randomUUID() });
      const res = await run.wait({ pollMs: 200, timeoutMs: 30_000 });
      expect(res.status, JSON.stringify(res.data)).toBe("COMPLETED");
      expect(res.text).toContain("Carla");
      const step = (await run.steps()).find((st) => st.type === "TOOL_CALL")!;
      expect(calls.at(-1)).toBe(`${run.id}:${step.step_key}`);
      const types: string[] = [];
      for await (const ev of run.stream()) types.push(ev.type);
      expect(types[0]).toBe("RUN_CREATED");
      expect(types.at(-1)).toBe("RUN_COMPLETED");
      expect(types).toContain("RUN_WAITING");
    });
  });

  it("returns the same run for the same idempotency key", async () => {
    const a = agent("idem", getCustomer);
    await withWorker([a], async (s) => {
      const k = "same-" + randomUUID();
      const [r1, r2] = [await s.run(a, "hi", { idempotencyKey: k }), await s.run(a, "hi", { idempotencyKey: k })];
      expect(r1.id).toBe(r2.id);
      await r1.wait({ pollMs: 200, timeoutMs: 30_000 });
    });
  });

  it("sends permanent errors and invalid input back to the model", async () => {
    const a = agent("perm", lookupMissing);
    const b = agent("badargs", wrongArgs);
    await withWorker([a, b], async (s) => {
      const r1 = await (await s.run(a, "find 42")).wait({ pollMs: 200, timeoutMs: 30_000 });
      expect(r1.status).toBe("COMPLETED");
      expect(r1.text).toMatch(/error=true.*does not exist/);
      const r2 = await (await s.run(b, "pay")).wait({ pollMs: 200, timeoutMs: 30_000 });
      expect(r2.status).toBe("COMPLETED");
      expect(r2.text).toMatch(/error=true.*invalid input for wrong_args/);
    });
  });

  it("runs a tool of an MCP server, with no tool worker", async () => {
    // A server without the handshake, with one tool.
    const mcp = createServer((req, res) => {
      let raw = "";
      req.on("data", (c) => (raw += c));
      req.on("end", () => {
        const body = JSON.parse(raw);
        if (body.method === "initialize") return res.writeHead(400).end();
        const result =
          body.method === "tools/list"
            ? { tools: [{ name: "crm.get", inputSchema: { type: "object" } }] }
            : { content: [{ type: "text", text: `${req.headers.authorization} ${body.params.arguments.customerId} ${body.params._meta["sinuelo/idempotencyKey"]}` }] };
        res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ jsonrpc: "2.0", id: body.id, result }));
      });
    });
    await new Promise<void>((ok) => mcp.listen(0, "127.0.0.1", ok));
    try {
      const tools = await mcpTools(`http://127.0.0.1:${(mcp.address() as AddressInfo).port}/mcp`, { publicHeaders: { Authorization: "public" } });
      const s = new Sinuelo({ apiKey: key, url: `http://127.0.0.1:${PORT}` });
      const run = await s.run(agent("mcp", tools[0]!), "who is customer 42?");
      const res = await run.wait({ pollMs: 200, timeoutMs: 30_000 });
      expect(res.status, JSON.stringify(res.data)).toBe("COMPLETED");
      const step = (await run.steps()).find((st) => st.type === "TOOL_CALL")!;
      expect(res.text).toContain(`public 42 ${run.id}:${step.step_key}`);
    } finally {
      mcp.close();
    }
  });

  for (const approve of [true, false]) {
    it(`waits for a person (${approve ? "approve" : "reject"})`, async () => {
      const a = agent("approval", closeAccount);
      await withWorker([a], async (s) => {
        const run = await s.run(a, "close 42");
        for (let i = 0; i < 100 && run.status !== "SUSPENDED"; i++) {
          await run.refresh();
          await new Promise((r) => setTimeout(r, 100));
        }
        expect(run.data.suspend_reason).toBe("approval_required");
        const pending = await s.approvals.list({ runId: run.id });
        expect(pending.map((p) => p.tool)).toEqual(["close_account"]);
        const before = calls.length;
        if (approve) await s.approvals.approve(pending[0]!, { comment: "ok", by: "tester" });
        else await s.approvals.reject(pending[0]!.id, { comment: "no way", by: "tester" });
        const res = await run.wait({ pollMs: 200, timeoutMs: 30_000 });
        expect(res.status).toBe("COMPLETED");
        if (approve) expect(calls.slice(before)).toEqual(["closed:42"]);
        else {
          expect(calls.slice(before)).toEqual([]);
          expect(res.text).toContain("no way");
        }
      });
    });
  }

  it("cancels a run", async () => {
    const a = agent("cancel", closeAccount);
    await withWorker([a], async (s) => {
      const run = await s.run(a, "close 42");
      await new Promise((r) => setTimeout(r, 1000));
      await run.cancel("changed my mind");
      expect((await run.wait({ pollMs: 200, timeoutMs: 30_000 })).status).toBe("CANCELLED");
    });
  });

  it("streams a reply as it is written", async () => {
    const story = "one two three four five six seven eight nine ten";
    const a = new Agent({
      name: `stream-${randomUUID().slice(0, 6)}`,
      model: "script:stream",
      conversation: true,
      extra: { script: [{ text: story, delay_ms: 200, chunk_delay_ms: 80 }, { text: "bye now", delay_ms: 100, chunk_delay_ms: 80 }] },
    });
    const s = new Sinuelo({ apiKey: key, url: `http://127.0.0.1:${PORT}` });
    const run = await s.run(a, "hi");
    const read = async () => {
      let text = "";
      let chunks = 0;
      for await (const chunk of run.replyStream()) {
        text = chunk.reset ? chunk.text : text + chunk.text;
        chunks++;
      }
      return { text, chunks };
    };
    const first = await read();
    expect(first.text).toBe(story);
    expect(first.chunks).toBeGreaterThan(1);
    expect(run.awaitingMessage).toBe(true);
    await run.send("more");
    expect((await read()).text).toBe("bye now");
    await run.end();
  });
});
