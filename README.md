# Sinuelo

Durable runtime para agentes de IA: execuções persistentes, recuperáveis e observáveis, com core em Go, PostgreSQL como fonte da verdade e SDK Python.

> Agents decide what to do. The runtime controls how execution happens, persists progress, and guarantees recoverability within its defined execution boundaries.

- Decisões de arquitetura: [docs/decisions.md](docs/decisions.md)

**Status:** Fases 1–6 concluídas: journal de eventos, state machine, API multi-tenant, workers com leases/fencing/heartbeat/recuperação, e agentes reais: Anthropic (SDK oficial) e OpenAI, tools HTTP, retries com backoff e idempotência. Fase 4: SDK Python (e, na Fase 7, TypeScript), tools executadas por workers Python, aprovação humana, reconciliação de steps incertos, retomada após limite e streaming de eventos (SSE). Fase 5: harness de caos que mata processos de verdade e verifica as garantias (veja abaixo). Fase 6: experiência de desenvolvimento (CLI para operar runs, saída legível, `sinuelo doctor`) e observabilidade (métricas Prometheus, traces OpenTelemetry). O agente `fake:echo` continua disponível para testes rápidos.

## Rodando localmente

Requer Go 1.24+ e Docker.

```sh
docker compose up -d --wait        # Postgres 17 em localhost:55432
go run ./cmd/sinuelo dev           # API em :8090 + worker no mesmo processo
```

Abra **http://localhost:8090** para a UI web: runs ao vivo, linha do tempo dos passos, aprovações e reconciliação com um clique.

`sinuelo dev` aplica as migrations, cria um tenant local e salva a API key em `.sinuelo/dev.json`. O CLI e o SDK Python acham esse arquivo sozinhos, então nada precisa ser configurado. Depois, em outro terminal:

```sh
python examples/hello/hello.py     # uma run que sobrevive a matar o servidor
sinuelo runs list                  # o que está acontecendo
sinuelo runs tail <id>             # acompanhar uma run ao vivo
sinuelo doctor                     # quando algo parece errado
```

Em produção, separe os papéis: `sinuelo server` (API) e quantos `sinuelo worker` quiser. Crie tenants com `sinuelo tenant create --name <nome>`. `sinuelo help` lista tudo; `sinuelo help env` lista as variáveis de ambiente.

### O que aparece no terminal

Cada processo descreve o que fez, uma linha por acontecimento, com o id curto da run e, quando você precisa agir, o comando para isso:

```
00:41:37  3e07bef4  closer v1              ▶ started · on worker-1
00:41:37  3e07bef4  model #1               ✓ replied · 812ms · 1.2k→48 tok · $0.0061
00:41:37  3e07bef4  close_account #2       ⏸ needs approval · sinuelo approvals approve ed87fc10
00:41:37  61fa1e6b  get_customer #2        ✓ done · 485ms
00:41:37  61fa1e6b  support v1             ■ completed · 3 steps · $0.0003 · 652ms
```

Fora de um terminal (redirecionado, em container), a saída vira JSON, um objeto por linha. Force com `SINUELO_LOG_FORMAT=pretty|json`; `SINUELO_LOG_LEVEL=debug` mostra os detalhes internos e `NO_COLOR` desliga as cores.

### Operando runs pelo CLI

| Comando | Faz |
|---|---|
| `sinuelo runs list [--status suspended] [--agent nome]` | lista runs |
| `sinuelo runs show <id>` | passos, custo, erro e o que está esperando por você |
| `sinuelo runs tail <id>` | segue uma run ao vivo (SSE) |
| `sinuelo runs cancel <id>` / `runs resume <id> --max-steps N` | cancela / retoma após um limite |
| `sinuelo approvals` / `approvals approve <id>` / `reject` | decisões humanas pendentes |
| `sinuelo reconcile <run> <step> completed\|failed\|retry` | resolve um passo de resultado incerto |
| `sinuelo agents` / `sinuelo workers` | agentes registrados / workers e sua saúde |

Ids curtos funcionam como no git: os 8 caracteres que aparecem nos logs, ou qualquer prefixo sem ambiguidade.

### Usando a API diretamente

```sh
KEY=$(jq -r .api_key .sinuelo/dev.json)
curl -X POST localhost:8090/v1/agents -H "Authorization: Bearer $KEY" \
  -d '{"name":"demo","configuration":{"model":"fake:echo","fake":{"steps":3,"step_delay_ms":500}}}'
curl -X POST localhost:8090/v1/runs -H "Authorization: Bearer $KEY" \
  -d '{"agent_name":"demo","input":{"message":"oi"}}'
```

## Exemplos

[`examples/`](examples/README.md) tem programas curtos que mostram cada garantia, a maioria sem chave de modelo: aprovação humana, pagamento que sobrevive a quedas sem cobrar duas vezes, reconciliação de uma chamada incerta, um pipeline que dorme com tudo desligado e um agente com tools em Python e TypeScript.

Eles usam o modelo roteirizado `script:<nome>`: a configuração do agente traz `"script": [...]`, uma lista de respostas (texto e chamadas de tool, com `{{message}}` e `{{result}}`), e a N-ésima chamada ao modelo recebe a N-ésima resposta. O resto é o runtime de verdade. Serve também para testes e demos sem custo.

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

sinuelo = Sinuelo()          # argumentos, SINUELO_API_KEY / SINUELO_URL, ou .sinuelo/dev.json
sinuelo.serve(support)       # registra o agente e executa as tools (bloqueante)
```

Em outro processo:

```python
run = await sinuelo.run(support, "Encerre a conta 42", idempotency_key="ticket-4821")
async for event in run.stream(): print(event["type"])
for a in await sinuelo.approvals.list(): await sinuelo.approvals.approve(a, by="ana")
result = await run.wait()
```

`serve()` imprime um cabeçalho (servidor, agentes, tools) e uma linha por chamada de tool, a menos que sua aplicação já tenha configurado `logging`. Erros do SDK são tipados (`Unauthorized`, `NotFound`, `Conflict`, `Unavailable`, `ConnectionFailed`, `ConfigError`, todos `SinueloError`) e trazem uma dica do que fazer; o pacote é tipado (`py.typed`).

Falhas de tool: `PermanentToolError` volta ao modelo; `NotProcessed` é retentada sempre; qualquer outra exceção é tratada como incerta (retentada só se `idempotent=True`, senão o step fica `UNKNOWN` e a run suspende até `sinuelo.runs.reconcile(...)`).

Endpoints novos: `POST /v1/tasks/poll|{id}/heartbeat|{id}/complete|{id}/fail` (protocolo dos tool workers; o poll declara `serves: {"<agente>": ["<tool>"]}`, porque tasks são roteadas por agente e tool), `GET /v1/approvals`, `POST /v1/runs/{id}/approvals/{aid}`, `POST /v1/runs/{id}/steps/{key}/reconcile`, `POST /v1/runs/{id}/resume`, e `GET /v1/runs/{id}/events` com `Accept: text/event-stream`. Runs podem ser criadas por `agent_name`; registrar um agente com a mesma configuração não cria versão nova.

Exemplos completos em [`examples/`](examples).

## SDK TypeScript

Em [`sdk/typescript`](sdk/typescript), com a mesma API do SDK Python: tools com input em Zod (o schema que o modelo vê sai dele, e entrada inválida volta para o modelo sem chegar no seu código), `serve()`, `run()`, `wait()`, `stream()`, aprovações, reconciliação, erros tipados com dica e a mesma saída de terminal. Node 20+, uma dependência (Zod).

```ts
const getCustomer = tool({
  name: "get_customer", description: "Look up a customer by id.",
  input: z.object({ customerId: z.string() }), idempotent: true,
  run: async ({ customerId }, ctx) => crm.get(customerId, { idempotencyKey: ctx.idempotencyKey }),
});
await new Sinuelo().serve(new Agent({ name: "support", model: "anthropic:claude-opus-5-5", tools: [getCustomer] }));
```

## UI web

Servida pelo próprio binário em `/ui/` (o build fica embutido; desligue com `SINUELO_UI=off`). Ela é independente dos SDKs: fala só com a API HTTP pública, com a mesma chave que qualquer cliente.

- **Runs**: filtros por estado em linguagem simples (`Needs you`, `Waiting`, ...), busca por id (`/`), filtro por agente; a URL guarda o filtro.
- **Run**: uma frase diz o que está acontecendo agora ("Waiting for a tool worker to run close_account", "Sleeping; wakes up in 2h"). Quando a run depende de alguém, o cartão com a decisão aparece no topo: aprovar ou rejeitar, dizer se uma chamada incerta aconteceu, ou subir um limite e retomar. Abaixo, a linha do tempo dos passos (duração, tokens e custo; clique para ver entrada, saída, erros e tentativas anteriores) e o journal bruto. Tudo atualiza ao vivo por SSE.
- **Needs you**: tudo que está parado esperando uma pessoa, com contador na barra lateral.
- **Agents** e **Workers**: versões e configuração; saúde, ocupação e heartbeat.

Com `sinuelo dev`, a UI entra sem pedir chave quando aberta na mesma máquina; em outros casos, pede uma API key, guardada só no navegador. Para mexer na UI: `cd ui && npm install && npm run dev` (Vite em :5173 com proxy para a API em :8090); `make ui` gera o build embutido.

## Observabilidade

**Métricas.** `GET /metrics` na porta da API, no formato do Prometheus (desligue com `SINUELO_METRICS=off`; workers sem API expõem em `SINUELO_METRICS_ADDR=:9464`). Os contadores vêm do journal: runs iniciadas e finalizadas por agente e status, passos por tipo, nome e resultado (incluindo `unknown`), duração de passos e runs, retries, tokens e custo por modelo, requisições HTTP por rota. Os gauges leem o Postgres no scrape, então todo processo reporta o mesmo valor: runs por status, runs prontas e há quanto tempo a mais antiga espera, aprovações pendentes, passos a reconciliar, tarefas de tools na fila e workers ativos.

**Traces.** Com `OTEL_EXPORTER_OTLP_ENDPOINT` definido, cada run vira um trace OpenTelemetry (OTLP/HTTP; as variáveis `OTEL_*` padrão valem). O trace id **é** o id da run, então os spans de processos diferentes (API, workers, um worker que morreu no meio) caem no mesmo trace sem propagar contexto: o journal já diz a qual run cada evento pertence. Cada tentativa de cada passo é um span (com modelo, tokens e custo nos atributos `gen_ai.*`), e esperas por aprovação também.

## Testes

```sh
go test ./internal/...                                       # unitários
go test -count=1 ./tests/integration/...                     # integração (Postgres real, banco sinuelo_test)
cd sdk/python && python -m venv .venv && .venv/Scripts/pip install -e ".[dev]"
.venv/Scripts/python -m pytest                               # SDK (unitários)
SINUELO_E2E=1 .venv/Scripts/python -m pytest                 # SDK ponta a ponta: binário real + Anthropic falso
cd sdk/typescript && npm install && npm test                 # SDK TypeScript (SINUELO_E2E=1 para ponta a ponta)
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
| `ui`, `internal/ui` | UI web (React + Vite) e o handler que serve o build embutido |
| `sdk/python` | SDK Python: `Agent`, `@tool`, `http_tool`, cliente async e tool worker |
| `migrations` | SQL embutido no binário |
