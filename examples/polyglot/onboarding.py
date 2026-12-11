"""One agent, tools in two languages. No model key needed.

    sinuelo dev                                          # terminal 1
    cd examples/polyglot && npm install && npm start     # terminal 2: TypeScript tool
    python examples/polyglot/onboarding.py               # terminal 3: Python tools + the run

`verify_identity` and `open_account` run here, in Python; `score_risk` runs
in the TypeScript process. Sinuelo routes each call to a worker that serves
that (agent, tool) pair, so each team keeps its code in its own language.
Stop the TypeScript process and the run simply waits for a worker that can
run `score_risk`; start it again and the run continues.

The agent is defined here. The TypeScript side only serves a tool for it.
"""

import asyncio

from sinuelo import Agent, Sinuelo, Tool, ToolWorker, tool


@tool(idempotent=True)
async def verify_identity(document: str) -> dict:
    """Check an identity document."""
    return {"document": document, "valid": True, "name": "Carla Souza"}


@tool(idempotent=True)
async def open_account(name: str, tier: str) -> dict:
    """Open the account."""
    return {"account": "ACC-5521", "name": name, "tier": tier}


# Declared here, implemented in score_risk.ts: no Python function.
score_risk = Tool(
    name="score_risk",
    description="Score the risk of a new customer.",
    input_schema={"type": "object", "properties": {"name": {"type": "string"}}, "required": ["name"]},
    idempotent=True,
)

onboarding = Agent(
    name="onboarding",
    model="script:onboarding",
    tools=[verify_identity, score_risk, open_account],
    extra={"script": [
        {"text": "Checking the document.", "tool_calls": [{"name": "verify_identity", "input": {"document": "123.456.789-00"}}]},
        {"text": "Scoring risk.", "tool_calls": [{"name": "score_risk", "input": {"name": "Carla Souza"}}]},
        {"text": "Low risk. Opening the account.", "tool_calls": [{"name": "open_account", "input": {"name": "Carla Souza", "tier": "standard"}}]},
        {"text": "Welcome aboard: {{result}}"},
    ]},
)


async def main() -> None:
    async with Sinuelo() as client:
        worker = ToolWorker(client, [onboarding])  # serves only the Python tools
        serving = asyncio.create_task(worker.run())
        run = await client.run(onboarding, "Open an account for Carla.")
        print(f"\nrun {run.id[-8:]} started; score_risk waits for the TypeScript worker\n")
        result = await run.wait(timeout=3600)
        print(f"\n{result.status}: {result.text or result.output}")
        worker.stop()
        await serving


asyncio.run(main())
