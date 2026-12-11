import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import { ACTIVE, api, follow, type Approval, type Run, type RunEvent, type Step } from "../api";
import { clock, duration, inputText, money, nowSentence, outputText, runDuration, shortId, stepLabel, STEP_STATUS, tokens } from "../format";
import { Empty, Icon, Json, Pill, StepPill, toast, useTick } from "../ui";

export function RunPage({ id }: { id: string }) {
  const [run, setRun] = useState<Run>();
  const [steps, setSteps] = useState<Step[]>([]);
  const [events, setEvents] = useState<RunEvent[]>([]);
  const [approvals, setApprovals] = useState<Approval[]>([]);
  const [error, setError] = useState<string>();
  const [live, setLive] = useState(false);
  const [tab, setTab] = useState<"timeline" | "io" | "journal">("timeline");
  const now = useTick(1000);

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
      );
    })();
    return () => {
      stop();
      clearTimeout(pending.current);
    };
  }, [id, refresh]);

  if (error && !run) return <div className="page"><a className="crumb" href="#/runs">← Runs</a><div className="error-box">{error}</div></div>;
  if (!run) return <div className="page"><Empty title="Loading…" /></div>;

  const active = ACTIVE.includes(run.status);
  const usage = events.reduce(
    (u, e) => {
      const x = e.type === "STEP_COMPLETED" ? e.payload.usage : undefined;
      return x ? { in: u.in + (x.input_tokens ?? 0), out: u.out + (x.output_tokens ?? 0) } : u;
    },
    { in: 0, out: 0 },
  );

  return (
    <div className="page stack">
      <div>
        <a className="crumb" href="#/runs">← Runs</a>
        <div className="page-head" style={{ marginBottom: 6 }}>
          <div className="grow">
            <h1 className="row" style={{ gap: 12 }}>
              <span>{run.agent_name}</span>
              <span className="mono dim" style={{ fontSize: 15 }} title={run.id}>{shortId(run.id)}</span>
              <Pill status={run.status} />
              {live && active && <span className="row dim" style={{ fontSize: 12.5, fontWeight: 500 }}><span className="dot live" />live</span>}
            </h1>
          </div>
          <CopyId id={run.id} />
          {active && <CancelButton run={run} onDone={refresh} />}
        </div>
        <p className="now">{nowSentence(run, events, steps)}</p>
      </div>

      <Attention run={run} steps={steps} approvals={approvals} onDone={refresh} />

      <div className="summary">
        <div><div className="k">Agent</div><div className="v">{run.agent_name} <span className="dim">v{run.agent_version}</span></div></div>
        <div><div className="k">Duration</div><div className="v">{duration(runDuration(run, now))}</div></div>
        <div><div className="k">Steps</div><div className="v">{run.steps_completed}{run.limits.max_steps ? <span className="dim"> / {run.limits.max_steps}</span> : null}</div></div>
        <div><div className="k">Cost</div><div className="v">{money(run.cost_usd)}{run.limits.max_cost ? <span className="dim"> / {money(run.limits.max_cost)}</span> : null}</div></div>
        <div><div className="k">Tokens in → out</div><div className="v">{tokens(usage.in)} → {tokens(usage.out)}</div></div>
        <div><div className="k">Started</div><div className="v" style={{ fontSize: 14 }}>{clock(run.created_at)}</div></div>
      </div>

      {run.status === "FAILED" && run.error && (
        <div className="error-box">
          <strong>{run.error.code}</strong>: {run.error.message}
        </div>
      )}

      <div className="card">
        <div className="tabs" style={{ padding: "0 14px", marginBottom: 0 }}>
          <button className={tab === "timeline" ? "on" : ""} onClick={() => setTab("timeline")}>Steps</button>
          <button className={tab === "io" ? "on" : ""} onClick={() => setTab("io")}>Input & output</button>
          <button className={tab === "journal" ? "on" : ""} onClick={() => setTab("journal")}>Journal <span className="dim">{events.length}</span></button>
        </div>
        {tab === "timeline" && <Timeline run={run} steps={steps} events={events} now={now} />}
        {tab === "io" && <InputOutput run={run} />}
        {tab === "journal" && <Journal events={events} />}
      </div>
    </div>
  );
}

function CopyId({ id }: { id: string }) {
  return (
    <button className="btn small" onClick={() => navigator.clipboard.writeText(id).then(() => toast("Run id copied"))} title="Copy the full run id">
      Copy id
    </button>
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
      Cancel run
    </button>
  );
}

/** What a person must do for this run to continue, with the controls to do it. */
function Attention({ run, steps, approvals, onDone }: { run: Run; steps: Step[]; approvals: Approval[]; onDone: () => void }) {
  if (run.status !== "SUSPENDED") return null;
  const pending = approvals.filter((a) => a.status === "PENDING");
  const unknown = steps.filter((s) => s.status === "UNKNOWN");
  return (
    <>
      {pending.map((a) => <ApprovalCard key={a.id} approval={a} onDone={onDone} />)}
      {unknown.map((s) => <ReconcileCard key={s.step_key} run={run} step={s} onDone={onDone} />)}
      {run.suspend_reason?.startsWith("limit_exceeded") && <ResumeCard run={run} onDone={onDone} />}
    </>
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
    <section className="attention" aria-label="Approval needed">
      <h2>Approve {approval.tool}?</h2>
      <p>
        The agent wants to run <strong>{approval.tool}</strong>, which needs a person's OK. Nothing has run yet.
        {showRun && <> · <a href={`#/runs/${approval.run_id}`} className="mono">run {shortId(approval.run_id)}</a></>}
      </p>
      <div className="what"><div className="label" style={{ marginTop: 0 }}>With</div><Json value={approval.input} /></div>
      <div className="row" style={{ flexWrap: "wrap" }}>
        <input className="input grow" placeholder="Comment (optional; on reject, the model sees it)" value={comment} onChange={(e) => setComment(e.target.value)} />
        <button className="btn primary" disabled={busy} onClick={() => decide("approve")}>Approve</button>
        <button className="btn danger" disabled={busy} onClick={() => decide("reject")}>Reject</button>
      </div>
    </section>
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
  return (
    <section className="attention" aria-label="Reconciliation needed">
      <h2>Did {step.name} happen?</h2>
      <p>
        The call to <strong>{step.name}</strong> was interrupted (timeout or crash), so it may or may not have taken effect. It is not safe to repeat
        blindly, so Sinuelo stopped. Check the system it talks to, then say what happened.
      </p>
      <div className="what"><div className="label" style={{ marginTop: 0 }}>The call was</div><Json value={toolArgs(step.input)} /><div className="dim" style={{ fontSize: 12.5, marginTop: 6 }}>Idempotency key <span className="mono">{step.idempotency_key}</span></div></div>
      <div className="chips" style={{ marginBottom: 10 }}>
        <button className={`chip ${choice === "completed" ? "on" : ""}`} onClick={() => setChoice("completed")}>It happened</button>
        <button className={`chip ${choice === "failed" ? "on" : ""}`} onClick={() => setChoice("failed")}>It did not; don't retry</button>
        <button className={`chip ${choice === "retry" ? "on" : ""}`} onClick={() => setChoice("retry")}>It did not; run it again</button>
      </div>
      {(choice === "completed" || choice === "failed") && (
        <textarea
          className="input"
          rows={3}
          style={{ width: "100%", marginBottom: 10 }}
          placeholder={choice === "completed" ? 'The result the model should see, e.g. {"status": "closed"}' : "Why it failed (the model sees this)"}
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      )}
      <button className="btn primary" disabled={!choice || busy} onClick={submit}>Continue the run</button>
    </section>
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
    <section className="attention" aria-label="Limit reached">
      <h2>Stopped at its {label.split(" (")[0]}</h2>
      <p>The run reached its {label} of <strong>{which === "max_cost" ? money(current ?? 0) : current}</strong>. Raise it to let it continue where it stopped.</p>
      <div className="row">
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
          Resume
        </button>
      </div>
    </section>
  );
}

function Timeline({ run, steps, events, now }: { run: Run; steps: Step[]; events: RunEvent[]; now: number }) {
  const [open, setOpen] = useState<string>();
  const start = new Date(run.created_at).getTime();
  const end = run.completed_at ? new Date(run.completed_at).getTime() : now;
  const span = Math.max(end - start, 1);
  const usage = useMemo(() => {
    const m = new Map<string, any>();
    for (const e of events) if (e.type === "STEP_COMPLETED" && e.payload.usage) m.set(e.payload.step_key, e.payload.usage);
    return m;
  }, [events]);
  const retries = useMemo(() => {
    const m = new Map<string, RunEvent[]>();
    for (const e of events) if (e.type === "STEP_RETRY_SCHEDULED") m.set(e.payload.step_key, [...(m.get(e.payload.step_key) ?? []), e]);
    return m;
  }, [events]);

  if (!steps.length) return <Empty title="No steps yet">{run.status === "PENDING" ? "Waiting for a worker to pick this run up." : null}</Empty>;
  return (
    <div className="timeline">
      {steps.map((s) => {
        const from = new Date(s.started_at ?? s.created_at).getTime();
        const to = s.completed_at ? new Date(s.completed_at).getTime() : now;
        const tone = STEP_STATUS[s.status].tone;
        const u = usage.get(s.step_key);
        const isOpen = open === s.step_key;
        return (
          <div key={s.step_key}>
            <div className="tl-row" onClick={() => setOpen(isOpen ? undefined : s.step_key)} aria-expanded={isOpen} role="button" tabIndex={0} onKeyDown={(e) => e.key === "Enter" && setOpen(isOpen ? undefined : s.step_key)}>
              <span className="tl-icon"><Icon name={s.type === "LLM_CALL" ? "model" : "tool"} /></span>
              <div style={{ minWidth: 0 }}>
                <div className="tl-name">{stepLabel(s)} <span className="dim" style={{ fontWeight: 400 }}>#{s.sequence}</span></div>
                <div className="row" style={{ gap: 6 }}>
                  <StepPill status={s.status} />
                  {s.attempt > 1 && <span className="dim" style={{ fontSize: 12 }}>attempt {s.attempt}</span>}
                </div>
              </div>
              <div className="tl-track" title={`${clock(s.started_at ?? s.created_at)} → ${s.completed_at ? clock(s.completed_at) : "now"}`}>
                {s.started_at && <div className={`tl-bar ${tone}`} style={{ left: `${((from - start) / span) * 100}%`, width: `${Math.max(((to - from) / span) * 100, 0.4)}%` }} />}
              </div>
              <div className="tl-meta">
                {s.started_at ? duration(to - from) : "—"}
                {u && <div>{tokens(u.input_tokens ?? 0)}→{tokens(u.output_tokens ?? 0)} · {money(u.cost_usd ?? 0)}</div>}
              </div>
            </div>
            {isOpen && <StepDetail step={s} usage={u} retries={retries.get(s.step_key) ?? []} />}
          </div>
        );
      })}
    </div>
  );
}

function StepDetail({ step, usage, retries }: { step: Step; usage?: any; retries: RunEvent[] }) {
  const text = step.type === "LLM_CALL" ? modelText(step.output) : undefined;
  return (
    <div className="tl-detail">
      <div>
        <div className="label">{step.type === "LLM_CALL" ? "Request" : "Input"}</div>
        {step.type === "LLM_CALL" ? <span className="dim">The conversation so far (see the journal for every message).</span> : <Json value={toolArgs(step.input)} />}
      </div>
      <div>
        <div className="label">{step.error ? "Error" : step.type === "LLM_CALL" ? "Model said" : "Output"}</div>
        {step.error ? (
          <div className="error-box"><strong>{step.error.code}</strong>: {step.error.message}</div>
        ) : text !== undefined ? (
          <div className="prose">{text || <span className="dim">(only tool calls)</span>}</div>
        ) : (
          <Json value={step.output} />
        )}
      </div>
      {retries.length > 0 && (
        <div className="full">
          <div className="label">Earlier attempts</div>
          {retries.map((r) => (
            <div key={r.sequence} className="dim" style={{ fontSize: 13 }}>
              {clock(r.created_at)} · {r.payload.error?.code}: {r.payload.error?.message}
            </div>
          ))}
        </div>
      )}
      <dl className="kv full">
        <dt>Step key</dt><dd className="mono">{step.step_key}</dd>
        <dt>Idempotency key</dt><dd className="mono">{step.idempotency_key}</dd>
        {usage?.model && <><dt>Model</dt><dd>{usage.model} · {usage.input_tokens} in, {usage.output_tokens} out · {money(usage.cost_usd ?? 0)}</dd></>}
        {step.started_at && <><dt>Started</dt><dd>{clock(step.started_at)}</dd></>}
      </dl>
    </div>
  );
}

/** What the tool was called with, without the runtime's envelope. */
function toolArgs(input: unknown): unknown {
  const o = input as any;
  return o && typeof o === "object" && "tool" in o && "input" in o ? o.input : input;
}

/** Text blocks of a model reply, in either provider's native format. */
function modelText(output: unknown): string | undefined {
  const o = output as any;
  if (!o) return undefined;
  const content = o.content ?? o.message?.content ?? o.choices?.[0]?.message?.content;
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    return content.filter((b: any) => b.type === "text").map((b: any) => b.text).join("\n\n");
  }
  if (typeof o.echo === "string") return o.echo;
  return undefined;
}

function InputOutput({ run }: { run: Run }) {
  const out = outputText(run.output);
  return (
    <div className="grid-2" style={{ padding: 16 }}>
      <div>
        <div className="label" style={{ marginTop: 0 }}>Input</div>
        {typeof (run.input as any)?.message === "string" ? <div className="prose">{inputText(run.input)}</div> : <Json value={run.input} />}
      </div>
      <div>
        <div className="label" style={{ marginTop: 0 }}>Output</div>
        {run.output === undefined ? <span className="dim">{ACTIVE.includes(run.status) ? "Not finished yet." : "None."}</span> : out ? <div className="prose">{out}</div> : <Json value={run.output} />}
      </div>
    </div>
  );
}

function Journal({ events }: { events: RunEvent[] }) {
  const [open, setOpen] = useState<number>();
  return (
    <>
      <p className="dim" style={{ margin: "4px 16px 10px", fontSize: 13 }}>
        The journal is the source of truth: every change to this run, in order. Steps and status above are derived from it.
      </p>
      <ul className="events">
        {events.map((e) => (
          <li key={e.sequence} onClick={() => setOpen(open === e.sequence ? undefined : e.sequence)} style={{ cursor: "pointer", gridTemplateColumns: open === e.sequence ? "44px 210px 1fr 90px" : undefined }}>
            <span className="dim mono">{e.sequence}</span>
            <span className="mono">{e.type}</span>
            {open === e.sequence ? <Json value={e.payload} /> : <span className="p">{JSON.stringify(e.payload)}</span>}
            <span className="dim" style={{ textAlign: "right" }}>{new Date(e.created_at).toLocaleTimeString()}</span>
          </li>
        ))}
      </ul>
    </>
  );
}
