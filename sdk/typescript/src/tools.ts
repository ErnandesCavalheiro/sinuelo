import { z } from "zod";

/** Passed to every tool call. */
export interface ToolContext {
  runId: string;
  stepKey: string;
  /** Stable across retries of this call: forward it to the systems you call. */
  idempotencyKey: string;
  attempt: number;
  taskId: string;
  /** Aborted when this worker loses the call (lease lost) or shuts down. */
  signal: AbortSignal;
}

export interface RetryPolicy {
  max_attempts?: number;
  initial_interval_ms?: number;
  max_interval_ms?: number;
  multiplier?: number;
}

type JSONSchema = Record<string, unknown>;

/** A tool the model can call. Build one with `tool()`, `httpTool()` or `sleepTool()`. */
export class Tool<I = unknown, O = unknown> {
  constructor(
    readonly name: string,
    readonly description: string,
    readonly inputSchema: JSONSchema,
    readonly options: {
      idempotent?: boolean;
      requiresApproval?: boolean;
      retry?: RetryPolicy;
      queue?: string;
      executor?: Record<string, unknown>;
      parse?: (input: unknown) => I;
      run?: (input: I, ctx: ToolContext) => O | Promise<O>;
    } = {},
  ) {}

  /** True when this process runs the tool (as opposed to the Go worker). */
  get local(): boolean {
    return this.options.run !== undefined;
  }

  get queue(): string {
    return this.options.queue ?? "default";
  }

  config(): Record<string, unknown> {
    const cfg: Record<string, unknown> = {
      name: this.name,
      description: this.description,
      input_schema: this.inputSchema,
      executor: this.options.executor ?? { type: "worker", queue: this.queue },
      idempotent: this.options.idempotent ?? false,
    };
    if (this.options.retry) cfg.retry = this.options.retry;
    if (this.options.requiresApproval) cfg.requires_approval = true;
    return cfg;
  }

  /** Validate the model's input and run the tool. Invalid input throws a PermanentToolError. */
  async invoke(input: unknown, ctx: ToolContext): Promise<O> {
    const { run, parse } = this.options;
    if (!run) throw new Error(`tool ${this.name} has no local implementation`);
    return await run(parse ? parse(input ?? {}) : (input as I), ctx);
  }
}

export interface ToolOptions<S extends z.ZodType, O> {
  name: string;
  /** What the tool does, for the model. Be specific: it decides when to call it. */
  description: string;
  /** Arguments, as a Zod schema. It becomes the JSON schema the model sees. */
  input: S;
  run: (input: z.infer<S>, ctx: ToolContext) => O | Promise<O>;
  /**
   * Safe to repeat? Tools are not idempotent by default: after an ambiguous
   * failure (timeout, crash) Sinuelo will not call them again blindly.
   */
  idempotent?: boolean;
  /** A person must approve each call before it runs. */
  requiresApproval?: boolean;
  retry?: RetryPolicy;
  /** Lets several worker pools split the tools. */
  queue?: string;
}

/** A tool run by TypeScript tool workers (this process, via `serve()`). */
export function tool<S extends z.ZodType, O>(opts: ToolOptions<S, O>): Tool<z.infer<S>, O> {
  const schema = z.toJSONSchema(opts.input, { target: "draft-7", io: "input" }) as JSONSchema;
  delete schema.$schema;
  return new Tool<z.infer<S>, O>(opts.name, opts.description, schema, {
    idempotent: opts.idempotent,
    requiresApproval: opts.requiresApproval,
    retry: opts.retry,
    queue: opts.queue,
    run: opts.run,
    parse: (input) => {
      const r = opts.input.safeParse(input);
      if (!r.success) throw new InvalidToolInput(opts.name, r.error);
      return r.data;
    },
  });
}

/** The model sent arguments that do not match the schema: it sees why and can retry. */
export class InvalidToolInput extends Error {
  constructor(tool: string, err: z.ZodError) {
    super(`invalid input for ${tool}: ${z.prettifyError(err).replace(/\n/g, "; ")}`);
    this.name = "InvalidToolInput";
  }
}

/**
 * A tool the Go worker calls over HTTP; no TypeScript process is involved.
 * Header values like "env:CRM_TOKEN" are read from the Go worker's
 * environment, so secrets never travel through runs. The worker must bind each
 * variable to the host of the tool in SINUELO_TOOL_ENV
 * ("NAME=host[:port],..."); by default no variable is readable.
 */
export function httpTool(opts: {
  name: string;
  description: string;
  url: string;
  input: z.ZodType | JSONSchema;
  idempotent?: boolean;
  requiresApproval?: boolean;
  headers?: Record<string, string>;
  timeoutMs?: number;
  retry?: RetryPolicy;
}): Tool {
  const executor: Record<string, unknown> = { type: "http", url: opts.url };
  if (opts.headers) executor.headers = opts.headers;
  if (opts.timeoutMs) executor.timeout_ms = opts.timeoutMs;
  const schema =
    opts.input instanceof z.ZodType ? (z.toJSONSchema(opts.input, { target: "draft-7", io: "input" }) as JSONSchema) : { ...opts.input };
  delete schema.$schema;
  return new Tool(opts.name, opts.description, schema, {
    idempotent: opts.idempotent,
    requiresApproval: opts.requiresApproval,
    retry: opts.retry,
    executor,
  });
}

/** Built-in tool that lets the model pause the run (minutes, days). No process holds it while it sleeps. */
export function sleepTool(name = "sleep", description?: string): Tool {
  return new Tool(
    name,
    description ?? "Pause this task for the given number of seconds, then continue.",
    { type: "object", properties: { seconds: { type: "number" } }, required: ["seconds"] },
    { idempotent: true, executor: { type: "sleep" } },
  );
}
