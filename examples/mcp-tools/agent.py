"""An agent whose tools come from an MCP server. No model key needed.

    sinuelo dev                           # terminal 1
    python examples/mcp-tools/agent.py    # terminal 2

`mcp_tools` lists the server's tools when the agent is defined. The Go worker
calls them: this process runs no tool, it only hosts the example's MCP server
(server.py) so there is nothing else to start. The server names its tools
`orders.get` and `orders.refund`; models get `orders_get` and `orders_refund`.

The refund has requires_approval, so the run waits for you:

    sinuelo approvals approve <run>       # or: reject <run> --comment "..."
"""

import asyncio
import threading

from server import serve

from sinuelo import Agent, Sinuelo, mcp_tools

PORT = 8765


async def main() -> None:
    server = serve(PORT)
    threading.Thread(target=server.serve_forever, daemon=True).start()

    # A real server would also take headers={"Authorization": "env:ORDERS_TOKEN"}.
    tools = await mcp_tools(f"http://127.0.0.1:{PORT}/mcp",
                            idempotent=["orders.get"],  # safe to repeat; nothing else is assumed to be
                            requires_approval=["orders.refund"])
    agent = Agent(
        name="mcp-refunds",
        model="script:mcp-refunds",  # a scripted model: replays the replies below in order
        tools=tools,
        extra={"script": [
            {"text": "Let me check the order.", "tool_calls": [{"name": "orders_get", "input": {"order_id": "A-1001"}}]},
            {"text": "It arrived damaged; refunding.",
             "tool_calls": [{"name": "orders_refund", "input": {"order_id": "A-1001"}}]},
            {"text": "Outcome: {{result}}"},
        ]},
    )
    async with Sinuelo() as client:
        run = await client.run(agent, "Order A-1001 arrived broken, I want my money back.")
        print(f"\nrun {run.id[-8:]} started. When it asks, approve it in the UI or with:")
        print(f"    sinuelo approvals approve {run.id[-8:]}\n")
        result = await run.wait(timeout=3600)
        print(f"\n{result.status}: {result.text or result.output}")
    server.shutdown()


asyncio.run(main())
