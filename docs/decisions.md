# Sinuelo — Decisões de Arquitetura (v1)

Complementa a spec "Durable Agent Runtime v1.0". Onde houver conflito, este documento prevalece.
Status: decidido, sujeito a ajuste após os testes de falha.

---

## D1. Modelo de execução: loop em Go, tools fora

- O **loop do agente roda nos workers Go**. O agente é **definido por configuração** (`model`, `instructions`, `tools`, `limits`), versionado em `agents`.
- Cada run guarda um **snapshot** da configuração do agente (`runs.agent_snapshot JSONB`).
- **LLM:** adapters em Go (`internal/llm`): `anthropic`, `openai` e `fake`, este último determinístico e usado nos testes.
- **Tools** são executadas fora do worker Go, por dois tipos de executor:
  - `python`: tool workers do SDK Python fazem long-poll em `/v1/tasks/poll`, executam e respondem em `/v1/tasks/{id}/complete|fail`.
  - `http`: webhook, que o próprio worker Go chama com timeout.
- Quando o LLM pede uma tool `python`, o worker Go cria um step `TOOL_CALL` (`READY`), grava o evento, põe a run em `WAITING` (interno) e **libera a lease**. O resultado da tool gera o evento `TOOL_CALL_COMPLETED` e a run volta a ficar elegível.
- Fica fora do MVP: agentes com loop próprio (LangGraph etc.). No futuro entram como agent type `custom`.

## D2. Estado: event sourcing

- `run_events` é a fonte da verdade. `runs` e `steps` são **projeções atualizadas na mesma transação** que o append do evento.
- O reducer `internal/events.Reduce(events) -> RunState` é puro e testado por property tests: a projeção deve ser sempre igual a `Reduce(journal)`.
- O histórico de mensagens do LLM é derivado dos eventos `MODEL_CALL_COMPLETED` e `TOOL_CALL_COMPLETED`, sem cópia separada.
- Não há replay de código do usuário, então não existe requisito de determinismo.

## D3. Estados

Run: `PENDING → RUNNING → {WAITING, SUSPENDED, COMPLETED, FAILED, CANCELLED}`.
- `WAITING` (interno) aguarda uma tool, um retry ou um timer. É reativado automaticamente pelo runtime.
- `SUSPENDED` aguarda um humano (aprovação, orçamento excedido, erro de auth).
- `WAITING|SUSPENDED → PENDING` quando chega o evento esperado. A run volta para a fila em vez de ir direto para RUNNING.

Step: `PENDING, READY, RUNNING, RETRYING, COMPLETED, FAILED, CANCELLED, UNKNOWN`.
- **`UNKNOWN`**: a operação pode ter ocorrido externamente sem confirmação (ver D5).

As transições são validadas em Go e por `CHECK` constraints.

## D4. Fila, leases e fencing

- Uma única tabela `runs` funciona como fila: `status='PENDING' AND available_at <= now()` com `FOR UPDATE SKIP LOCKED`.
- **A lease fica na própria linha da run** (`lease_owner`, `lease_expires_at`, `fencing_token BIGINT`). Isso elimina a tabela `leases` separada e as corridas entre ela e `runs`.
- O claim incrementa `fencing_token` na mesma transação.
- **Toda escrita** do worker usa `WHERE id=$1 AND fencing_token=$2`. Se 0 linhas forem afetadas, o worker perdeu a lease e aborta sem gravar.
- O reaper (goroutine em todo worker, com `pg_try_advisory_lock` para eleger um) devolve para `PENDING` as runs `RUNNING` com lease expirada e emite `RUN_RECOVERED`.
- Tasks de tool usam o mesmo mecanismo na tabela `tasks`, com lease, fencing e attempt próprios.
- Parâmetros iniciais: lease 30s, heartbeat 10s, poll 500ms com backoff até 5s, concurrency 10.
- `LISTEN/NOTIFY` acorda os workers ociosos, mas o polling continua como fallback.

## D5. Idempotência e incerteza

- `idempotency_key = "{run_id}:{step_key}"`. O `step_key` é determinístico: `llm:{n}` e `tool:{n}:{tool_call_id}`.
- Antes de uma operação externa, o worker grava `STEP_STARTED`. Depois, grava o resultado.
- Na recuperação, um step `RUNNING` sem resultado é tratado assim:
  - **LLM**: repete a chamada. O custo duplicado é aceito e registrado como evento `DUPLICATE_SUSPECTED`.
  - **Tool com `idempotent: true`**: repete com a mesma idempotency key, enviada no header `Idempotency-Key` ou em `ctx.idempotency_key`.
  - **Tool não idempotente**: o step vai para `UNKNOWN`, a run vai para `SUSPENDED` com o motivo `reconciliation_required` e só um humano decide (`retry`, `mark_completed` com output, `fail`).
- O comportamento padrão de uma tool é **não idempotente**, que é a opção segura.

## D6. Retries e timeouts

- Retry é **sempre por step**, nunca da run inteira. Ele agenda `available_at` em vez de dormir no worker.
- Backoff exponencial com jitter: max 5 tentativas, 1s inicial, 30s máximo, multiplicador 2, jitter 0.2. A política é configurável por tool e por agente.
- A classificação de erros segue a tabela da seção 9 da spec. `429` respeita `Retry-After`.
- Timeouts têm default por step (LLM 120s, tool 60s) e por run (`max_duration`, default 24h).

## D7. Limites

`max_steps` (default 25), `max_cost` (USD, calculado a partir de uma tabela de preços por modelo em config) e `max_duration`.
Ao estourar um limite, a run vai para `SUSPENDED` com o motivo `limit_exceeded`. O usuário pode aumentar o limite e dar resume, ou cancelar.

## D8. Human-in-the-loop e timers

- Uma tool com `requires_approval: true` cria um registro em `approvals` antes de executar e deixa a run em `SUSPENDED`.
- `POST /v1/runs/{id}/approvals/{aid}` com `{decision: approve|reject, comment}`. Uma rejeição vira resultado de tool para o LLM, não um erro.
- Timer/sleep: uma tool embutida `sleep(seconds)` deixa a run em `WAITING` com `available_at = now()+s`. Nenhum worker fica bloqueado.

## D9. Cancelamento

Cooperativo. `POST /cancel` grava `cancel_requested_at`. O worker checa isso a cada heartbeat e entre steps, cancela o `context` da chamada LLM em andamento e emite `RUN_CANCELLED`. Uma run `PENDING`, `WAITING` ou `SUSPENDED` é cancelada imediatamente.

## D10. Multi-tenancy e auth

- `tenant_id UUID NOT NULL` em todas as tabelas desde a migration 001. Todas as queries filtram por tenant.
- Auth por API key: header `Authorization: Bearer sk_...`, armazenada como hash SHA-256 em `api_keys` (prefixo visível).
- Tool workers usam a mesma API key do tenant.
- Segredos dos providers de LLM ficam em variáveis de ambiente do runtime no MVP e nunca vão para payloads. Um secret store por tenant fica para a fase de hardening.

## D11. Stack e versões

| Item | Escolha |
|---|---|
| Go | 1.24+ |
| PostgreSQL | 17 |
| Driver / SQL | pgx v5 + sqlc |
| Migrations | golang-migrate (`migrations/`) |
| HTTP | `net/http` (mux do Go 1.22+) — sem framework |
| Logs | `log/slog` JSON |
| Config | env vars + YAML opcional |
| Python SDK | 3.11+, `httpx`, `pydantic` v2, publicado como `sinuelo` |
| Dashboard | React + TS + Vite (fase 5) |
| Testes | `testing` + testcontainers-go (Postgres real) |
| Binário | um único `sinuelo` com subcomandos: `server`, `worker`, `migrate`, `dev` (server+worker) |
| Licença | Apache-2.0 |
| Módulo Go | `github.com/<user>/sinuelo` |

## D12. API (v1)

Erros no formato `{"error":{"code":"...","message":"...","details":{}}}`. IDs são UUIDv7 (ordenáveis). Paginação por cursor.

Endpoints da spec, mais estes:
- `POST/GET /v1/agents`, `GET /v1/agents/{id}`
- `GET /v1/runs` (filtros: status, agent_id)
- `GET /v1/runs/{id}/events?after=seq` e `Accept: text/event-stream` para SSE
- `POST /v1/runs/{id}/steps/{sid}/reconcile`
- `POST /v1/tasks/poll` (long-poll 30s), `POST /v1/tasks/{id}/heartbeat|complete|fail`
- `POST /v1/runs` aceita o header `Idempotency-Key`, que garante a criação de uma run só uma vez.

## D13. Ordem de implementação (ajusta a seção 19 da spec)

1. **Foundation**: migrations, eventos, reducer, state machine, API de agents/runs.
2. **Workers**: claim, fencing, heartbeat, reaper, graceful shutdown, com um agente `fake` LLM ponta a ponta.
3. **Agent loop**: adapters Anthropic/OpenAI, tools HTTP, limites e custo.
4. **SDK Python + tool workers**: tasks, aprovações, sleep, cancel.
5. **Recovery e caos**: suíte de falhas da seção 16.3 com kill -9 real e um demo gravado.
6. **Observabilidade**: OTel, métricas, SSE e dashboard.
7. **Hardening e publicação**: benchmarks com 100, 500 e 1000 runs.
8. **DAG**: `step_dependencies` e scheduler de steps `READY` em paralelo. O desenho de `tasks` já suporta isso.

## Notas de implementação (Fase 3)
- O turno do assistente é guardado no formato nativo do provider (output do step LLM) e reenviado sem alteração; isso preserva thinking blocks e ids de tool call.
- O retry do SDK da Anthropic está desligado (`WithMaxRetries(0)`): o runtime faz os retries para que cada tentativa fique no journal.
- Retry curto (≤ 2s) acontece no worker; retry longo coloca a run em `WAITING` com `available_at` e o reaper a retoma.
- Falhas de tool têm três classes: definitiva (4xx, volta para o modelo), não processada (429/503/conexão recusada, sempre retentável) e incerta (timeout/5xx, retentável só se `idempotent`).
- `refusal` do modelo é falha definitiva da run. O fallback de modelo do lado do servidor da Anthropic não está ligado.

## Notas de implementação (Fase 4)

- **Tools em worker externo** (`executor: {"type":"worker","queue":...}`): o worker Go registra `RUN_WAITING` e cria a linha em `tasks` na mesma transação, e solta o lease da run. O tool worker reivindica a task com `SKIP LOCKED`, recebe um `fencing_token` e manda heartbeat; `complete`/`fail` só valem com o token atual. A conclusão grava `STEP_COMPLETED` + `RUN_RESUMED` e o NOTIFY acorda um worker Go.
- **Falhas reportadas pelo tool worker** seguem D5: `permanent` volta ao modelo, `not_processed` é retentada com backoff (a task volta a `PENDING` com `available_at` futuro e um novo `STEP_STARTED` na próxima tentativa), `ambiguous` é retentada só se a tool for idempotente; senão `STEP_UNKNOWN` + `RUN_SUSPENDED reconciliation_required`. Um tool worker que para de mandar heartbeat conta como `ambiguous` (reaper).
- **Aprovação**: tool com `requires_approval` gera `APPROVAL_REQUESTED` + `RUN_SUSPENDED approval_required` antes de rodar. A decisão (`APPROVAL_DECIDED` + `RUN_RESUMED`) é um evento do journal; a tabela `approvals` é projeção. Rejeição vira `STEP_FAILED approval_rejected` e o modelo recebe o motivo.
- **Reconciliação**: `completed` (com output), `failed` ou `retry` para steps `UNKNOWN`; a run só volta quando não sobra nenhum.
- **Resume** vale só para runs suspensas por limite; aceita limites novos (`RUN_LIMITS_UPDATED`).
- **SSE**: polling interno de 250 ms sobre o journal, `id` = sequência (retomada com `Last-Event-ID`), fecha quando a run termina.
- **Registro de agente idempotente**: mesma configuração que a última versão devolve essa versão (200), para `serve()` poder registrar a cada deploy.
- Tool `sleep` (`executor: {"type":"sleep"}`, ou `sleep_tool()` no SDK): grava `STEP_COMPLETED` + `RUN_WAITING until` juntos; a run fica no banco sem lease e o reaper a acorda. Teto de 30 dias. O SDK ganhou `run_sync()` para scripts.

## Notas de implementação (Fase 5)

- **Harness** (`cmd/chaos`): processos reais, `kill -9`, restart do Postgres, falhas injetadas antes e depois do efeito externo. O mundo externo aplica o efeito antes de responder, então "chegou" = "aconteceu", e o ledger serve de fonte de verdade para reconciliar.
- **Verificador** (`internal/chaos.Check`) roda ao final do caos e de cada teste de integração.
- **Prova de sensibilidade**: `-sabotage` declara tools não idempotentes como idempotentes; o harness acusa efeitos duplicados e sai com 1. Um teste de caos que nunca falha não prova nada.
- **Achados e correções**: com o Postgres fora, a API respondia 500 `internal`; agora responde **503 `unavailable` + `Retry-After: 1`** (`store.Unavailable` classifica erros de conexão, SQLSTATE 08/57P e `conn closed`), e requisições cujo cliente já saiu (long-poll, SSE) não são logadas como erro. Nenhuma violação de consistência apareceu nas sessões rodadas.
- Fora do escopo por ora: pausar processos (zumbi real com SIGSTOP; coberto por teste de integração com fencing), partição de rede parcial e relógio dessincronizado entre máquinas.

## Notas de implementação (Fase 6)

- **Uma fonte para logs, métricas e traces**: o store chama um `Observer` depois de cada commit com os eventos gravados e o estado da run. A linha no terminal, os contadores e os spans saem todos do journal, então nunca contam algo que fez rollback e não precisam de instrumentação espalhada pelo engine. Os logs internos do engine viraram `debug`.
- **Saída para pessoas e para máquinas**: no terminal, uma linha por acontecimento com id curto, sujeito (`model #2`, `close_account #3`) e, quando há algo a fazer, o comando exato. Fora do terminal, JSON com os mesmos campos estruturados. Retries viram uma linha só; falha de passo que derruba a run aparece uma vez.
- **CLI de operação** (`runs`, `approvals`, `reconcile`, `agents`, `workers`, `doctor`) usa a mesma API pública do SDK. Ids curtos por prefixo, como no git. Saída em inglês, por ser a convenção de ferramentas abertas.
- **`sinuelo dev` sem configuração**: cria o tenant e salva a chave em `.sinuelo/dev.json` (com um `.gitignore` que ignora a pasta); CLI e SDK procuram esse arquivo subindo a partir do diretório atual. Em dev, o lease cai para 10 s para que a recuperação após matar um worker apareça em segundos; o heartbeat passou a ser um terço do lease (antes era fixo em 10 s, o que quebraria leases curtos).
- **Métricas sem dependência**: o formato de texto do Prometheus é pequeno e estável. Contadores por processo (cada processo conta o que gravou, então a soma entre processos conta uma vez); gauges de fila lidos do Postgres no scrape. Rótulos nunca usam id de run.
- **Trace id = id da run**: spans montados depois do fato a partir dos timestamps do journal, com ids derivados da run e do passo. Processos diferentes contribuem para o mesmo trace sem propagar contexto, e uma tentativa interrompida por crash vira um span irmão da que concluiu. O span da run só é exportado quando ela termina.
- **Tasks roteadas por agente e tool** (migration 4): a task guarda o nome do agente da run, e o tool worker declara o que atende como `serves: {"<agente>": ["<tool>", ...]}`. Antes o roteamento era só pelo nome da tool, e um worker de outro agente com uma tool homônima podia receber a chamada e rodar código errado. O formato antigo (`tools`) é recusado com 400 e uma mensagem que explica a mudança, em vez de continuar funcionando de um jeito perigoso.
- **Testes e caos em bancos próprios** (`sinuelo_test`, `sinuelo_chaos`): workers atendem todos os tenants do banco, então um `sinuelo dev` aberto pegaria as runs dos testes.

## Notas de implementação (Fase 7)

- **SDK TypeScript** espelha o Python: mesma API, mesmas garantias, mesma saída de terminal. Fala com a API pública por `fetch` nativo; a única dependência é o Zod.
- **Zod no lugar de type hints**: o schema que o modelo vê sai do Zod no modo de entrada (`io: "input"`), para que campos com valor padrão fiquem opcionais para o modelo. Entrada inválida vira `permanent`: o modelo recebe o erro de validação e o código da tool não roda.
- **Cancelamento cooperativo**: `ctx.signal` é abortado quando o worker perde o lease; o worker para de esperar a chamada e não reporta resultado, mas código que ignora o sinal continua rodando (JavaScript não interrompe promessas). Por isso o fencing no servidor continua sendo a garantia, e o sinal é uma cortesia.

- **UI independente dos SDKs**: a UI faz parte do runtime e fala só com a API HTTP pública, com cliente próprio. Os SDKs são para o código dos usuários e evoluem no ritmo deles; acoplar a UI a um deles prenderia as duas coisas. Isso também mantém a UI honesta: tudo que ela faz, qualquer cliente HTTP pode fazer.
- **UI embutida no binário**: o build (`internal/ui/dist`) é versionado e entra com `go:embed`, então `go install` e o binário de release trazem a UI sem Node. React + Vite, sem biblioteca de rotas (rotas por hash) e sem lib de componentes; SSE lido por `fetch` para a chave ir no header e nunca na URL.
- **Chave em dev sem login**: com `sinuelo dev`, `GET /ui/config.json` devolve a chave local só para requisições de loopback sem cabeçalho de proxy. Em `server` a rota responde `{}` e a UI pede a chave, guardada só no `localStorage`.
- **Linguagem da UI**: estados com nomes do que significam para quem opera (`SUSPENDED` vira "Needs you", `PENDING` vira "Queued"), uma frase sobre o que a run está fazendo agora, e as ações no lugar onde a decisão é necessária. O journal bruto continua a um clique para quem quer a verdade completa.
- **Relógio do banco**: a UI expôs runs com duração negativa. O Postgres (no Docker) estava 3 s à frente do Windows, e o runtime misturava relógios: `created_at` vinha do banco, eventos e prazos de sleep/retry do host. Agora horários do journal e prazos usam `clock_timestamp()` do banco, o único relógio que todos os processos compartilham; antes, um worker com relógio atrasado acordava sleeps antes da hora (o teste de sleep pegou isso).

- **Modelo roteirizado (`script:`)**: os exemplos precisam rodar sem chave e sem custo, mas mostrando tools, aprovações e quedas de verdade; o `fake:echo` não chama tools. O roteiro vive na configuração do agente (então faz parte da versão) e a resposta depende só da conversa no journal, então o replay é exato.
- **Ids curtos em todo lugar**: CLI, UI e agora `runs.get` dos SDKs aceitam o id curto; `approvals approve/reject` aceita o id da run, que é o que o usuário tem em mãos.

## Pendências (decidir nos testes)
- Política padrão para LLM incerto (repetir vs. suspender).
- Fazer ou não streaming de tokens do LLM via SSE no MVP.
- Retenção e compactação de `run_events`.
