DB_URL ?= postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable

.PHONY: build up down test test-unit test-integration server tenant

build:
	go build -o bin/sinuelo ./cmd/sinuelo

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
