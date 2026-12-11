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
  return <pre className="json">{typeof value === "string" ? value : JSON.stringify(value, null, 2)}</pre>;
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="empty">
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
};
export function Icon({ name }: { name: keyof typeof paths }) {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
      {paths[name]}
    </svg>
  );
}
