# sinuelo (TypeScript)

TypeScript SDK for [Sinuelo](../../README.md), a durable runtime for AI agents. Define agents and tools here; Sinuelo runs the model loop, keeps every step in Postgres, and carries runs through crashes, retries and human approvals.

Node 20+. One dependency: [Zod](https://zod.dev) (v4), for tool inputs.

## Quickstart

```sh
npm install sinuelo zod
```

[`sinuelo` on npm](https://www.npmjs.com/package/sinuelo) is at 0.1.0. Pin the version in production.

The package requires Node.js 20 or newer. Install and run the Sinuelo server separately: the [quickstart](https://github.com/ErnandesCavalheiro/sinuelo#quickstart) starts one. The SDK uses Node APIs (`node:fs`, `node:os`, `node:crypto`, `process`) and is intended for Node.js applications and tool workers, not Cloudflare Workers or other edge runtimes. `serve()` is an outbound long-polling worker and does not open a port.

To try unreleased changes, run `npm ci && npm pack` in `sdk/typescript` of a checkout and install the generated `.tgz`. Do not use a floating Git branch as a production dependency. Releases are described in [docs/releasing.md](https://github.com/ErnandesCavalheiro/sinuelo/blob/main/docs/releasing.md#typescript-sdk-npm).

```ts
import { Agent, Sinuelo, tool } from "sinuelo";
import { z } from "zod";

const getCustomer = tool({
  name: "get_customer",
  description: "Look up a customer by id.",
  input: z.object({ customerId: z.string() }),
  idempotent: true, // safe to repeat after a crash
  run: async ({ customerId }, ctx) => crm.get(customerId, { idempotencyKey: ctx.idempotencyKey }),
});

const support = new Agent({
  name: "support",
  model: "anthropic:claude-opus-5-5",
  instructions: "You help the support team.",
  tools: [getCustomer],
  maxSteps: 12,
});

const sinuelo = new Sinuelo(); // finds the key `sinuelo dev` saved in .sinuelo/dev.json
await sinuelo.serve(support);   // registers the agent and runs its tools until Ctrl+C
```

In another process:

```ts
const run = await sinuelo.run(support, "Is customer 42 on the pro plan?", { idempotencyKey: "ticket-4821" });
for await (const ev of run.stream()) console.log(ev.type); // live, from the journal
// Or print the reply as the model writes it (`reset`: replace what you showed):
// for await (const chunk of run.replyStream()) text = chunk.reset ? chunk.text : text + chunk.text;
const result = await run.wait();
console.log(result.status, result.text);
```

## Credentials

`new Sinuelo()` looks for, in order: `{ apiKey, url }`, `SINUELO_API_KEY` / `SINUELO_URL`, and `.sinuelo/dev.json` (written by `sinuelo dev`, searched from the current directory upwards). Locally there is nothing to configure.

The API derives tenant identity from the Bearer API key on every request; the SDK does not send a separate tenant id. Keep each tenant's key in that tenant's Node service or worker secret store, use HTTPS outside local development, and never put API keys in agent configuration, run input, tool input, or logs. A key from another tenant cannot read or operate this tenant's agents, runs, approvals, tasks, or events.

## SaaS run and worker contract

- Register an agent with `POST /v1/agents` (the SDK's `register()` does this). The name is unique within a tenant. Re-registering the same configuration keeps its version; a changed configuration creates a new version.
- Create a run with `POST /v1/runs`, supplying exactly one of `agent_id` or `agent_name`, a JSON object `input`, and optional positive `limits`. An input string passed to `run()` becomes `{ message: string }`.
- Send `Idempotency-Key` when a request may be retried after a timeout. Within one tenant, repeating the key returns the original run, including when the retry uses a different body. Use a stable business operation key and do not reuse it for a distinct operation. Keys in different tenants are independent.
- The response's `output` is arbitrary JSON controlled by the agent/model/tools. SDK `RunResult.output` is `unknown`; validate it against the consumer's own Zod schema (for example, `MyOutput.parse(result.output)`) before using it as trusted application data. `text` is only a convenience accessor for a string output or its `text`/`message` field.
- A Node tool worker calls `POST /v1/tasks/poll` with `worker_id`, queues, and `serves: { "agent-name": ["tool-name"] }`. Routing is tenant-scoped and matches both agent and tool. Keep `max_tasks` at or below free execution slots because every returned task is leased immediately. Heartbeat with the task's `fencing_token`; complete or fail with that same token. A stale token is rejected. On a definite failure, report `permanent` or `not_processed`; an ambiguous failure may have caused side effects, so mark tools idempotent only when safe to retry, or reconcile the suspended step after checking the external system. Tool idempotency keys are stable across attempts; pass them to downstream systems.
- Read live events with `GET /v1/runs/{id}/events` and `Accept: text/event-stream`. Every SSE event has `id` equal to its gapless per-run `sequence`; reconnect with `Last-Event-ID` set to the last completely processed sequence (the SDK `stream()` does this automatically). The stream ends once the terminal run has delivered all events. For history without a long-lived connection, use JSON mode with `?after=<sequence>`. With `?deltas=true` the stream also carries `step.delta` and `step.reset` frames, which are not journal events and have no `id`; `replyStream()` handles them.

## Tools

| | Runs in | Use for |
|---|---|---|
| `tool({ ... })` | this process, via `serve()` | your code: databases, internal APIs |
| `httpTool({ ... })` | the Go worker, over HTTP | an HTTP API; `"env:NAME"` header values come from the worker's environment, so secrets never enter runs. The worker must bind the variable to the tool's host in `SINUELO_TOOL_ENV` (`NAME=host[:port],...`; by default none is readable) |
| `await mcpTools(url, { ... })` | the Go worker, over MCP (Streamable HTTP) | the tools of an MCP server, listed when the agent is defined; `headers` take only `"env:NAME"`; `idempotent` and `requiresApproval` take the server's tool names. See [MCP tools](https://github.com/ErnandesCavalheiro/sinuelo#mcp-tools) |
| `sleepTool()` | nowhere: the run is parked in Postgres | letting the model wait minutes or days |

How a failure is treated depends on what you throw:

| Throw | Meaning | Sinuelo |
|---|---|---|
| `PermanentToolError` | the call was rejected | the model sees the error and continues |
| `NotProcessed` | it certainly had no effect | retries |
| anything else | it may have happened | retries only if `idempotent: true`; otherwise the run suspends until someone reconciles it (`sinuelo reconcile`) |

Input that does not match the Zod schema never reaches `run`: the model gets the validation error and can try again.

Calls are routed by agent **and** tool name, so two agents may each have a `close_account` tool with different code.

## People in the loop

```ts
const closeAccount = tool({ name: "close_account", /* ... */ requiresApproval: true, run: ... });

for (const a of await sinuelo.approvals.list()) await sinuelo.approvals.approve(a, { by: "ana" });
await sinuelo.runs.reconcile(runId, stepKey, "completed", { output: { ok: true } });
await run.resume({ max_steps: 30 }); // after a limit
```

The CLI does the same: `sinuelo approvals`, `sinuelo reconcile`, `sinuelo runs resume`.

## Conversations

With `conversation: true`, one run is a whole conversation: after each reply it waits for the next message, holding no worker.

```ts
const run = await sinuelo.run(assistant, "Hi");
console.log(await run.reply());        // an approval along the way pauses it
await run.send("Refund order A-1001");
console.log(await run.reply());
await run.end();                       // completes with the last reply
```

## Errors

Every error is a `SinueloError` with a `hint` saying what to do: `ConfigError`, `ConnectionFailed`, `Unauthorized`, `NotFound`, `Conflict`, `Unavailable` (database down; retry), `WaitTimeout`. API errors carry a stable `code`.

## Worker output

`serve()` prints a banner and one line per tool call on a terminal, and JSON lines elsewhere. `SINUELO_LOG_FORMAT=pretty|json`, `SINUELO_LOG_LEVEL=debug|info|warn|error`, `NO_COLOR`. Pass `{ logger }` to send it to your own logger.

## Tests

```sh
npm test                      # unit
SINUELO_E2E=1 npm test        # end to end: real binary + Postgres + a fake model (needs Go and Docker)
```
