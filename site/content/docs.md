## Install

You need Go 1.27.4 or newer, Docker and Python 3.11 or newer. No runtime release is published yet, so for now Sinuelo is installed from source.

```sh
git clone https://github.com/ErnandesCavalheiro/sinuelo && cd sinuelo
go install ./cmd/sinuelo           # puts `sinuelo` in $(go env GOPATH)/bin
docker compose up -d --wait        # Postgres 17 on localhost:55432
sinuelo dev                        # API and web UI on :8090, plus a worker
```

If the shell cannot find `sinuelo`, add `$(go env GOPATH)/bin` to your `PATH`.

## Your first run

In another terminal, from the same folder:

```sh
python3 -m venv .venv && .venv/bin/pip install ./sdk/python
.venv/bin/python examples/hello/hello.py
```

The example uses a built-in fake model, so it needs no model key. While it runs, stop `sinuelo dev` with Ctrl+C twice and start it again: the run continues from the step where it stopped. Open [localhost:8090](http://localhost:8090) to watch it.

`sinuelo dev` saves an API key in `.sinuelo/dev.json`. The CLI and both SDKs find it on their own.

## Define an agent

<!-- agent -->

`serve` registers the agent and runs its tools. It only makes outgoing requests, so it opens no port and can run next to your application. Start runs from any other process with `run`.

`model` is `provider:model`: `anthropic:…`, `openai:…`, or `script:…` and `fake:echo` for tests that cost nothing. The runtime's worker reads `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`.

## Tools that change something

Decide two things for each tool:

| Setting | Meaning |
|---|---|
| `idempotent` | Repeating the call with the same key has no second effect. Sinuelo retries it on its own after a crash or a timeout. |
| `requires_approval` (Python), `requiresApproval` (TypeScript) | The run pauses before the tool runs, until a person approves or rejects. |

Pass `ctx.idempotency_key` (`ctx.idempotencyKey` in TypeScript) to the API you call. It is the same on every attempt of the step.

What a tool raises decides what happens next:

| Your tool raises | Sinuelo |
|---|---|
| `PermanentToolError` | Gives the error to the model, which decides what to do. |
| `NotProcessed` | Retries: you are saying that nothing happened. |
| Anything else | Treats the outcome as unknown. Retries only if the tool is idempotent; otherwise it asks a person. |

## Tools from an MCP server

List a server's tools when you define the agent. The runtime calls them, so your process runs nothing for them.

```python
tools = await mcp_tools("https://mcp.example.com/mcp",
                        headers={"Authorization": "env:CRM_TOKEN"},
                        idempotent=["orders.get"], requires_approval=["orders.refund"])
agent = Agent(name="support", model="anthropic:claude-opus-5-5", tools=tools)
```

A tool is not idempotent unless you list it, whatever the server says. `env:NAME` is read by the runtime's worker, from variables bound to that host in `SINUELO_TOOL_ENV`. Only Streamable HTTP is supported, not stdio. See [MCP tools](../README.md#mcp-tools) for the details.

## When a run needs you

The web UI lists these under “Needs you”. From a terminal:

```sh
sinuelo approvals                                # tool calls waiting for a decision
sinuelo approvals approve <run>
sinuelo reconcile <run> <step> completed         # it happened; or: failed, retry
sinuelo runs resume <run> --max-steps 50         # after it reached a limit
```

## Conversations

With `conversation=True`, one run is a whole conversation. Between messages it waits without holding a worker.

```python
run = await client.run(assistant, "Hi")
print(await run.reply())
await run.send("Refund order A-1001")
print(await run.reply())
await run.end()
```

## Streaming the reply

`reply_stream()` in Python and `replyStream()` in TypeScript give the answer as the model writes it:

```python
text = ""
async for chunk in run.reply_stream():
    text = chunk.text if chunk.reset else text + chunk.text
```

At the end `text` is what `reply()` returns. `reset` means: replace what you have shown. It happens when a model call is retried or its worker dies, when the model starts again after using a tool, or when the connection drops.

## Limits

A run can have `max_steps`, `max_cost` and `max_duration`. There is no limit unless you set one, so set at least `max_steps` for an agent that runs unattended. A run that reaches a limit pauses instead of failing, so you can raise it and resume.

## In production

Run the roles as separate processes:

```sh
sinuelo migrate
sinuelo server                     # the HTTP API and the web UI
sinuelo worker                     # as many as you need
sinuelo tenant create --name acme  # prints its API key once
```

- Keep the number of processes times `SINUELO_DB_MAX_CONNS`, plus the few connections that listen for notifications, under Postgres's `max_connections`.
- Each server and worker keeps recent run states in memory, up to 64 MiB. `SINUELO_STATE_CACHE_MB` changes that.
- `/metrics` has no authentication by default. Set `SINUELO_METRICS_ADDR` or `SINUELO_METRICS_TOKEN` if others can reach the API port.
- HTTP and MCP tools can read an environment variable only when you bind it to a host in `SINUELO_TOOL_ENV`. If you do not trust your tenants, also set `SINUELO_TOOL_ALLOWED_HOSTS`.
- API keys have no scopes yet: each key has full access to its tenant.

`sinuelo doctor` checks the database, the workers and the model keys. `sinuelo help env` lists every variable.

## Reference

- [Every command, setting and endpoint](../README.md) in the README
- [Python SDK](../sdk/python/README.md) and [TypeScript SDK](../sdk/typescript/README.md)
- [Architecture decisions](../docs/decisions.md)
