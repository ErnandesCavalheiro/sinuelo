# Sinuelo

Durable runtime para agentes de IA: execuções persistentes, recuperáveis e observáveis, com core em Go, PostgreSQL como fonte da verdade e SDK Python.

> Agents decide what to do. The runtime controls how execution happens, persists progress, and guarantees recoverability within its defined execution boundaries.

- Decisões de arquitetura: [docs/decisions.md](docs/decisions.md)

**Status:** Fases 1–5 concluídas: journal de eventos, state machine, API multi-tenant, workers com leases/fencing/heartbeat/recuperação, e agentes reais: Anthropic (SDK oficial) e OpenAI, tools HTTP, retries com backoff e idempotência. Fase 4: SDK Python, tools executadas por workers Python, aprovação humana, reconciliação de steps incertos, retomada após limite e streaming de eventos (SSE). Fase 5: harness de caos que mata processos de verdade e verifica as garantias (veja abaixo). O agente `fake:echo` continua disponível para testes rápidos.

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

## SDK Python

O SDK fica em [`sdk/python`](sdk/python). Tools Python rodam no seu processo; o worker só faz HTTP de saída (long-poll), sem porta aberta.

```python
from sinuelo import Sinuelo, Agent, tool, ToolContext, PermanentToolError

@tool(idempotent=True)
async def get_customer(customer_id: str) -> dict:
    """Busca um cliente no CRM."""
    return {"id": customer_id, "name": "Carla"}

@tool(requires_approval=True)
async def close_account(ctx: ToolContext, customer_id: str) -> str:
    """Encerra a conta do cliente."""
    return "closed"  # ctx.idempotency_key é estável entre tentativas

support = Agent(name="suporte", model="anthropic:claude-opus-5-5",
                instructions="Você é o suporte.", tools=[get_customer, close_account], max_steps=15)

sinuelo = Sinuelo()          # SINUELO_API_KEY / SINUELO_URL
sinuelo.serve(support)       # registra o agente e executa as tools (bloqueante)
```

Em outro processo:

```python
run = await sinuelo.run(support, "Encerre a conta 42", idempotency_key="ticket-4821")
async for event in run.stream(): print(event["type"])
for a in await sinuelo.approvals.list(): await sinuelo.approvals.approve(a, by="ana")
result = await run.wait()
```

Falhas de tool: `PermanentToolError` volta ao modelo; `NotProcessed` é retentada sempre; qualquer outra exceção é tratada como incerta (retentada só se `idempotent=True`, senão o step fica `UNKNOWN` e a run suspende até `sinuelo.runs.reconcile(...)`).

Endpoints novos: `POST /v1/tasks/poll|{id}/heartbeat|{id}/complete|{id}/fail` (protocolo dos tool workers), `GET /v1/approvals`, `POST /v1/runs/{id}/approvals/{aid}`, `POST /v1/runs/{id}/steps/{key}/reconcile`, `POST /v1/runs/{id}/resume`, e `GET /v1/runs/{id}/events` com `Accept: text/event-stream`. Runs podem ser criadas por `agent_name`; registrar um agente com a mesma configuração não cria versão nova.

## Testes

```sh
go test ./internal/...                                       # unitários
SINUELO_TEST_DATABASE_URL=postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable \
  go test -count=1 ./tests/integration/...                   # integração (Postgres real)
cd sdk/python && python -m venv .venv && .venv/Scripts/pip install -e ".[dev]"
.venv/Scripts/python -m pytest                               # SDK (unitários)
SINUELO_E2E=1 .venv/Scripts/python -m pytest                 # SDK ponta a ponta: binário real + Anthropic falso
```

## Caos: provando as garantias

`cmd/chaos` sobe o servidor, 3 workers Go e 2 tool workers como **processos separados**, cria runs com planos aleatórios de tools (HTTP e worker, idempotentes ou não, mais `sleep`) e, durante alguns minutos:

- mata processos com `kill -9` / `TerminateProcess` (workers, tool workers e o próprio servidor);
- reinicia o Postgres (`-pg-restart-every`);
- injeta falhas no modelo falso (429, 529) e no "mundo externo" (503 sem efeito, 500 **depois** de aplicar o efeito, timeout depois de aplicar).

Depois espera tudo assentar. Os steps que ficaram `UNKNOWN` são reconciliados consultando o ledger do sistema externo, como faria um operador. Aí ele verifica:

- o journal não tem buracos, faz replay sem erro e bate com as projeções (`runs`, `steps`);
- nenhum step foi concluído duas vezes e nenhuma tool não idempotente aplicou o efeito duas vezes;
- só runs `RUNNING` têm lease, os fencing tokens não voltam atrás e não sobra task órfã;
- toda run terminou e retries de criação com `Idempotency-Key` não duplicaram runs.

```sh
make chaos            # 3 min, 150 runs; sai com 1 se houver qualquer violação
make chaos-demo       # 30 s, para mostrar ao vivo
make chaos-sabotage   # declara tools não idempotentes como idempotentes: o harness TEM que acusar
```

Relatório da última execução: [`docs/chaos-report.md`](docs/chaos-report.md). O mesmo verificador (`internal/chaos`) roda ao final de cada teste de integração.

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
| `internal/api` | API HTTP v1, protocolo de tasks, SSE |
| `internal/chaos` | verificador de invariantes (journal, projeções, leases, tasks) |
| `cmd/chaos` | harness de caos com processos reais |
| `sdk/python` | SDK Python: `Agent`, `@tool`, `http_tool`, cliente async e tool worker |
| `migrations` | SQL embutido no binário |
