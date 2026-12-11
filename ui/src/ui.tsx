import { useEffect, useRef, useState, type ReactNode } from "react";

import type { RunStatus, Step } from "./api";
import { STATUS, STEP_STATUS } from "./format";

export function Pill({ status }: { status: RunStatus }) {
  const s = STATUS[status];
  return <span className={`pill t-${s.tone}`}>{s.label}</span>;
}

export function StepPill({ status }: { status: Step["status"] }) {
  const s = STEP_STATUS[status];
  return <span className={`pill t-${s.tone}`}>{s.label}</span>;
}

export function Json({ value }: { value: unknown }) {
  if (value === undefined || value === null) return <span className="dim">—</span>;
  if (typeof value === "string") return <pre className="json">{value}</pre>;
  return <JsonView value={value} />;
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="empty" role="status">
      <h3>{title}</h3>
      {children}
    </div>
  );
}

/** Re-renders every `ms` so relative times stay fresh. */
export function useTick(ms = 1000): number {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms]);
  return now;
}

/** Loads data, then reloads every `everyMs` while the tab is visible. */
export function usePoll<T>(load: () => Promise<T>, deps: unknown[], everyMs = 2500) {
  const [data, setData] = useState<T>();
  const [error, setError] = useState<Error>();
  const loadRef = useRef(load);
  loadRef.current = load;
  const [reloads, setReloads] = useState(0);
  useEffect(() => {
    let alive = true;
    const run = () =>
      loadRef.current().then(
        (d) => alive && (setData(d), setError(undefined)),
        (e) => alive && setError(e),
      );
    run();
    const t = setInterval(() => document.visibilityState === "visible" && run(), everyMs);
    return () => {
      alive = false;
      clearInterval(t);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, reloads, everyMs]);
  return { data, error, reload: () => setReloads((n) => n + 1) };
}

let toastTimer: number | undefined;
export function toast(msg: string) {
  window.dispatchEvent(new CustomEvent("sinuelo:toast", { detail: msg }));
}
export function Toaster() {
  const [msg, setMsg] = useState<string>();
  useEffect(() => {
    const on = (e: Event) => {
      setMsg((e as CustomEvent).detail);
      clearTimeout(toastTimer);
      toastTimer = window.setTimeout(() => setMsg(undefined), 3200);
    };
    window.addEventListener("sinuelo:toast", on);
    return () => window.removeEventListener("sinuelo:toast", on);
  }, []);
  return msg ? <div className="toast" role="status">{msg}</div> : null;
}

const paths: Record<string, ReactNode> = {
  runs: <path d="M4 6h16M4 12h16M4 18h10" />,
  inbox: <path d="M4 13l2.5-7h11L20 13v5H4zM4 13h5l1 2h4l1-2h5" />,
  agents: <><circle cx="12" cy="8" r="3.5" /><path d="M5 20c1-4 4-6 7-6s6 2 7 6" /></>,
  workers: <><rect x="4" y="4" width="16" height="6" rx="1.5" /><rect x="4" y="14" width="16" height="6" rx="1.5" /><path d="M8 7h.01M8 17h.01" /></>,
  model: <path d="M12 3l2.2 5.3L20 9l-4.4 3.8L17 19l-5-3-5 3 1.4-6.2L4 9l5.8-.7z" />,
  tool: <path d="M14.5 5.5a4 4 0 0 0-5.2 5.2L4 16v4h4l5.3-5.3a4 4 0 0 0 5.2-5.2l-2.6 2.6-2.5-.6-.6-2.5z" />,
  run: <><circle cx="12" cy="12" r="8" /><path d="M10 9l5 3-5 3z" /></>,
  plus: <path d="M12 6v12M6 12h12" />,
  play: <path d="M8 6l10 6-10 6z" />,
  check: <path d="M5 12.5l4.5 4.5L19 7.5" />,
  x: <path d="M7 7l10 10M17 7L7 17" />,
  clock: <><circle cx="12" cy="12" r="8" /><path d="M12 8v4l3 2" /></>,
  pause: <path d="M9 6v12M15 6v12" />,
  retry: <path d="M5 12a7 7 0 0 1 12-5l2 2M19 5v4h-4M19 12a7 7 0 0 1-12 5l-2-2M5 19v-4h4" />,
  question: <><circle cx="12" cy="12" r="8" /><path d="M9.8 9.5a2.3 2.3 0 1 1 3.2 2.1c-.6.3-1 .8-1 1.4v.5M12 16.5h.01" /></>,
  hand: <path d="M8 13V6.5a1.5 1.5 0 0 1 3 0V12m0-6.5v-1a1.5 1.5 0 0 1 3 0V12m0-5a1.5 1.5 0 0 1 3 0v7a6 6 0 0 1-6 6h-.5a6 6 0 0 1-5-2.7L3.8 14a1.5 1.5 0 0 1 2.5-1.6L8 14.5" />,
  flag: <path d="M6 20V4m0 1h11l-2 4 2 4H6" />,
  stop: <rect x="7" y="7" width="10" height="10" rx="1.5" />,
  send: <path d="M4 12l16-7-6 16-3-7z" />,
  sliders: <path d="M5 7h9M18 7h1M5 17h3M12 17h7M16 5v4M10 15v4" />,
  rescue: <><circle cx="12" cy="12" r="8" /><circle cx="12" cy="12" r="3.5" /><path d="M6.3 6.3l3.2 3.2M14.5 14.5l3.2 3.2M17.7 6.3l-3.2 3.2M9.5 14.5l-3.2 3.2" /></>,
  copy: <><rect x="8" y="8" width="11" height="11" rx="2" /><path d="M5 15V6a1 1 0 0 1 1-1h9" /></>,
  sun: <><circle cx="12" cy="12" r="3.5" /><path d="M12 3v2M12 19v2M3 12h2M19 12h2M5.6 5.6l1.4 1.4M17 17l1.4 1.4M5.6 18.4L7 17M17 7l1.4-1.4" /></>,
  moon: <path d="M19 14.5A7.5 7.5 0 0 1 9.5 5a7.5 7.5 0 1 0 9.5 9.5z" />,
  chevron: <path d="M9 6l6 6-6 6" />,
  key: <><circle cx="8" cy="15" r="3.5" /><path d="M10.5 12.5L19 4M16 7l2.5 2.5" /></>,
};
export type IconKey = keyof typeof paths;
export function Icon({ name, size }: { name: IconKey; size?: number }) {
  return (
    <svg viewBox="0 0 24 24" width={size} height={size} fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden className="icon">
      {paths[name]}
    </svg>
  );
}

/** Light by default, whatever the OS says; dark only when asked for. */
export const theme = {
  get(): "light" | "dark" {
    return localStorage.getItem("sinuelo.theme") === "dark" ? "dark" : "light";
  },
  apply(t: "light" | "dark" = theme.get()): void {
    document.documentElement.dataset.theme = t;
  },
  toggle() {
    const t = theme.get() === "dark" ? "light" : "dark";
    localStorage.setItem("sinuelo.theme", t);
    theme.apply(t);
    return t;
  },
};

export function CopyButton({ value, label = "Copy", what = "Copied" }: { value: string; label?: string; what?: string }) {
  return (
    <button className="icon-btn" title={`${label}: ${value}`} aria-label={label} onClick={(e) => { e.stopPropagation(); navigator.clipboard.writeText(value).then(() => toast(what)); }}>
      <Icon name="copy" size={14} />
    </button>
  );
}

/** Text when the value is text; formatted JSON otherwise. */
export function Value({ value, empty = "—" }: { value: unknown; empty?: string }) {
  if (value === undefined || value === null || value === "") return <span className="dim">{empty}</span>;
  if (typeof value === "string") return <div className="prose">{value}</div>;
  return <JsonView value={value} />;
}

/** JSON with keys, strings and numbers told apart; long values wrap. */
export function JsonView({ value }: { value: unknown }) {
  const text = JSON.stringify(value, null, 2) ?? "";
  const parts: ReactNode[] = [];
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)/g;
  let last = 0, m: RegExpExecArray | null, i = 0;
  while ((m = re.exec(text))) {
    if (m.index > last) parts.push(text.slice(last, m.index));
    if (m[1]) parts.push(<span key={i++} className={m[2] ? "j-k" : "j-s"}>{m[1]}</span>, m[2] ?? "");
    else if (m[3]) parts.push(<span key={i++} className="j-b">{m[3]}</span>);
    else parts.push(<span key={i++} className="j-n">{m[4]}</span>);
    last = re.lastIndex;
  }
  parts.push(text.slice(last));
  return <pre className="json">{parts}</pre>;
}
