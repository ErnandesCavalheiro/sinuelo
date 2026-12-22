# Sinuelo — Architecture Decisions (v1)

Complements the "Durable Agent Runtime v1.0" spec. Where they conflict, this document wins.
Status: decided, subject to adjustment after failure testing.

---

## D1. Execution model: the loop in Go, tools outside

- The **agent loop runs in the Go workers**. An agent is **defined by configuration** (`model`, `instructions`, `tools`, `limits`) and versioned in `agents`.
- Each run keeps a **snapshot** of the agent's configuration (`runs.agent_snapshot JSONB`).
- **LLM:** adapters in Go (`internal/llm`): `anthropic`, `openai` and `fake`; the last one is deterministic and used in tests.
- **Tools** run outside the Go worker, through two kinds of executor:
  - `python`: tool workers in the Python SDK long-poll `/v1/tasks/poll`, run the tool and answer on `/v1/tasks/{id}/complete|fail`.
  - `http`: a webhook that the Go worker calls itself, with a timeout.
- When the LLM asks for a `python` tool, the Go worker creates a `TOOL_CALL` step (`READY`), writes the event, puts the run in `WAITING` (internal) and **releases the lease**. The tool's result produces a `TOOL_CALL_COMPLETED` event and the run becomes eligible again.
- Out of the MVP: agents with their own loop (LangGraph etc.). They may come later as a `custom` agent type.

## D2. State: event sourcing

- `run_events` is the source of truth. `runs` and `steps` are **projections updated in the same transaction** as the event append.
- The reducer `internal/events.Reduce(events) -> RunState` is pure and covered by property tests: the projection must always equal `Reduce(journal)`.
- The LLM message history is derived from the `MODEL_CALL_COMPLETED` and `TOOL_CALL_COMPLETED` events, with no separate copy.
- User code is never replayed, so there is no determinism requirement.

## D3. States

Run: `PENDING → RUNNING → {WAITING, SUSPENDED, COMPLETED, FAILED, CANCELLED}`.
- `WAITING` (internal) waits for a tool, a retry or a timer. The runtime reactivates it automatically.
- `SUSPENDED` waits for a human (an approval, an exceeded budget, an auth error, repeated worker errors).
- `WAITING|SUSPENDED → PENDING` when the expected event arrives. The run goes back to the queue instead of straight to RUNNING.

Step: `PENDING, READY, RUNNING, RETRYING, COMPLETED, FAILED, CANCELLED, UNKNOWN`.
- **`UNKNOWN`**: the operation may have happened externally without confirmation (see D5).

Transitions are validated in Go and by `CHECK` constraints.

## D4. Queue, leases and fencing

- A single `runs` table is the queue: `status='PENDING' AND available_at <= now()` with `FOR UPDATE SKIP LOCKED`.
- **The lease lives on the run's own row** (`lease_owner`, `lease_expires_at`, `fencing_token BIGINT`). This removes a separate `leases` table and the races between it and `runs`.
- A claim increments `fencing_token` in the same transaction.
- **Every write** by a worker uses `WHERE id=$1 AND fencing_token=$2`. If 0 rows are affected, the worker has lost the lease and aborts without writing.
- The reaper (a goroutine in every worker, with `pg_try_advisory_lock` to elect one) returns `RUNNING` runs with an expired lease to `PENDING` and emits `RUN_RECOVERED`.
- Tool tasks use the same mechanism in the `tasks` table, with their own lease, fencing token and attempt count.
- Initial parameters: 30s lease, 10s heartbeat, 500ms poll backing off to 5s, concurrency 10 (now 100, see [Runs per worker](#runs-per-worker-and-waiting-for-a-run)).
- `LISTEN/NOTIFY` wakes idle workers, with polling kept as a fallback.

## D5. Idempotency and uncertainty

- `idempotency_key = "{run_id}:{step_key}"`. The `step_key` is deterministic: `llm:{n}` and `tool:{n}:{tool_call_id}`.
- Before an external operation, the worker writes `STEP_STARTED`. Afterwards, it writes the result.
- On recovery, a `RUNNING` step with no result is handled like this:
  - **LLM**: repeat the call. The duplicate cost is accepted and recorded as a `DUPLICATE_SUSPECTED` event.
  - **Tool with `idempotent: true`**: repeat it with the same idempotency key, sent in the `Idempotency-Key` header or in `ctx.idempotency_key`.
  - **Non-idempotent tool**: the step becomes `UNKNOWN`, the run becomes `SUSPENDED` with the reason `reconciliation_required`, and only a human decides (`retry`, `mark_completed` with an output, `fail`).
- A tool is **non-idempotent by default**, which is the safe choice.

## D6. Retries and timeouts

- Retries are **always per step**, never for the whole run. A retry schedules `available_at` instead of sleeping in the worker.
- Exponential backoff with jitter: at most 5 attempts, 1s initial, 30s maximum, multiplier 2, jitter 0.2. The policy is configurable per tool and per agent.
- Error classification follows the table in section 9 of the spec. `429` honors `Retry-After`.
- A rate limited or overloaded model provider is waited for by time instead of attempts: see "Waiting out the provider".
- Timeouts have a default per step (LLM 120s, tool 60s) and, when set, per run (`max_duration`; the planned 24h default is not implemented).

## D7. Limits

`max_steps` (the planned default of 25 is not implemented: unset means no limit), `max_cost` (USD, computed from a per-model price table in the config) and `max_duration`.
When a limit is exceeded, the run becomes `SUSPENDED` with the reason `limit_exceeded`. The user can raise the limit and resume, or cancel.

## D8. Human-in-the-loop and timers

- A tool with `requires_approval: true` creates a record in `approvals` before running and leaves the run `SUSPENDED`.
- `POST /v1/runs/{id}/approvals/{aid}` with `{decision: approve|reject, comment}`. A rejection becomes a tool result for the LLM, not an error.
- Timer/sleep: a built-in `sleep(seconds)` tool leaves the run `WAITING` with `available_at = now()+s`. No worker is blocked.

## D9. Cancellation

Cooperative. `POST /cancel` writes `cancel_requested_at`. The worker checks it on every heartbeat and between steps, cancels the `context` of the LLM call in progress and emits `RUN_CANCELLED`. A `PENDING`, `WAITING` or `SUSPENDED` run is cancelled immediately.

## D10. Multi-tenancy and auth

- `tenant_id UUID NOT NULL` on every table from migration 001. Every query filters by tenant.
- API key auth: an `Authorization: Bearer sk_...` header, stored as a SHA-256 hash in `api_keys` (with a visible prefix).
- Keys are created, listed and revoked by the operator with `sinuelo key`, against the database. The HTTP API has no key management, so a leaked key cannot mint or revoke keys. A key is revoked by setting `revoked_at`, which authentication reads on every request; an event stream already open is not cut. Keys have no scopes yet.
- Tool workers use the tenant's API key.
- LLM provider secrets live in the runtime's environment variables in the MVP and never go into payloads. A per-tenant secret store is left for the hardening phase.

## D11. Stack and versions

| Item | Choice |
|---|---|
| Go | 1.27.4+ |
| PostgreSQL | 17 |
| Driver / SQL | pgx v5 + sqlc |
| Migrations | golang-migrate (`migrations/`) |
| HTTP | `net/http` (Go 1.22+ mux), no framework |
| Logs | `log/slog` JSON |
| Config | env vars + optional YAML |
| Python SDK | 3.11+, `httpx`, `pydantic` v2, published as `sinuelo` |
| Dashboard | React + TS + Vite (phase 5) |
| Tests | `testing` + testcontainers-go (real Postgres) |
| Binary | a single `sinuelo` with subcommands: `server`, `worker`, `migrate`, `dev` (server+worker) |
| License | Apache-2.0 |
| Go module | `github.com/<user>/sinuelo` |

## D12. API (v1)

Errors use the format `{"error":{"code":"...","message":"...","details":{}}}`. IDs are UUIDv7 (sortable). Pagination is cursor-based.

The spec's endpoints, plus these:
- `POST/GET /v1/agents`, `GET /v1/agents/{id}`
- `GET /v1/runs` (filters: status, agent_id)
- `GET /v1/runs/{id}/events?after=seq`, and `Accept: text/event-stream` for SSE
- `GET /v1/runs/{id}?wait_seconds=N&until=end|reply` (held up to 30s, see [below](#runs-per-worker-and-waiting-for-a-run))
- `POST /v1/runs/{id}/steps/{sid}/reconcile`
- `POST /v1/tasks/poll` (30s long-poll), `POST /v1/tasks/{id}/heartbeat|complete|fail`
- `POST /v1/runs` accepts an `Idempotency-Key` header, which guarantees a run is created only once.

## D13. Implementation order (adjusts section 19 of the spec)

1. **Foundation**: migrations, events, reducer, state machine, agents/runs API.
2. **Workers**: claim, fencing, heartbeat, reaper, graceful shutdown, with a `fake` LLM agent end to end.
3. **Agent loop**: Anthropic/OpenAI adapters, HTTP tools, limits and cost.
4. **Python SDK + tool workers**: tasks, approvals, sleep, cancel.
5. **Recovery and chaos**: the failure suite from section 16.3 with a real kill -9, and a recorded demo.
6. **Observability**: OTel, metrics, SSE and a dashboard.
7. **Hardening and release**: benchmarks with 100, 500 and 1000 runs.
8. **DAG**: `step_dependencies` and a scheduler for `READY` steps in parallel. The `tasks` design already supports it.

## Implementation notes (Phase 3)

- **Assistant turns:** each one is stored in the provider's native format (the LLM step's output) and sent back unchanged. This preserves thinking blocks and tool call ids.
- **No SDK retries:** the Anthropic SDK's retry is turned off (`WithMaxRetries(0)`). The runtime does the retries, so every attempt is in the journal.
- **Short and long retries:** a short retry (≤ 2s) happens in the worker. A long retry puts the run in `WAITING` with `available_at`, and the reaper picks it up.
- **Three classes of tool failure:**
  - permanent (4xx): goes back to the model;
  - not processed (429/503/connection refused): always retryable;
  - uncertain (timeout/5xx): retryable only if `idempotent`.
- **Refusals:** a model `refusal` is a permanent failure of the run. Anthropic's server-side model fallback is not enabled.

## Implementation notes (Phase 4)

- **Tools in an external worker** (`executor: {"type":"worker","queue":...}`):
  - The Go worker writes `RUN_WAITING` and creates the row in `tasks` in the same transaction, then releases the run's lease.
  - The tool worker claims the task with `SKIP LOCKED`, gets a `fencing_token` and sends heartbeats. `complete`/`fail` count only with the current token.
  - Completion writes `STEP_COMPLETED` + `RUN_RESUMED`, and the NOTIFY wakes a Go worker.
- **Failures reported by the tool worker** follow D5:
  - `permanent` goes back to the model.
  - `not_processed` is retried with backoff: the task returns to `PENDING` with a future `available_at`, and the next attempt gets a new `STEP_STARTED`.
  - `ambiguous` is retried only if the tool is idempotent; otherwise `STEP_UNKNOWN` + `RUN_SUSPENDED reconciliation_required`.
  - A tool worker that stops sending heartbeats counts as `ambiguous` (reaper).
- **Approval:** a tool with `requires_approval` produces `APPROVAL_REQUESTED` + `RUN_SUSPENDED approval_required` before it runs. The decision (`APPROVAL_DECIDED` + `RUN_RESUMED`) is a journal event, and the `approvals` table is a projection. A rejection becomes `STEP_FAILED approval_rejected`, and the model is told the reason.
- **Reconciliation:** `completed` (with an output), `failed` or `retry` for `UNKNOWN` steps. The run resumes only when none are left.
- **Resume** applies only to runs suspended by a limit or by worker errors, and accepts new limits (`RUN_LIMITS_UPDATED`).
- **SSE:** internal 250 ms polling over the journal, `id` = sequence (resume with `Last-Event-ID`). The stream closes when the run ends. Reply text as it is written is extra: see [Token streaming](#token-streaming).
- **Idempotent agent registration:** registering the same configuration as the latest version returns that version (200), so `serve()` can register on every deploy.
- **`sleep` tool** (`executor: {"type":"sleep"}`, or `sleep_tool()` in the SDK): writes `STEP_COMPLETED` + `RUN_WAITING until` together. The run stays in the database with no lease, and the reaper wakes it up. The ceiling is 30 days. The SDK also gained `run_sync()` for scripts.

## Implementation notes (Phase 5)

- **Harness** (`cmd/chaos`): real processes, `kill -9`, Postgres restarts, and faults injected before and after the external effect. The outside world applies the effect before it answers, so "arrived" means "happened", and its ledger is the source of truth for reconciliation.
- **Checker** (`internal/chaos.Check`): runs at the end of every chaos session and every integration test.
- **Proof of sensitivity:** `-sabotage` declares non-idempotent tools as idempotent. The harness then reports duplicated effects and exits with 1. A chaos test that never fails proves nothing.
- **Findings and fixes:**
  - With Postgres down, the API answered 500 `internal`. It now answers **503 `unavailable` + `Retry-After: 1`**: `store.Unavailable` classifies connection errors, SQLSTATE 08/57P and `conn closed`.
  - Requests whose client has already left (long-poll, SSE) are no longer logged as errors.
  - No consistency violation appeared in the sessions we ran.
- **Out of scope for now:** pausing processes (a real zombie with SIGSTOP; covered by an integration test with fencing), partial network partitions, and clocks out of sync across machines.

## Implementation notes (Phase 6)

- **One source for logs, metrics and traces:** the store calls an `Observer` after each commit with the events written and the run's state. The terminal line, the counters and the spans all come from the journal. So they never count something that rolled back, and they need no instrumentation scattered across the engine. The engine's internal logs became `debug`.
- **Output for people and for machines:**
  - In a terminal: one line per thing that happened, with the short id, the subject (`model #2`, `close_account #3`) and, when there is something to do, the exact command.
  - Outside a terminal: JSON with the same structured fields.
  - Retries collapse into one line, and a step failure that brings the run down appears once.
- **Operating CLI** (`runs`, `approvals`, `reconcile`, `agents`, `workers`, `doctor`): uses the same public API as the SDK. Short ids by prefix, as in git. Output in English, the convention for open-source tools.
- **`sinuelo dev` with no configuration:** creates the tenant and saves the key to `.sinuelo/dev.json`, with a `.gitignore` that ignores the folder. The CLI and the SDK look for that file walking up from the current directory.
- **Short lease in dev:** the lease drops to 10 s so that recovery after killing a worker shows up in seconds. The heartbeat is now a third of the lease; it used to be a fixed 10 s, which would break short leases.
- **Metrics with no dependency:** the Prometheus text format is small and stable.
  - Counters are per process: each process counts what it wrote, so the sum across processes counts each event once.
  - Queue gauges are read from Postgres at scrape time.
  - Labels never use a run id.
- **Who can read metrics:** they span tenants, so API keys do not apply. `SINUELO_METRICS_ADDR` moves them off the API port (serving them on both would leave the public one open), and `SINUELO_METRICS_TOKEN` requires a bearer token on whichever serves them. With neither set, `/metrics` stays open on the API port, as before.
- **Trace id = run id:** spans are built after the fact from the journal's timestamps, with ids derived from the run and the step. Different processes contribute to the same trace without propagating context. An attempt cut short by a crash becomes a sibling span of the one that completed. The run's span is exported only when the run ends.
- **Tasks routed by agent and tool** (migration 4): the task stores the name of the run's agent, and the tool worker declares what it serves as `serves: {"<agent>": ["<tool>", ...]}`.
  - Before this, routing used only the tool name, so a worker for another agent with a tool of the same name could receive the call and run the wrong code.
  - The old format (`tools`) is rejected with a 400 and a message explaining the change, instead of keeping on working in a dangerous way.
- **Tests and chaos in their own databases** (`sinuelo_test`, `sinuelo_chaos`): workers serve every tenant in the database, so an open `sinuelo dev` would pick up the tests' runs.

## Implementation notes (Phase 7)

- **The TypeScript SDK** mirrors the Python one: same API, same guarantees, same terminal output. It talks to the public API with native `fetch`, and its only dependency is Zod.
- **Zod instead of type hints:** the schema the model sees comes from Zod in input mode (`io: "input"`), so fields with default values are optional for the model. Invalid input becomes `permanent`: the model gets the validation error and the tool's code does not run.
- **Cooperative cancellation:** `ctx.signal` is aborted when the worker loses the lease. The worker stops waiting for the call and reports no result. But code that ignores the signal keeps running, because JavaScript does not interrupt promises. So fencing on the server remains the guarantee, and the signal is a courtesy.

- **A UI independent of the SDKs:** the UI is part of the runtime and talks only to the public HTTP API, with its own client.
  - The SDKs are for users' code and evolve at their own pace; tying the UI to one of them would bind the two together.
  - It also keeps the UI honest: anything it does, any HTTP client can do.
- **UI embedded in the binary:** the build (`internal/ui/dist`) is committed and included with `go:embed`, so `go install` and the release binary ship the UI without Node. React + Vite, no router library (hash routes) and no component library. SSE is read with `fetch`, so the key travels in a header and never in the URL.
- **No sign-in in dev:** with `sinuelo dev`, `GET /ui/config.json` returns the local key only to loopback requests with no proxy headers. With `server`, the route answers `{}` and the UI asks for the key, which is kept only in `localStorage`.
- **The UI's language:**
  - States are named for what they mean to an operator: `SUSPENDED` becomes "Needs you", `PENDING` becomes "Queued".
  - A sentence says what the run is doing right now, and actions sit where the decision is needed.
  - The raw journal stays one click away for anyone who wants the full truth.
- **The database clock:** the UI exposed runs with negative durations.
  - Postgres (in Docker) was 3 s ahead of Windows, and the runtime mixed clocks: `created_at` came from the database, while events and sleep/retry deadlines came from the host.
  - Journal times and deadlines now use the database's `clock_timestamp()`, the one clock every process shares.
  - Before this, a worker whose clock ran behind woke sleeps too early; the sleep test caught it.

- **Scripted model (`script:`):** the examples must run with no key and no cost while still showing real tools, approvals and crashes, and `fake:echo` does not call tools. The script lives in the agent's configuration, so it is part of the version. The reply depends only on the conversation in the journal, so replay is exact.
- **Short ids everywhere:** the CLI, the UI and now the SDKs' `runs.get` accept the short id. `approvals approve/reject` accepts the run id, which is the id the user has at hand.

## Conversations

- **One run per conversation, opt-in per agent.** `"conversation": true` turns "reply and complete" into "reply and wait". A conversation needs everything a run already has (approvals, crashes, limits, cost), so a new kind of object would duplicate all of it.
- **Waiting is `RUN_WAITING` with reason `message` and no deadline,** like a tool wait: the reaper never wakes it, and `POST /messages` appends `MESSAGE_RECEIVED` + `RUN_RESUMED` in one transaction. A message is accepted only while the agent waits for one (409 otherwise), so a retried request can never duplicate a message, and the ordering of the conversation is the journal's.
- **Each message records `AfterLLM`,** the number of model calls made when it arrived; the conversation is rebuilt from the journal by placing it after that call's reply. Replay is exact, and the projection needs no new columns: `output` holds the last reply (`AGENT_REPLIED`).
- **`end`** completes after the current reply, or at once if the agent is waiting. Ending is an event, not a status, so an in-flight reply is never lost.
- **Not yet:** a cap on conversation length (limits still apply: `max_steps` counts every model call of the conversation).

## Claim order

- **Runs are claimed by `created_at`, not by `available_at`.** `available_at` only says *when* a run may be claimed (backoff, sleeps); among claimable runs the oldest goes first. A run resuming after a tool, an approval or a sleep used to get `available_at = NOW()` and wait behind every run created since; under load that put ~300 ms of queueing between a tool's result and the next model call. Measured in `docs/benchmark.md` (finding 2).

## Worker errors

An execution can end in an error that no step owns: a bug, an append the journal refuses, a lost database. The run used to go back to `PENDING` at once and, being the oldest, was claimed again in a hot loop ahead of every newer run of every tenant.

- **The run waits, and no worker does.** The lease holder appends `RUN_WAITING` with the reason `worker_error`, the error and a deadline (`store.ParkFailedRun`, fenced like every write). The reaper wakes it like any timer. This is not a retry of the run (D6): completed steps stay completed, and execution goes on from the journal.
- **10 consecutive errors, then `SUSPENDED` with the reason `worker_error`.** Waits are 1s doubling up to 60s, with jitter: about 4 minutes in all. Suspended and not failed, because the usual cause is outside the run: after a fix, `resume` continues it without losing its work.
- **The count comes from the journal** (`RunState.WorkerErrors`), so it survives changes of worker. A step that ends or a person who resumes the run sets it back to zero.
- **Losing the database does not count.** The run waits for the first delay, with the reason `database_unavailable`: an outage must not suspend healthy runs.
- **Parallel calls do not cut the wait short.** A task, an approval or a reconciliation that ends meanwhile is recorded, but only the timer, or a person once the run is suspended, resumes it. `Resting` does not apply to a run parked this way.
- **A graceful shutdown still releases at once** (`RUN_RECOVERED worker_shutdown`), and a cancel request the failed worker did not get to is applied instead of waiting.
- **A journal that cannot be replayed is put aside for a minute at a time, with no limit.** It fails in the claim or in the reaper, before anyone executes it, and used to block both for every run. No event can be appended to it, so neither a count nor a suspension could come from the journal; only the queue's own columns (`available_at`, `lease_expires_at`) move, and the worker logs an error each time. It is tried again because the cause may be an old worker reading a newer version's events during a rolling upgrade.
- **The chaos checker does not accept `worker_error` as a resting state:** there it means a bug.

## TypeScript SDK distribution

- **Ship `sdk/typescript` as the `sinuelo` npm package with semver versions.** The package includes built ESM JavaScript, declarations, and its README; Zod is the only runtime dependency. It targets Node.js 20+ because the client and tool worker use Node APIs. Cloudflare Workers and other edge runtimes are outside this SDK's runtime contract.
- **Build and verify an npm tarball before release.** CI packs the SDK, installs it with Zod into an isolated consumer, and imports its public entry point. A `sdk-typescript-v<version>` tag runs checks and publishes with npm provenance through GitHub Actions trusted publishing.
- **0.1.0 is published.** `sinuelo@0.1.0` has been on npm since 2026-12-19. Later versions are released by tag, which needs this repository configured as the package's trusted publisher.
- **Run outputs stay untrusted JSON.** `RunResult.output` remains `unknown` and consumers validate it against their own schema, because the result shape is defined by each agent and its tools.

## HTTP tool limits

Agent configurations come from API clients, while HTTP tools are called by the Go worker, with the worker's environment and network. So the operator grants access on the worker; the configuration cannot.

- **Environment variables are bound to hosts** by `SINUELO_TOOL_ENV` (`NAME=host[:port]`, comma-separated). Empty by default. This breaks `env:NAME` headers that relied on reading any variable. Binding the variable to hosts, and not only listing its name, matters because the agent also chooses the URL. A binding applies to every tenant; per-tenant secrets are still left for later (D10).
- **Checked at execution**, so runs whose agent snapshot predates a policy are covered too.
- **A refused call is permanent.** Nothing was sent (D5), and only a change of configuration would change the result, so retrying does not help. The model receives the error, which names the variable and the setting.
- **Redirects are not followed,** because custom headers would travel to a host that was never checked. `307`/`308` ask for the request to be sent elsewhere, so it was not handled: permanent. `301`/`302`/`303` (and other 3xx) are also used to answer a handled POST, so the outcome is ambiguous: an idempotent tool is retried and a non-idempotent one goes to reconciliation.
- **Link-local and metadata addresses are always refused,** in the dialer, after name resolution, so a name cannot change its answer between check and connect. Behind an HTTP proxy the dialer only sees the proxy; the worker then checks what it can resolve, and the proxy has to enforce the rest.
- **Private networks and localhost stay reachable,** because self-hosted tools live there. `SINUELO_TOOL_ALLOWED_HOSTS` is the strict allowlist for deployments with untrusted tenants.

## MCP tools

`executor: {"type": "mcp", "url", "tool", "headers", "timeout_ms"}` calls one tool of an MCP server over Streamable HTTP, from the Go worker. Protocol facts below are from the specification's revisions 2025-11-25 and 2026-07-28.

- **No stdio.** A stdio server is a command line, and the agent's configuration comes from API clients: the worker would start arbitrary processes on the server.
- **Discovery happens in the SDK, not in a run.** A run replays against its agent version, so names, descriptions and schemas are fixed at registration (`mcp_tools`, `mcpTools`). A server that changes a tool does not change registered agents.
- **A small client of our own** (`internal/tools/mcp.go`). A call needs `initialize`, `tools/call` and the SSE framing of one response; the official SDKs bring a protocol engine, a server and more dependencies, and the guarded HTTP client, the failure classes and the journal rules would still be ours.
- **The same client and policy as HTTP tools:** allowed hosts, refused addresses, no redirects, `env:NAME` bound to a host, 8 MiB per response. `timeout_ms` (default 60 s) covers the whole exchange.
- **Both kinds of server.** The worker sends `initialize`. A server without the handshake (2026-07-28) rejects it with a 400, a 404 or "method not found", and is then called directly, with the version in `_meta` and in headers.
- **A session per call.** Initialize, call, and end the session in the background. It costs two extra requests and shares nothing between runs, tenants or credentials. A `404` for a session means the request was not handled: the worker starts another session once.
- **Failures** follow D5:

  | What happened | Class |
  |---|---|
  | Refused by the policy; `4xx`; `307`/`308` | permanent |
  | Any failure before `tools/call` was sent (connection, timeout, `5xx` on `initialize`) | not processed (`4xx` and redirects: permanent) |
  | `429`, `503`, connection refused, session lost twice | not processed |
  | `isError: true` | permanent: it is the tool's answer, and the model gets its text |
  | JSON-RPC parse error, invalid request, method not found, invalid params, and the 2026-07-28 header, capability and version errors | permanent: rejected before the tool ran |
  | Any other JSON-RPC error, internal error included | uncertain |
  | After sending: timeout, dropped connection, stream without a response, unreadable or too large response, `408`, other `5xx`, `301`/`302`/`303` | uncertain |

  "Uncertain" is retried for an idempotent tool and is `UNKNOWN` otherwise. On a timeout the worker also sends `notifications/cancelled`; that does not change the outcome.
- **Annotations are ignored.** `readOnlyHint` and `idempotentHint` come from the server, so they never loosen a guarantee. `idempotent` and `requires_approval` are set by the agent's author, per tool.
- **Idempotency key:** the `Idempotency-Key` header, as for HTTP tools, and `_meta["sinuelo/idempotencyKey"]` on `tools/call`, which server frameworks expose to the tool's code.
- **Results** become JSON the model reads as text. `structuredContent` alone when the rest is text (the specification says that text repeats it); otherwise the text, with a line in place of each image, audio or binary resource, and the links and text of resources. Base64 data would fill the journal and the context for something the model cannot read as text.

## Distribution

- **Three artifacts, three tag prefixes,** so each is released on its own: the runtime on `vX.Y.Z` (which is also the Go module version), the TypeScript SDK on `sdk-typescript-vX.Y.Z`, the Python SDK on `sdk-python-vX.Y.Z`. Steps are in [releasing.md](releasing.md).
- **Plain workflow steps, no GoReleaser.** A shell script builds the archives and one Dockerfile serves both users and releases; GoReleaser would have needed a second Dockerfile.
- **The image is Alpine,** not distroless, so the compose file has a health check to wait on. It runs as a non-root user and its final stage executes nothing, so arm64 needs no emulation.
- **The quickstart does not loosen dev sign-in.** A containerised `sinuelo dev` sees the host as a remote address, so the UI asks for the key, and the SDK gets it by copying `dev.json` out of the container.

## Open questions (to decide during testing)

- The default policy for an uncertain LLM call (repeat vs. suspend).
- Retention and compaction of `run_events`.

## Implementation notes (incremental append)

- **The lease holder keeps the run's state.** Each of its appends locks the run row, checks the fencing token, reads only the events after the state's last sequence and applies them to a clone (`store.AppendEventsFrom`). The clone replaces the worker's state only after the commit, so a rollback, or a commit whose outcome is unknown, leaves a state that is still a prefix of the journal. A state that is ahead of the journal is ignored and the journal is replayed.
- **Clones share steps and copy them on write** (`events.RunState.Clone`), so cloning does not cost a replay again.
- **State is built from what Postgres stored** (`INSERT ... RETURNING`), not from what was sent: `jsonb` rewrites key order and spacing. A kept state is then byte for byte what a replay gives, and the model conversation, which the provider's prompt cache is keyed on, does not depend on who rebuilt it.
- **Other writers start from a kept state** (next section). Messages, resumes, reconciliations and parking after a worker error still replay the whole journal: none happens on every step. A snapshot is left for long-run compaction.

## Kept states

A tool call that runs in a tool worker passes the run from one writer to another: the worker parks it, the server records the result, a worker claims it. Each of those replayed the whole journal under the run's row lock.

- **Each process keeps the states it may need again** (`store.stateCache`, one per `Store`): after a commit that leaves a run parked, queued, or running with calls out at tool workers. The next append reads only the events after it, as the lease holder does. A result, a claim, an approval, a cancel and the reaper all go through this. A run with HTTP tools only that never parks is never copied.
- **No coordination between processes.** A server or worker that is behind reads more events; one that never saw the run replays the journal. Both give the same state.
- **Added only after the commit,** so a kept state is a committed prefix of the journal and a rollback adds nothing.
- **Checked against the journal before use:** the read starts at the last event the state has, which must still be there with the same id. A failover or a restore can lose committed events and write others at the same sequences. It does not notice a change to an earlier event alone, which the journal's append-only trigger refuses.
- **Bounded:** 64 MiB per process by default (`SINUELO_STATE_CACHE_MB`; 0 keeps none), least recently used first out. The size is estimated from the inputs, outputs and messages. A finished run is dropped by the process that finished it, and ages out of the others.
- **Limit:** when the runs that are active at once do not fit, they evict each other and replay as before, plus the cost of copying the state in and out.

Alternatives: a snapshot table, which is a migration and a second thing that must agree with the journal; keeping the wake decision in columns or SQL, a second implementation of `Resting` next to the reducer, which would still leave the claim replaying; and a cache in the worker alone, which leaves the server's replay on every result.

**Not done: fewer hand-overs.** A lone worker call still parks the run and queues it again. Keeping the lease while the tool runs would save two commits and a claim, but the worker has to learn of the result: a new notification, or polling, which is slower than the claim it replaces. It also keeps a run's place in the worker while a slow tool runs.

## Waiting out the provider

A rate limit or an overload (429, 529) passes; five attempts in half a minute turned it into a `FAILED` run that had to be started again.

- **What:** model calls failing with `rate_limited` or `overloaded` are retried until `rate_limit_max_wait_seconds` has passed since the first such failure of the step. These attempts do not count against `retry.max_attempts`; other errors keep their limit. Authentication errors, bad requests and OpenAI's `insufficient_quota` (also a 429) fail at once.
- **Default: 1 hour.** Longer than provider incidents usually last and than per-minute or per-hour windows, short enough that a run with no hope (a daily quota) fails the same day. An explicit `retry` in the agent configuration is honored as before, unless the wait is set too; 0 turns it off.
- **Parking:** as any retry, a delay over 2 s leaves the run `WAITING` (`retry:<step>`) with no lease.
- **Bounds:** backoff doubles up to the larger of one minute (or `retry.max_interval_ms`) and a sixtieth of the wait, so a step journals some 60 to 70 attempts at most (about 5 events each) whatever the wait. `Retry-After` is a floor; one beyond the time left fails at once. The last attempt is made when the time ends.
- **max_duration:** a wait that would outlast it suspends the run (`limit_exceeded:max_duration`). Resuming the run grants the provider wait again.
- **Upgrade:** runs in flight get the default unless their agent set `retry`. No new event type: the count and the start are derived from `STEP_RETRY_SCHEDULED`.

## Parallel tool calls

### Choice

- **Calls of one reply run together, by default.** A model puts several calls in one reply when they do not depend on each other; a call that needs another's result comes in a later reply. The frameworks Sinuelo is compared with run them together too. Order between calls only matters for side effects the model cannot see, and only the author of the agent knows about those.
- **`max_parallel_tools` in the agent configuration** is how many calls of one run may be in progress at once (default 10, `max_parallel_tools` / `maxParallelTools` in the SDKs). **1 is the opt-out:** calls run one at a time, in the order of the reply, exactly as before. One setting, so there is no combination of two to explain.
- **Decided per run, at creation.** `RUN_CREATED` records `max_parallel_tools`, read from the agent snapshot. A run created by an older server has no such field and keeps one call at a time until it ends, whatever the workers that execute it are; so an upgrade never changes the behavior of a run in flight. The reducer stays pure: the number is in the journal.
- Upgrade the server and the workers together: an older process cannot read the new `STEP_DISPATCHED` event.

### State machine

The **batch** is the tool steps scheduled after the last `LLM_CALL` step. The model is called again only when every call of the reply has a step and every one of them is terminal. Results go to the model in the order of the calls, not of completion.

1. All calls of the reply are scheduled in one append, in call order. `max_steps` may admit only some of them; those run, and the limit suspends the run when the next one is due, as today. With `max_parallel_tools` 1 they are scheduled one by one.
2. While holding the lease, the worker **settles** what needs no execution (asks for approvals, all at once; records rejections; requeues retries that are due; completes timers that are due), then **starts** every `READY` call that may run, up to the limit.
3. A call that needs approval and has none is never started. The others are.
4. HTTP calls run concurrently in goroutines. **Only the engine's goroutine writes the journal:** results arrive on a channel and are appended one batch at a time, from the state the worker keeps (`AppendEventsFrom` reads whatever other writers appended in between, so that state stays a prefix of the journal).
5. A worker tool is **dispatched**: `STEP_STARTED`, `STEP_DISPATCHED` and the task row in one transaction, and the run stays `RUNNING` while there is other work. A dispatched step belongs to the task, not to the lease: recovery never touches it.
6. A `sleep` that shares its reply with other calls is dispatched to the clock (`STEP_DISPATCHED` with `until`) and completed by the engine when due. A `sleep` alone keeps today's form (completed at once, run `WAITING`).
7. When nothing can start and nothing is running in the worker, the run is **parked**, releasing the lease.

Where a parked run rests is one pure function of the state, `RunState.Resting`, in this order:

| Condition on the open calls of the batch | Run |
|---|---|
| none left, a rejection to record, a `READY` call with a free slot, or a call the worker holds | runnable: `RUNNING`, or `PENDING` to be claimed |
| a retry backing off in the worker | `WAITING retry:<key>` until the earliest one |
| an `UNKNOWN` call | `SUSPENDED reconciliation_required` |
| an approval not yet decided | `SUSPENDED approval_required` |
| a timer | `WAITING sleep:<key>` until the earliest one |
| tasks out with tool workers | `WAITING tool:<key>`, or `tools` for more than one |

A retry comes before the two human rows because it needs no human; a timer comes after them because nothing can follow it until the human acts.

### Races: who resumes

Every decision is made **under the run's row lock, on the state at the end of the journal**.

- The engine parks by asking `Resting` inside the append transaction, not from the state it had when it decided to stop.
- A task completing or failing, an approval decided and a reconciliation append their events and then, in the same transaction, ask `Resting`: if the run is parked and `Resting` differs from where it is, it is resumed (`RUN_RESUMED`), or suspended if a waiting run now needs a person. If the run is `RUNNING` or `PENDING` they only record.

Two workers completing at the same instant are serialized by the lock: the first sees a call still out and leaves the run parked, the second sees none and resumes it. Neither both miss nor both resume, and a completion racing the engine's park is seen by whichever comes second.

Locks are taken run first, then task. Claiming a task locks the task first, so it takes the run with `SKIP LOCKED` and cannot deadlock.

### Failures

- **`UNKNOWN`:** only the ambiguous call becomes `UNKNOWN`. Its siblings, started or queued, run and are recorded; the run is suspended for reconciliation when nothing else can progress. Tasks still out report into the suspended run. Nothing is discarded and nothing is repeated.
- **Approvals:** several can be pending at once. Deciding one starts that call at once if the run is parked; a worker that is busy with inline calls notices within 500 ms. The run goes back to `SUSPENDED approval_required` afterwards while others are undecided.
- **Retries:** each call backs off on its own. While other calls run, the worker keeps the lease and a timer; with nothing else to do, a delay over 2 s parks the run. A claim for another reason leaves a retry that is not due alone.
- **Cancellation:** the context of every call in progress is cancelled, the engine waits for them, records `RUN_CANCELLED`, which cancels every open step, approval and task.
- **Crash:** each `RUNNING` step the worker held is treated on its own by D5: idempotent ones are requeued, the others become `UNKNOWN`. Dispatched steps are untouched.
- **Lease lost:** the first append fails; the engine cancels the calls in progress and writes nothing.
- **Graceful shutdown:** calls that finish within the grace are recorded; on cancel, results that already arrived are still recorded before the run is released.
- **Old journals:** a `RUN_WAITING tool:<key>` marks that step dispatched, so a run that was waiting for a worker during the upgrade resumes as before.

## Text that Postgres cannot store

`jsonb` refuses some text that is valid JSON for Go: the NUL character (`\u0000`), half of a surrogate pair (`\ud83d` alone) and bytes that are not UTF-8. A tool that returned one had already run, but its result could not be recorded: a non-idempotent call became `UNKNOWN`, and a run with an idempotent one did not complete.

- **It is replaced by U+FFFD,** the character for unreadable text, not refused. The call happened, and its result matters more than one unreadable character.
- **On the way into the journal** (`events.Storable` in `appendTx`), so it covers tool results, errors and model replies, whoever appends them. The state is built from the stored payload, so the model reads what the journal has.
- **And in API request bodies,** because parts of them (a run's input, an agent's configuration) are also stored in other columns. Refusing them would make a chat fail on a message pasted with a stray character.

## Runs per worker, and waiting for a run

Both come from the [comparison](comparison.md) with LangGraph.

**A worker takes 100 runs at a time by default** (`SINUELO_WORKER_CONCURRENCY`; it was 10). A run keeps its place while the model answers, so with a slow model the places ran out long before the machine did. One worker, one round each, 4 CPUs shared with other work:

| Case | Places | Runs/s | Worker memory, peak |
|---|---|---|---|
| 200 runs of 10 steps, 1 s model | 50 | 4.4 | 48 MB |
| | 100 | 8.3 | 59 MB |
| | 200 | 12.4 | 78 MB |
| 100 runs of 50 steps, instant model | 10 | 5.7 | 44 MB |
| | 100 | 6.4 | 63 MB |

- Connections to Postgres do not grow with it: the pool caps them (`SINUELO_DB_MAX_CONNS`).
- When the model is instant the runs compete for the machine, so each takes longer (p50 of a run 15.0 s against 10.2 s in the last case) while the total stays about the same. Real models are not instant.
- Tool results in the test are small. A run keeps its conversation in memory, so agents with large ones need more, or fewer places.
- A worker can now make 100 model calls and more HTTP tool calls at once. Lower the setting to protect a provider's rate limit or a tool.

**`GET /v1/runs/{id}` can wait.** With `wait_seconds` (30 at most) the server holds the request until the run ends, or with `until=reply` also until the agent waits for a message, and answers with the run either way.

- The transaction that ends the run sends a `NOTIFY` with its id. The server listens on the connection it already had for tasks and wakes the requests for that run. A step sends nothing, so only the end pays for it.
- It looks again every second in case a notification is lost or a worker is older than this.
- `wait()` and `reply()` of the SDKs hold for 20 s at a time. A server that does not know `wait_seconds` answers at once, and they go back to checking from 50 ms up to the poll interval. If a held request drops, they ask once without holding, which fails if the server is gone.
- The Python client holds 50 at most, half of the connections httpx opens, so waiting never blocks other calls.
- A server that shuts down answers the held requests first.

## Token streaming

A client sees a reply as the model writes it. The journal does not change: it keeps the complete reply, once, and replay and recovery read only that. Deltas may be lost at any point.

**Path: Postgres `NOTIFY`, not a direct worker → server stream.** Workers need no address of a server, several servers work without finding each other, and there is no new protocol or credential. The costs are a payload limit of 8000 bytes and load on Postgres for every listened reply.

- **Only watched runs are published.** A server with a subscriber announces the run on `sinuelo_watch`, again every 2 s; a worker forgets it 6 s after the last one. With nobody listening there is no notification.
- **Batches.** One goroutine per worker sends what all its calls have gathered, in one statement, at most every 40 ms. The first delta after a quiet spell goes at once. A notification carries at most 1200 bytes of text, which stays under 8000 when escaped.
- **The provider is always streamed from** by the worker, listening or not: someone may subscribe halfway through a reply. The worker builds the same response as before from the stream, and a stream that does not end with the provider's final event is an error.
- **`SINUELO_STREAMING=off` turns that off for a worker,** which then asks for whole replies as before. It is for OpenAI-compatible servers that refuse `stream` or `stream_options`, or that stream without reporting token usage, which cost limits need. Clients of `?deltas=true` and `reply_stream()` get the reply whole, at the end.

**Never wrong text.** An attempt at a model call is identified by the sequence of its `STEP_STARTED`, and each delta says at which byte its text starts.

- The server forwards a delta only after it has delivered that `STEP_STARTED`, and drops it once the journal shows that the attempt ended. A worker that lost its lease can go on publishing: it changes nothing.
- A gap (a lost or late notification, or a subscriber that joined late) makes the server ask the worker to send the reply again from the start.
- `step.reset` is derived from journal events (retry, requeue, recovery, a run parked after a worker error, failure, cancellation), so it does not depend on a worker that may be dead.

**The frames are opt-in: `?deltas=true`.** Frames `step.delta` (`step_key`, `text`, and `first` when the text replaces what came before) and `step.reset` (`step_key`) have no `id`, so `Last-Event-ID` still means a journal sequence. Sending them to every client would break those that read each frame as a journal event, such as `stream()` of the published TypeScript SDK 0.1.0 and `sinuelo logs`. `?from=turn` starts at the latest message of a conversation. The response header `Sinuelo-Deltas: true` tells an SDK that the server streams.

**In the SDKs**, `reply_stream()` / `replyStream()` yields chunks with `text` and `reset`. A reset means "throw away what you showed", and applying every chunk ends with exactly what `reply()` returns, because the persisted reply has the last word. With a server that does not stream, the reply arrives as one chunk.

**Measured** (2026-12-22, Linux, 4 CPUs, Postgres 16, one worker, a stub of Anthropic's streaming API):

- Time to first token added over the model, p95, 200 runs, 7 rounds (`bench -scenarios ttft`): 9 to 14 ms one run at a time; 83 to 108 ms with 20 at once; 122 to 168 ms with 50 at once. From the model writing its first token to the client having it: 41 ms at most at p95. The rest is the time before the model is called (create, claim, journal), which streaming does not change.
- 50 runs at once, each reply 200 deltas 10 ms apart, medians of 3 rounds, CPU seconds:

  | | Server | Worker | Postgres backends | Notifications |
  |---|---|---|---|---|
  | Before this change | 0.18 | 0.20 | 0.22 | 0 |
  | Nobody listening | 0.18 | 0.85 | 0.23 | 0 |
  | Every run listened to | 0.47 | 0.85 | 0.38 | about 2,460 |

  Reading a stream costs the worker about 65 µs of CPU per delta, listener or not. Listening adds about 25 notifications a second per run.

Not measured: a real provider, a remote Postgres, or many listeners on one run. Every server receives the deltas of every watched run, also those followed on another server.

`NOTIFY` also takes a lock at commit that all notifying transactions share. At the rates above it did not show; with thousands of listened replies at once, a direct stream would be the thing to reconsider.
