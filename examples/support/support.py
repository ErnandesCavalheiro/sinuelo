"""A support agent with Python tools, one of which needs a human's approval.

    export ANTHROPIC_API_KEY=...          # read by `sinuelo dev`, not by this script
    sinuelo dev                           # terminal 1
    python examples/support/support.py    # terminal 2: serves the tools
    python examples/support/support.py "close the account of customer 42"   # terminal 3

The tools run here, in this process; Sinuelo runs the model loop and keeps
every step in Postgres. Stop this process in the middle of a tool call and
start it again: idempotent tools are retried, and the others are never
repeated blindly (the run waits for `sinuelo reconcile`).
"""

import sys

from sinuelo import Agent, PermanentToolError, Sinuelo, tool

CUSTOMERS = {"42": {"name": "Carla Souza", "plan": "pro", "open_invoices": 0}}


@tool(idempotent=True)
async def get_customer(customer_id: str) -> dict:
    """Look up a customer by id."""
    if customer_id not in CUSTOMERS:
        raise PermanentToolError(f"no customer {customer_id}")  # the model sees this and can recover
    return CUSTOMERS[customer_id]


@tool(requires_approval=True)
async def close_account(customer_id: str, reason: str) -> str:
    """Close a customer's account. Irreversible."""
    return f"account {customer_id} closed ({reason})"


support = Agent(
    name="support",
    model="anthropic:claude-opus-5-5",
    instructions="You help the support team. Check the customer before changing anything.",
    tools=[get_customer, close_account],
    max_steps=12,
    max_cost=0.50,
)

if __name__ == "__main__":
    client = Sinuelo()
    if len(sys.argv) > 1:
        run = client.run_sync(support, sys.argv[1], timeout=600)
        print(run.status, run.output)
    else:
        client.serve(support)  # Ctrl+C to stop
