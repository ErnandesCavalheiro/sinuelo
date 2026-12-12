# Sinuelo — Roadmap

Ordered by dependency: each phase uses what the previous one delivered. Every item ends with **done when**, the check that closes it. Every item that touches execution also passes `make chaos` with `violations: 0` and gets a new invariant in the harness when it adds a guarantee.

| Phase | Items | Why this order |
|---|---|---|
| 0. Baseline | Throughput and latency benchmark | Measure before changing the queue, the journal or the scheduler. |
| 1. Operations | Retention and compaction · Approval timeout · Webhooks | What someone needs before running it in production. Webhooks reuse the approval timeout's events. |
| 2. Experience | Token streaming | Conversations already exist; replies arriving whole is the main gap. |
| 3. Orchestration | Schedules · Sub-runs and parallel steps | Both create runs from the runtime itself; schedules are the simpler case and come first. |
| 4. Adoption | Adapters | Wrap a stable API: done last so they do not chase changes. |

---

## Phase 0 — Baseline

### Throughput and latency benchmark

A `cmd/bench` (and `make bench`) that drives the real runtime with `fake:echo` and fake tools, so neither model nor tool latency is measured.

- **Scenarios:**
  - `steps`: N runs of K model steps, no tools: the runtime's own overhead per step.
  - `tools`: runs calling SDK tools through `/v1/tasks/poll`: the tool-worker round trip.
  - `approval`: create → approval → approve → complete: end to end with a person.
  - `idle`: one run every few seconds: latency at low load, where polling dominates.
- **Matrix:** 1, 4 and 16 workers; 100, 1k and 10k runs.
- **Measures:** runs/s and steps/s; p50/p95/p99 from `RUN_CREATED` to `RUN_STARTED`, between steps, and run total; Postgres CPU, connections and lock waits; `run_events` rows and bytes per run.
- **Output:** a report in the format of `docs/chaos-report.md` (machine, versions, command), saved as `docs/benchmark.md`, plus JSON for comparison between commits.
- **Then:** act on what the numbers show, each fix its own change measured with the same benchmark. The first run (see `docs/benchmark.md`) found: the per-process connection pool exhausting Postgres at 16 workers (now capped with `SINUELO_DB_MAX_CONNS`), resumed runs queued behind new ones (fixed: runs are claimed by creation), and the tool long-poll checking every 200 ms (`NOTIFY` on tasks, on its own branch until it wakes one poll at a time); and tool workers fetching one task per poll (fixed: `max_tasks`).
- **CI:** a short `steps` scenario in each PR that fails on a regression above a threshold (e.g. 20% in steps/s).

**Done when:** `make bench` reproduces the published numbers on another machine within the stated variance, and the `idle` p50 is known.

---

## Phase 1 — Operations

### Retention and compaction of `run_events`

Closes the open question in `decisions.md`.

- **Policy per tenant:** `retention_days` for finished runs (`COMPLETED`, `FAILED`, `CANCELLED`). Active, waiting and suspended runs are never touched.
- **Deletion:** a background job in the server deletes finished runs older than the policy in small batches (events, steps, tasks, approvals), with a metric of rows deleted.
- **Archive (optional):** before deleting, export the run's journal as JSONL to a directory or S3-compatible storage; `sinuelo runs export <id>` does the same on demand.
- **Partitioning:** evaluate monthly partitioning of `run_events` by `created_at` with the benchmark's numbers; dropping a partition is cheaper than `DELETE`. Decide from the data, not up front.
- **Long runs:** a conversation or a sleeping pipeline can have thousands of events. Compaction means a snapshot event with the projection and the conversation so far; replay starts from the latest snapshot. Only if the benchmark shows replay cost growing with length.
- **CLI/UI:** `sinuelo tenant set --retention-days N`; the run page says when a run will be deleted.

**Done when:** an integration test proves that finished runs past the policy disappear and active runs of any age stay, and the chaos run keeps `violations: 0` with the job running.

### Approval timeout with a default action

- **Config:** per tool (`requires_approval: {timeout: "4h", on_timeout: "reject" | "approve" | "fail_run"}`), in the agent configuration and in both SDKs. Default: no timeout (today's behavior).
- **Journal:** `APPROVAL_REQUESTED` records `expires_at`; on expiry the reaper appends `APPROVAL_DECIDED` with `by: "timeout"` and the configured decision, in the same transaction that resumes the run. A person who decides in the same instant gets 409, so exactly one decision wins.
- **`approve` on timeout** is allowed but logged as a warning when registering the agent: it is a decision nobody made.
- **UI/CLI:** the "Needs you" card and `sinuelo approvals` show the time left.

**Done when:** tests cover expiry, a decision racing the expiry, and a reaper restart mid-expiry; the chaos harness gets an invariant "each approval has exactly one decision".

### Webhooks / callbacks

- **Subscriptions per tenant:** `POST /v1/webhooks {url, events: ["approval.requested", "run.completed", "run.failed", "run.suspended", "step.unknown"], secret}`, plus list and delete, in the CLI and the UI.
- **Outbox:** the journal is the source. A dispatcher reads new events by cursor, so no event is lost on a crash and none is sent before its transaction commits.
- **Delivery:** at least once, with retries and backoff for up to 24 h; each delivery carries an `id` stable across attempts (for deduplication on the receiver) and an `X-Sinuelo-Signature` HMAC with the secret and a timestamp.
- **Payload:** the event, the run's short id and status, and for approvals the URL and the API call to decide.
- **Visibility:** recent deliveries with status per subscription; `sinuelo webhooks test <id>` sends a sample.
- **Example:** `examples/slack-approval`: an approval posted to a channel and decided from it.

**Done when:** killing the dispatcher mid-delivery produces no lost event (the harness checks that every subscribed event was delivered at least once), and the signature is verified in both SDKs with a helper.

---

## Phase 2 — Experience

### Token streaming

Closes the open question in `decisions.md` and the "Not yet" in Conversations.

- **Not in the journal:** deltas are ephemeral. The journal keeps only the complete reply (`AGENT_REPLIED`, `STEP_COMPLETED`), so replay and guarantees do not change.
- **Path:** the worker streams from Anthropic/OpenAI and publishes deltas to the server; the SSE endpoint `GET /v1/runs/{id}/events` emits `step.delta` frames between persisted events. With workers in other processes, the channel is Postgres `NOTIFY` (small payloads) or a direct worker → API stream; choose using the benchmark.
- **Crash during a stream:** the client gets a `step.reset` and the retried step streams again from the start; the UI and the SDKs discard the partial text.
- **SDKs:** `async for chunk in run.reply_stream()` in Python, `for await` in TypeScript; `reply()` keeps working.
- **UI and examples:** the web chat example and the run page show text as it arrives.

**Done when:** a test kills a worker mid-stream and the client receives `step.reset` and then the full reply exactly once in the journal; time to first token is in the benchmark.

---

## Phase 3 — Orchestration

### Schedules

- **Object:** `POST /v1/schedules {agent_name, cron | at, timezone, input, overlap: "skip" | "allow" | "cancel_previous"}`, plus list, pause and delete; in the CLI, UI and SDKs.
- **Firing:** the scheduler claims due schedules with `FOR UPDATE SKIP LOCKED` and creates the run with the idempotency key `schedule:<id>:<fire_time>`, so two servers or a crash never create a firing twice.
- **Missed firings** (server down): a `catch_up` policy, `none` by default (one run for the latest missed time).
- **Visibility:** next and last firing; runs carry `schedule_id`, filterable in the UI.

**Done when:** with servers killed during firings, each fire time yields exactly one run (new chaos invariant).

### Sub-runs and parallel steps

- **Sub-run:** a tool whose executor is another agent (`executor: {type: "agent", agent: "researcher"}`). Starting it records the child's id in the parent's journal; the parent waits (`RUN_WAITING` with reason `child`, holding no worker) and resumes with the child's output as the `tool_result`.
- **Idempotency:** the child's idempotency key comes from the parent's `step_key`, so a crashed parent that retries the step finds the same child instead of creating another.
- **Propagation:** cancelling the parent cancels children; a child's approvals show the parent in the UI; cost and limits roll up to the parent (`max_cost` applies to the tree).
- **Parallel tool calls:** when the model returns several tool calls in one reply, schedule them together and resume when all finish; each keeps its own step, retries and `UNKNOWN` handling. A concurrency limit per run.
- **UI:** the run page shows children as nested rows in the timeline; the trace keeps child runs linked to the parent span.

**Done when:** chaos runs with parent/child and parallel steps keep `violations: 0`, with new invariants: no child created twice for one parent step, and a parent completes only after all its children reach a final state.

---

## Phase 4 — Adoption

### Adapters

Thin layers over the SDKs and the HTTP API, each in its own package with an example and a test against `sinuelo dev`.

- **MCP:** tools exposed by an MCP server become Sinuelo tools (`executor: {type: "mcp", ...}`), keeping `idempotent` and `requires_approval` per tool. Also the reverse: an MCP server that lets an assistant start runs and decide approvals.
- **Vercel AI SDK (TypeScript):** use existing AI SDK `tool()` definitions as Sinuelo tools, and stream a run into `useChat` (depends on token streaming).
- **LangChain / LangGraph (Python):** wrap LangChain tools as Sinuelo tools; document how to move an existing agent loop into a run.
- **OpenAI-compatible model endpoints:** any server speaking the OpenAI API (vLLM, Ollama, gateways) through `openai:` with `*_BASE_URL`, documented and tested.

**Done when:** each adapter has an example that runs with `script:` (no model key) and a CI test, and the README lists them.

---

## Not on this roadmap yet

Cost limits per run and tenant, API key scopes and rate limiting, upgrade and backup guide, replay and evals from the journal. Their order depends on what Phase 0 and real use show.
