"""A refund needs a person's OK. No model key needed: the model is scripted.

    sinuelo dev                          # terminal 1
    python examples/refund/refund.py     # terminal 2

The agent looks up the order, then asks to refund it. `issue_refund` has
requires_approval=True, so the run stops *before* the tool runs and waits,
holding no process, for as long as it takes. Approve it in the web UI
(http://localhost:8090, "Needs you") or from a terminal:

    sinuelo approvals                    # see what is waiting
    sinuelo approvals approve <run>      # or: reject <run> --comment "..."

On reject, the model is told why and answers accordingly.
"""

import asyncio

from sinuelo import Agent, Sinuelo, ToolWorker, tool

ORDERS = {"A-1001": {"customer": "Carla Souza", "total": 129.90, "status": "delivered damaged"}}


@tool(idempotent=True)
async def get_order(order_id: str) -> dict:
    """Look up an order."""
    return ORDERS[order_id]


@tool(requires_approval=True)
async def issue_refund(order_id: str, amount: float) -> str:
    """Refund an order. Moves money: a person must approve."""
    return f"refunded {amount:.2f} for {order_id}"


refunds = Agent(
    name="refunds",
    model="script:refunds",  # a scripted model: replays the replies below in order
    tools=[get_order, issue_refund],
    extra={"script": [
        {"text": "Let me check the order.", "tool_calls": [{"name": "get_order", "input": {"order_id": "A-1001"}}]},
        {"text": "It arrived damaged; refunding in full.",
         "tool_calls": [{"name": "issue_refund", "input": {"order_id": "A-1001", "amount": 129.90}}]},
        {"text": "Outcome: {{result}}"},
    ]},
)


async def main() -> None:
    async with Sinuelo() as client:
        worker = ToolWorker(client, [refunds])  # runs the tools, in this process
        serving = asyncio.create_task(worker.run())
        run = await client.run(refunds, "Order A-1001 arrived broken, I want my money back.")
        print(f"\nrun {run.id[-8:]} started. When it asks, approve it in the UI or with:")
        print(f"    sinuelo approvals approve {run.id[-8:]}\n")
        result = await run.wait(timeout=3600)
        print(f"\n{result.status}: {result.text or result.output}")
        worker.stop()
        await serving


asyncio.run(main())
