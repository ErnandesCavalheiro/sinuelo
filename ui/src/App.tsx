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
          <svg className="brand-mark" viewBox="338 364 574 577" aria-hidden>
            <path fillRule="evenodd" d="M612 384H676C724 384 762 422 762 470V488C762 508 766 526 774 544L850 716C871 764 836 815 784 815H588C556 815 534 826 516 846C502 861 486 868 466 868C402 868 364 802 394 746L514 520C522 505 526 490 526 474V470C526 422 564 384 612 384ZM612 434C592 434 576 450 576 470V494H712V470C712 450 696 434 676 434ZM606 546C583 546 563 558 552 578L444 778C433 799 455 821 477 806C510 778 546 763 588 763H768C789 763 803 742 795 722L729 572C722 556 707 546 690 546Z" />
            <path className="clapper" d="M574 846H708C713 846 717 850 716 855C711 893 680 921 642 921C604 921 572 893 566 855C565 850 569 846 574 846Z" />
          </svg>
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
