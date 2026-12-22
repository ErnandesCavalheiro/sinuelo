/** mcpTools against a fake MCP server in this process. */
import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { ConfigError, McpError, mcpTools, type McpOptions } from "../src/index.js";
import { toolName } from "../src/mcp.js";

const PAGES = [
  [
    {
      name: "files.read",
      description: "Read a file",
      inputSchema: { $schema: "https://json-schema.org/draft/2020-12/schema", type: "object", properties: { q: { type: "string" } } },
      annotations: { readOnlyHint: true, idempotentHint: true },
    },
  ],
  [
    { name: "delete", title: "Delete it", inputSchema: { type: "object" } },
    { name: "research", inputSchema: { type: "object" }, execution: { taskSupport: "required" } },
  ],
];

let server: Server;
let url: string;
let modern = false;
let sse = false;
let expire = 0;
let log: { method: string; headers: IncomingHttpHeaders; params: any }[] = [];

beforeAll(async () => {
  server = createServer((req, res) => {
    let raw = "";
    req.on("data", (c) => (raw += c));
    req.on("end", () => {
      const body = raw ? JSON.parse(raw) : { method: req.method };
      log.push({ method: body.method, headers: req.headers, params: body.params });
      const send = (status: number, text = "", headers: Record<string, string> = {}) => res.writeHead(status, headers).end(text);
      const reply = (result: unknown, headers: Record<string, string> = {}) => {
        const msg = JSON.stringify({ jsonrpc: "2.0", id: body.id, result });
        if (!sse) return send(200, msg, { "Content-Type": "application/json", ...headers });
        const ping = JSON.stringify({ jsonrpc: "2.0", id: body.id, method: "ping" });
        send(200, `: hi\r\n\r\ndata: ${ping}\r\n\r\nid: 1\ndata: ${msg}\n\n`, { "Content-Type": "text/event-stream", ...headers });
      };
      if (req.method === "DELETE") return send(200);
      if (req.headers.authorization !== "Bearer real") return send(401);
      if (body.method === "initialize") {
        if (modern) return send(400);
        return reply({ protocolVersion: "2025-06-18", capabilities: {} }, { "Mcp-Session-Id": `s${log.length}` });
      }
      if (body.method === "notifications/initialized") return send(202);
      if (expire > 0) {
        expire--;
        return send(404);
      }
      const page = Number(body.params.cursor ?? 0);
      reply({ tools: PAGES[page], ...(page + 1 < PAGES.length ? { nextCursor: String(page + 1) } : {}) });
    });
  });
  await new Promise<void>((ok) => server.listen(0, "127.0.0.1", ok));
  url = `http://127.0.0.1:${(server.address() as AddressInfo).port}/mcp`;
});

afterAll(() => {
  server.close();
  vi.unstubAllEnvs();
});

beforeEach(() => {
  [modern, sse, expire, log] = [false, false, 0, []];
  vi.stubEnv("MCP_TOKEN", "Bearer real");
});

const auth = { Authorization: "env:MCP_TOKEN" };

describe("mcpTools", () => {
  for (const [m, s] of [[false, false], [false, true], [true, false], [true, true]] as const) {
    it(`lists every page (modern=${m}, sse=${s})`, async () => {
      [modern, sse] = [m, s];
      const [read, del] = await mcpTools(url, { headers: auth, publicHeaders: { "X-Team": "a" }, prefix: "fs_", requiresApproval: ["delete"], timeoutMs: 5000 });
      expect(read!.config()).toEqual({
        name: "fs_files_read",
        description: "Read a file",
        input_schema: { type: "object", properties: { q: { type: "string" } } },
        executor: { type: "mcp", url, tool: "files.read", timeout_ms: 5000, headers: { "X-Team": "a", Authorization: "env:MCP_TOKEN" } },
        idempotent: false, // whatever the server's annotations say
      });
      expect(del!.description).toBe("Delete it");
      expect(del!.config().requires_approval).toBe(true);
      expect(del!.local).toBe(false);
      expect(JSON.stringify([read!.config(), del!.config()])).not.toContain("Bearer real");
      const methods = log.map((r) => r.method);
      if (m) {
        expect(methods).toEqual(["initialize", "tools/list", "tools/list"]);
        expect(log.at(-1)!.headers).toMatchObject({ "mcp-protocol-version": "2026-07-28", "mcp-method": "tools/list" });
        expect(log.at(-1)!.params._meta["io.modelcontextprotocol/protocolVersion"]).toBe("2026-07-28");
      } else {
        expect(methods).toEqual(["initialize", "notifications/initialized", "tools/list", "tools/list", "DELETE"]);
      }
    });
  }

  it("starts again when the session expired", async () => {
    expire = 1;
    const tools = await mcpTools(url, { headers: auth, only: ["delete"], idempotent: ["delete"] });
    expect(tools.map((t) => [t.name, t.config().idempotent])).toEqual([["delete", true]]);
    expect(log.filter((r) => r.method === "initialize")).toHaveLength(2);
    expire = 2;
    await expect(mcpTools(url, { headers: auth })).rejects.toThrow("two sessions");
  });

  it("does not register discovery headers", async () => {
    vi.stubEnv("MCP_TOKEN", "");
    await expect(mcpTools(url, { headers: auth })).rejects.toThrow(McpError);
    const tools = await mcpTools(url, { headers: auth, discoveryHeaders: { Authorization: "Bearer real" } });
    expect(JSON.stringify(tools.map((t) => t.config()))).not.toContain("Bearer real");
  });

  it("refuses what would store a secret", async () => {
    const bad: McpOptions[] = [{ headers: { Authorization: "Bearer real" } }, { publicHeaders: { A: "env:MCP_TOKEN" } }, { headers: auth, publicHeaders: { authorization: "x" } }];
    for (const opts of bad) {
      const e = await mcpTools(url, opts).catch((e: Error) => e);
      expect(e).toBeInstanceOf(ConfigError);
      expect((e as Error).message).not.toContain("Bearer real");
    }
    for (const url of ["http://user:pw@host/mcp", "https://host/mcp?apiKey=abc", "ftp://host"]) {
      await expect(mcpTools(url)).rejects.toThrow(ConfigError);
    }
    expect(log).toEqual([]);
  });

  it("requires the named tools to exist", async () => {
    for (const opts of [{ only: ["nope"] }, { requiresApproval: ["Delete"] }, { only: ["delete"], idempotent: ["files.read"] }]) {
      await expect(mcpTools(url, { headers: auth, ...opts })).rejects.toThrow(ConfigError);
    }
  });

  it("makes names the models accept", () => {
    // The Python SDK checks the same values.
    expect(toolName("admin.tools/list é")).toBe("admin_tools_list__");
    expect(toolName("a".repeat(64))).toBe("a".repeat(64));
    expect(toolName("a".repeat(65))).toBe("a".repeat(55) + "_635361c4");
  });
});
