DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable
# Tests and the chaos harness get databases of their own: workers serve every
# tenant in a database, so a running `sinuelo dev` would pick up their runs.
TEST_DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo_test?sslmode=disable
BENCH_DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo_bench?sslmode=disable
CHAOS_DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo_chaos?sslmode=disable

EXE := $(if $(filter Windows_NT,$(OS)),.exe,)

.PHONY: ui dev doctor build up down test test-unit test-integration server tenant chaos chaos-demo chaos-sabotage bench bench-quick

build:
	go build -o bin/sinuelo$(EXE) ./cmd/sinuelo
	go build -o bin/chaos$(EXE) ./cmd/chaos
	go build -o bin/bench$(EXE) ./cmd/bench

up:
	docker compose up -d --wait

down:
	docker compose down

test-unit:
	go test ./internal/...

test-integration: up
	SINUELO_TEST_DATABASE_URL="$(TEST_DB_URL)" go test -count=1 ./tests/integration/...

test: test-unit test-integration

# Everything local in one process; creates a dev API key in .sinuelo/dev.json.
dev: up
	SINUELO_DATABASE_URL="$(DB_URL)" go run ./cmd/sinuelo dev

# Rebuild the web UI into internal/ui/dist (embedded in the binary; the built
# files are committed, so building Sinuelo itself never needs Node).
ui:
	cd ui && npm ci && npm run build

doctor:
	SINUELO_DATABASE_URL="$(DB_URL)" go run ./cmd/sinuelo doctor

server: up
	SINUELO_DATABASE_URL="$(DB_URL)" go run ./cmd/sinuelo server

tenant: up
	SINUELO_DATABASE_URL="$(DB_URL)" go run ./cmd/sinuelo tenant create --name $(or $(NAME),default)

# Kill processes and restart Postgres for 3 minutes; exits 1 on any violation.
chaos: up build
	bin/chaos$(EXE) -bin bin/sinuelo$(EXE) -db "$(CHAOS_DB_URL)" -duration 3m -runs 150 -faults 0.3 -pg-restart-every 45s

# Short session for showing it live.
chaos-demo: up build
	bin/chaos$(EXE) -bin bin/sinuelo$(EXE) -db "$(CHAOS_DB_URL)" -duration 30s -runs 25 -kill-every 2s

# Proves the harness catches bugs: declares non-idempotent tools idempotent; must fail.
chaos-sabotage: up build
	! bin/chaos$(EXE) -bin bin/sinuelo$(EXE) -db "$(CHAOS_DB_URL)" -duration 45s -runs 50 -faults 0.3 -sabotage

# Throughput and latency on the real runtime (fake model, no-op tools); see docs/benchmark.md.
bench: up build
	bin/bench$(EXE) -bin bin/sinuelo$(EXE) -db "$(BENCH_DB_URL)" -pool-max-conns 5 -json bin/benchmark.json

# Short case: fails if steps/s drops more than 35% against docs/benchmark.json
# (the steps case varies about 20% between rounds on one machine).
bench-quick: up build
	bin/bench$(EXE) -bin bin/sinuelo$(EXE) -db "$(BENCH_DB_URL)" -scenarios steps -workers 4 -runs 200 -pool-max-conns 5 -baseline docs/benchmark.json -max-regression 0.35
