"""Money moves once, even when the process dies mid-call. No model key needed.

    sinuelo dev                                     # terminal 1
    python examples/payments/payments.py --crash    # dies right after charging the card
    python examples/payments/payments.py --crash    # retries the charge (no double charge),
                                                    # then dies right after sending a wire
    python examples/payments/payments.py            # the run now asks you what happened

Two tools, two kinds of external effect:

* `charge_card` forwards Sinuelo's idempotency key to the payment provider,
  like Stripe's Idempotency-Key header. A retry after a crash is safe: the
  provider recognizes the key and returns the first charge. So the tool is
  declared idempotent and Sinuelo retries it on its own.

* `send_wire` talks to a bank with no idempotency keys. If the process dies
  during the call, nobody knows whether the money left. Sinuelo does not
  guess: it pauses the run and asks a person (the web UI shows "Did
  send_wire happen?"; or `sinuelo reconcile`). Retrying blindly could pay
  twice; giving up blindly could pay never.

The "provider" and the "bank" are a JSON file next to this script, so you
can look at them: examples/payments/world.json.
"""

import asyncio
import json
import os
import sys
from pathlib import Path

from sinuelo import Agent, Sinuelo, ToolContext, ToolWorker, tool

WORLD = Path(__file__).with_name("world.json")
CRASH = "--crash" in sys.argv


def load() -> dict:
    if WORLD.exists():
        return json.loads(WORLD.read_text())
    return {"charges": {}, "wires": [], "crashed": [], "run": None}


def save(w: dict) -> None:
    WORLD.write_text(json.dumps(w, indent=2))


def maybe_crash(w: dict, where: str) -> None:
    """With --crash, die once in each tool, right after its effect happened."""
    if CRASH and where not in w["crashed"]:
        w["crashed"].append(where)
        save(w)
        print(f"\n  ✗ simulated crash inside {where}, after the effect. Run me again.\n", flush=True)
        os._exit(1)


@tool(idempotent=True)
async def charge_card(customer_id: str, amount: float, ctx: ToolContext) -> dict:
    """Charge a customer's card."""
    w = load()
    key = ctx.idempotency_key  # the same on every attempt of this step
    if key in w["charges"]:
        print(f"  provider: key seen before, returning the original charge (attempt {ctx.attempt})")
        return w["charges"][key]
    receipt = {"charge_id": f"ch_{len(w['charges']) + 1}", "customer_id": customer_id, "amount": amount}
    w["charges"][key] = receipt
    save(w)
    print(f"  provider: charged {amount:.2f}")
    maybe_crash(w, "charge_card")
    return receipt


@tool  # not idempotent: the bank has no idempotency keys
async def send_wire(supplier: str, amount: float) -> dict:
    """Wire money to a supplier."""
    w = load()
    wire = {"wire_id": f"wt_{len(w['wires']) + 1}", "supplier": supplier, "amount": amount}
    w["wires"].append(wire)
    save(w)
    print(f"  bank: sent {amount:.2f} to {supplier}")
    maybe_crash(w, "send_wire")
    return wire


billing = Agent(
    name="billing",
    model="script:billing",
    tools=[charge_card, send_wire],
    extra={"script": [
        {"text": "Charging the customer first.", "tool_calls": [{"name": "charge_card", "input": {"customer_id": "42", "amount": 49.90}}]},
        {"text": "Paid. Now paying the supplier.", "tool_calls": [{"name": "send_wire", "input": {"supplier": "ACME", "amount": 30.00}}]},
        {"text": "Order settled: {{result}}"},
    ]},
)


async def main() -> None:
    w = load()
    async with Sinuelo() as client:
        worker = ToolWorker(client, [billing])
        serving = asyncio.create_task(worker.run())
        if w["run"]:
            run = await client.runs.get(w["run"])
            print(f"\ncontinuing run {run.id[-8:]} ({run.status})")
        else:
            run = await client.run(billing, "Settle order 7781.")
            w["run"] = run.id
            save(w)
            print(f"\nrun {run.id[-8:]} started")
        async for event in run.stream():
            if event["type"] == "STEP_UNKNOWN":
                step = event["payload"]["step_key"]
                print("\n  ? send_wire was cut off mid-call: did the money leave? Sinuelo won't guess.")
                print("    Look at the bank (wires in world.json), then answer in the web UI,")
                print(f"    http://localhost:8090/ui/#/runs/{run.id}, or with:")
                print(f"      sinuelo reconcile {run.id[-8:]} {step} completed   # it happened")
                print(f"      sinuelo reconcile {run.id[-8:]} {step} retry       # it did not; send it again\n")
            if event["type"] in ("RUN_COMPLETED", "RUN_FAILED", "RUN_CANCELLED"):
                break
        result = await run.wait()
        print(f"\n{result.status}: {result.text or result.output}")
        final = load()
        print(f"card charges: {len(final['charges'])}   wires sent: {len(final['wires'])}   ({WORLD.name})")
        WORLD.unlink()  # start fresh next time
        worker.stop()
        await serving


asyncio.run(main())
