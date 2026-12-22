# Sinuelo — Roadmap

Ordered by dependency: each phase uses what the previous one delivered. Every item ends with **done when**, the check that closes it. Every item that touches execution also passes `make chaos` with `violations: 0` and gets a new invariant in the harness when it adds a guarantee.

| Phase | Items | Why this order |
|---|---|---|
| 0. Baseline | Throughput and latency benchmark | Measure before changing the queue, the journal or the scheduler. |
| 1. Performance | Overhead budget and comparison · Closing the gaps the comparison found · Flat cost per step · Prompt caching of the history · Parallel tool calls · Token streaming | Moving an agent to Sinuelo must not make it slower or more expensive. Changes the engine and the event flow, so it comes before features built on them. |
| 2. Operations | Retention and compaction · Approval timeout · Webhooks | What someone needs before running it in production. Webhooks reuse the approval timeout's events. |
| 3. Orchestration | Schedules · Sub-runs | Both create runs from the runtime itself; schedules are the simpler case and come first. |
| 4. Adoption | Adapters | Wrap a stable API: done last so they do not chase changes. |

---

## Phase 0 — Baseline

### Throughput and latency benchmark

A `cmd/bench` (and `make bench`) that drives the real runtime with `fake:echo` and fake tools, so neither model nor tool latency is measured.

**Status: published in [`benchmark.md`](benchmark.md), and the problems it found first are fixed.** Still open: the 100 and 10k-run cases, Postgres CPU, and the check in CI.

- **Scenarios:**
  - `steps`: N runs of K model steps, no tools: the runtime's own overhead per step.
  - `tools`: runs calling SDK tools through `/v1/tasks/poll`: the tool-worker round trip.
  - `approval`: create → approval → approve → complete: end to end with a person.
  - `idle`: one run every few seconds: latency at low load, where polling dominates.
- **Matrix:** 1, 4 and 16 workers; 100, 1k and 10k runs.
- **Measures:** runs/s and steps/s; p50/p95/p99 from `RUN_CREATED` to `RUN_STARTED`, between steps, and run total; Postgres CPU, connections and lock waits; `run_events` rows and bytes per run.
- **Output:** a report in the format of `docs/chaos-report.md` (machine, versions, command), saved as `docs/benchmark.md`, plus JSON for comparison between commits.
- **Then:** act on what the numbers show, each fix its own change measured with the same benchmark. The first run (see `docs/benchmark.md`) found: the per-process connection pool exhausting Postgres at 16 workers (now capped with `SINUELO_DB_MAX_CONNS`), resumed runs queued behind new ones (fixed: runs are claimed by creation), and the tool long-poll checking every 200 ms (fixed: `NOTIFY` on tasks, waking one matching poll); and tool workers fetching one task per poll (fixed: `max_tasks`).
- **CI:** a short `steps` scenario in each PR that fails on a regression above a threshold (e.g. 20% in steps/s).

**Done when:** `make bench` reproduces the published numbers on another machine within the stated variance, and the `idle` p50 is known.

---

## Phase 1 — Performance

The goal: **an agent moved to Sinuelo is not slower, and does not cost more in tokens, than the same agent on what it used before.** Durability has a price (every step is written to Postgres), so the promise is a small, published budget checked in CI, not zero overhead. Items are in priority order.

### Overhead budget and comparison

**Status (2026-12-22): measured twice** against a plain loop and LangGraph ([`comparison.md`](comparison.md)). Still open: DBOS and Temporal, and the CI check of the budget.

- **Budget** (measured on one 4-CPU machine):

  | What | Target | Measured |
  |---|---|---|
  | Overhead per step at low load, p95 | ≤ 50 ms (5% of a 1 s model call) | met: 11 ms (HTTP tools), 24 ms (Python worker) |
  | Step 1000 against step 10 of the same run, p50 | ≤ 1.5× | Runtime alone: met at the median ([`benchmark.md`](benchmark.md#long-runs)). Seen from the model, one run: 2.1× with HTTP tools, most of it the growing request; **not met** with a Python worker, 4.9× |
  | Time to first token added over calling the provider directly, p95 | ≤ 100 ms | met at low load: 9 to 14 ms. **Not met** with 20 or 50 runs started at once: 83 to 168 ms, against a stub ([`decisions.md`](decisions.md#token-streaming)) |
  | N parallel tool calls | the slowest call plus the overhead, not the sum | met: 5 × 500 ms in 521 ms (HTTP), 547 ms (worker) |
  | Input tokens billed at full price | no more than a direct loop with prompt caching | met in a simulation of the cache, not checked with a provider |

- **New bench scenarios:** `long` (one run of 1000 steps, with small and with 4 KB outputs), `fanout` (a reply with 5 slow tool calls), `ttft` (time to first token).
- **Comparison:** the same agent, fake model and fake tools on a plain loop calling the provider, LangGraph with its Postgres checkpointer, DBOS and Temporal. Same machine and Postgres; code in the repo so anyone can rerun it. Publish the cases Sinuelo loses too, and say which guarantees each setup gives.
- **CI:** compare each PR with its base on the same runner, interleaved. The `steps` case varies ≈20% between rounds, so the threshold must sit above the measured noise.

**Done when:** `docs/comparison.md` covers DBOS and Temporal too, and CI fails a PR that breaks the budget.

### Closing the gaps the comparison found

**Status (2026-12-22): in progress.** The first two and the reading part of the last are done and [measured again](comparison.md#what-changed-since-the-second-comparison). The third is next.

The first [comparison](comparison.md) found LangGraph ahead of Sinuelo in four places. The causes were read from the code and from the times in the journal of each run.

| Where we lost | Why | What we are changing | State |
|---|---|---|---|
| Many runs on a slow model | A worker took 10 runs at a time, and a run keeps its place while the model answers | A higher default, chosen after measuring memory and the load on Postgres | Done: 100. 50 runs at once went from 0.86 to 4.13 runs/s; LangGraph does 4.12 |
| Short runs | The SDK asked whether the run had ended, and learned it late | The server holds the request and answers the moment the run ends | Done. The result arrives 6 ms after the last reply instead of 34, as with LangGraph. A 10-step run is still slower: 113 ms against 91 |
| Every step | Up to six commits between a model's reply and the next model call | Write what happens together in one commit. A step is still saved as started before it runs | Planned |
| Tools in a Python or TypeScript worker, above all in long runs | Each call parks the run, queues it again and reads its whole history twice | Read only the new events, and hand the run over less often | Done for the reading ([`decisions.md`](decisions.md#kept-states)). In a 1000-step run the last 20 steps went from 122 to 29 ms p50 and the run from 77 to 28 s (one round each); step 1000 against the first ones is still 1.7×, above the 1.5× target. In the comparison, with the old build in the same session, that run went from 95 to 39 s (42 in TypeScript); LangGraph takes 77. 10-step runs: 15.4 to 14.7 ms per step (median of 12 rounds), still almost three times LangGraph's step. Not done: a lone call still parks the run and queues it again |

One cost stays: starting a run takes an HTTP call and a queue, a few milliseconds more than a library inside the application.

**Done when:** the comparison is run again on the same setups after each change, and [`comparison.md`](comparison.md) shows the new numbers, better or not.

### Flat cost per step

**Status (2026-12-22): done for the worker's appends; the 1.5× target is met at the median, not in every round.** Last 50 steps of a 1000-step run against steps 2–50: ×1.26 tiny outputs, ×0.93 4 KB, ×1.21 HTTP tool (medians of 6 rounds; 2 of the 18 measurements were above 1.5, at ×1.73 and ×1.75, and one more at ×1.95). Before: ×8.8, ×12.5, ×13.3. Tool results and claims read only new events too since then; messages still replay the whole journal (≈25 ms for a 1000-step run). Numbers in [`benchmark.md`](benchmark.md#long-runs).

The problem, as measured before: `appendTx` reads and reduces the run's whole journal on every append, inside the transaction that holds the run's row lock. A step does three appends, so total work grows with the square of the run's length. One run, one worker, instant model and tools (2026-12-22, Linux, 4 CPUs, local Postgres 16; one round, so read the trend and not the exact values):

| Steps already in the run | Per step p50, tiny outputs | Per step p50, 4 KB tool results |
|---|---|---|
| 0–99 | 4.5 ms | 14.6 ms |
| 300–399 | 12.0 ms | 34.3 ms |
| 700–799 | 20.5 ms | 48.0 ms |
| 900–999 | 28.0 ms | not measured |

Next to a model call this is small for one run; the cost lands on the shared Postgres, which is already the bottleneck.

- **Incremental append:** the worker that holds the lease already has the state. Under the row lock, read only the events after its last sequence and apply them. Fencing and validation stay the same.
- **Other writers** (task completion, approvals, messages) still replay everything; measure them before adding a snapshot (Phase 2, long runs).

**Done when:** the `long` scenario meets the 1.5× target, a test proves the incremental state equals `Reduce(journal)`, and `make chaos` keeps `violations: 0`.

### Prompt caching of the history

The Anthropic adapter puts a cache breakpoint only on the system prompt, so the message history, the part that grows, is sent uncached on every step.

- **Cache breakpoint on the latest turn** as well, so each call reuses the prefix of the previous one.
- **Usage:** record cache writes and reads separately and price them as such; today they count as normal input, so the reported cost, and `max_cost`, are off.

**Done when:** a test checks the breakpoints in the request, and the run page and the metrics show cached tokens.

**Status (2026-12-22): done**, checked against a stub of the API only: no call to a real provider has confirmed the cache hit rate or the billed amounts.

### Parallel tool calls

**Status (2026-12-22): done.** Five 2 s calls take 2.07 s over HTTP (10.07 s before) and 2.25 s with tool workers (11.08 s before); numbers in [`benchmark.md`](benchmark.md#parallel-tool-calls), design in [`decisions.md`](decisions.md#parallel-tool-calls). No measurement above 5 calls.

The problem: tool calls in one model reply ran one after the other: five 2 s calls took 10 s, where a framework that runs them in parallel takes 2 s.

- **Scheduling:** schedule them together and resume when all finish; each keeps its own step, retries, approval and `UNKNOWN` handling. A concurrency limit per run.
- **Opt-out:** a way to keep calls in order, for tools that depend on it.

**Done when:** the `fanout` scenario meets the budget, and chaos runs with parallel steps keep `violations: 0`, with a new invariant: the next model call starts only after every call of the reply is resolved.

### Waiting out rate limits

**Status (2026-12-22): done**, tested against a stub of the API only. A rate limited or overloaded provider is waited for up to 1 hour by default, instead of failing the run after 5 attempts (see [`decisions.md`](decisions.md#waiting-out-the-provider)). Not done: nothing coordinates runs that wait for the same provider; each backs off on its own.

### Token streaming

**Status (2026-12-22): done**, checked against stubs of both providers' streaming APIs only. A client sees the reply as it is written, over `?deltas=true` and `reply_stream()` ([`decisions.md`](decisions.md#token-streaming)). The time to first token is within the budget one run at a time (p95 9 to 14 ms added), and not always with 20 or 50 runs started at once on 4 CPUs (83 to 168 ms), where the wait is mostly before the model is called.

Closes the open question in `decisions.md` and the "Not yet" in Conversations.

- **Not in the journal:** deltas are ephemeral. The journal keeps only the complete reply (`AGENT_REPLIED`, `STEP_COMPLETED`), so replay and guarantees do not change.
- **Path:** the worker streams from Anthropic/OpenAI and publishes deltas to the server; the SSE endpoint `GET /v1/runs/{id}/events` emits `step.delta` frames between persisted events. With workers in other processes, the channel is Postgres `NOTIFY` (small payloads) or a direct worker → API stream; choose using the benchmark.
- **Crash during a stream:** the client gets a `step.reset` and the retried step streams again from the start; the UI and the SDKs discard the partial text.
- **SDKs:** `async for chunk in run.reply_stream()` in Python, `for await` in TypeScript; `reply()` keeps working.
- **UI and examples:** the web chat example and the run page show text as it arrives.

**Done when:** a test kills a worker mid-stream and the client receives `step.reset` and then the full reply exactly once in the journal; the time to first token Sinuelo adds is in the benchmark and within the budget.

---

## Phase 2 — Operations

### Retention and compaction of `run_events`

Closes the open question in `decisions.md`.

- **Policy per tenant:** `retention_days` for finished runs (`COMPLETED`, `FAILED`, `CANCELLED`). Active, waiting and suspended runs are never touched.
- **Deletion:** a background job in the server deletes finished runs older than the policy in small batches (events, steps, tasks, approvals), with a metric of rows deleted.
- **Archive (optional):** before deleting, export the run's journal as JSONL to a directory or S3-compatible storage; `sinuelo runs export <id>` does the same on demand.
- **Partitioning:** evaluate monthly partitioning of `run_events` by `created_at` with the benchmark's numbers; dropping a partition is cheaper than `DELETE`. Decide from the data, not up front.
- **Long runs:** a conversation or a sleeping pipeline can have thousands of events. Compaction means a snapshot event with the projection and the conversation so far; replay starts from the latest snapshot. Replay cost does grow with length; do this only if it is still over budget after the incremental append in Phase 1.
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

## Phase 3 — Orchestration

### Schedules

- **Object:** `POST /v1/schedules {agent_name, cron | at, timezone, input, overlap: "skip" | "allow" | "cancel_previous"}`, plus list, pause and delete; in the CLI, UI and SDKs.
- **Firing:** the scheduler claims due schedules with `FOR UPDATE SKIP LOCKED` and creates the run with the idempotency key `schedule:<id>:<fire_time>`, so two servers or a crash never create a firing twice.
- **Missed firings** (server down): a `catch_up` policy, `none` by default (one run for the latest missed time).
- **Visibility:** next and last firing; runs carry `schedule_id`, filterable in the UI.

**Done when:** with servers killed during firings, each fire time yields exactly one run (new chaos invariant).

### Sub-runs

- **Sub-run:** a tool whose executor is another agent (`executor: {type: "agent", agent: "researcher"}`). Starting it records the child's id in the parent's journal; the parent waits (`RUN_WAITING` with reason `child`, holding no worker) and resumes with the child's output as the `tool_result`.
- **Idempotency:** the child's idempotency key comes from the parent's `step_key`, so a crashed parent that retries the step finds the same child instead of creating another.
- **Propagation:** cancelling the parent cancels children; a child's approvals show the parent in the UI; cost and limits roll up to the parent (`max_cost` applies to the tree).
- **UI:** the run page shows children as nested rows in the timeline; the trace keeps child runs linked to the parent span.

**Done when:** chaos runs with parent/child runs keep `violations: 0`, with new invariants: no child created twice for one parent step, and a parent completes only after all its children reach a final state.

---

## Phase 4 — Adoption

### Adapters

Thin layers over the SDKs and the HTTP API, each in its own package with an example and a test against `sinuelo dev`.

- **MCP:** tools exposed by an MCP server become Sinuelo tools (`executor: {type: "mcp", ...}`), keeping `idempotent` and `requires_approval` per tool. Also the reverse: an MCP server that lets an assistant start runs and decide approvals.

  **Status (2026-12-22): the first half is done** (design in [`decisions.md`](decisions.md#mcp-tools), example in `examples/mcp-tools`). Checked by hand against local servers built with the TypeScript and Python SDKs, not against a hosted one. Still open: the reverse server, OAuth, and resuming a broken response stream.
- **Vercel AI SDK (TypeScript):** use existing AI SDK `tool()` definitions as Sinuelo tools, and stream a run into `useChat` (depends on token streaming).
- **LangChain / LangGraph (Python):** wrap LangChain tools as Sinuelo tools; document how to move an existing agent loop into a run.
- **OpenAI-compatible model endpoints:** any server speaking the OpenAI API (vLLM, Ollama, gateways) through `openai:` with `*_BASE_URL`, documented and tested.

**Done when:** each adapter has an example that runs with `script:` (no model key) and a CI test, and the README lists them.

---

## Not on this roadmap yet

Cost limits per run and tenant, API key scopes and rate limiting, upgrade and backup guide, replay and evals from the journal. Their order depends on what the benchmarks and real use show.
