# Sinuelo

Durable runtime para agentes de IA: execuções persistentes, recuperáveis e observáveis, com core em Go, PostgreSQL como fonte da verdade e SDK Python.

> Agents decide what to do. The runtime controls how execution happens, persists progress, and guarantees recoverability within its defined execution boundaries.

- Decisões de arquitetura: [docs/decisions.md](docs/decisions.md)

**Status:** Fases 1–3 concluídas: journal de eventos, state machine, API multi-tenant, workers com leases/fencing/heartbeat/recuperação, e agentes reais: Anthropic (SDK oficial) e OpenAI, tools HTTP, retries com backoff e idempotência. O agente `fake:echo` continua disponível para testes rápidos.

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

## Agente com LLM e tools

O worker lê `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` (e `*_BASE_URL` opcionais).

```json
{
  "name": "analista",
  "configuration": {
    "model": "anthropic:claude-opus-5-5",
    "instructions": "Você analisa clientes.",
    "effort": "medium",
    "tools": [{
      "name": "get_customer",
      "description": "Busca um cliente",
      "input_schema": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]},
      "executor": {"type": "http", "url": "https://crm.internal/tools/get_customer", "timeout_ms": 5000,
                   "headers": {"Authorization": "env:CRM_TOKEN"}},
      "idempotent": true
    }]
  }
}
```

- `model` é `provider:modelo` (`anthropic:…`, `openai:…`, `fake:echo`).
- A tool recebe um POST com `{run_id, step_key, idempotency_key, tool, input}` e o header `Idempotency-Key`, igual em todas as tentativas do mesmo step.
- Valores de header `env:NOME` são lidos do ambiente do worker; segredos nunca vão para o journal.
- Tools são **não idempotentes por padrão**: se o resultado for incerto (timeout, 5xx), o step vai para `UNKNOWN` e a run é suspensa para reconciliação, em vez de repetir às cegas. `429`/`503` e conexão recusada são retentados sempre.
- Erro definitivo de tool (4xx) volta para o modelo como `tool_result` com erro; a run continua.
- Custo por chamada vem da tabela de preços em `internal/llm` ou de `"pricing": {"input_per_mtok", "output_per_mtok"}` na configuração.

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
| `internal/agent` | interface de agente, agente LLM (loop modelo → tools) e agente `fake` |
| `internal/llm` | adapters Anthropic (SDK oficial) e OpenAI, classificação de erros, preços |
| `internal/tools` | executor de tools HTTP e classificação de falhas (definitiva / não processada / incerta) |
| `internal/retry` | backoff exponencial com jitter e `Retry-After` |
| `internal/engine` | executa uma run com lease: recuperação de steps, loop de decisão |
| `internal/worker` | pool, claim, heartbeat, reaper, LISTEN/NOTIFY, shutdown |
| `internal/api` | HTTP/JSON v1 |
| `migrations` | SQL embutido no binário |
