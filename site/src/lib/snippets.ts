import { codeBlock } from "./markdown";

const python = `from sinuelo import Agent, Sinuelo, ToolContext, tool

@tool(idempotent=True)  # safe to retry: the provider knows the key
async def charge_card(customer_id: str, amount: float, ctx: ToolContext) -> dict:
    """Charge a customer's card."""
    return await payments.charge(customer_id, amount, key=ctx.idempotency_key)

@tool  # not idempotent: if the outcome is unknown, ask a person
async def send_wire(supplier: str, amount: float) -> dict:
    """Wire money to a supplier."""
    return await bank.wire(supplier, amount)

billing = Agent(
    name="billing",
    model="anthropic:claude-opus-5-5",
    instructions="Charge the customer, then pay the supplier.",
    tools=[charge_card, send_wire],
)

Sinuelo().serve(billing)  # registers the agent and runs its tools
`;

const ts = `import { Agent, Sinuelo, tool } from "sinuelo";
import { z } from "zod";

const chargeCard = tool({
  name: "charge_card",
  description: "Charge a customer's card.",
  input: z.object({ customerId: z.string(), amount: z.number() }),
  idempotent: true, // safe to retry: the provider knows the key
  run: ({ customerId, amount }, ctx) =>
    payments.charge(customerId, amount, { key: ctx.idempotencyKey }),
});

const sendWire = tool({
  name: "send_wire", // not idempotent: if the outcome is unknown, ask a person
  description: "Wire money to a supplier.",
  input: z.object({ supplier: z.string(), amount: z.number() }),
  run: ({ supplier, amount }) => bank.wire(supplier, amount),
});

const billing = new Agent({
  name: "billing",
  model: "anthropic:claude-opus-5-5",
  instructions: "Charge the customer, then pay the supplier.",
  tools: [chargeCard, sendWire],
});

await new Sinuelo().serve(billing); // registers the agent and runs its tools
`;

export const agentTabs = [
  { name: "Python", html: codeBlock(python, "python") },
  { name: "TypeScript", html: codeBlock(ts, "ts") },
];

export const quickstart = codeBlock(
  `git clone https://github.com/ErnandesCavalheiro/sinuelo && cd sinuelo
go install ./cmd/sinuelo
docker compose up -d --wait     # Postgres
sinuelo dev                     # API, worker and web UI on :8090

# in another terminal
python3 -m venv .venv && .venv/bin/pip install ./sdk/python
.venv/bin/python examples/hello/hello.py`,
  "sh",
);
