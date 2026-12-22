import { useEffect, useRef, useState } from "react";

type Kind = "ok" | "crash" | "unknown" | "person";
type Frame = {
  t: string;
  what: string;
  detail: string;
  kind?: Kind;
  tools?: "up" | "down";
  charges?: string[];
  wires?: string[];
};

// examples/payments, run with --crash twice against a real server. Events and
// times come from the run's journal (28 events; the ones that only move the run
// between states are left out). The two crashes are not journal events: the
// process was gone.
const recorded: Frame[] = [
  { t: "0.0 s", what: "RUN_CREATED", detail: "“Settle order 7781.”", tools: "up", charges: [], wires: [] },
  { t: "0.0 s", what: "STEP_COMPLETED", detail: "model: charge the customer first" },
  { t: "0.0 s", what: "STEP_STARTED", detail: "charge_card, 49.90", charges: ["ch_1"] },
  { t: "", what: "Tool worker killed", detail: "after the charge, before it could answer", kind: "crash", tools: "down" },
  { t: "34.4 s", what: "STEP_RETRY_SCHEDULED", detail: "charge_card is idempotent, so it is safe to repeat", tools: "up" },
  { t: "35.6 s", what: "STEP_STARTED", detail: "charge_card again, with the same idempotency key" },
  { t: "35.7 s", what: "STEP_COMPLETED", detail: "the provider knew the key and returned ch_1", kind: "ok" },
  { t: "35.7 s", what: "STEP_STARTED", detail: "send_wire, 30.00 to ACME", wires: ["wt_1"] },
  { t: "", what: "Tool worker killed", detail: "after the wire left, before it could answer", kind: "crash", tools: "down" },
  { t: "69.4 s", what: "STEP_UNKNOWN", detail: "send_wire has no idempotency key: do not guess", kind: "unknown", tools: "up" },
  { t: "129.9 s", what: "STEP_COMPLETED", detail: "a person checked the bank: it happened", kind: "person" },
  { t: "129.9 s", what: "RUN_COMPLETED", detail: "one charge, one wire", kind: "ok" },
];

const plain: Frame[] = [
  { t: "", what: "Loop starts", detail: "“Settle order 7781.”", tools: "up", charges: [], wires: [] },
  { t: "", what: "charge_card", detail: "49.90", charges: ["ch_1"] },
  { t: "", what: "Process killed", detail: "after the charge, before saving anything", kind: "crash", tools: "down" },
  { t: "", what: "Loop restarts", detail: "from the first step: nothing says the charge happened", tools: "up" },
  { t: "", what: "charge_card", detail: "49.90, a second time", kind: "unknown", charges: ["ch_1", "ch_2"] },
  { t: "", what: "send_wire", detail: "30.00 to ACME", wires: ["wt_1"] },
  { t: "", what: "Process killed", detail: "after the wire left", kind: "crash", tools: "down" },
  { t: "", what: "Loop restarts", detail: "from the first step, again", tools: "up" },
  { t: "", what: "charge_card", detail: "49.90, a third time", kind: "unknown", charges: ["ch_1", "ch_2", "ch_3"] },
  { t: "", what: "send_wire", detail: "30.00 to ACME, a second time", kind: "unknown", wires: ["wt_1", "wt_2"] },
  { t: "", what: "Loop ends", detail: "three charges, two wires, and it reports success" },
];

const modes = { sinuelo: recorded, plain };
type Mode = keyof typeof modes;

export default function CrashDemo() {
  const [mode, setMode] = useState<Mode>("sinuelo");
  const frames = modes[mode];
  // Without JavaScript, or with reduced motion, the whole run is shown.
  const [at, setAt] = useState(recorded.length - 1);
  const [playing, setPlaying] = useState(false);
  const list = useRef<HTMLOListElement>(null);

  const start = (m: Mode) => {
    setMode(m);
    setAt(0);
    setPlaying(true);
  };

  useEffect(() => {
    if (!matchMedia("(prefers-reduced-motion: reduce)").matches) start("sinuelo");
  }, []);

  useEffect(() => {
    if (!playing) return;
    if (at >= frames.length - 1) return setPlaying(false);
    const slow = frames[at]!.kind === "crash" || frames[at]!.kind === "unknown";
    const id = setTimeout(() => setAt(at + 1), slow ? 2200 : 1100);
    return () => clearTimeout(id);
  }, [playing, at, frames]);

  // Scrolls the list only, never the page.
  useEffect(() => {
    const el = list.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [at, mode]);

  const state = { tools: "up", charges: [] as string[], wires: [] as string[] };
  for (const f of frames.slice(0, at + 1)) {
    if (f.tools) state.tools = f.tools;
    if (f.charges) state.charges = f.charges;
    if (f.wires) state.wires = f.wires;
  }
  const done = at >= frames.length - 1;

  return (
    <div className="demo">
      <div className="demo-tabs" role="group" aria-label="What runs the agent">
        <button type="button" aria-pressed={mode === "sinuelo"} onClick={() => start("sinuelo")}>With Sinuelo</button>
        <button type="button" aria-pressed={mode === "plain"} onClick={() => start("plain")}>With a plain loop</button>
      </div>
      <div className="demo-world">
        <World name="Tool worker" value={state.tools === "up" ? "running" : "killed"} bad={state.tools === "down"} />
        <World name="Card charged" value={times(state.charges.length)} bad={state.charges.length > 1} />
        <World name="Wire sent" value={times(state.wires.length)} bad={state.wires.length > 1} />
      </div>
      <ol className="demo-log" ref={list} tabIndex={0} aria-label="Events, in order">
        {frames.slice(0, at + 1).map((f, i) => (
          <li key={`${mode}${i}`} className={f.kind}>
            <span className="t">{f.t}</span>
            <span><b>{f.what}</b> {f.detail}</span>
          </li>
        ))}
      </ol>
      <div className="demo-foot">
        <p>{mode === "sinuelo" ? "A recorded run of examples/payments. Waits are shortened." : "An illustration: no saved state, no idempotency key, the same two crashes."}</p>
        <button type="button" onClick={() => (playing ? setPlaying(false) : done ? start(mode) : setPlaying(true))}>
          {playing ? "Pause" : done ? "Replay" : "Play"}
        </button>
      </div>
    </div>
  );
}

const times = (n: number) => (n === 0 ? "not yet" : n === 1 ? "once" : `${n} times`);

function World({ name, value, bad }: { name: string; value: string; bad: boolean }) {
  return <div className={bad ? "bad" : undefined}><span>{name}</span><b>{value}</b></div>;
}
