/**
 * Worker output. For people on a terminal: one line per tool call, like the
 * Go runtime's. Anywhere else (redirected, in a container): JSON lines.
 * SINUELO_LOG_FORMAT=pretty|json forces one; NO_COLOR turns colors off;
 * SINUELO_LOG_LEVEL=debug|info|warn|error.
 */

export type Level = "debug" | "info" | "warn" | "error";
const ORDER: Record<Level, number> = { debug: 0, info: 1, warn: 2, error: 3 };

export interface Line {
  run?: string;
  subject?: string;
  symbol?: string;
  tone?: "ok" | "bad" | "warn" | "info" | "muted";
  detail?: string;
  [key: string]: unknown;
}

/** Where the worker writes. Pass your own to `serve({ logger })` to route it elsewhere. */
export interface Logger {
  log(level: Level, msg: string, fields?: Line): void;
  /** The startup banner: `text` for people, `fields` for machines. */
  banner?(text: string, fields: Line): void;
}

const TONES: Record<string, string> = { ok: "32", bad: "31", warn: "33", info: "36", muted: "2" };

export class ConsoleLogger implements Logger {
  private readonly pretty: boolean;
  private readonly color: boolean;
  private readonly min: number;

  constructor(private readonly out: NodeJS.WriteStream = process.stderr) {
    const fmt = process.env.SINUELO_LOG_FORMAT;
    this.pretty = fmt === "pretty" || (fmt !== "json" && Boolean(out.isTTY));
    this.color = this.pretty && !process.env.NO_COLOR && Boolean(out.isTTY);
    this.min = ORDER[(process.env.SINUELO_LOG_LEVEL?.toLowerCase() as Level) ?? "info"] ?? 1;
  }

  private paint(code: string | undefined, s: string): string {
    return this.color && code ? `\x1b[${code}m${s}\x1b[0m` : s;
  }

  log(level: Level, msg: string, f: Line = {}): void {
    if (ORDER[level] < this.min) return;
    if (!this.pretty) {
      const { symbol: _s, tone: _t, subject: _j, ...rest } = f;
      this.out.write(JSON.stringify({ time: new Date().toISOString(), level, msg, ...rest }) + "\n");
      return;
    }
    const ts = this.paint("2", new Date().toTimeString().slice(0, 8));
    let line: string;
    if (f.run && f.subject) {
      line = `${ts}  ${this.paint("35", f.run.replace(/-/g, "").slice(-8))}  ${f.subject.padEnd(22)} `;
      line += this.paint(TONES[f.tone ?? ""], `${f.symbol ?? "·"} ${msg}`);
      if (f.detail) line += this.paint("2", ` · ${f.detail}`);
    } else {
      const lvl = level === "warn" ? this.paint("33", "warn") : level === "error" ? this.paint("31", "error") : this.paint("2", level);
      line = `${ts}  ${lvl}  ${msg}`;
      if (f.detail) line += this.paint("2", ` · ${f.detail}`);
    }
    this.out.write(line + "\n");
  }

  banner(text: string, fields: Line): void {
    if (!this.pretty) return this.log("info", "tool worker started", fields);
    this.out.write(text.replace(/^(\s{2}\S+)/gm, (m) => this.paint("2", m)).replace(/^(sinuelo .*)$/m, (m) => this.paint("1", m)) + "\n");
  }
}

export function humanDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const s = Math.floor(ms / 1000);
  return `${Math.floor(s / 60)}m${String(s % 60).padStart(2, "0")}s`;
}

export function short(s: string, n = 160): string {
  s = s.split(/\s+/).join(" ");
  return s.length <= n ? s : s.slice(0, n - 1) + "…";
}
