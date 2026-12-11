# sinuelo (Python SDK)

Python SDK for [Sinuelo](../../README.md), a durable runtime for AI agents.

```python
from sinuelo import Sinuelo, Agent, tool

@tool(idempotent=True)
async def get_customer(customer_id: str) -> dict:
    """Fetch a customer from the CRM."""
    return {"id": customer_id}

agent = Agent(name="support", model="anthropic:claude-opus-5-5", tools=[get_customer])
Sinuelo().serve(agent)
```

See the main README for runs, approvals, reconciliation and streaming.
