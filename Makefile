DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable
# The chaos harness gets a database of its own: its workers serve every tenant.
CHAOS_DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo_chaos?sslmode=disable

EXE := $(if $(filter Windows_NT,$(OS)),.exe,)

.PHONY: build up down test test-unit test-integration server tenant chaos chaos-demo chaos-sabotage

build:
	go build -o bin/sinuelo$(EXE) ./cmd/sinuelo
	go build -o bin/chaos$(EXE) ./cmd/chaos

up:
	docker compose up -d --wait

down:
	docker compose down

test-unit:
	go test ./internal/...

test-integration: up
	SINUELO_TEST_DATABASE_URL="$(DB_URL)" go test -count=1 ./tests/integration/...

test: test-unit test-integration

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
