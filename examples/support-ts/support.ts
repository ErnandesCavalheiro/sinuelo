/**
 * The support agent from examples/support, with its tools in TypeScript.
 *
 *   export ANTHROPIC_API_KEY=...       # read by `sinuelo dev`, not by this script
 *   sinuelo dev                        # terminal 1
 *   npm start                          # terminal 2: serves the tools
 *   npm start -- "close the account of customer 42"   # terminal 3
 *
 * The tools run here; Sinuelo runs the model loop and keeps every step in
 * Postgres. Kill this process in the middle of a call and start it again:
 * idempotent tools are retried, the others are never repeated blindly.
 */
import { Agent, PermanentToolError, Sinuelo, tool } from "sinuelo";
import { z } from "zod";

const customers: Record<string, { name: string; plan: string; openInvoices: number }> = {
  "42": { name: "Carla Souza", plan: "pro", openInvoices: 0 },
};

const getCustomer = tool({
  name: "get_customer",
  description: "Look up a customer by id.",
  input: z.object({ customerId: z.string() }),
  idempotent: true,
  run: async ({ customerId }) => {
    const c = customers[customerId];
    if (!c) throw new PermanentToolError(`no customer ${customerId}`); // the model sees this and can recover
    return c;
  },
});

const closeAccount = tool({
  name: "close_account",
  description: "Close a customer's account. Irreversible.",
  input: z.object({ customerId: z.string(), reason: z.string() }),
  requiresApproval: true,
  run: async ({ customerId, reason }, ctx) => {
    // ctx.idempotencyKey is stable across retries: pass it to your billing system.
    return `account ${customerId} closed (${reason}), ref ${ctx.idempotencyKey}`;
  },
});

const support = new Agent({
  name: "support-ts",
  model: "anthropic:claude-opus-5-5",
  instructions: "You help the support team. Check the customer before changing anything.",
  tools: [getCustomer, closeAccount],
  maxSteps: 12,
  maxCost: 0.5,
});

const client = new Sinuelo(); // finds the key `sinuelo dev` saved in .sinuelo/dev.json
const message = process.argv[2];

if (message) {
  const run = await client.run(support, message);
  console.log(`run ${run.shortId} started - follow it with: sinuelo runs tail ${run.shortId}`);
  const result = await run.wait();
  console.log(result.status, result.text ?? result.output);
} else {
  await client.serve(support); // Ctrl+C to stop
}
