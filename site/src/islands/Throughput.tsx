import { useState } from "react";

type Scenario = { id: string; name: string; about: string; bars: { workers: number; small: number; large: number }[] };

/** Small multiples on one scale: steps per second by number of workers. */
export default function Throughput({ scenarios }: { scenarios: Scenario[] }) {
  const [size, setSize] = useState<"large" | "small">("large");
  const max = 300;
  return (
    <div className="chart">
      <div className="chart-head">
        <h3>Steps per second, by number of worker processes</h3>
        <div className="switch" role="group" aria-label="Runs in the burst">
          <button type="button" aria-pressed={size === "large"} onClick={() => setSize("large")}>1000 runs</button>
          <button type="button" aria-pressed={size === "small"} onClick={() => setSize("small")}>200 runs</button>
        </div>
      </div>
      <div className="multiples">
        {scenarios.map((s) => (
          <figure key={s.id}>
            <figcaption><b>{s.name}</b> {s.about}</figcaption>
            {s.bars.map((b) => (
              <div className="bar" key={b.workers} title={`${s.name}, ${b.workers} workers, ${size === "large" ? 1000 : 200} runs: ${b[size]} steps/s`}>
                <span>{b.workers} {b.workers === 1 ? "worker" : "workers"}</span>
                <span className="track"><i style={{ width: `${(b[size] / max) * 100}%` }} /><b>{b[size]}</b></span>
              </div>
            ))}
          </figure>
        ))}
      </div>
    </div>
  );
}
