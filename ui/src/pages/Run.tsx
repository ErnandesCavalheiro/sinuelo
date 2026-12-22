import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";

import { ACTIVE, api, follow, type Approval, type Run, type RunEvent, type Step } from "../api";
import { clock, duration, inputText, money, nowSentence, outputText, runDuration, shortId, STATUS, STEP_STATUS, tokens } from "../format";
import {
  brief, buildLanes, eventMeta, makeScale, modelText, modelToolCalls, rel, SEG_LEGEND, stepIndex, summarize, ticks, timeOf, toolArgs,
  type Lane, type Seg, type StepRef,
} from "../model";
import { CopyButton, Empty, Icon, Json, JsonView, Pill, StepPill, toast, useTick, Value } from "../ui";

type Tab = "timeline" | "history" | "io";

export function RunPage({ id }: { id: string }) {
  const [run, setRun] = useState<Run>();
  const [steps, setSteps] = useState<Step[]>([]);
  const [events, setEvents] = useState<RunEvent[]>([]);
  const [approvals, setApprovals] = useState<Approval[]>([]);
  const [error, setError] = useState<string>();
  const [live, setLive] = useState(false);
  const [writing, setWriting] = useState(""); // the reply as the model writes it
  const [tab, setTab] = useState<Tab>(() => (localStorage.getItem("sinuelo.runTab") as Tab) || "timeline");
  const [focus, setFocus] = useState<string>(); // a step key to show in the history
  const now = useTick(1000);

  const pick = (t: Tab) => {
    setTab(t);
    localStorage.setItem("sinuelo.runTab", t);
  };

  const refresh = useCallback(async () => {
    try {
      const [r, s, a] = await Promise.all([api.run(id), api.steps(id), api.approvals({ run_id: id, status: "" })]);
      setRun(r);
      setSteps(s);
      setApprovals(a);
    } catch (e) {
      setError((e as Error).message);
    }
  }, [id]);

  // Load once, then follow the journal live; each event refreshes the projection.
  const pending = useRef<number | undefined>(undefined);
  useEffect(() => {
    let stop = () => {};
    (async () => {
      await refresh();
      const evs = await api.events(id).catch(() => [] as RunEvent[]);
      setEvents(evs);
      setLive(true);
      stop = follow(
        id,
        evs.at(-1)?.sequence ?? 0,
        (ev) => {
          setEvents((list) => (list.some((x) => x.sequence === ev.sequence) ? list : [...list, ev]));
          clearTimeout(pending.current);
          pending.current = window.setTimeout(refresh, 120);
        },
        () => {
          setLive(false);
          refresh();
        },
        setWriting,
      );
    })();
    return () => {
      stop();
      clearTimeout(pending.current);
    };
  }, [id, refresh]);

  const names = useMemo(() => stepIndex(events, steps), [events, steps]);

  if (error && !run)
    return (
      <div className="page">
        <div className="crumb"><a href="#/runs">Runs</a></div>
        <div className="error-box" style={{ marginTop: 12 }}>Couldn't load this run: {error}</div>
      </div>
    );
  if (!run) return <div className="page"><Empty title="Loading run…" /></div>;

  const active = ACTIVE.includes(run.status);
  const usage = events.reduce(
    (u, e) => {
      const x = e.type === "STEP_COMPLETED" ? e.payload.usage : undefined;
      return x ? { in: u.in + (x.input_tokens ?? 0), out: u.out + (x.output_tokens ?? 0), cached: u.cached + (x.cache_read_tokens ?? 0) } : u;
    },
    { in: 0, out: 0, cached: 0 },
  );
  const out = run.output !== undefined ? outputText(run.output) ?? modelText(run.output) : undefined;

  return (
    <div className="page">
      <div className="run-head">
        <div className="crumb">
          <a href="#/runs">Runs</a>
          <Icon name="chevron" size={12} />
          <span className="mono">{shortId(run.id)}</span>
        </div>
        <div className="run-title">
          <h1>{run.agent_name}</h1>
          <Pill status={run.status} />
          {live && active && (
            <span className="row dim" style={{ fontSize: 12.5 }} title="New events appear as they happen">
              <span className="dot live" />
              Live
            </span>
          )}
          <span className="grow" />
          {active && <CancelButton run={run} onDone={refresh} />}
        </div>
        <p className="now">{nowSentence(run, events, steps)}</p>
      </div>

      <div className="stack">
        <Attention run={run} events={events} steps={steps} approvals={approvals} onDone={refresh} />

        {writing && active && (
          <div className="card writing" aria-label="Reply being written">
            <div className="k">Writing…</div>
            <div className="v">{writing}</div>
          </div>
        )}

        <div className="facts">
          <div>
            <div className="k">Run id</div>
            <div className="v"><span className="mono ellipsis" title={run.id}>{shortId(run.id)}</span><CopyButton value={run.id} label="Copy the full run id" what="Run id copied" /></div>
          </div>
          <div>
            <div className="k">Agent</div>
            <div className="v"><a className="link ellipsis" href={`#/runs?agent=${run.agent_id}`}>{run.agent_name}</a><span className="sub">v{run.agent_version}</span></div>
          </div>
          <div>
            <div className="k">Started</div>
            <div className="v" title={new Date(run.created_at).toLocaleString()}>{clock(run.created_at)}</div>
          </div>
          <div>
            <div className="k">{run.completed_at ? "Ended" : "Running for"}</div>
            <div className="v">{run.completed_at ? <span title={new Date(run.completed_at).toLocaleString()}>{clock(run.completed_at)}</span> : duration(runDuration(run, now))}</div>
          </div>
          <div>
            <div className="k">Duration</div>
            <div className="v">{duration(runDuration(run, now))}</div>
          </div>
          <div>
            <div className="k">Steps</div>
            <div className="v">{run.steps_completed}{run.limits.max_steps ? <span className="sub">of {run.limits.max_steps} max</span> : null}</div>
          </div>
          <div>
            <div className="k">Cost</div>
            <div className="v">{money(run.cost_usd)}{run.limits.max_cost ? <span className="sub">of {money(run.limits.max_cost)}</span> : null}</div>
          </div>
          <div>
            <div className="k">Tokens</div>
            <div className="v">{tokens(usage.in)} <span className="sub">in</span> · {tokens(usage.out)} <span className="sub">out</span>{usage.cached ? <span className="sub">{tokens(usage.cached)} cached</span> : null}</div>
          </div>
        </div>

        <div className="io-strip">
          <div>
            <div className="k">Task</div>
            <div className="v" title={inputText(run.input)}>{inputText(run.input)}</div>
          </div>
          <div>
            <div className="k">{run.error ? "Error" : "Result"}</div>
            <div className="v">
              {run.error ? (
                <span style={{ color: "var(--bad)" }}>{run.error.code}: {run.error.message}</span>
              ) : run.output !== undefined ? (
                out ?? brief(run.output, 300)
              ) : (
                <span className="dim">{active ? "Not finished yet." : "No output."}</span>
              )}
            </div>
          </div>
        </div>

        <div className="card">
          <div className="tabs" role="tablist">
            <button role="tab" aria-selected={tab === "timeline"} className={tab === "timeline" ? "on" : ""} onClick={() => pick("timeline")}>
              Timeline <span className="n">{names.size}</span>
            </button>
            <button role="tab" aria-selected={tab === "history"} className={tab === "history" ? "on" : ""} onClick={() => pick("history")}>
              Event history <span className="n">{events.length}</span>
            </button>
            <button role="tab" aria-selected={tab === "io"} className={tab === "io" ? "on" : ""} onClick={() => pick("io")}>
              Input &amp; output
            </button>
          </div>
          {tab === "timeline" && (
            <Timeline
              run={run}
              steps={steps}
              events={events}
              names={names}
              now={now}
              onHistory={(k) => {
                setFocus(k);
                pick("history");
              }}
            />
          )}
          {tab === "history" && <History run={run} steps={steps} events={events} names={names} focus={focus} />}
          {tab === "io" && <InputOutput run={run} />}
        </div>
      </div>
    </div>
  );
}

function CancelButton({ run, onDone }: { run: Run; onDone: () => void }) {
  const [busy, setBusy] = useState(false);
  if (run.cancel_requested) return <span className="dim">Cancelling…</span>;
  return (
    <button
      className="btn small danger"
      disabled={busy}
      onClick={async () => {
        const reason = prompt("Cancel this run? Steps already done stay done. Reason (optional):");
        if (reason === null) return;
        setBusy(true);
        try {
          await api.cancel(run.id, reason);
          toast("Cancellation requested");
          onDone();
        } catch (e) {
          toast((e as Error).message);
        } finally {
          setBusy(false);
        }
      }}
    >
      <Icon name="stop" size={14} />
      Cancel run
    </button>
  );
}

/* ------------------------------------------------------------------ */
/* Needs you                                                            */
/* ------------------------------------------------------------------ */

function Attention({ run, events, steps, approvals, onDone }: { run: Run; events: RunEvent[]; steps: Step[]; approvals: Approval[]; onDone: () => void }) {
  if (run.status === "WAITING" && run.suspend_reason === "message") return <MessageCard run={run} onDone={onDone} />;
  // With parallel calls, one can need a person while others still run.
  if (run.status === "COMPLETED" || run.status === "FAILED" || run.status === "CANCELLED") return null;
  const pending = approvals.filter((a) => a.status === "PENDING");
  const unknown = steps.filter((s) => s.status === "UNKNOWN");
  return (
    <>
      {pending.map((a) => <ApprovalCard key={a.id} approval={a} onDone={onDone} />)}
      {unknown.map((s) => <ReconcileCard key={s.step_key} run={run} step={s} onDone={onDone} />)}
      {run.suspend_reason?.startsWith("limit_exceeded") && <ResumeCard run={run} onDone={onDone} />}
      {run.status === "SUSPENDED" && run.suspend_reason === "worker_error" && <WorkerErrorCard run={run} events={events} onDone={onDone} />}
    </>
  );
}

function AttentionShell({ icon, title, label, lead, children }: { icon: "hand" | "question" | "sliders"; title: string; label: string; lead: React.ReactNode; children: React.ReactNode }) {
  return (
    <section className="attention" aria-label={label}>
      <div className="attention-head">
        <span className="attention-icon"><Icon name={icon} /></span>
        <div className="grow">
          <div className="eyebrow">Needs you</div>
          <h2>{title}</h2>
          <p>{lead}</p>
        </div>
      </div>
      <div className="attention-body">{children}</div>
    </section>
  );
}

function MessageCard({ run, onDone }: { run: Run; onDone: () => void }) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const act = async (f: () => Promise<unknown>, done: string) => {
    setBusy(true);
    try {
      await f();
      toast(done);
      setText("");
      onDone();
    } catch (e) {
      toast((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const reply = (run.output as { text?: string } | null)?.text;
  return (
    <section className="attention" aria-label="Conversation">
      <div className="attention-head">
        <span className="attention-icon"><Icon name="send" /></span>
        <div className="grow">
          <div className="eyebrow">Conversation</div>
          <h2>The agent replied and is waiting</h2>
          <p>Nothing holds a worker while it waits. Send the next message, or end the conversation to complete the run.</p>
        </div>
      </div>
      <div className="attention-body">
        {reply && <div className="what"><div className="label">Last reply</div><p style={{ whiteSpace: "pre-wrap", margin: 0 }}>{reply}</p></div>}
        <form className="attention-actions" onSubmit={(e) => { e.preventDefault(); if (text.trim()) act(() => api.sendMessage(run.id, text, localStorage.getItem("sinuelo.name") ?? "web"), "Message sent"); }}>
          <input className="input grow" style={{ minWidth: 200 }} placeholder="Next message" value={text} onChange={(e) => setText(e.target.value)} aria-label="Message" />
          <button className="btn primary" type="submit" disabled={busy || !text.trim()}><Icon name="send" size={15} />Send</button>
          <button className="btn" type="button" disabled={busy} onClick={() => act(() => api.endConversation(run.id), "Conversation ended")}><Icon name="flag" size={15} />End</button>
        </form>
      </div>
    </section>
  );
}

export function ApprovalCard({ approval, onDone, showRun }: { approval: Approval; onDone: () => void; showRun?: boolean }) {
  const [comment, setComment] = useState("");
  const [busy, setBusy] = useState(false);
  const decide = async (d: "approve" | "reject") => {
    setBusy(true);
    try {
      await api.decide(approval, d, comment, localStorage.getItem("sinuelo.name") ?? "web");
      toast(d === "approve" ? `Approved: ${approval.tool} will run now` : `Rejected: the model will be told why`);
      onDone();
    } catch (e) {
      toast((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <AttentionShell
      icon="hand"
      label="Approval needed"
      title={`Approve ${approval.tool}?`}
      lead={
        <>
          The agent wants to run <strong>{approval.tool}</strong>, which needs a person's OK. This call has not run.
          {showRun && <> Run <a href={`#/runs/${approval.run_id}`} className="idlink">{shortId(approval.run_id)}</a>, asked {clock(approval.created_at)}.</>}
        </>
      }
    >
      <div className="what">
        <div className="label">It will be called with</div>
        <Json value={toolArgs(approval.input)} />
      </div>
      <div className="attention-actions">
        <input className="input grow" style={{ minWidth: 200 }} placeholder="Comment (optional; on reject, the model sees it)" value={comment} onChange={(e) => setComment(e.target.value)} aria-label="Comment" />
        <button className="btn primary" disabled={busy} onClick={() => decide("approve")}><Icon name="check" size={15} />Approve</button>
        <button className="btn danger" disabled={busy} onClick={() => decide("reject")}><Icon name="x" size={15} />Reject</button>
      </div>
    </AttentionShell>
  );
}

function ReconcileCard({ run, step, onDone }: { run: Run; step: Step; onDone: () => void }) {
  const [choice, setChoice] = useState<"completed" | "failed" | "retry">();
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  async function submit() {
    if (!choice) return;
    let output: unknown;
    if (choice === "completed") {
      try {
        output = text.trim() ? JSON.parse(text) : null;
      } catch {
        output = text; // plain text is a fine result too
      }
    }
    setBusy(true);
    try {
      await api.reconcile(run.id, step.step_key, choice, output, choice === "failed" ? text : undefined);
      toast("Thanks: the run continues");
      onDone();
    } catch (e) {
      toast((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  const options = [
    { v: "completed" as const, t: "It happened", d: "Tell the model the result" },
    { v: "retry" as const, t: "It did not; run it again", d: "Safe to send once more" },
    { v: "failed" as const, t: "It did not; don't retry", d: "The model is told it failed" },
  ];
  return (
    <AttentionShell
      icon="question"
      label="Reconciliation needed"
      title={`Did ${step.name} happen?`}
      lead={
        <>
          The call to <strong>{step.name}</strong> was cut off (crash or timeout), so it may or may not have taken effect. Repeating it blindly could do it twice,
          so Sinuelo stopped. Check the system it talks to, then say what happened.
        </>
      }
    >
      <div className="what">
        <div className="label">The call was</div>
        <Json value={toolArgs(step.input)} />
        <div className="dim" style={{ fontSize: 12.5, marginTop: 6 }}>
          Idempotency key <span className="mono">{step.idempotency_key}</span>
        </div>
      </div>
      <div className="choice" role="radiogroup" aria-label="What happened">
        {options.map((o) => (
          <button key={o.v} role="radio" aria-checked={choice === o.v} className={choice === o.v ? "on" : ""} onClick={() => setChoice(o.v)}>
            <strong>{o.t}</strong>
            <span>{o.d}</span>
          </button>
        ))}
      </div>
      {(choice === "completed" || choice === "failed") && (
        <textarea
          className="input"
          rows={3}
          style={{ width: "100%" }}
          aria-label={choice === "completed" ? "Result" : "Reason"}
          placeholder={choice === "completed" ? 'The result the model should see, e.g. {"status": "sent"}' : "Why it failed (the model sees this)"}
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      )}
      <div className="attention-actions">
        <button className="btn primary" disabled={!choice || busy} onClick={submit}>Continue the run</button>
        {!choice && <span className="dim" style={{ fontSize: 13 }}>Pick one of the three answers above.</span>}
      </div>
    </AttentionShell>
  );
}

function WorkerErrorCard({ run, events, onDone }: { run: Run; events: RunEvent[]; onDone: () => void }) {
  const [busy, setBusy] = useState(false);
  const error: string | undefined = [...events].reverse().find((e) => e.type === "RUN_SUSPENDED")?.payload.error?.message;
  return (
    <AttentionShell
      icon="question"
      label="Worker errors"
      title="Workers keep failing to run it"
      lead={<>Several attempts in a row ended in an error outside the run's steps, so it was paused. Fix the cause, then resume it: finished steps are kept.</>}
    >
      {error && <pre className="json">{error}</pre>}
      <div className="attention-actions">
        <button
          className="btn primary"
          disabled={busy}
          onClick={async () => {
            setBusy(true);
            try {
              await api.resume(run.id);
              toast("Resumed");
              onDone();
            } catch (e) {
              toast((e as Error).message);
            } finally {
              setBusy(false);
            }
          }}
        >
          Resume
        </button>
      </div>
    </AttentionShell>
  );
}

function ResumeCard({ run, onDone }: { run: Run; onDone: () => void }) {
  const which = run.suspend_reason!.split(":")[1] as "max_steps" | "max_cost" | "max_duration";
  const current = { max_steps: run.limits.max_steps, max_cost: run.limits.max_cost, max_duration: run.limits.max_duration_seconds }[which];
  const [value, setValue] = useState(String(current ? (which === "max_cost" ? current * 2 : Math.ceil(current * 1.5)) : ""));
  const [busy, setBusy] = useState(false);
  const field = which === "max_duration" ? "max_duration_seconds" : which;
  const label = { max_steps: "step limit", max_cost: "cost limit (USD)", max_duration: "time limit (seconds)" }[which];
  return (
    <AttentionShell
      icon="sliders"
      label="Limit reached"
      title={`Stopped at its ${label.split(" (")[0]}`}
      lead={<>The run reached its {label} of <strong>{which === "max_cost" ? money(current ?? 0) : current}</strong>. Raise it to let it continue where it stopped.</>}
    >
      <div className="attention-actions">
        <label className="dim" htmlFor="limit">New {label}</label>
        <input id="limit" className="input" style={{ width: 140 }} type="number" min="0" step="any" value={value} onChange={(e) => setValue(e.target.value)} />
        <button
          className="btn primary"
          disabled={busy || !Number(value)}
          onClick={async () => {
            setBusy(true);
            try {
              await api.resume(run.id, { [field]: Number(value) });
              toast("Resumed");
              onDone();
            } catch (e) {
              toast((e as Error).message);
            } finally {
              setBusy(false);
            }
          }}
        >
          Raise and resume
        </button>
      </div>
    </AttentionShell>
  );
}

/* ------------------------------------------------------------------ */
/* Timeline                                                             */
/* ------------------------------------------------------------------ */

const ATTEMPT_KINDS = new Set(["running", "ok", "retry", "fail", "unknown"]);

function laneTone(lane: Lane, run: Run, steps: Step[]): string {
  if (lane.type === "RUN") return STATUS[run.status].tone;
  const s = steps.find((x) => x.step_key === lane.key);
  return s ? STEP_STATUS[s.status].tone : "muted";
}

function Timeline({ run, steps, events, names, now, onHistory }: { run: Run; steps: Step[]; events: RunEvent[]; names: Map<string, StepRef>; now: number; onHistory: (key: string) => void }) {
  const [sel, setSel] = useState<string>();
  const [compress, setCompress] = useState(() => localStorage.getItem("sinuelo.compress") !== "off");
  const [tip, setTip] = useState<{ seg: Seg; lane: Lane; x: number; y: number }>();
  const trackRef = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(800);

  useLayoutEffect(() => {
    const el = trackRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setWidth(el.clientWidth || 800));
    ro.observe(el);
    setWidth(el.clientWidth || 800);
    return () => ro.disconnect();
  }, [events.length > 0]);

  const active = ACTIVE.includes(run.status);
  const start = new Date(run.created_at).getTime();
  const end = Math.max(run.completed_at ? new Date(run.completed_at).getTime() : now, start + 1);
  const lanes = useMemo(() => buildLanes(events, names, end, active), [events, names, end, active]);
  const scale = useMemo(() => makeScale(start, end, lanes, compress), [start, end, lanes, compress]);
  const marks = useMemo(() => ticks(scale, start, width), [scale, start, width]);

  if (!events.length) return <Empty title="Nothing has happened yet">{run.status === "PENDING" ? "The run is queued; it starts when a worker picks it up." : null}</Empty>;

  const pct = (t: number) => `${scale.x(t) * 100}%`;
  const selected = sel ? lanes.find((l) => l.key === sel) : undefined;
  const selStep = sel ? steps.find((s) => s.step_key === sel) : undefined;

  return (
    <div className="gantt">
      <div className="gantt-tools">
        <span className="dim" style={{ fontSize: 13 }}>
          One row per step, left to right in time. Hover a bar for exact times; click a row for details.
        </span>
        <span className="grow" />
        <label className="check" title="Long stretches where nothing starts or ends (sleeps, waiting for a person) are drawn short so the steps stay readable">
          <input
            type="checkbox"
            checked={compress}
            onChange={(e) => {
              setCompress(e.target.checked);
              localStorage.setItem("sinuelo.compress", e.target.checked ? "on" : "off");
            }}
          />
          Shorten idle gaps
        </label>
      </div>
      <div className="gantt-grid" onMouseLeave={() => setTip(undefined)}>
        <div className="g-row ruler" aria-hidden>
          <div className="g-label dim" style={{ fontSize: 11.5, fontWeight: 600, textTransform: "uppercase", letterSpacing: "0.05em" }}>Step</div>
          <div className="g-track" ref={trackRef}>
            {marks.map((m, i) => (
              <span key={i} className={`g-ticklabel ${i === 0 ? "first" : ""}`} style={{ left: `${m.x * 100}%` }}>
                {m.label}
              </span>
            ))}
            {scale.breaks.map((b, i) => (
              <span key={"b" + i} className="g-breaklabel" style={{ left: `${((b.x0 + b.x1) / 2) * 100}%` }} title={`${duration(b.to - b.from)} with nothing starting or ending, drawn short`}>
                ⋯ {duration(b.to - b.from)}
              </span>
            ))}
          </div>
        </div>
        {lanes.map((lane) => {
          const tone = laneTone(lane, run, steps);
          const isRun = lane.type === "RUN";
          const step = steps.find((s) => s.step_key === lane.key);
          const toggle = () => !isRun && setSel(sel === lane.key ? undefined : lane.key);
          return (
            <div
              key={lane.key}
              className={`g-row lane ${isRun ? "runlane" : ""} ${sel === lane.key ? "sel" : ""}`}
              onClick={toggle}
              role={isRun ? undefined : "button"}
              tabIndex={isRun ? undefined : 0}
              aria-expanded={isRun ? undefined : sel === lane.key}
              aria-label={isRun ? undefined : `${lane.name}: ${step ? STEP_STATUS[step.status].label : ""}. Show details`}
              onKeyDown={(e) => {
                if (e.key === "Enter" || e.key === " ") {
                  e.preventDefault();
                  toggle();
                }
              }}
            >
              <div className="g-label">
                <span className={`g-ico t-${tone}`}>
                  <Icon name={isRun ? "run" : lane.type === "LLM_CALL" ? "model" : "tool"} />
                </span>
                <span className="nm" title={lane.name}>{isRun ? "Whole run" : lane.name}</span>
                <span className="meta">
                  {lane.attempts > 1 && <span className="att" title={`${lane.attempts} attempts`}>×{lane.attempts}</span>}
                  {duration(lane.last - lane.first)}
                </span>
              </div>
              <div className="g-track">
                {marks.map((m, i) => <span key={i} className="g-tick" style={{ left: `${m.x * 100}%` }} />)}
                {scale.breaks.map((b, i) => <span key={"b" + i} className="g-break" style={{ left: `${b.x0 * 100}%`, width: `${(b.x1 - b.x0) * 100}%` }} />)}
                {active && <span className="g-now" style={{ left: pct(end) }} />}
                {lane.segs.map((seg, i) => {
                  const x0 = scale.x(seg.from), x1 = scale.x(seg.to);
                  const closed = seg.kind === "running" && !seg.open ? "closed" : "";
                  return (
                    <span
                      key={i}
                      className={`g-seg s-${seg.kind} ${seg.open ? "open" : ""} ${closed} ${tip?.seg === seg ? "hl" : ""}`}
                      style={{ left: `${x0 * 100}%`, width: `max(3px, ${(x1 - x0) * 100}%)` }}
                      onMouseMove={(e) => setTip({ seg, lane, x: e.clientX, y: e.clientY })}
                      onMouseLeave={() => setTip(undefined)}
                    />
                  );
                })}
              </div>
            </div>
          );
        })}
      </div>
      <div className="gantt-tools" style={{ borderBottom: 0, borderTop: selected ? undefined : "1px solid var(--line-2)" }}>
        <div className="g-legend">
          {SEG_LEGEND.map((l) => (
            <span key={l.kind}><i className={`g-seg s-${l.kind}`} />{l.label}</span>
          ))}
        </div>
      </div>
      {selected && <StepDetail lane={selected} step={selStep} events={events} start={start} onClose={() => setSel(undefined)} onHistory={() => onHistory(selected.key)} />}
      {tip && <Tip {...tip} start={start} />}
    </div>
  );
}

function Tip({ seg, lane, x, y, start }: { seg: Seg; lane: Lane; x: number; y: number; start: number }) {
  const left = Math.min(x + 14, window.innerWidth - 380);
  const top = y + 16 + 120 > window.innerHeight ? y - 110 : y + 16;
  return (
    <div className="tip" style={{ left, top }} role="tooltip">
      <div className="tt">{lane.type === "RUN" ? "Run" : lane.name} · {seg.label}</div>
      <div className="tm">
        {timeOf(seg.from)} → {seg.open ? "now" : timeOf(seg.to)}
      </div>
      <div className="tm">
        {rel(seg.from, start)} from start · lasted {duration(seg.to - seg.from)}{seg.open ? " so far" : ""}
      </div>
      {seg.detail && <div className="td">{seg.detail}</div>}
    </div>
  );
}

function StepDetail({ lane, step, events, start, onClose, onHistory }: { lane: Lane; step?: Step; events: RunEvent[]; start: number; onClose: () => void; onHistory: () => void }) {
  const isModel = lane.type === "LLM_CALL";
  const usage = events.find((e) => e.type === "STEP_COMPLETED" && e.payload.step_key === lane.key)?.payload.usage;
  const text = isModel ? modelText(step?.output) : undefined;
  const calls = isModel ? modelToolCalls(step?.output) : [];
  const attempts = lane.segs.filter((s) => ATTEMPT_KINDS.has(s.kind) && s.attempt);
  const waits = lane.segs.filter((s) => s.kind === "approval");
  return (
    <section className="detail" aria-label={`${lane.name} details`}>
      <div className="detail-head">
        <span className={`g-ico t-${step ? STEP_STATUS[step.status].tone : "muted"}`}><Icon name={isModel ? "model" : "tool"} /></span>
        <h3>{lane.name}</h3>
        {step && <StepPill status={step.status} />}
        {lane.attempts > 1 && <span className="tag">{lane.attempts} attempts</span>}
        <span className="grow" />
        <button className="btn small" onClick={onHistory}>See its events</button>
        <button className="icon-btn" onClick={onClose} aria-label="Close details" title="Close"><Icon name="x" size={15} /></button>
      </div>
      <div className="detail-body">
        <div>
          <div className="label">{isModel ? "Request" : "Called with"}</div>
          {isModel ? <span className="dim">The conversation so far. Every message is in the event history.</span> : <Value value={toolArgs(step?.input)} />}
        </div>
        <div>
          <div className="label">{step?.error ? "Error" : isModel ? "Model answered" : "Result"}</div>
          {step?.error ? (
            <div className="error-box"><strong>{step.error.code}</strong>: {step.error.message}</div>
          ) : step?.output === undefined ? (
            <span className="dim">{step?.status === "UNKNOWN" ? "Unknown: the call was cut off." : "Nothing yet."}</span>
          ) : text !== undefined ? (
            <>
              <div className="prose">{text || <span className="dim">(no text)</span>}</div>
              {calls.length > 0 && <div className="dim" style={{ marginTop: 6, fontSize: 13 }}>Asked to call: {calls.join(", ")}</div>}
            </>
          ) : (
            <Value value={step.output} />
          )}
        </div>
        {(attempts.length > 0 || waits.length > 0) && (
          <div className="full">
            <div className="label">Attempts</div>
            <div className="attempts">
              {[...attempts, ...waits].sort((a, b) => a.from - b.from).map((a, i) => (
                <div key={i}>
                  <span className={`pill plain t-${a.kind === "ok" ? "ok" : a.kind === "running" ? "run" : a.kind === "approval" ? "you" : a.kind === "unknown" ? "you" : "bad"}`} style={{ justifySelf: "start" }}>
                    {a.attempt ? `#${a.attempt}` : "Wait"}
                  </span>
                  <span className="mono hide-sm">{timeOf(a.from)} <span className="dim">{rel(a.from, start)}</span></span>
                  <span className="num hide-sm">{duration(a.to - a.from)}{a.open ? "…" : ""}</span>
                  <span className="ellipsis" title={a.detail}>{a.label}{a.detail ? <span className="dim"> · {a.detail}</span> : null}</span>
                </div>
              ))}
            </div>
          </div>
        )}
        <dl className="kv full">
          <dt>Step key</dt><dd className="mono">{lane.key}</dd>
          {step && <><dt>Idempotency key</dt><dd className="mono">{step.idempotency_key}</dd></>}
          {usage?.model && <><dt>Model</dt><dd>{usage.model} · {usage.input_tokens ?? 0} tokens in{usage.cache_read_tokens ? ` (${usage.cache_read_tokens} cached)` : ""}, {usage.output_tokens ?? 0} out{usage.cost_usd ? ` · ${money(usage.cost_usd)}` : ""}{usage.latency_ms ? ` · ${duration(usage.latency_ms)}` : ""}</dd></>}
          {step?.started_at && <><dt>Started</dt><dd>{clock(step.started_at)}</dd></>}
          {step?.completed_at && <><dt>Finished</dt><dd>{clock(step.completed_at)}</dd></>}
        </dl>
      </div>
    </section>
  );
}

/* ------------------------------------------------------------------ */
/* Event history                                                        */
/* ------------------------------------------------------------------ */

type Row =
  | { kind: "event"; e: RunEvent; child?: boolean; attempt?: number }
  | { kind: "group"; key: string; first: RunEvent; events: RunEvent[] };

function History({ run, steps, events, names, focus }: { run: Run; steps: Step[]; events: RunEvent[]; names: Map<string, StepRef>; focus?: string }) {
  const [grouped, setGrouped] = useState(() => localStorage.getItem("sinuelo.historyMode") !== "all");
  const [openEv, setOpenEv] = useState<Set<number>>(new Set());
  const [openGroups, setOpenGroups] = useState<Set<string>>(() => new Set(focus ? [focus] : []));
  const focusRef = useRef<HTMLTableRowElement>(null);
  const start = new Date(run.created_at).getTime();

  useEffect(() => {
    focusRef.current?.scrollIntoView({ block: "center" });
  }, []);

  // Attempt number of every STEP_STARTED.
  const attemptOf = useMemo(() => {
    const n = new Map<string, number>(), out = new Map<number, number>();
    for (const e of events)
      if (e.type === "STEP_STARTED") {
        const k = e.payload.step_key;
        n.set(k, (n.get(k) ?? 0) + 1);
        out.set(e.sequence, n.get(k)!);
      }
    return out;
  }, [events]);

  const rows = useMemo(() => {
    const out: Row[] = [];
    if (!grouped) {
      for (const e of events) out.push({ kind: "event", e });
      return out;
    }
    const byStep = new Map<string, RunEvent[]>();
    for (const e of events) {
      const k = e.payload?.step_key;
      if (k) byStep.set(k, [...(byStep.get(k) ?? []), e]);
    }
    const seen = new Set<string>();
    for (const e of events) {
      const k = e.payload?.step_key;
      if (!k) out.push({ kind: "event", e });
      else if (!seen.has(k)) {
        seen.add(k);
        out.push({ kind: "group", key: k, first: e, events: byStep.get(k)! });
      }
    }
    return out;
  }, [events, grouped]);

  const toggleEv = (seq: number) =>
    setOpenEv((s) => {
      const n = new Set(s);
      if (n.has(seq)) n.delete(seq);
      else n.add(seq);
      return n;
    });
  const toggleGroup = (k: string) =>
    setOpenGroups((s) => {
      const n = new Set(s);
      if (n.has(k)) n.delete(k);
      else n.add(k);
      return n;
    });

  const active = ACTIVE.includes(run.status);
  if (!events.length) return <Empty title="No events yet">Events appear here as the run makes progress.</Empty>;

  const eventRow = (e: RunEvent, child = false) => {
    const m = eventMeta(e.type);
    const t = new Date(e.created_at).getTime();
    const open = openEv.has(e.sequence);
    const step = e.payload?.step_key ? names.get(e.payload.step_key) : undefined;
    const sum = summarize(e, names, attemptOf.get(e.sequence));
    return (
      <Fragment key={e.sequence}>
        <tr
          className={`ev ${child ? "child" : ""} ${open ? "open" : ""}`}
          tabIndex={0}
          aria-expanded={open}
          onClick={() => toggleEv(e.sequence)}
          onKeyDown={(k) => (k.key === "Enter" || k.key === " ") && (k.preventDefault(), toggleEv(e.sequence))}
        >
          <td className="c-chev"><Icon name="chevron" /></td>
          <td className="c-seq">{e.sequence}</td>
          <td className="c-time" title={new Date(e.created_at).toLocaleString()}>{timeOf(t)}</td>
          <td className="c-rel">{rel(t, start)}</td>
          <td className="c-type">
            <span className="ev-type" title={e.type}>
              <span className={`ev-ico t-${m.tone}`}><Icon name={m.icon} /></span>
              <span>{m.label}</span>
            </span>
          </td>
          <td className="c-step" title={step?.name}>{step?.name ?? <span className="dim">Run</span>}</td>
          <td className="c-sum" title={sum}>{sum}</td>
        </tr>
        {open && (
          <tr>
            <td colSpan={7} className="payload">
              <EventPayload e={e} names={names} steps={steps} />
            </td>
          </tr>
        )}
      </Fragment>
    );
  };

  return (
    <div>
      <div className="hist-tools">
        <div className="seg" role="radiogroup" aria-label="How to show events">
          <button role="radio" aria-checked={grouped} className={grouped ? "on" : ""} onClick={() => { setGrouped(true); localStorage.setItem("sinuelo.historyMode", "grouped"); }}>
            Grouped by step
          </button>
          <button role="radio" aria-checked={!grouped} className={!grouped ? "on" : ""} onClick={() => { setGrouped(false); localStorage.setItem("sinuelo.historyMode", "all"); }}>
            Every event
          </button>
        </div>
        {grouped && (
          <button className="linkish" style={{ fontSize: 13 }} onClick={() => setOpenGroups(openGroups.size ? new Set() : new Set(names.keys()))}>
            {openGroups.size ? "Collapse all steps" : "Expand all steps"}
          </button>
        )}
        <span className="grow" />
        <span className="dim hide-sm" style={{ fontSize: 12.5 }}>The journal is the source of truth; everything else on this page is derived from it. Click a row for details.</span>
      </div>
      <div className="table-wrap">
        <table className="hist">
          <thead>
            <tr>
              <th className="c-chev" aria-label="Expand" />
              <th className="c-seq" style={{ textAlign: "right" }}>#</th>
              <th className="c-time">Time</th>
              <th className="c-rel" style={{ textAlign: "right" }}>Since start</th>
              <th className="c-type">Event</th>
              <th className="c-step">Step</th>
              <th className="c-sum">Summary</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => {
              if (r.kind === "event") return eventRow(r.e);
              const last = r.events.at(-1)!;
              const lm = eventMeta(last.type);
              const ref = names.get(r.key);
              const s = steps.find((x) => x.step_key === r.key);
              const open = openGroups.has(r.key);
              const t = new Date(r.first.created_at).getTime();
              const tEnd = new Date(last.created_at).getTime();
              const tries = r.events.filter((e) => e.type === "STEP_STARTED").length;
              const sum = summarize(last, names, attemptOf.get(last.sequence));
              return (
                <Fragment key={"g" + r.key}>
                  <tr
                    ref={focus === r.key ? focusRef : undefined}
                    className={`ev ${open ? "expanded" : ""}`}
                    tabIndex={0}
                    aria-expanded={open}
                    onClick={() => toggleGroup(r.key)}
                    onKeyDown={(k) => (k.key === "Enter" || k.key === " ") && (k.preventDefault(), toggleGroup(r.key))}
                  >
                    <td className="c-chev"><Icon name="chevron" /></td>
                    <td className="c-seq">{r.first.sequence}</td>
                    <td className="c-time">{timeOf(t)}</td>
                    <td className="c-rel">{rel(t, start)}</td>
                    <td className="c-type">
                      <span className="ev-type" title={`${r.events.length} events`}>
                        <span className={`ev-ico t-${s ? STEP_STATUS[s.status].tone : lm.tone}`}><Icon name={ref?.type === "LLM_CALL" ? "model" : "tool"} /></span>
                        <span>
                          {ref?.name ?? r.key}
                          <span className="group-count">{r.events.length} events{tries > 1 ? ` · ${tries} attempts` : ""}</span>
                        </span>
                      </span>
                    </td>
                    <td className="c-step">
                      {s ? <StepPill status={s.status} /> : <span className={`pill t-${lm.tone}`}>{lm.label}</span>}
                      <span className="dim" style={{ marginLeft: 6, fontSize: 12 }}>{duration(tEnd - t)}</span>
                    </td>
                    <td className="c-sum" title={sum}>{sum}</td>
                  </tr>
                  {open && r.events.map((e) => eventRow(e, true))}
                </Fragment>
              );
            })}
            {active && (
              <tr className="pending">
                <td className="c-chev"><span className="spinner" /></td>
                <td className="c-seq">…</td>
                <td colSpan={5}>{run.status === "SUSPENDED" ? "Paused until someone acts (see above)." : nowSentence(run, events, steps)}</td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function EventPayload({ e, names, steps }: { e: RunEvent; names: Map<string, StepRef>; steps: Step[] }) {
  const p = e.payload ?? {};
  const isModel = names.get(p.step_key)?.type === "LLM_CALL";
  const blocks: React.ReactNode[] = [];
  const block = (label: string, node: React.ReactNode, full = false) =>
    blocks.push(<div key={label} className={full ? "full" : ""}><div className="label">{label}</div>{node}</div>);

  switch (e.type) {
    case "RUN_CREATED":
      block("Input", <Value value={p.input} />);
      if (p.limits && Object.keys(p.limits).length) block("Limits", <JsonView value={p.limits} />);
      break;
    case "RUN_COMPLETED":
      block("Output", <Value value={modelText(p.output) ?? p.output} />, true);
      break;
    case "STEP_SCHEDULED":
      block(isModel ? "Model call" : "Called with", isModel ? <span className="dim">Ask {p.name} for the next move.</span> : <Value value={toolArgs(p.input)} />);
      break;
    case "STEP_COMPLETED": {
      const text = isModel ? modelText(p.output) : undefined;
      const calls = isModel ? modelToolCalls(p.output) : [];
      block(isModel ? "Model answered" : "Result", text !== undefined ? <><div className="prose">{text || <span className="dim">(no text)</span>}</div>{calls.length > 0 && <div className="dim" style={{ marginTop: 6 }}>Asked to call: {calls.join(", ")}</div>}</> : <Value value={p.output} />);
      if (p.usage) block("Usage", <dl className="kv"><dt>Model</dt><dd>{p.usage.model}</dd><dt>Tokens</dt><dd>{p.usage.input_tokens ?? 0} in{p.usage.cache_read_tokens ? ` (${p.usage.cache_read_tokens} read from cache)` : ""}{p.usage.cache_write_tokens ? ` (${p.usage.cache_write_tokens} written to cache)` : ""}, {p.usage.output_tokens ?? 0} out</dd>{p.usage.cost_usd ? <><dt>Cost</dt><dd>{money(p.usage.cost_usd)}</dd></> : null}{p.usage.latency_ms ? <><dt>Latency</dt><dd>{duration(p.usage.latency_ms)}</dd></> : null}</dl>);
      break;
    }
    case "STEP_FAILED":
    case "RUN_FAILED":
    case "STEP_RETRY_SCHEDULED":
      block("Error", <div className="error-box"><strong>{p.error?.code}</strong>: {p.error?.message}{p.error?.retryable ? <div className="dim" style={{ marginTop: 4 }}>Retryable.</div> : null}</div>);
      if (p.retry_at) block("Retry at", <span>{clock(p.retry_at)}</span>);
      break;
    case "STEP_DISPATCHED":
      if (p.until) block("Sleeping until", <span>{clock(p.until)}</span>);
      break;
    case "STEP_UNKNOWN": {
      const s = steps.find((x) => x.step_key === p.step_key);
      block("Why the outcome is unknown", <div className="prose">{p.reason}</div>);
      if (s) block("The call was", <Value value={toolArgs(s.input)} />);
      break;
    }
    case "APPROVAL_REQUESTED":
      block(`${p.tool} would be called with`, <Value value={toolArgs(p.input)} />);
      break;
    case "APPROVAL_DECIDED":
      block("Decision", <dl className="kv"><dt>Decision</dt><dd>{p.decision}</dd>{p.decided_by && <><dt>By</dt><dd>{p.decided_by}</dd></>}{p.comment && <><dt>Comment</dt><dd>{p.comment}</dd></>}</dl>);
      break;
  }
  return (
    <div className="payload-grid">
      {blocks}
      <div className="full">
        <div className="label">Raw event <span className="mono" style={{ textTransform: "none", letterSpacing: 0, fontWeight: 500 }}>{e.type}</span></div>
        <JsonView value={p} />
      </div>
    </div>
  );
}

/* ------------------------------------------------------------------ */
/* Input & output                                                       */
/* ------------------------------------------------------------------ */

function InputOutput({ run }: { run: Run }) {
  const input = run.input as any;
  const msg = input && typeof input === "object" && typeof input.message === "string" ? input.message : undefined;
  const rest = msg !== undefined ? Object.fromEntries(Object.entries(input).filter(([k]) => k !== "message")) : undefined;
  const out = run.output !== undefined ? outputText(run.output) ?? modelText(run.output) : undefined;
  return (
    <div className="grid-2 io-pane">
      <div>
        <div className="label">Input</div>
        {msg !== undefined ? (
          <>
            <div className="prose">{msg}</div>
            {rest && Object.keys(rest).length > 0 && <div style={{ marginTop: 8 }}><JsonView value={rest} /></div>}
          </>
        ) : (
          <Value value={run.input} />
        )}
      </div>
      <div>
        <div className="label">{run.error ? "Error" : "Output"}</div>
        {run.error ? (
          <div className="error-box"><strong>{run.error.code}</strong>: {run.error.message}</div>
        ) : run.output === undefined ? (
          <span className="dim">{ACTIVE.includes(run.status) ? "Not finished yet. The output appears here when the run completes." : "None."}</span>
        ) : out !== undefined ? (
          <>
            <div className="prose">{out}</div>
            {typeof run.output === "object" && <details style={{ marginTop: 8 }}><summary className="dim" style={{ cursor: "pointer", fontSize: 13 }}>Full output as JSON</summary><div style={{ marginTop: 6 }}><JsonView value={run.output} /></div></details>}
          </>
        ) : (
          <Value value={run.output} />
        )}
      </div>
    </div>
  );
}
