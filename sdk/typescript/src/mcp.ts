/**
 * Tools of an MCP server (Model Context Protocol) as Sinuelo tools.
 *
 * `mcpTools` lists a server's tools once, here, when the agent is defined, so
 * that the names and schemas are part of the agent's version. The Go worker
 * makes the calls; this process only needs to be able to list them.
 */
import { createHash } from "node:crypto";

import { ConfigError, McpError } from "./errors.js";
import { Tool, type RetryPolicy } from "./tools.js";

const VERSION = "2026-07-28"; // the revision without a handshake
const LEGACY_VERSION = "2025-11-25"; // what initialize asks for
const CLIENT = { name: "sinuelo", version: "1" };
const MAX_PAGES = 100;
const SECRET_PARAM = /key|token|secret|passw|auth|credential|sig/i;

export interface McpOptions {
  /**
   * For secrets. Each value must be `"env:NAME"`: that text is registered with
   * the agent, and the Go worker reads the variable (bind it to the server's
   * host in SINUELO_TOOL_ENV). To list the tools, this process reads the same
   * variable from its own environment, or takes `discoveryHeaders`.
   */
  headers?: Record<string, string>;
  /** Registered as they are, readable by anyone who can read the agent. */
  publicHeaders?: Record<string, string>;
  /** Real values used only here, to list the tools. Never registered. */
  discoveryHeaders?: Record<string, string>;
  /** Server tool names to keep. Default: all. */
  only?: string[];
  /**
   * Server tool names that are safe to repeat. Tools are not idempotent unless
   * listed: what the server says about them (`annotations`) is ignored.
   */
  idempotent?: string[];
  /** Server tool names that a person must approve. */
  requiresApproval?: string[];
  /** Goes before each name, to tell two servers apart. */
  prefix?: string;
  timeoutMs?: number;
  retry?: RetryPolicy;
}

interface McpTool {
  name: string;
  title?: string;
  description?: string;
  inputSchema?: Record<string, unknown>;
  execution?: { taskSupport?: string };
}

/** List the tools of an MCP server (Streamable HTTP) as Sinuelo tools. */
export async function mcpTools(url: string, opts: McpOptions = {}): Promise<Tool[]> {
  const headers = opts.headers ?? {};
  const publicHeaders = opts.publicHeaders ?? {};
  checkUrl(url);
  const send = { ...publicHeaders, ...resolve(headers), ...opts.discoveryHeaders };
  const names = [...Object.keys(headers), ...Object.keys(publicHeaders)];
  if (new Set(names.map((n) => n.toLowerCase())).size !== names.length) {
    throw new ConfigError("a header is in both headers and publicHeaders");
  }
  for (const [k, v] of Object.entries(publicHeaders)) {
    if (v.startsWith("env:")) throw new ConfigError(`publicHeaders["${k}"] reads a variable; put it in headers`);
  }

  // Tools that only run as MCP tasks cannot be called by the worker.
  const callable = (await listTools(url, send)).filter((t) => t.execution?.taskSupport !== "required");
  const listed = new Map(callable.map((t) => [t.name, t]));
  const selected = [...listed.keys()].filter((n) => opts.only?.includes(n) ?? true);
  // A misspelled name must not silently leave a tool without its approval.
  for (const arg of ["only", "idempotent", "requiresApproval"] as const) {
    const missing = (opts[arg] ?? []).filter((n) => !selected.includes(n));
    if (missing.length) {
      throw new ConfigError(`${arg}: no such tool ${missing.join(", ")}`, `the server has: ${[...listed.keys()].join(", ") || "no tools"}`);
    }
  }

  const out = new Map<string, Tool>();
  const originals = new Map<string, string>();
  for (const original of selected) {
    const t = listed.get(original)!;
    const name = toolName((opts.prefix ?? "") + original);
    if (originals.has(name)) {
      throw new ConfigError(`MCP tools "${originals.get(name)}" and "${original}" are both named "${name}"; leave one out with only`);
    }
    originals.set(name, original);
    const schema: Record<string, unknown> = { type: "object", ...t.inputSchema };
    delete schema.$schema;
    if (schema.type !== "object") {
      throw new ConfigError(`MCP tool "${original}" takes ${JSON.stringify(schema.type)}, not an object; leave it out with only`);
    }
    const executor: Record<string, unknown> = { type: "mcp", url, tool: original };
    if (names.length) executor.headers = { ...publicHeaders, ...headers };
    if (opts.timeoutMs) executor.timeout_ms = opts.timeoutMs;
    out.set(
      name,
      new Tool(name, t.description || t.title || original, schema, {
        idempotent: opts.idempotent?.includes(original),
        requiresApproval: opts.requiresApproval?.includes(original),
        retry: opts.retry,
        executor,
      }),
    );
  }
  return [...out.values()];
}

/** The URL is stored with the agent in the clear. */
function checkUrl(url: string): void {
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    throw new ConfigError("the MCP server url is not a URL");
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") throw new ConfigError("the MCP server url must start with http:// or https://");
  if (u.username || u.password || [...u.searchParams.keys()].some((k) => SECRET_PARAM.test(k))) {
    throw new ConfigError(
      "the MCP server url carries a credential, which would be stored with the agent",
      'send it as a header: headers: { Authorization: "env:NAME" }',
    );
  }
}

/** The values of the env:NAME headers in this process, where it has them. */
function resolve(headers: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [key, value] of Object.entries(headers)) {
    // The value is not echoed: it is probably a secret.
    if (!value.startsWith("env:")) {
      throw new ConfigError(`headers["${key}"] must be "env:NAME", so that no secret is stored with the agent`, "a value that is not secret goes in publicHeaders");
    }
    const found = process.env[value.slice(4)];
    if (found) out[key] = found;
  }
  return out;
}

/** A name that Sinuelo and the model providers accept: [a-zA-Z0-9_-]{1,64}. */
export function toolName(name: string): string {
  const clean = name.replace(/[^a-zA-Z0-9_-]/gu, "_");
  if (clean.length <= 64) return clean;
  return `${clean.slice(0, 55)}_${createHash("sha256").update(name).digest("hex").slice(0, 8)}`;
}

class SessionExpired extends Error {}

interface Reply {
  id?: unknown;
  method?: string;
  result?: Record<string, unknown>;
  error?: { code?: number; message?: string };
}

/** One session with a server, to list its tools. */
class Server {
  private headers: Record<string, string> = {};
  private modern = false;
  private ids = 0;

  constructor(
    private url: string,
    private base: Record<string, string>,
  ) {}

  async open(): Promise<void> {
    const [res, reply] = await this.post("initialize", { protocolVersion: LEGACY_VERSION, capabilities: {}, clientInfo: CLIENT });
    const code = reply?.error?.code;
    // A server without the handshake rejects it.
    if ([400, 404, 405].includes(res.status) || code === -32601 || code === -32022) {
      this.modern = true;
      return;
    }
    this.headers["MCP-Protocol-Version"] = String(result(res, reply).protocolVersion);
    const session = res.headers.get("mcp-session-id");
    if (session) this.headers["Mcp-Session-Id"] = session;
    await this.post("notifications/initialized", undefined, true);
  }

  async listTools(): Promise<McpTool[]> {
    const tools: McpTool[] = [];
    let cursor: unknown;
    for (let page = 0; page < MAX_PAGES; page++) {
      const params: Record<string, unknown> = cursor === undefined ? {} : { cursor };
      if (this.modern) {
        params._meta = {
          "io.modelcontextprotocol/protocolVersion": VERSION,
          "io.modelcontextprotocol/clientCapabilities": {},
          "io.modelcontextprotocol/clientInfo": CLIENT,
        };
      }
      const r = result(...(await this.post("tools/list", params)));
      tools.push(...((r.tools as McpTool[] | undefined) ?? []));
      cursor = r.nextCursor || undefined;
      if (cursor === undefined) return tools;
    }
    throw new McpError(`the MCP server's tool list has more than ${MAX_PAGES} pages`);
  }

  async close(): Promise<void> {
    if (!this.headers["Mcp-Session-Id"]) return;
    await this.fetch("DELETE").then(
      (res) => res.body?.cancel(),
      () => {},
    );
  }

  private fetch(method: string, body?: string, extra: Record<string, string> = {}): Promise<Response> {
    return fetch(this.url, {
      method,
      body,
      headers: { ...this.base, ...this.headers, ...extra },
      // Redirects are not followed: the headers would go to another server.
      redirect: "manual",
      signal: AbortSignal.timeout(30_000),
    });
  }

  private async post(method: string, params: unknown, notification = false): Promise<[Response, Reply | undefined]> {
    const id = notification ? undefined : ++this.ids;
    const extra: Record<string, string> = { "Content-Type": "application/json", Accept: "application/json, text/event-stream" };
    if (this.modern) Object.assign(extra, { "MCP-Protocol-Version": VERSION, "Mcp-Method": method });
    const res = await this.fetch("POST", JSON.stringify({ jsonrpc: "2.0", id, method, params }), extra);
    if (res.status === 404 && this.headers["Mcp-Session-Id"]) {
      await res.body?.cancel();
      throw new SessionExpired();
    }
    if (!notification && res.ok && res.headers.get("content-type")?.startsWith("text/event-stream")) {
      return [res, await fromStream(res, id)];
    }
    return [res, decode(await res.text())];
  }
}

/** The reply to request `id` in an SSE stream; server requests and notifications are skipped. */
async function fromStream(res: Response, id: unknown): Promise<Reply | undefined> {
  let buffer = "";
  let data: string[] = [];
  for await (const chunk of res.body!.pipeThrough(new TextDecoderStream())) {
    const lines = (buffer + chunk).split("\n");
    buffer = lines.pop()!;
    for (let line of lines) {
      line = line.replace(/\r$/, "");
      if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""));
      else if (!line && data.length) {
        const reply = decode(data.join("\n"));
        data = [];
        // Leaving the loop cancels the stream.
        if (reply && reply.method === undefined && reply.id === id) return reply;
      }
    }
  }
  return undefined;
}

function decode(raw: string): Reply | undefined {
  try {
    const v = JSON.parse(raw) as Reply;
    return v && typeof v === "object" && ("result" in v || "error" in v || "method" in v) ? v : undefined;
  } catch {
    return undefined;
  }
}

function result(res: Response, reply: Reply | undefined): Record<string, unknown> {
  if (res.status >= 300 && res.status < 400) throw new McpError(`the MCP server answered ${res.status}, a redirect; use its final URL`);
  if (reply?.error) throw new McpError(`the MCP server answered: ${reply.error.message}`);
  if (!res.ok) {
    throw new McpError(`the MCP server answered ${res.status}`, res.status === 401 || res.status === 403 ? "check headers / discoveryHeaders" : undefined);
  }
  if (!reply?.result) throw new McpError("the URL did not answer like an MCP server (Streamable HTTP)");
  return reply.result;
}

async function listTools(url: string, headers: Record<string, string>): Promise<McpTool[]> {
  for (let again = false; ; again = true) {
    const server = new Server(url, headers);
    try {
      await server.open();
      const tools = await server.listTools();
      await server.close();
      return tools;
    } catch (e) {
      if (e instanceof SessionExpired) {
        if (again) throw new McpError("the MCP server dropped two sessions in a row");
        continue;
      }
      if (e instanceof McpError) throw e;
      const code = (e as { cause?: { code?: string } }).cause?.code;
      throw new McpError(`can't reach the MCP server (${code ?? (e as Error).name})`);
    }
  }
}
