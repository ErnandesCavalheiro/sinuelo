# Changelog

All notable changes to this project are documented here. The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows [Semantic Versioning](https://semver.org/). Before 1.0.0, a minor version may break compatibility.

The runtime and each SDK are versioned and released separately; see [docs/releasing.md](docs/releasing.md).

## [Unreleased]

### Added

- Release workflows: runtime binaries and a multi-arch container image from `v*` tags, and the Python SDK on PyPI from `sdk-python-v*` tags.
- A `Dockerfile` and `docker-compose.quickstart.yml`, to try Sinuelo without Go or a checkout.
- CI checks on every pull request: SDK end-to-end tests, a 60-second chaos run and the Python package. A longer chaos run every night.
- A code of conduct and issue templates.
- `sinuelo key create`, `key list` and `key revoke`, to manage a tenant's API keys.
- `SINUELO_TOOL_ALLOWED_HOSTS`, the only hosts HTTP tools may call; `SINUELO_METRICS_TOKEN`, a Bearer token for `/metrics`.
- Prompt caching of the conversation history on Anthropic models. Cached tokens are recorded, priced and shown in the metrics and on the run page.
- A `long` benchmark scenario: what a step costs early and late in a 1000-step run.

### Changed

- **Breaking:** an `env:NAME` header value in an HTTP tool is read only if the worker binds that variable to the tool's host in `SINUELO_TOOL_ENV`, a comma-separated list of `NAME=host[:port]`. By default no variable is readable. To upgrade, list each variable your tools use, for example `SINUELO_TOOL_ENV=CRM_TOKEN=crm.internal`.
- **Breaking:** HTTP tools do not follow redirects, and can never call link-local or cloud metadata addresses.
- **Breaking:** with `SINUELO_METRICS_ADDR` set, `/metrics` is served only there and no longer on the API port.
- **Breaking:** a run with `max_cost` on an Anthropic or OpenAI model that has no known price and no `pricing` is refused (422 `unpriced_model`). The limit used to be ignored.
- A worker's appends read only the events it has not seen instead of the run's whole journal, so a step no longer gets much slower as a run grows.
- `sinuelo version` reports the release version, or the module version Go built the binary from.
- A run whose execution keeps ending in an unexpected worker error is retried with exponential backoff and, after 10 errors in a row, suspended with the reason `worker_error`. Continue it with `sinuelo runs resume`.

### Fixed

- CI runs the integration tests; it was skipping them and reporting success.
- A run that always fails with a worker error, or whose journal cannot be read, no longer holds back newer runs.

## TypeScript SDK 0.1.0 - 2026-12-19

First release on [npm](https://www.npmjs.com/package/sinuelo/v/0.1.0): agents, tools with Zod inputs, runs, event streaming, approvals, reconciliation, conversations and typed errors, for Node.js 20+.

[Unreleased]: https://github.com/ErnandesCavalheiro/sinuelo/commits/main
