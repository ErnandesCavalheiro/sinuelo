# Sinuelo

Durable runtime para agentes de IA: execuções persistentes, recuperáveis e observáveis, com core em Go, PostgreSQL como fonte da verdade e SDK Python.

> Agents decide what to do. The runtime controls how execution happens, persists progress, and guarantees recoverability within its defined execution boundaries.

- Decisões de arquitetura: [docs/decisions.md](docs/decisions.md)

**Status:** Fases 1 e 2 concluídas: journal de eventos, reducer, state machine, API multi-tenant, e workers com leases, fencing tokens, heartbeat, reaper de leases expiradas, cancelamento cooperativo e graceful shutdown. Agentes reais (LLM e tools) chegam na Fase 3; por enquanto existe o agente `fake:echo`.

## Rodando localmente

Requer Go 1.24+ e Docker.

```sh
docker compose up -d --wait                      # Postgres 17 em localhost:55432
go run ./cmd/sinuelo tenant create --name dev    # imprime a API key
go run ./cmd/sinuelo dev                         # API em :8090 + worker no mesmo processo
# ou separados: `sinuelo server` e quantos `sinuelo worker` quiser
```

```sh
curl -X POST localhost:8090/v1/agents -H "Authorization: Bearer $KEY" \
  -d '{"name":"demo","configuration":{"model":"fake:echo","fake":{"steps":3,"step_delay_ms":500}}}'
curl -X POST localhost:8090/v1/runs -H "Authorization: Bearer $KEY" \
  -d '{"agent_id":"<id>","input":{"message":"oi"}}'
```

## Testes

```sh
go test ./internal/...                                       # unitários
SINUELO_TEST_DATABASE_URL=postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable \
  go test -count=1 ./tests/integration/...                   # integração (Postgres real)
```

## Estrutura

| Caminho | Conteúdo |
|---|---|
| `cmd/sinuelo` | binário único (`server`, `worker`, `dev`, `migrate`, `tenant create`) |
| `internal/domain` | estados de run/step e transições válidas |
| `internal/events` | tipos de evento e o reducer (journal → estado) |
| `internal/store` | Postgres: append transacional + projeções, fencing |
| `internal/agent` | interface de agente + agente `fake` |
| `internal/engine` | executa uma run com lease: recuperação de steps, loop de decisão |
| `internal/worker` | pool, claim, heartbeat, reaper, LISTEN/NOTIFY, shutdown |
| `internal/api` | HTTP/JSON v1 |
| `migrations` | SQL embutido no binário |
