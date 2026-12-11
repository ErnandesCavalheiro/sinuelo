import { useEffect, useState } from "react";

import { api, auth } from "./api";
import { Agents } from "./pages/Agents";
import { Inbox } from "./pages/Inbox";
import { Login } from "./pages/Login";
import { RunPage } from "./pages/Run";
import { Runs } from "./pages/Runs";
import { Workers } from "./pages/Workers";
import { Icon, theme, Toaster, usePoll } from "./ui";

/** Hash routes: #/runs, #/runs/<id>, #/inbox, #/agents, #/workers. */
function useRoute(): string[] {
  const read = () => (location.hash.replace(/^#\/?/, "") || "runs").split("?")[0]!.split("/");
  const [route, setRoute] = useState(read);
  useEffect(() => {
    const on = () => setRoute(read());
    window.addEventListener("hashchange", on);
    return () => window.removeEventListener("hashchange", on);
  }, []);
  return route;
}

export function App() {
  const [ready, setReady] = useState(false);
  const [authed, setAuthed] = useState(Boolean(auth.key));

  useEffect(() => {
    (async () => {
      if (!auth.key) setAuthed(await auth.fromDev());
      setReady(true);
    })();
    const out = () => {
      auth.clear();
      setAuthed(false);
    };
    window.addEventListener("sinuelo:unauthorized", out);
    return () => window.removeEventListener("sinuelo:unauthorized", out);
  }, []);

  if (!ready) return null;
  if (!authed) return <Login onDone={() => setAuthed(true)} />;
  return <Shell />;
}

function Shell() {
  const route = useRoute();
  const [page, id] = route;
  const health = usePoll(() => fetch("/health").then((r) => r.ok), [], 5000);
  // What needs a person: pending approvals and suspended runs.
  const attention = usePoll(
    async () => (await api.runs({ status: "SUSPENDED", limit: 100 })).data.length,
    [],
    4000,
  );
  const online = health.data !== false && !health.error;

  const nav = [
    { to: "runs", label: "Runs", icon: "runs" as const },
    { to: "inbox", label: "Needs you", icon: "inbox" as const, badge: attention.data || undefined },
    { to: "agents", label: "Agents", icon: "agents" as const },
    { to: "workers", label: "Workers", icon: "workers" as const },
  ];

  const [mode, setMode] = useState(theme.get());

  return (
    <div className="shell">
      <a className="skip" href="#main">Skip to content</a>
      <header className="top">
        <a className="brand" href="#/runs" aria-label="Sinuelo, all runs">
          <span className="brand-mark">
            <svg width="15" height="15" viewBox="0 0 32 32" aria-hidden>
              <path d="M7 22c3-7 15-7 18 0" stroke="white" strokeWidth="3.4" fill="none" strokeLinecap="round" />
              <circle cx="16" cy="10" r="3.6" fill="white" />
            </svg>
          </span>
          <span className="brand-name">Sinuelo</span>
        </a>
        <nav className="nav" aria-label="Main">
          {nav.map((n) => (
            <a key={n.to} href={`#/${n.to}`} className={page === n.to || (!page && n.to === "runs") ? "on" : ""} aria-current={page === n.to ? "page" : undefined}>
              <Icon name={n.icon} />
              <span>{n.label}</span>
              {n.badge ? <span className="badge" title={`${n.badge} run${n.badge === 1 ? "" : "s"} paused until someone acts`}>{n.badge}</span> : null}
            </a>
          ))}
        </nav>
        <div className="top-end">
          <span className={`conn ${online ? "" : "off"}`} title={online ? "Connected to the Sinuelo server" : "The server is not answering"}>
            <span className={`dot ${online ? "" : "off"}`} />
            <span className="conn-label">{online ? "Connected" : "Server unreachable"}</span>
          </span>
          <button className="icon-btn" onClick={() => setMode(theme.toggle())} title={mode === "dark" ? "Switch to light mode" : "Switch to dark mode"} aria-label="Toggle dark mode">
            <Icon name={mode === "dark" ? "sun" : "moon"} size={16} />
          </button>
          <button
            className="icon-btn"
            title="Sign out and use another API key"
            aria-label="Use another API key"
            onClick={() => {
              auth.clear();
              location.reload();
            }}
          >
            <Icon name="key" size={16} />
          </button>
        </div>
      </header>
      <main className="main" id="main">
        {page === "runs" && id ? (
          <RunPage key={id} id={id} />
        ) : page === "inbox" ? (
          <Inbox />
        ) : page === "agents" ? (
          <Agents />
        ) : page === "workers" ? (
          <Workers />
        ) : (
          <Runs />
        )}
      </main>
      <Toaster />
    </div>
  );
}
