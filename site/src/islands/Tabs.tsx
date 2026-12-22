import { useId, useRef, useState, type KeyboardEvent } from "react";

/** Panels are HTML built from this repository's own files at build time. */
export default function Tabs({ label, tabs }: { label: string; tabs: { name: string; html: string }[] }) {
  const id = useId();
  const [on, setOn] = useState(0);
  const buttons = useRef<(HTMLButtonElement | null)[]>([]);
  const key = (e: KeyboardEvent) => {
    const step = { ArrowRight: 1, ArrowLeft: -1 }[e.key];
    if (!step) return;
    const next = (on + step + tabs.length) % tabs.length;
    setOn(next);
    buttons.current[next]?.focus();
  };
  return (
    <div className="tabs">
      <div role="tablist" aria-label={label} onKeyDown={key}>
        {tabs.map((t, i) => (
          <button key={t.name} ref={(el) => { buttons.current[i] = el; }} role="tab" type="button" id={`${id}t${i}`}
            aria-selected={i === on} aria-controls={`${id}p${i}`} tabIndex={i === on ? 0 : -1} onClick={() => setOn(i)}>
            {t.name}
          </button>
        ))}
      </div>
      {tabs.map((t, i) => (
        <div key={t.name} role="tabpanel" id={`${id}p${i}`} aria-labelledby={`${id}t${i}`} hidden={i !== on}
          dangerouslySetInnerHTML={{ __html: t.html }} />
      ))}
    </div>
  );
}
