# sinuelo (Python SDK)

Python SDK for [Sinuelo](https://github.com/ErnandesCavalheiro/sinuelo#readme), a durable runtime for AI agents.

```sh
pip install sinuelo   # Python 3.11+; available from the first PyPI release
```

The SDK talks to a running Sinuelo server; the [quickstart](https://github.com/ErnandesCavalheiro/sinuelo#quickstart) starts one with Docker.

```python
from sinuelo import Sinuelo, Agent, tool

@tool(idempotent=True)
async def get_customer(customer_id: str) -> dict:
    """Fetch a customer from the CRM."""
    return {"id": customer_id}

agent = Agent(name="support", model="anthropic:claude-opus-5-5", tools=[get_customer])
Sinuelo().serve(agent)
```

Tools of an MCP server, called by the Go worker (Streamable HTTP):

```python
from sinuelo import mcp_tools

tools = await mcp_tools("https://mcp.example.com/mcp", headers={"Authorization": "env:CRM_TOKEN"},
                        idempotent=["orders.get"], requires_approval=["orders.refund"])
```

`headers` take only `env:NAME`, so no secret is registered. See [MCP tools](https://github.com/ErnandesCavalheiro/sinuelo#mcp-tools).

See the main README for runs, approvals, reconciliation, and streaming events and replies (`run.reply_stream()`).
