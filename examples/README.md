# Examples

Start the runtime first. It needs only Docker for Postgres:

```sh
docker compose up -d
sinuelo dev
```

`sinuelo dev` creates a local tenant and saves its API key to `.sinuelo/dev.json`. Both the SDK and the CLI find that file, so the examples need no configuration.

The TypeScript example manifests use `file:../../sdk/typescript` so they exercise the SDK source from this checkout. For a standalone application, install the published package, as described in [`sdk/typescript/README.md`](../sdk/typescript/README.md#quickstart).

Most examples need no model key: their agents use `model="script:..."`, a scripted model that replays a fixed list of replies (tool calls included). Everything else is real: the journal, the workers, the tools, the crashes. Swap in `anthropic:claude-opus-5-5` and drop the `script` to run them against a real model.

| Example | Needs | Shows |
|---|---|---|
| [hello](hello/hello.py) | nothing | a run that survives the server being killed |
| [refund](refund/refund.py) | nothing | a tool that needs a person's OK; approve or reject in the UI or CLI |
| [payments](payments/payments.py) | nothing | crashes mid-payment: an idempotent charge is retried without charging twice; a wire with no idempotency key waits for a person to say what happened |
| [pipeline](pipeline/pipeline.py) | nothing | a run that sleeps; stop everything during the sleep and it still wakes on time |
| [mcp-tools](mcp-tools/agent.py) | nothing | tools from an MCP server, called by the runtime; the refund waits for your OK |
| [chat](chat/chat.py) | nothing | a conversation that waits between messages; the person approves the refund inside the chat |
| [chat-web](chat-web/server.py) | `pip install fastapi uvicorn` | the same chat on a web page: the POST returns 202, the reply arrives over SSE, the approval is a button; reload the page or restart the server mid-conversation |
| [polyglot](polyglot/onboarding.py) | Node 20+ | one agent with Python and TypeScript tools, each served by its own process |
| [support](support/support.py) | `ANTHROPIC_API_KEY` | a real model with Python tools and an approval |
| [support-ts](support-ts/support.ts) | `ANTHROPIC_API_KEY`, Node 20+ | the same agent with TypeScript tools (`npm install && npm start` here) |

While they run, open the web UI at http://localhost:8090, or:

```sh
sinuelo runs list            # what is happening
sinuelo runs tail <id>       # follow one run live
sinuelo approvals            # tool calls waiting for you
sinuelo doctor               # when something looks wrong
```
