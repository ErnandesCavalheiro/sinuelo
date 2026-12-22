# Contributing to Sinuelo

Thanks for your interest! Bug reports, docs fixes and code are all welcome. Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## Before you start

- For anything bigger than a small fix, open an issue first so we can agree on the approach.
- Architectural choices are recorded in [docs/decisions.md](docs/decisions.md). If your change touches the runtime's guarantees (leases, fencing, the event journal, recovery), read it first and update it in the same PR.
- Security problems: do **not** open a public issue, see [SECURITY.md](SECURITY.md).

## Development setup

Requires Go 1.27.4+ and Docker. Python 3.11+ and Node 20+ only if you work on the SDKs or the UI.

```sh
docker compose up -d --wait   # Postgres 17 on localhost:55432
make dev                      # API on :8090 + a worker
```

## Running the tests

```sh
make test-unit          # go test ./internal/...
make test-integration   # needs Postgres; uses its own sinuelo_test database
make chaos-demo         # 30s chaos session that kills real processes
```

SDKs:

```sh
cd sdk/python && pip install -e ".[dev]" && pytest
cd sdk/typescript && npm ci && npm test
```

Set `SINUELO_E2E=1` to also run the SDK end-to-end tests against a real server. CI runs on a PR only the jobs its files can affect (`scripts/ci-changes.sh`, tested by `scripts/test-ci-changes.sh`); changes to the runtime include the SDK end-to-end tests and a 60-second chaos run, and every push to `main` runs everything. `ci-ok` sums up the result and is the one check to require in branch protection. Releases are described in [docs/releasing.md](docs/releasing.md).

The web UI is built into `internal/ui/dist` and committed, so if you change `ui/`, run `make ui` and commit the result. CI rebuilds it with the Node version in `ui/.nvmrc` and fails when it differs.

The website lives in `site/` (`npm ci && npm run dev`; `npm run build && npm run check` before sending). Its releases, roadmap, benchmark, examples and contributing pages are generated from the Markdown and JSON in this repository, so edit those files and not a copy.

## Pull requests

- Keep each PR focused on one change, and add tests for it.
- `go vet ./...`, `golangci-lint run` and the tests must pass; CI checks them.
- New migrations go in `migrations/` with both `up` and `down` files and the next number.
- Write commit messages in the imperative, and explain *why* in the body when it isn't obvious.

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
