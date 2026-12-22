/** Base class for SDK errors. `hint` says what to do about it, when known. */
export class SinueloError extends Error {
  hint?: string;
  constructor(message: string, hint?: string) {
    super(hint ? `${message}\n  hint: ${hint}` : message);
    this.name = new.target.name;
    this.hint = hint;
  }
}

/** The client is missing something it needs, such as an API key. */
export class ConfigError extends SinueloError {}

/** The Sinuelo server could not be reached. */
export class ConnectionFailed extends SinueloError {
  constructor(
    readonly url: string,
    override readonly cause: unknown,
  ) {
    super(
      `can't reach Sinuelo at ${url} (${causeName(cause)})`,
      "is it running? start it locally with `sinuelo dev`; `sinuelo doctor` checks the setup",
    );
  }
}

/** An MCP server could not be listed (see `mcpTools`). */
export class McpError extends SinueloError {}

/** The server answered with an error. `code` is stable; match on it. */
export class ApiError extends SinueloError {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly detail: string,
  ) {
    super(`${detail} (${status} ${code})`, HINTS[code]);
  }
}
/** The API key was rejected. */
export class Unauthorized extends ApiError {}
/** The run, agent or approval does not exist (for this tenant). */
export class NotFound extends ApiError {}
/** The request does not fit the current state, e.g. resuming a finished run. */
export class Conflict extends ApiError {}
/** The server is up but its database is not; safe to retry. */
export class Unavailable extends ApiError {}
/** The task's lease moved to another worker (or the run ended). */
export class LeaseLost extends ApiError {}

/** A run did not finish within the time given to `wait()`. */
export class WaitTimeout extends SinueloError {
  constructor(
    readonly runId: string,
    readonly status: string,
  ) {
    super(`run ${runId} is still ${status}`, "follow it with `sinuelo runs tail " + runId.slice(-8) + "`");
  }
}

const HINTS: Record<string, string> = {
  unauthorized: "check SINUELO_API_KEY; `sinuelo dev` writes a working key to .sinuelo/dev.json",
  unavailable: "the database is unreachable; the server will recover when it is back",
};

export function apiError(status: number, code: string, message: string): ApiError {
  if (code === "lease_lost") return new LeaseLost(status, code, message);
  const cls = { 401: Unauthorized, 404: NotFound, 409: Conflict, 503: Unavailable }[status] ?? ApiError;
  return new cls(status, code, message);
}

/**
 * Throw from a tool to say how Sinuelo should treat the failure.
 *
 * - `permanent`: the call was rejected; the model sees the error and continues
 * - `not_processed`: the call certainly had no effect; always safe to retry
 * - `ambiguous`: it may have taken effect; retried only if the tool is
 *   idempotent, otherwise the run suspends for reconciliation
 *
 * Any other error thrown by a tool counts as `ambiguous`.
 */
export class ToolError extends Error {
  kind: "permanent" | "not_processed" | "ambiguous" = "ambiguous";
  code: string;
  retryAfterSeconds?: number;
  constructor(message: string, opts: { code?: string; retryAfterSeconds?: number; kind?: ToolError["kind"] } = {}) {
    super(message);
    this.name = new.target.name;
    this.code = opts.code ?? "tool_error";
    this.retryAfterSeconds = opts.retryAfterSeconds;
    if (opts.kind) this.kind = opts.kind;
  }
}
/** The model sees this error and can recover (bad input, not found...). */
export class PermanentToolError extends ToolError {
  override kind = "permanent" as const;
}
/** The call certainly had no effect (e.g. refused by a rate limiter). */
export class NotProcessed extends ToolError {
  override kind = "not_processed" as const;
}

function causeName(e: unknown): string {
  const c = (e as { cause?: { code?: string } })?.cause;
  return c?.code ?? (e as Error)?.name ?? "error";
}
