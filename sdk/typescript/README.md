# sinuelo (TypeScript)

TypeScript SDK for [Sinuelo](../../README.md), a durable runtime for AI agents. Define agents and tools here; Sinuelo runs the model loop, keeps every step in Postgres, and carries runs through crashes, retries and human approvals.

Node 20+. One dependency: [Zod](https://zod.dev) (v4), for tool inputs.

## Quickstart

```sh
docker compose up -d && sinuelo dev     # the runtime, in the repo root
npm install sinuelo zod
```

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
const result = await run.wait();
console.log(result.status, result.text);
```

## Credentials

`new Sinuelo()` looks for, in order: `{ apiKey, url }`, `SINUELO_API_KEY` / `SINUELO_URL`, and `.sinuelo/dev.json` (written by `sinuelo dev`, searched from the current directory upwards). Locally there is nothing to configure.

## Tools

| | Runs in | Use for |
|---|---|---|
| `tool({ ... })` | this process, via `serve()` | your code: databases, internal APIs |
| `httpTool({ ... })` | the Go worker, over HTTP | an HTTP API; `"env:NAME"` header values come from the worker's environment, so secrets never enter runs |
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
