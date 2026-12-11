"""The smallest Sinuelo program. No model key needed: it uses the built-in
`fake` model, which takes a few slow steps and echoes your message.

    sinuelo dev                 # in one terminal
    python examples/hello/hello.py

Try killing `sinuelo dev` (Ctrl+C twice) while the run is going, then start
it again: the run picks up where it stopped instead of starting over.
"""

import asyncio

from sinuelo import Agent, Sinuelo

hello = Agent(
    name="hello",
    model="fake:echo",
    extra={"fake": {"steps": 5, "step_delay_ms": 2000}},
)



async def main() -> None:
    # Sinuelo() finds the key that `sinuelo dev` saved in .sinuelo/dev.json.
    async with Sinuelo() as client:
        run = await client.run(hello, "hello, durable world")
        print(f"run {run.id[-8:]} started - follow it with: sinuelo runs tail {run.id[-8:]}")
        result = await run.wait(timeout=300)
        print(result.status, result.output)


asyncio.run(main())
