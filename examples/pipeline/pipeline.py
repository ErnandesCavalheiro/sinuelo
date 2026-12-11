"""A run that waits for hours costs nothing while it waits. No model key needed.

    sinuelo dev                              # terminal 1
    python examples/pipeline/pipeline.py     # terminal 2

The agent collects a day's numbers, then sleeps until the data settles
(30 seconds here; days work the same), then publishes a report. While it
sleeps, no process holds the run: it is a row in Postgres with a wake-up
time. Stop everything during the sleep (this script and `sinuelo dev`),
start them again later: the run wakes at the planned time, or right away
if that time has passed, and carries on from the sleep, not from the start.

    python examples/pipeline/pipeline.py --follow <run>   # come back to a run
"""

import asyncio
import sys

from sinuelo import Agent, Sinuelo, ToolWorker, sleep_tool, tool


@tool(idempotent=True)
async def collect(day: str) -> dict:
    """Collect the day's sales numbers."""
    print(f"  collecting numbers for {day}")
    return {"day": day, "orders": 1284, "revenue": 98113.40}


@tool(idempotent=True)
async def publish(title: str, body: str) -> str:
    """Publish a report to the team."""
    print(f"  published: {title}")
    return f"published '{title}'"


nightly = Agent(
    name="nightly-report",
    model="script:nightly",
    tools=[collect, sleep_tool(), publish],
    extra={"script": [
        {"text": "Collecting today's numbers.", "tool_calls": [{"name": "collect", "input": {"day": "2026-12-11"}}]},
        {"text": "Late orders keep arriving for a while; waiting before reporting.",
         "tool_calls": [{"name": "sleep", "input": {"seconds": 30}}]},
        {"text": "Publishing.", "tool_calls": [{"name": "publish", "input": {"title": "Sales, Dec 11", "body": "1284 orders"}}]},
        {"text": "Report is out."},
    ]},
)


async def main() -> None:
    async with Sinuelo() as client:
        worker = ToolWorker(client, [nightly])
        serving = asyncio.create_task(worker.run())
        if "--follow" in sys.argv:
            run = await client.runs.get(sys.argv[-1])
        else:
            run = await client.run(nightly, "Send tonight's sales report.")
        print(f"\nrun {run.id[-8:]}: stop everything while it sleeps, then come back with")
        print(f"    python examples/pipeline/pipeline.py --follow {run.id[-8:]}\n")
        async for event in run.stream():
            if event["type"] == "RUN_WAITING" and event["payload"].get("until"):
                print(f"  sleeping until {event['payload']['until']} (no process holds the run)")
            if event["type"] in ("RUN_COMPLETED", "RUN_FAILED", "RUN_CANCELLED"):
                break
        result = await run.wait()
        print(f"\n{result.status}: {result.text or result.output}")
        worker.stop()
        await serving


asyncio.run(main())
