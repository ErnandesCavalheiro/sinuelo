# Examples

Start the runtime first. It needs only Docker for Postgres:

```sh
docker compose up -d
sinuelo dev
```

`sinuelo dev` creates a local tenant and saves its API key to `.sinuelo/dev.json`. Both the SDK and the CLI find that file, so the examples need no configuration.

| Example | Needs | Shows |
|---|---|---|
| [hello](hello/hello.py) | nothing | a run that survives the server being killed |
| [support](support/support.py) | `ANTHROPIC_API_KEY` | Python tools, an approval, a worker that can crash |
| [support-ts](support-ts/support.ts) | `ANTHROPIC_API_KEY`, Node 20+ | the same agent with TypeScript tools (`npm install && npm start` here) |

While they run:

```sh
sinuelo runs list            # what is happening
sinuelo runs tail <id>       # follow one run live
sinuelo approvals            # tool calls waiting for you
sinuelo doctor               # when something looks wrong
```
