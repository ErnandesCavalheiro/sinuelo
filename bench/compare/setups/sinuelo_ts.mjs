// The TypeScript SDK side of the "sinuelo-ts" setup: the same tools as
// tools.py in a tool worker, and the same client as runner.py. Needs a built
// SDK (npm ci in sdk/typescript).
//   node setups/sinuelo_ts.mjs worker | runner
import { createRequire } from "node:module";
import { createInterface } from "node:readline";
import { setTimeout as sleep } from "node:timers/promises";
import { Agent, Sinuelo, tool } from "../../../sdk/typescript/dist/index.js";

// zod is the SDK's own dependency, not one of this directory.
const { z } = createRequire(new URL("../../../sdk/typescript/package.json", import.meta.url))("zod");

const lookup = (n) => `item ${n}: ` + "in stock, shelf B, restocked weekly. ".repeat(6);
const idempotent = (process.env.BENCH_IDEMPOTENT ?? "1") === "1";

const agent = new Agent({
  name: "bench",
  model: "anthropic:claude-sonnet-4-5",
  instructions: "You are a catalog assistant. Look items up one at a time unless asked for several. ".repeat(4),
  maxTokens: 16000,
  tools: [
    tool({
      name: "lookup", description: "Look up item n in the catalog.", idempotent,
      input: z.object({ n: z.number() }),
      run: ({ n }) => lookup(n),
    }),
    tool({
      name: "slow_lookup", description: "Look up item n in a slow remote catalog.", idempotent,
      input: z.object({ n: z.number(), delay_ms: z.number() }),
      run: async ({ n, delay_ms }) => { await sleep(delay_ms); return lookup(n); },
    }),
  ],
});

const api = new Sinuelo();

// CLOCK_MONOTONIC, like runner.py and the fake model.
const now = () => Number(process.hrtime.bigint());

async function runner() {
  console.log("ready");
  for await (const line of createInterface({ input: process.stdin })) {
    const { jobs, concurrency } = JSON.parse(line);
    const out = new Array(jobs.length);
    let next = 0;
    const lane = async () => {
      while (next < jobs.length) {
        const i = next++;
        const start = now();
        const run = await api.run(agent, jobs[i].message);
        const result = await run.wait();
        if (result.status !== "COMPLETED") throw new Error(`run ${run.id}: ${result.status}`);
        out[i] = { id: jobs[i].id, start_ns: start, done_ns: now() };
      }
    };
    await Promise.all(Array.from({ length: concurrency }, lane));
    console.log(JSON.stringify(out));
  }
}

await (process.argv[2] === "worker" ? api.serve(agent) : runner());
