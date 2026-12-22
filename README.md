<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/logo-dark.svg">
    <img src="docs/brand/logo-light.svg" alt="Sinuelo" height="72">
  </picture>
</h1>

[![CI](https://github.com/ErnandesCavalheiro/sinuelo/actions/workflows/ci.yml/badge.svg)](https://github.com/ErnandesCavalheiro/sinuelo/actions/workflows/ci.yml) [![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

A durable runtime for AI agents: persistent, recoverable and observable runs, with a Go core, PostgreSQL as the source of truth, and Python and TypeScript SDKs.

> Agents decide what to do. The runtime controls how execution happens, persists progress, and guarantees recoverability within its defined execution boundaries.

In southern Brazil, a *sinuelo* is the tame animal that guides the herd. The logo is the bell of a lead animal.

- Site: [sinuelo.dev](https://sinuelo.dev)
- Architecture decisions: [docs/decisions.md](docs/decisions.md)
- Performance against a plain loop and LangGraph: [docs/comparison.md](docs/comparison.md)

**What's in it:**
- An append-only event journal and a run/step state machine.
- A multi-tenant HTTP API.
- Workers with leases, fencing tokens, heartbeats and crash recovery.
- Real agents on Anthropic (official SDK) and OpenAI, with HTTP tools, retries with backoff, and idempotency keys.
- Python and TypeScript SDKs whose tools run in your own processes.
- Human approvals, reconciliation of steps whose outcome is unknown, resuming after a limit, and live event streaming (SSE), including the model's reply as it is written.
- A chaos harness that kills real processes and verifies the guarantees (see below).
- A CLI to operate runs, readable terminal output and `sinuelo doctor`.
- Prometheus metrics and OpenTelemetry traces.
- A web UI.
- Examples that run without a model key.

## Quickstart

Both paths end with the same server on **http://localhost:8090** (API and web UI), running the `hello` example. It uses a built-in fake model, so no model key is needed.

### With Docker (no Go, no clone)

Needs Docker with Compose, Python 3.11+ and `curl`.

> **Available from the first release.** No runtime release or PyPI package is published yet, so until then use [From source](#from-source).

```sh
mkdir sinuelo-quickstart && cd sinuelo-quickstart
raw=https://raw.githubusercontent.com/ErnandesCavalheiro/sinuelo/main
curl -fsSLO $raw/docker-compose.quickstart.yml
curl -fsSLO $raw/examples/hello/hello.py

docker compose -f docker-compose.quickstart.yml up -d --wait            # Postgres + Sinuelo
docker compose -f docker-compose.quickstart.yml cp sinuelo:/data/.sinuelo .   # the API key, for the SDK

python3 -m venv .venv && .venv/bin/pip install sinuelo                  # Windows: .venv\Scripts\pip
.venv/bin/python hello.py
```

The copy creates `.sinuelo/dev.json` in this folder, where the SDKs look for it. The web UI asks for a key, because requests reach the container from Docker's network and not from its loopback: paste the `api_key` from that file. The `sinuelo` CLI is inside the container:

```sh
docker compose -f docker-compose.quickstart.yml exec sinuelo sinuelo runs list
```

The run lives in Postgres, not in a process. Start `hello.py` again and, while it runs, `kill sinuelo` then `up -d --wait` with the same compose file: the script loses its connection, but `runs list` shows the run finishing where it left off.

This setup is for trying Sinuelo on your machine: it listens on localhost only and uses a default database password. Set `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` in your shell before `up` to run real models. `down` stops it; `down -v` also deletes the data. If you run Docker with `sudo`, the copied key belongs to root: `sudo chown -R "$USER" .sinuelo`.

### From source

Needs Go 1.27.4+, Docker and Python 3.11+.

```sh
git clone https://github.com/ErnandesCavalheiro/sinuelo && cd sinuelo
go install ./cmd/sinuelo           # puts `sinuelo` in $(go env GOPATH)/bin
docker compose up -d --wait        # Postgres 17 on localhost:55432
sinuelo dev                        # API on :8090 + a worker in the same process
```

`go install` puts the binary in `$(go env GOPATH)/bin` (`~/go/bin` by default); that folder must be on your `PATH` for the `sinuelo` commands below to work. Without installing, use `go run ./cmd/sinuelo <command>` from the repo root instead.

In another terminal, from the repo root:

```sh
python3 -m venv .venv && .venv/bin/pip install ./sdk/python   # Windows: .venv\Scripts\pip
.venv/bin/python examples/hello/hello.py                      # a run that survives the server being killed
sinuelo runs list                                             # what is happening
sinuelo runs tail <id>                                        # follow a run live
sinuelo doctor                                                # when something looks wrong
```

Open **http://localhost:8090** for the web UI. It shows live runs, a timeline of every step, and one-click approvals and reconciliation.

`sinuelo dev` applies the migrations, creates a local tenant and saves its API key to `.sinuelo/dev.json`. The CLI and the SDKs find that file on their own, so nothing needs configuring.

In production, split the roles: run `sinuelo server` for the API and as many `sinuelo worker` processes as you need. Create tenants with `sinuelo tenant create --name <name>`. `sinuelo help` lists every command; `sinuelo help env` lists the environment variables.

**API keys.** These commands talk to the database, so they are for the operator:

```sh
sinuelo key create --tenant acme   # another key for an existing tenant, shown once
sinuelo key list                   # id, prefix, tenant, created, revoked; never the key
sinuelo key revoke sk_1a2b3c4      # by id or prefix, when it matches a single key
```

A revoked key is refused from its next request (an event stream already open stays open until it ends). To rotate, create the new key, move your clients to it, then revoke the old one. Keys have no scopes: each one has full access to its tenant.

### Releases

From the first release, binaries for Linux, macOS and Windows (amd64 and arm64) with checksums are attached to the [GitHub releases](https://github.com/ErnandesCavalheiro/sinuelo/releases), the image is at `ghcr.io/ernandescavalheiro/sinuelo`, and `go install github.com/ErnandesCavalheiro/sinuelo/cmd/sinuelo@vX.Y.Z` installs that version. Changes are listed in [CHANGELOG.md](CHANGELOG.md). To run the image before then, build it in a checkout and point the compose file at it: `docker build -t sinuelo:local .`, then `SINUELO_IMAGE=sinuelo:local docker compose -f docker-compose.quickstart.yml up -d --wait`.

### What the terminal shows

Each process writes one line per thing that happened. Each line carries the run's short id and, when you need to act, the command to do it:

```
00:41:37  3e07bef4  closer v1              ▶ started · on worker-1
00:41:37  3e07bef4  model #1               ✓ replied · 812ms · 1.2k→48 tok · $0.0061
00:41:37  3e07bef4  close_account #2       ⏸ needs approval · sinuelo approvals approve ed87fc10
00:41:37  61fa1e6b  get_customer #2        ✓ done · 485ms
00:41:37  61fa1e6b  support v1             ■ completed · 3 steps · $0.0003 · 652ms
```

Outside a terminal (redirected output, a container), the output is JSON, one object per line. Force a format with `SINUELO_LOG_FORMAT=pretty|json`. `SINUELO_LOG_LEVEL=debug` shows internal details, and `NO_COLOR` turns colors off.

### Operating runs from the CLI

| Command | Does |
|---|---|
| `sinuelo runs list [--status suspended] [--agent name]` | lists runs |
| `sinuelo runs show <id>` | steps, cost, error, and what is waiting for you |
| `sinuelo runs tail <id>` | follows a run live (SSE) |
| `sinuelo runs cancel <id>` / `runs resume <id> --max-steps N` | cancels a run / resumes it after a limit |
| `sinuelo approvals` / `approvals approve <id>` / `reject` | pending human decisions (`<id>` is the approval's or its run's) |
| `sinuelo reconcile <run> <step> completed\|failed\|retry` | resolves a step whose outcome is unknown |
| `sinuelo agents` / `sinuelo workers` | registered agents / workers and their health |

Short ids work like in git: the 8 characters shown in the logs, or any unambiguous prefix.

### Using the API directly

```sh
KEY=$(jq -r .api_key .sinuelo/dev.json)
curl -X POST localhost:8090/v1/agents -H "Authorization: Bearer $KEY" \
  -d '{"name":"demo","configuration":{"model":"fake:echo","fake":{"steps":3,"step_delay_ms":500}}}'
curl -X POST localhost:8090/v1/runs -H "Authorization: Bearer $KEY" \
  -d '{"agent_name":"demo","input":{"message":"hi"}}'
```

## Examples

[`examples/`](examples/README.md) has short programs that each show one guarantee, most of them without a model key:
- a human approval;
- a payment that survives crashes without charging twice;
- reconciling a call whose outcome is unknown;
- a pipeline that sleeps through a full shutdown;
- one agent with tools in Python and TypeScript;
- a chat where the person approves actions mid-conversation, in a terminal and on a web page (the reply arrives over SSE).

They use the scripted model `script:<name>`. The agent's configuration carries `"script": [...]`, a list of replies: text and tool calls, which can use `{{message}}` and `{{result}}`. The Nth model call gets the Nth reply. Everything else is the real runtime. The scripted model also works for tests and demos that cost nothing.

## An agent with a model and tools

The worker reads `ANTHROPIC_API_KEY` / `OPENAI_API_KEY`, and optionally `*_BASE_URL`.

```json
{
  "name": "analyst",
  "configuration": {
    "model": "anthropic:claude-opus-5-5",
    "instructions": "You analyze customers.",
    "effort": "medium",
    "tools": [{
      "name": "get_customer",
      "description": "Look up a customer",
      "input_schema": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]},
      "executor": {"type": "http", "url": "https://crm.internal/tools/get_customer", "timeout_ms": 5000,
                   "headers": {"Authorization": "env:CRM_TOKEN"}},
      "idempotent": true
    }]
  }
}
```

- `model` is `provider:model` (`anthropic:…`, `openai:…`, `script:…`, `fake:echo`).
- The tool receives a POST with `{run_id, step_key, idempotency_key, tool, input}` and an `Idempotency-Key` header. Both stay the same on every attempt of the same step.
- Header values written as `env:NAME` are read from the worker's environment, if the operator allows that variable for the tool's host (see [HTTP tool limits](#http-tool-limits)). Secrets never reach the journal.
- Tools are **not idempotent by default**. If the outcome is unknown (timeout, 5xx), the step becomes `UNKNOWN` and the run is suspended for reconciliation instead of being retried blindly. `429`/`503` and refused connections are always retried.
- A definite tool error (4xx) goes back to the model as a `tool_result` with an error, and the run continues.
- Redirects are not followed; use the tool's final URL. A `301`, `302` or `303` counts as an unknown outcome, because it can be the answer to a call that was handled. A `307` or `308` counts as a definite error.
- The cost of each call comes from the price table in `internal/llm`, or from `"pricing": {"input_per_mtok", "output_per_mtok"}` in the configuration (optionally `"cache_write_per_mtok"` and `"cache_read_per_mtok"`). A run with `max_cost` whose Anthropic or OpenAI model has neither is refused.

### MCP tools

The tools of an [MCP](https://modelcontextprotocol.io) server can be an agent's tools. The SDKs list them when the agent is defined, so names and schemas are part of the agent's version; the worker calls them during runs.

```python
tools = await mcp_tools("https://mcp.example.com/mcp",
                        headers={"Authorization": "env:CRM_TOKEN"},
                        only=["orders.get", "orders.refund"],
                        idempotent=["orders.get"], requires_approval=["orders.refund"],
                        prefix="crm_")
agent = Agent(name="support", model="anthropic:claude-opus-5-5", tools=tools)
```

TypeScript: `await mcpTools(url, { headers, only, idempotent, requiresApproval, prefix })`. Each tool is registered as

```json
{"name": "crm_orders_get", "description": "Look up an order", "input_schema": {"type": "object"},
 "executor": {"type": "mcp", "url": "https://mcp.example.com/mcp", "tool": "orders.get",
              "headers": {"Authorization": "env:CRM_TOKEN"}, "timeout_ms": 5000},
 "idempotent": true}
```

- **Transport:** Streamable HTTP only, from both the handshake revisions of the protocol (up to 2025-11-25) and 2026-07-28. There is no stdio: it would let an agent's configuration start processes on the server. To use a stdio server, run it behind an HTTP bridge you control.
- **Guarantees** are those of any tool. A tool is not idempotent unless you list it, whatever the server's annotations say. If the outcome is unknown (timeout or dropped connection after the call was sent, `5xx`, an internal error), a non-idempotent tool goes to reconciliation. A result with `isError` goes back to the model.
- **Idempotency key:** sent in the `Idempotency-Key` header and in `_meta["sinuelo/idempotencyKey"]`. MCP does not define one, so only a server written to use it makes a call safe to repeat.
- **Secrets:** `headers` take only `env:NAME`. To list the tools, your process reads the same variable, or takes `discovery_headers`, which are not registered. The URL is stored in the clear, so the helpers refuse credentials in it.
- **Results:** structured content is the step's output; otherwise the text is. Images, audio and binary resources are replaced by a line with their type and size: the model does not see them and they are not stored.
- The [HTTP tool limits](#http-tool-limits) below apply to MCP servers too.
- **Not supported:** OAuth, stdio, the old HTTP+SSE transport, resources, prompts, sampling, elicitation, MCP tasks and resuming a broken response stream.

### HTTP tool limits

Agents are defined by API clients, but HTTP and MCP tools are called by the worker. What the worker may read and reach is set by the operator, on the worker, and checked every time a tool runs.

```sh
# Which variables tool headers may read, and where each may be sent.
SINUELO_TOOL_ENV="CRM_TOKEN=crm.internal,STRIPE_KEY=api.stripe.com:443"
# Optional: the only hosts HTTP and MCP tools may call.
SINUELO_TOOL_ALLOWED_HOSTS="crm.internal,api.stripe.com"
```

> **Breaking change:** `env:NAME` headers used to read any variable. `SINUELO_TOOL_ENV` is empty by default, so add an entry for each variable your agents use, or those tool calls fail with an error naming the variable.

- Entries are `host` (any port) or `host:port`, matched exactly and ignoring case. There are no wildcards; repeat a variable name to allow several hosts. Invalid syntax stops the worker at startup.
- A listed variable is available to the agents of **every tenant**, for the hosts it is bound to. Only list a variable for a host where that is acceptable.
- An entry does not require TLS. Use `https://` URLs for any tool that receives a secret across a network you do not trust.
- A variable that is not allowed, or allowed but unset, fails the call without sending the request.
- Link-local and cloud metadata addresses (`169.254.0.0/16`, `fe80::/10`, `fd00:ec2::254` and similar) are always refused, checked against the address actually dialled.
- Private networks and `localhost` are reachable by default, for self-hosted tools. **If your tenants are not trusted, set `SINUELO_TOOL_ALLOWED_HOSTS`.**
- With `HTTP_PROXY`/`HTTPS_PROXY`, the proxy resolves names and connects. The worker still refuses names that it can see resolve to a refused address, but the proxy must enforce the same rules.

## Python SDK

The SDK lives in [`sdk/python`](sdk/python); `pip install sinuelo` from its first PyPI release, `pip install ./sdk/python` from a checkout until then. Python tools run in your process. The worker only makes outgoing HTTP calls (long-poll) and opens no port.

```python
from sinuelo import Sinuelo, Agent, tool, ToolContext, PermanentToolError

@tool(idempotent=True)
async def get_customer(customer_id: str) -> dict:
    """Look up a customer in the CRM."""
    return {"id": customer_id, "name": "Carla"}

@tool(requires_approval=True)
async def close_account(ctx: ToolContext, customer_id: str) -> str:
    """Close the customer's account."""
    return "closed"  # ctx.idempotency_key is stable across attempts

support = Agent(name="support", model="anthropic:claude-opus-5-5",
                instructions="You are support.", tools=[get_customer, close_account], max_steps=15)

sinuelo = Sinuelo()          # arguments, SINUELO_API_KEY / SINUELO_URL, or .sinuelo/dev.json
sinuelo.serve(support)       # registers the agent and runs its tools (blocking)
```

In another process:

```python
run = await sinuelo.run(support, "Close account 42", idempotency_key="ticket-4821")
async for event in run.stream(): print(event["type"])
for a in await sinuelo.approvals.list(): await sinuelo.approvals.approve(a, by="ana")
result = await run.wait()
```

`serve()` prints a header (server, agents, tools) and one line per tool call, unless your application has already configured `logging`.

SDK errors are typed: `Unauthorized`, `NotFound`, `Conflict`, `Unavailable`, `ConnectionFailed` and `ConfigError`, all subclasses of `SinueloError`. Each carries a hint on what to do. The package ships type information (`py.typed`).

How tool failures are handled:
- `PermanentToolError` goes back to the model.
- `NotProcessed` is always retried.
- Any other exception is treated as an unknown outcome. It is retried only if `idempotent=True`; otherwise the step becomes `UNKNOWN` and the run is suspended until `sinuelo.runs.reconcile(...)`.

**Parallel tool calls:** when a reply asks for several tools, they run at the same time, up to `max_parallel_tools` (default 10), and the model is called again once all have ended, with the results in the order it asked. Each call keeps its own retries, approval and `UNKNOWN` handling; none of them stops the others. Set `max_parallel_tools=1` (`maxParallelTools: 1`) if your tools depend on order, for example one that creates what the next one reads.

**Rate limits:** when the model provider is rate limited or overloaded (429, 529), the run waits and tries again for up to an hour, holding no worker between attempts, instead of failing after a few. Change it with `rate_limit_max_wait_seconds`; with an explicit `retry` policy and no wait set, the policy's attempts apply.

**Endpoints for tools, approvals and reconciliation:**
- `POST /v1/tasks/poll|{id}/heartbeat|{id}/complete|{id}/fail`: the tool-worker protocol. The poll declares `serves: {"<agent>": ["<tool>"]}`, because tasks are routed by agent and tool. With `max_tasks: N` (a worker's free slots) one poll returns up to N tasks as `{"tasks": [...]}`; each lease starts at once, so ask only for what can start now. Both SDKs do this.
- `GET /v1/approvals` and `POST /v1/runs/{id}/approvals/{aid}`.
- `POST /v1/runs/{id}/steps/{key}/reconcile` and `POST /v1/runs/{id}/resume`.
- `GET /v1/runs/{id}?wait_seconds=20` holds the request until the run ends, up to 30 seconds; with `until=reply`, also until the agent waits for a message.
- `GET /v1/runs/{id}/events` with `Accept: text/event-stream`. With `?deltas=true` it also sends the reply as it is written (below).

**Conversations:** with `conversation=True` (`"conversation": true` in the configuration), one run is a whole conversation. After each reply the run is `WAITING` with reason `message`, holding no worker, for as long as it takes:

```python
run = await client.run(assistant, "Hi")
print(await run.reply())          # waits; an approval along the way pauses it
await run.send("Refund order A-1001")
print(await run.reply())
await run.end()                   # completes with the last reply
```

**Streaming the reply:** `reply_stream()` yields the answer as the model writes it (`for await (const chunk of run.replyStream())` in TypeScript):

```python
text = ""
async for chunk in run.reply_stream():
    text = chunk.text if chunk.reset else text + chunk.text
```

At the end `text` is what `reply()` returns. A reset tells you to replace what you showed: a model call was retried or its worker died, the model started again after using a tool, or the connection dropped. Over HTTP, `?deltas=true` adds `step.delta` and `step.reset` frames to the event stream, without an `id`, and `&from=turn` starts at the latest message. The partial text is never saved: the journal keeps only the complete reply.

Workers ask the model provider for streamed replies. If yours cannot stream, or reports no token usage when it does, set `SINUELO_STREAMING=off` on the worker: replies then arrive whole.

Over HTTP: `POST /v1/runs/{id}/messages {"message": "..."}` (409 unless the agent is waiting for one) and `POST /v1/runs/{id}/end`. The journal records `AGENT_REPLIED`, `MESSAGE_RECEIVED` and `CONVERSATION_ENDED`; the model gets the whole conversation rebuilt from it.

Runs can be created by `agent_name`. Registering an agent with the same configuration does not create a new version.

Complete examples are in [`examples/`](examples).

## TypeScript SDK

[`sdk/typescript`](sdk/typescript) has the same API as the Python SDK:
- tools whose input is a Zod schema: the schema the model sees comes from it, and invalid input goes back to the model without reaching your code;
- `serve()`, `run()`, `wait()`, `stream()` and `replyStream()`;
- approvals and reconciliation;
- typed errors with hints, and the same terminal output.

It needs Node 20+ and has one dependency (Zod).

It is published on npm as [`sinuelo`](https://www.npmjs.com/package/sinuelo): `npm install sinuelo zod`. It runs on Node.js services and workers, not Cloudflare Workers. Run output is arbitrary JSON; validate it in the consuming application before relying on its shape.

The API contract for tenant credentials, idempotent run creation, the outbound Node tool worker protocol, and resumable SSE is documented in [`sdk/typescript/README.md`](sdk/typescript/README.md#saas-run-and-worker-contract). Releases are described in [docs/releasing.md](docs/releasing.md).

```ts
const getCustomer = tool({
  name: "get_customer", description: "Look up a customer by id.",
  input: z.object({ customerId: z.string() }), idempotent: true,
  run: async ({ customerId }, ctx) => crm.get(customerId, { idempotencyKey: ctx.idempotencyKey }),
});
await new Sinuelo().serve(new Agent({ name: "support", model: "anthropic:claude-opus-5-5", tools: [getCustomer] }));
```

## Web UI

The binary itself serves the UI at `/ui/`; the build is embedded. Turn it off with `SINUELO_UI=off`. The UI is independent of the SDKs: it talks only to the public HTTP API, with the same key as any other client.

- **Runs:** a dense table with plain-language status filters (`Needs you`, `Waiting`, ...), an agent filter and find-by-id (press `/`). The URL keeps the filters.
- **Run:**
  - **Header:** a sentence says what is happening now ("Waiting for a tool worker to run close_account", "Sleeping; wakes up in 2h"). When the run needs someone, a card at the top holds the decision: approve or reject, say whether an uncertain call happened, or raise a limit and resume.
  - **Timeline:** a time axis with one bar per attempt. Waits (queue, backoff, sleep, waiting for a person) are drawn differently from work, and long idle gaps are shortened.
  - **Event history:** the journal in plain words, grouped by step.
  - Everything updates live over SSE.
- **Needs you:** everything paused until a person acts, with a counter in the navigation bar.
- **Agents** and **Workers:** versions and configuration; health, load and heartbeats.

Light theme by default, with a dark toggle. With `sinuelo dev`, a page opened on the same machine needs no key; otherwise it asks for an API key, which stays in the browser.

To work on the UI: `cd ui && npm install && npm run dev` starts Vite on :5173, proxying to the API on :8090. `make ui` produces the embedded build.

## Observability

**Metrics.** `GET /metrics` in Prometheus format, on the API port by default. Turn it off with `SINUELO_METRICS=off`.
- **The endpoint is not authenticated by default,** and it covers all tenants: agent and tool names, volumes and cost. If the API port is reachable by anyone who should not see that, use one or both of:
  - `SINUELO_METRICS_ADDR=127.0.0.1:9464` (or a private address): metrics are served only there, **no longer on the API port**. Workers without an API need this to be scraped at all.
  - `SINUELO_METRICS_TOKEN=<secret>`: requires `Authorization: Bearer <secret>` (Prometheus: `authorization.credentials` in the scrape config).
- **Counters** come from the journal: runs started and finished by agent and status; steps by type, name and outcome (including `unknown`); step and run durations; retries; tokens and cost by model; HTTP requests by route.
- **Gauges** read Postgres at scrape time, so every process reports the same value: runs by status, ready runs and how long the oldest has waited, pending approvals, steps to reconcile, queued tool tasks and active workers.

**Traces.** With `OTEL_EXPORTER_OTLP_ENDPOINT` set, each run becomes an OpenTelemetry trace (OTLP/HTTP; the standard `OTEL_*` variables apply).
- The trace id **is** the run id. Spans from different processes (the API, workers, a worker that died midway) land in the same trace with no context propagation, because the journal already says which run each event belongs to.
- Each attempt of each step is a span, with model, tokens and cost in the `gen_ai.*` attributes. Waits for approval are spans too.

## Tests

```sh
go test ./internal/...                                       # unit
go test -count=1 ./tests/integration/...                     # integration (real Postgres, sinuelo_test database)
cd sdk/python && python -m venv .venv && .venv/Scripts/pip install -e ".[dev]"
.venv/Scripts/python -m pytest                               # SDK (unit)
SINUELO_E2E=1 .venv/Scripts/python -m pytest                 # SDK end to end: real binary + fake Anthropic
cd sdk/typescript && npm install && npm test                 # TypeScript SDK (SINUELO_E2E=1 for end to end)
```

## Chaos: proving the guarantees

`cmd/chaos` starts the server, 3 Go workers and 2 tool workers as **separate processes**. It creates runs with random plans of tools: HTTP and worker tools, idempotent or not, plus `sleep`. For a few minutes it:

- kills processes with `kill -9` / `TerminateProcess` (workers, tool workers and the server itself);
- restarts Postgres (`-pg-restart-every`);
- injects failures into the fake model (429, 529) and into the "outside world": 503 with no effect, 500 **after** applying the effect, and a timeout after applying it.

Then it waits for everything to settle. Steps left `UNKNOWN` are reconciled by checking the external system's ledger, as an operator would. Then it verifies that:

- the journal has no gaps, replays without errors and matches the projections (`runs`, `steps`);
- no step completed twice, and no non-idempotent tool applied its effect twice;
- only `RUNNING` runs hold a lease, fencing tokens never go backwards, and no task is orphaned;
- every run finished, and retried creations with an `Idempotency-Key` did not duplicate runs.

```sh
make chaos            # 3 min, 150 runs; exits with 1 on any violation
make chaos-demo       # 30 s, to show it live
make chaos-sabotage   # declares non-idempotent tools as idempotent: the harness MUST catch it
```

CI runs a 60-second session on every pull request and a 10-minute one, with Postgres restarts, every night.

Report from the last run: [`docs/chaos-report.md`](docs/chaos-report.md). The same checker (`internal/chaos`) runs at the end of every integration test.

## Layout

| Path | Contents |
|---|---|
| `cmd/sinuelo` | the single binary (`server`, `worker`, `dev`, `migrate`, `tenant create`, `key`, the operating CLI) |
| `internal/domain` | run/step states and valid transitions |
| `internal/events` | event types and the reducer (journal → state) |
| `internal/store` | Postgres: transactional append + projections, fencing |
| `internal/agent` | the agent interface, the LLM agent (model → tools loop) and the `fake` agent |
| `internal/llm` | Anthropic (official SDK), OpenAI and scripted adapters, error classification, prices |
| `internal/tools` | HTTP and MCP tool executors and failure classification (permanent / not processed / unknown) |
| `internal/retry` | exponential backoff with jitter and `Retry-After` |
| `internal/engine` | runs a leased run: step recovery, the decision loop |
| `internal/worker` | pool, claim, heartbeat, reaper, LISTEN/NOTIFY, shutdown |
| `internal/api` | HTTP API v1, task protocol, SSE |
| `internal/chaos` | invariant checker (journal, projections, leases, tasks) |
| `cmd/chaos` | chaos harness with real processes |
| `ui`, `internal/ui` | web UI (React + Vite) and the handler that serves the embedded build |
| `sdk/python`, `sdk/typescript` | the SDKs: `Agent`, tools, async client and tool worker |
| `examples` | runnable examples, most without a model key |
| `site` | public website (React, prerendered); it reads `docs/`, `CHANGELOG.md` and `examples/README.md` |
| `migrations` | SQL embedded in the binary |

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). To report a vulnerability, see [SECURITY.md](SECURITY.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
