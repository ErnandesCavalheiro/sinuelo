import asyncio

import pytest

from sinuelo import Agent, ToolContext, http_tool, tool


@tool(idempotent=True, retry={"max_attempts": 3})
async def create_refund(ctx: ToolContext, payment_id: str, amount: float, reason: str = "") -> dict:
    """Issue a refund for a payment.

    Longer details are not sent to the model."""
    return {"key": ctx.idempotency_key, "payment_id": payment_id, "amount": amount}


def test_schema_from_type_hints():
    assert create_refund.name == "create_refund"
    assert create_refund.description == "Issue a refund for a payment."
    s = create_refund.input_schema
    assert s["type"] == "object"
    assert s["properties"]["payment_id"] == {"type": "string"}
    assert s["properties"]["amount"] == {"type": "number"}
    assert set(s["required"]) == {"payment_id", "amount"}
    assert "ctx" not in s["properties"]


def test_agent_configuration():
    crm = http_tool("get_customer", url="https://crm.example/tools/get", description="Fetch customer",
                    input_schema={"type": "object"}, idempotent=True, headers={"Authorization": "env:CRM_TOKEN"})

    @tool(requires_approval=True)
    def close_account(customer_id: str) -> str:
        """Close an account."""
        return "closed"

    a = Agent(name="support", model="anthropic:claude-opus-5-5", instructions="Be nice.",
              tools=[crm, create_refund, close_account], max_steps=10)
    cfg = a.configuration()
    by = {t["name"]: t for t in cfg["tools"]}
    assert by["get_customer"]["executor"] == {"type": "http", "url": "https://crm.example/tools/get",
                                              "headers": {"Authorization": "env:CRM_TOKEN"}}
    assert by["create_refund"]["executor"] == {"type": "worker", "queue": "default"}
    assert by["create_refund"]["retry"] == {"max_attempts": 3}
    assert by["close_account"]["requires_approval"] is True and by["close_account"]["idempotent"] is False
    assert set(a.local_tools()) == {"create_refund", "close_account"}
    assert a.limits() == {"max_steps": 10}
    # Left out, the runtime decides; 1 keeps calls in order.
    assert "max_parallel_tools" not in cfg
    assert Agent(name="a", model="fake:echo", max_parallel_tools=1).configuration()["max_parallel_tools"] == 1
    assert "rate_limit_max_wait_seconds" not in cfg
    patient = Agent(name="a", model="fake:echo", rate_limit_max_wait_seconds=0)
    assert patient.configuration()["rate_limit_max_wait_seconds"] == 0


def test_invoke_validates_and_injects_context():
    ctx = ToolContext(run_id="r", step_key="tool:1:x", idempotency_key="r:tool:1:x", attempt=1, task_id="t")
    out = asyncio.run(create_refund.invoke({"payment_id": "p1", "amount": "12.5"}, ctx))
    assert out == {"key": "r:tool:1:x", "payment_id": "p1", "amount": 12.5}
    with pytest.raises(Exception):
        asyncio.run(create_refund.invoke({"amount": 1}, ctx))
