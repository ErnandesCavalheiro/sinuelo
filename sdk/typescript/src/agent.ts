import type { RetryPolicy, Tool } from "./tools.js";

export interface AgentOptions {
  /** Unique per tenant. Registering the same configuration again keeps the version. */
  name: string;
  /** "anthropic:claude-opus-5-5", "openai:gpt-4.1", or "fake:echo" for tests. */
  model: string;
  instructions?: string;
  tools?: Tool<any, any>[];
  maxTokens?: number;
  effort?: "low" | "medium" | "high" | "xhigh" | "max";
  retry?: RetryPolicy;
  /** Default limits for runs of this agent; `run()` can override them. */
  maxSteps?: number;
  maxCost?: number;
  maxDurationSeconds?: number;
  /** Keep each run open after a reply: `run.send()` more, `run.end()` to finish. */
  conversation?: boolean;
  /**
   * How many tool calls of one model reply may run at once (runtime default: 10).
   * 1 runs them one at a time, in order, for tools that depend on each other.
   */
  maxParallelTools?: number;
  /**
   * How long to keep retrying while the model provider is rate limited or
   * overloaded (runtime default: 1 hour, unless `retry` is set; 0 counts those
   * errors against `retry`).
   */
  rateLimitMaxWaitSeconds?: number;
  /** Passed through to the configuration as is. */
  extra?: Record<string, unknown>;
}

export class Agent {
  readonly name: string;
  readonly tools: Tool<any, any>[];
  constructor(readonly options: AgentOptions) {
    this.name = options.name;
    this.tools = options.tools ?? [];
  }

  configuration(): Record<string, unknown> {
    const o = this.options;
    const cfg: Record<string, unknown> = { model: o.model, ...o.extra };
    if (o.instructions) cfg.instructions = o.instructions;
    if (this.tools.length) cfg.tools = this.tools.map((t) => t.config());
    if (o.maxTokens) cfg.max_tokens = o.maxTokens;
    if (o.effort) cfg.effort = o.effort;
    if (o.retry) cfg.retry = o.retry;
    if (o.conversation) cfg.conversation = true;
    if (o.maxParallelTools !== undefined) cfg.max_parallel_tools = o.maxParallelTools;
    if (o.rateLimitMaxWaitSeconds !== undefined) cfg.rate_limit_max_wait_seconds = o.rateLimitMaxWaitSeconds;
    return cfg;
  }

  limits(): Limits {
    return dropUndefined({ max_steps: this.options.maxSteps, max_cost: this.options.maxCost, max_duration_seconds: this.options.maxDurationSeconds });
  }

  /** Tools this process runs, by name. */
  localTools(): Map<string, Tool<any, any>> {
    return new Map(this.tools.filter((t) => t.local).map((t) => [t.name, t]));
  }
}

export interface Limits {
  max_steps?: number;
  max_cost?: number;
  max_duration_seconds?: number;
}

export function dropUndefined<T extends object>(o: T): T {
  return Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined)) as T;
}
