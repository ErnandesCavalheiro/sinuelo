// The TypeScript half of examples/polyglot: serves `score_risk` for the
// `onboarding` agent, which is defined (and registered) by onboarding.py.
import { Agent, Sinuelo, tool } from "sinuelo";
import { z } from "zod";

const scoreRisk = tool({
  name: "score_risk",
  description: "Score the risk of a new customer.",
  input: z.object({ name: z.string() }),
  idempotent: true,
  run: async ({ name }) => {
    console.log(`  scoring ${name} in TypeScript`);
    return { name, score: 0.12, band: "low" };
  },
});

// register: false — this process serves a tool; it does not own the agent.
await new Sinuelo().serve(new Agent({ name: "onboarding", model: "script:onboarding", tools: [scoreRisk] }), { register: false });
