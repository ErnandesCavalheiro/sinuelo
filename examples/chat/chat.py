"""A chat where some actions need the person's OK. No model key needed.

    sinuelo dev                        # terminal 1
    python examples/chat/chat.py       # terminal 2

The agent has conversation=True: one run is the whole conversation. After
each reply it waits for the next message, holding no process, for minutes or
days; send() puts it back in the queue. When the agent wants to refund, the
run pauses *before* the tool runs and this chat asks you right in the
conversation, the way a chat product would show an Approve button. The same
approval also shows up in the web UI and in `sinuelo approvals`, so someone
else (a manager, say) could decide it instead.

Kill this script mid-conversation and resume it with --run <id>: the
conversation is in the journal, not in this process.

The scripted model ignores what you actually type and plays its lines in
order; swap in a real model to have a real conversation.
"""

import argparse
import asyncio

from sinuelo import Agent, Sinuelo, ToolWorker, tool

ORDERS = {"A-1001": {"customer": "Carla Souza", "total": 129.90, "status": "delivered damaged"}}


@tool(idempotent=True)
async def get_order(order_id: str) -> dict:
    """Look up an order."""
    return ORDERS[order_id]


@tool(requires_approval=True)
async def issue_refund(order_id: str, amount: float) -> str:
    """Refund an order. Moves money: the customer must confirm."""
    return f"refunded {amount:.2f} for {order_id}"


assistant = Agent(
    name="refund-chat",
    model="script:refund-chat",
    conversation=True,
    tools=[get_order, issue_refund],
    extra={"script": [
        {"text": "Hi! I can help with refunds. What's your order number?"},
        {"text": "Let me look that up.", "tool_calls": [{"name": "get_order", "input": {"order_id": "A-1001"}}]},
        {"text": "Order A-1001 was delivered damaged (129.90). Shall I refund it in full?"},
        {"text": "Refunding now.", "tool_calls": [{"name": "issue_refund", "input": {"order_id": "A-1001", "amount": 129.90}}]},
        {"text": "Done: {{result}}. Anything else?"},
        {"text": "Glad I could help. Type /end to finish."},
    ]},
)


async def ask(prompt: str) -> str:
    return (await asyncio.to_thread(input, prompt)).strip()


async def next_reply(client: Sinuelo, run) -> str | None:
    """Wait for the reply; on the way, ask the person about any approval."""
    asked: set[str] = set()
    while True:
        await run.refresh()
        if run.awaiting_message or run.status in ("COMPLETED", "FAILED", "CANCELLED"):
            out = run.data.get("output")
            return out.get("text") if isinstance(out, dict) else None
        if run.status == "SUSPENDED" and run.data.get("suspend_reason") == "approval_required":
            for a in await client.approvals.list(run_id=run.id):
                if a["id"] in asked:
                    continue
                asked.add(a["id"])
                args = ", ".join(f"{k}={v!r}" for k, v in (a["input"] or {}).items())
                answer = await ask(f"  [approval] {a['tool']}({args}) - approve? [y/N] ")
                if answer.lower().startswith("y"):
                    await client.approvals.approve(a, by="customer")
                else:
                    await client.approvals.reject(a, by="customer", comment=await ask("  why? ") or "declined")
        await asyncio.sleep(0.3)


async def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--run", help="continue an earlier conversation")
    args = ap.parse_args()

    async with Sinuelo() as client:
        worker = ToolWorker(client, [assistant])
        serving = asyncio.create_task(worker.run())
        if args.run:
            run = await client.runs.get(args.run)
        else:
            run = await client.run(assistant, "Hi")
        print(f"conversation {run.id[-8:]}  (/end to finish, Ctrl+C to leave it open)\n")
        try:
            while True:
                text = await next_reply(client, run)
                if run.status != "WAITING":
                    print(f"agent> {text}\n\n[{run.status.lower()}]")
                    break
                print(f"agent> {text}")
                msg = await ask("you>   ")
                if msg == "/end":
                    await run.end()
                elif msg:
                    await run.send(msg, by="customer")
        except (KeyboardInterrupt, EOFError):
            print(f"\nleft open. Continue with: python examples/chat/chat.py --run {run.id[-8:]}")
        worker.stop()
        await serving


asyncio.run(main())
