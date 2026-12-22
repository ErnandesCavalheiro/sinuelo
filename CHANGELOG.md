# Changelog

All notable changes to this project are documented here. The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows [Semantic Versioning](https://semver.org/). Before 1.0.0, a minor version may break compatibility.

The runtime and each SDK are versioned and released separately; see [docs/releasing.md](docs/releasing.md).

## [0.2.0] - 2026-12-22

The first published version of the runtime. The changes are against running it from source before. Use it with version 0.2.0 of the SDKs.

### Added

- Release workflows: runtime binaries and a multi-arch container image from `v*` tags, and the Python SDK on PyPI from `sdk-python-v*` tags.
- A `Dockerfile` and `docker-compose.quickstart.yml`, to try Sinuelo without Go or a checkout.
- CI checks on every pull request: SDK end-to-end tests, a 60-second chaos run and the Python package. A longer chaos run every night.
- A code of conduct and issue templates.
- `sinuelo key create`, `key list` and `key revoke`, to manage a tenant's API keys.
- `SINUELO_TOOL_ALLOWED_HOSTS`, the only hosts HTTP tools may call; `SINUELO_METRICS_TOKEN`, a Bearer token for `/metrics`.
- Prompt caching of the conversation history on Anthropic models. Cached tokens are recorded, priced and shown in the metrics and on the run page.
- Token streaming. `GET /v1/runs/{id}/events?deltas=true` also sends `step.delta` and `step.reset` frames with the reply as the model writes it; `reply_stream()` in the Python SDK and `replyStream()` in TypeScript iterate it. The run page shows it. The journal is unchanged. Upgrade the server and the workers to get it; older clients are not affected. Workers now ask the model provider for a streamed reply; set `SINUELO_STREAMING=off` on a worker if yours cannot stream or reports no token usage when it does.
- `chunk_delay_ms` in a `script:` reply, to imitate a model that writes slowly.
- A `ttft` benchmark scenario: the time to first token Sinuelo adds over the model.
- A `long` benchmark scenario: what a step costs early and late in a 1000-step run.
- `max_parallel_tools` in an agent's configuration (`max_parallel_tools` in the Python SDK, `maxParallelTools` in TypeScript): how many tool calls of one reply run at once, 10 by default, 1 to run them in order.
- `rate_limit_max_wait_seconds` in an agent's configuration (`rate_limit_max_wait_seconds` in Python, `rateLimitMaxWaitSeconds` in TypeScript): how long to wait for a rate limited or overloaded model provider.
- A `fanout` benchmark scenario: a reply with 5 slow tool calls.
- A comparison with a plain loop and LangGraph on the same agent, with its code and raw results: [docs/comparison.md](docs/comparison.md).
- MCP tools: an agent can use the tools of an MCP server over Streamable HTTP (`executor: {"type": "mcp"}`), listed with `mcp_tools` in the Python SDK and `mcpTools` in TypeScript. They have the guarantees and limits of HTTP tools. Upgrade the server and workers before registering such an agent.

### Changed

- **Breaking:** an `env:NAME` header value in an HTTP tool is read only if the worker binds that variable to the tool's host in `SINUELO_TOOL_ENV`, a comma-separated list of `NAME=host[:port]`. By default no variable is readable. To upgrade, list each variable your tools use, for example `SINUELO_TOOL_ENV=CRM_TOKEN=crm.internal`.
- **Breaking:** HTTP tools do not follow redirects, and can never call link-local or cloud metadata addresses.
- **Breaking:** with `SINUELO_METRICS_ADDR` set, `/metrics` is served only there and no longer on the API port.
- **Breaking:** a run with `max_cost` on an Anthropic or OpenAI model that has no known price and no `pricing` is refused (422 `unpriced_model`). The limit used to be ignored.
- A worker's appends read only the events it has not seen instead of the run's whole journal, so a step no longer gets much slower as a run grows.
- Recording a tool worker's result and claiming a run also read only new events. Each server and worker keeps recent run states in memory, up to 64 MiB (`SINUELO_STATE_CACHE_MB`).
- **Behavior change:** the tool calls of one model reply run at the same time instead of one after the other, and the model is called again when all have ended. If your tools depend on the order of the calls, set `max_parallel_tools` to 1. Runs created before the upgrade keep running their calls one at a time.
- **Breaking (upgrade):** the journal has a new event, `STEP_DISPATCHED`, that older servers and workers cannot read. Upgrade the server and all workers together.
- A call that needs approval or becomes `UNKNOWN` no longer stops the other calls of the same reply. An approved call starts without waiting for the other decisions. A run waiting for several tool workers has reason `tools`.
- **Behavior change:** a rate limited or overloaded model provider (429, 529) no longer fails the run after 5 attempts. It is retried for up to 1 hour, parked between attempts, within `max_duration`. Agents with an explicit `retry` behave as before.
- Workers ask Anthropic and OpenAI for streamed responses, also when nobody follows the reply. A server with followers uses one more connection beyond `SINUELO_DB_MAX_CONNS`.
- Tool workers are woken by Postgres `NOTIFY` when a task is ready instead of checking every 200 ms. A task retried after a backoff is picked up by polling, within 1 second. Adds migration 6, and one connection per API process beyond `SINUELO_DB_MAX_CONNS`.
- OpenAI's `insufficient_quota` fails the run at once instead of being retried.
- **Behavior change:** a worker takes up to 100 runs at a time by default instead of 10, so many runs on a slow model no longer queue. It can make as many model calls at once: set `SINUELO_WORKER_CONCURRENCY` to protect a rate limit or a small machine.
- `GET /v1/runs/{id}` accepts `wait_seconds` and `until` (`end` or `reply`): the server holds the request and answers as soon as the run gets there. The SDKs' `wait()` and `reply()` use it. With an older server they check from 50 ms on, less and less often, up to the poll interval.
- `sinuelo version` reports the release version, or the module version Go built the binary from.
- A run whose execution keeps ending in an unexpected worker error is retried with exponential backoff and, after 10 errors in a row, suspended with the reason `worker_error`. Continue it with `sinuelo runs resume` or from the web UI, which shows the error.

### Fixed

- CI runs the integration tests; it was skipping them and reporting success.
- A tool result with a NUL character, half of a surrogate pair or invalid UTF-8 is stored, with U+FFFD in its place. Postgres refused it, so a call that worked ended as unknown, or its run never completed. Requests to the API get the same treatment.
- An HTTP tool call could be sent twice without a journal record when a reused connection closed before the response, even for a non-idempotent tool. It is now an unknown outcome.
- A run that always fails with a worker error, or whose journal cannot be read, no longer holds back newer runs.
- TypeScript SDK: aborting the `signal` of `wait()` or `reply()` rejects with the abort reason. It used to send requests without pause until the run ended.

## Python SDK 0.2.0 - 2026-12-22

First release on [PyPI](https://pypi.org/project/sinuelo/0.2.0/), for Python 3.11+: agents, tools, runs, event streaming, `reply_stream()`, MCP tools, approvals, reconciliation, conversations and typed errors.

## TypeScript SDK 0.2.0 - 2026-12-22

- `replyStream()`: the reply as the model writes it.
- `mcpTools()`: tools of an MCP server.
- `maxParallelTools` and `rateLimitMaxWaitSeconds` in an agent.
- `wait()` and `reply()` return as soon as the run gets there, with a server from 0.2.0 on.
- Aborting the `signal` of `wait()` or `reply()` rejects with the abort reason. It used to send requests without pause until the run ended.

## TypeScript SDK 0.1.0 - 2026-12-19

First release on [npm](https://www.npmjs.com/package/sinuelo/v/0.1.0): agents, tools with Zod inputs, runs, event streaming, approvals, reconciliation, conversations and typed errors, for Node.js 20+.

[0.2.0]: https://github.com/ErnandesCavalheiro/sinuelo/releases/tag/v0.2.0
