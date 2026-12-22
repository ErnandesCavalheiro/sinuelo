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

See the main README for runs, approvals, reconciliation and streaming.
