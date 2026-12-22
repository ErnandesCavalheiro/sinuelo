"""Compare the same agent on a plain loop, LangGraph and Sinuelo. See README.md."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import socket
import statistics
import subprocess
import sys
import time
import urllib.request
from importlib.metadata import version
from pathlib import Path
from urllib.parse import urlsplit, urlunsplit

import psycopg

from setups.base import HERE
from setups.langgraph_pg import LangGraph
from setups.plain import Plain
from setups.sinuelo import Sinuelo

ROOT = HERE.parent.parent

SETUPS = {
    "plain": Plain,
    "langgraph-async": lambda ctx: LangGraph(ctx, "async"),
    "langgraph-sync": lambda ctx: LangGraph(ctx, "sync"),
    "sinuelo-sdk": lambda ctx: Sinuelo(ctx, "sdk"),
    "sinuelo-http": lambda ctx: Sinuelo(ctx, "http"),
    "sinuelo-ts": lambda ctx: Sinuelo(ctx, "ts"),
    # Another build of the runtime, in the same session and rotation (--before-bin).
    "sinuelo-sdk-before": lambda ctx: Sinuelo(ctx, "sdk", before=True),
    "sinuelo-http-before": lambda ctx: Sinuelo(ctx, "http", before=True),
}
BEFORE = [n for n in SETUPS if n.endswith("-before")]


def scenarios(a) -> list[dict]:
    """name, the fake model's script, how many runs and how many at once."""
    def sc(name, kind, runs, conc, delay, **script):
        return dict(name=name, kind=kind, runs=runs, concurrency=conc, delay_ms=delay, script=script)

    out = [sc("steps", "steps", a.runs, 1, 0, steps=a.steps),
           sc("long", "steps", a.long_runs, 1, 0, steps=a.long_steps),
           sc("fanout", "fanout", a.fanout_runs, 1, 0, calls=5, tool_ms=a.tool_ms),
           sc("concurrency", "steps", a.agents, a.agents, 0, steps=a.steps)]
    if a.delay_ms:
        out += [sc("steps-delay", "steps", a.delay_runs, 1, a.delay_ms, steps=a.steps),
                sc("concurrency-delay", "steps", a.agents, a.agents, a.delay_ms, steps=a.steps)]
    return out


def jobs(sc: dict, n: int, tag: str = "") -> list[dict]:
    """The same ids, so the same conversations and model delays, for every setup."""
    out = []
    for k in range(n):
        i = hashlib.sha256(f"{sc['name']}/{tag}/{k}".encode()).hexdigest()[:12]
        script = " ".join(f"{k}={v}" for k, v in sc["script"].items())
        out.append({"id": i, "message": f"bench scenario={sc['kind']} {script} delay_ms={sc['delay_ms']} id={i}"})
    return out


class Context:
    def __init__(self, a):
        self.sinuelo_bin, self.logs, self.db = a.bin, a.logs, a.db
        self.before_bin = getattr(a, "before_bin", None)
        self.model_url = ""

    def free_port(self) -> int:
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            return s.getsockname()[1]

    def dsn(self, name: str) -> str:
        p = urlsplit(self.db)
        return urlunsplit((p.scheme, p.netloc, "/" + name, p.query, ""))

    def fresh_database(self, setup: str) -> str:
        name = "sinuelo_cmp_" + setup.replace("-", "_")
        with psycopg.connect(self.db, autocommit=True) as c:
            c.execute(f'DROP DATABASE IF EXISTS "{name}" WITH (FORCE)')
            c.execute(f'CREATE DATABASE "{name}"')
        return self.dsn(name)


def http(url: str, method: str = "GET"):
    with urllib.request.urlopen(urllib.request.Request(url, method=method), timeout=600) as r:
        return json.load(r)


def ask(setup, batch, concurrency, timeout):
    import select

    setup.runner.stdin.write(json.dumps({"jobs": batch, "concurrency": concurrency}) + "\n")
    setup.runner.stdin.flush()
    if not select.select([setup.runner.stdout], [], [], timeout)[0]:
        raise RuntimeError(f"{setup.name}: no answer after {timeout}s; see {setup.ctx.logs}")
    line = setup.runner.stdout.readline()
    if not line:
        raise RuntimeError(f"{setup.name}: runner exited; see {setup.ctx.logs}")
    return json.loads(line)


def db_usage(dsn: str, tables: list[str]) -> dict:
    """Live rows, the bytes of their column values, and the tables' size on disk (indexes and TOAST included)."""
    out = {"rows": 0, "data_bytes": 0, "disk_bytes": 0, "tables": {}}
    with psycopg.connect(dsn, autocommit=True) as c:
        for t in tables:
            cols = [r[0] for r in c.execute(
                "SELECT column_name FROM information_schema.columns WHERE table_name = %s AND table_schema = 'public'", (t,))]
            size = " + ".join(f'COALESCE(pg_column_size("{x}"), 0)' for x in cols)
            rows, data = c.execute(f'SELECT count(*), COALESCE(sum({size}), 0) FROM "{t}"').fetchone()
            disk = c.execute("SELECT pg_total_relation_size(%s::regclass)", (t,)).fetchone()[0]
            out["rows"] += rows
            out["data_bytes"] += int(data)
            out["disk_bytes"] += disk
            out["tables"][t] = {"rows": rows, "data_bytes": int(data), "disk_bytes": disk}
    return out


def truncate(dsn: str, tables: list[str]) -> None:
    with psycopg.connect(dsn, autocommit=True) as c:
        c.execute("TRUNCATE " + ", ".join(tables) + " CASCADE")


def pct(values: list[float], p: float) -> float:
    v = sorted(values)
    if not v:
        return float("nan")
    k = (len(v) - 1) * p / 100
    lo = int(k)
    hi = min(lo + 1, len(v) - 1)
    return v[lo] + (v[hi] - v[lo]) * (k - lo)


def run_cell(ctx: Context, sc: dict, name: str, round_: int, timeout: float) -> dict:
    """One setup on one scenario: fresh database and processes, warm up, measure, stop."""
    setup = SETUPS[name](ctx)
    try:
        dsn = ctx.fresh_database(name) if setup.database else ""
        setup.start(setup.env(dsn))
        warm = dict(sc, delay_ms=0)
        if sc["kind"] == "steps":
            warm["script"] = dict(sc["script"], steps=3)
        ask(setup, jobs(warm, min(sc["concurrency"], 10) * 2 if sc["concurrency"] > 1 else 2, "warm"), sc["concurrency"], timeout)
        if setup.database:
            truncate(dsn, setup.data_tables())
        http(ctx.model_url + "/_reset", "POST")

        load = os.getloadavg()[0]
        batch = jobs(sc, sc["runs"], str(round_))
        done = ask(setup, batch, sc["concurrency"], timeout)
        calls = http(ctx.model_url + "/_stats")
        usage = db_usage(dsn, setup.data_tables()) if setup.database else {"rows": 0, "data_bytes": 0, "disk_bytes": 0}
    finally:
        setup.stop()

    n = len(batch)
    expected = 2 if sc["kind"] == "fanout" else sc["script"]["steps"] + 1
    gaps, first, total, tail = [], [], [], []
    for d in done:
        cs = calls[d["id"]]
        if len(cs) != expected:
            raise RuntimeError(f"{name}/{sc['name']}: {len(cs)} model calls for a run, expected {expected}")
        gaps += [(b["arrived_ns"] - a["sent_ns"]) / 1e6 for a, b in zip(cs, cs[1:])]
        first.append((cs[0]["arrived_ns"] - d["start_ns"]) / 1e6)
        total.append((d["done_ns"] - d["start_ns"]) / 1e6)
        tail.append((d["done_ns"] - cs[-1]["sent_ns"]) / 1e6)
    flat = [c for cs in calls.values() for c in cs]
    wall = (max(d["done_ns"] for d in done) - min(d["start_ns"] for d in done)) / 1e9
    result = {
        "scenario": sc["name"], "setup": name, "runs": n, "load1": load,
        "gap_p50_ms": pct(gaps, 50), "gap_p95_ms": pct(gaps, 95),
        "first_call_p50_ms": pct(first, 50), "first_call_p95_ms": pct(first, 95),
        "total_p50_ms": pct(total, 50), "total_p95_ms": pct(total, 95),
        "tail_p50_ms": pct(tail, 50),
        "runs_per_s": n / wall, "model_calls": len(flat) / n,
        "db_rows": usage["rows"] / n, "db_data_bytes": usage["data_bytes"] / n, "db_disk_bytes": usage["disk_bytes"] / n,
        "request_bytes": sum(c["bytes"] for c in flat) / n,
        "cache_read_bytes": sum(c["cache_read"] for c in flat) / n,
        "cache_write_bytes": sum(c["cache_write"] for c in flat) / n,
        "uncached_bytes": sum(c["uncached"] for c in flat) / n,
    }
    if sc["name"] == "long":  # does a step get slower as the run grows?
        per = [calls[d["id"]] for d in done]
        step = lambda i, j: [(cs[k + 1]["arrived_ns"] - cs[k]["sent_ns"]) / 1e6 for cs in per for k in range(i, min(j, len(cs) - 1))]
        last = len(per[0]) - 1
        result["early_gap_p50_ms"] = pct(step(5, 25), 50)
        result["late_gap_p50_ms"] = pct(step(last - 20, last), 50)
    if "tables" in usage:
        result["db_tables"] = usage["tables"]
    return result


def environment(ctx: Context) -> dict:
    cpu = next((l.split(":", 1)[1].strip() for l in open("/proc/cpuinfo") if l.startswith("model name")), "?") \
        if os.path.exists("/proc/cpuinfo") else platform.processor()
    with psycopg.connect(ctx.db) as c:
        pg = {k: c.execute("SELECT current_setting(%s)", (k,)).fetchone()[0]
              for k in ("server_version", "shared_buffers", "fsync", "synchronous_commit", "max_connections")}
    cmd = lambda *a: subprocess.run(a, capture_output=True, text=True, cwd=ROOT).stdout.strip()
    packages = ("anthropic", "langgraph", "langgraph-checkpoint-postgres", "langchain-anthropic",
                "langchain-core", "psycopg", "psycopg-pool", "httpx", "pydantic")
    return {
        "date": time.strftime("%Y-%m-%d %H:%M UTC", time.gmtime()),
        "os": platform.platform(), "cpus": os.cpu_count(), "cpu": cpu, "python": platform.python_version(),
        "go": cmd("go", "env", "GOVERSION"), "node": cmd("node", "--version"), "commit": cmd("git", "rev-parse", "--short", "HEAD"),
        "runtime_changed": bool(cmd("git", "status", "--porcelain", "--", "cmd", "internal", "sdk", "migrations")),
        "postgres": pg, "packages": {p: version(p) for p in packages},
    }


# column, header, decimals
COLUMNS = [
    ("gap_p50_ms", "step p50 ms", 1), ("gap_p95_ms", "step p95 ms", 1),
    ("over_p50_ms", "over plain p50", 1), ("over_p95_ms", "over plain p95", 1),
    ("first_call_p50_ms", "start→model p50", 1), ("first_call_p95_ms", "start→model p95", 1),
    ("total_p50_ms", "run total p50 ms", 0), ("tail_p50_ms", "last reply→result p50", 1),
    ("runs_per_s", "runs/s", 2), ("db_rows", "DB rows/run", 0), ("db_data_bytes", "DB data B/run", 0),
    ("db_disk_bytes", "DB disk B/run", 0), ("request_bytes", "sent to model B/run", 0),
    ("cache_read_bytes", "cache read B/run", 0), ("cache_write_bytes", "cache write B/run", 0),
    ("uncached_bytes", "uncached B/run", 0),
]


def summarize(cells: list[dict]) -> list[dict]:
    """Median, min and max over rounds. Overhead is paired with the plain loop of the same round."""
    plain = {(c["round"], c["scenario"]): c for c in cells if c["setup"] == "plain"}
    for c in cells:
        base = plain.get((c["round"], c["scenario"]))
        if base:
            c["over_p50_ms"] = c["gap_p50_ms"] - base["gap_p50_ms"]
            c["over_p95_ms"] = c["gap_p95_ms"] - base["gap_p95_ms"]
    out = []
    for key in dict.fromkeys((c["scenario"], c["setup"]) for c in cells):
        group = [c for c in cells if (c["scenario"], c["setup"]) == key]
        row = {"scenario": key[0], "setup": key[1], "rounds": len(group)}
        for col in [c[0] for c in COLUMNS] + ["early_gap_p50_ms", "late_gap_p50_ms"]:
            v = [c[col] for c in group if col in c]
            if v:
                row[col] = {"median": statistics.median(v), "min": min(v), "max": max(v)}
        out.append(row)
    return out


def markdown(summary: list[dict]) -> str:
    lines = []
    for scenario in dict.fromkeys(r["scenario"] for r in summary):
        rows = [r for r in summary if r["scenario"] == scenario]
        rows.sort(key=lambda r: list(SETUPS).index(r["setup"]))
        lines += [f"\n### {scenario}\n", "| | " + " | ".join(r["setup"] for r in rows) + " |",
                  "|---|" + "---:|" * len(rows)]
        cols = COLUMNS + ([("early_gap_p50_ms", "steps 6–25 p50 ms", 1), ("late_gap_p50_ms", "last 20 steps p50 ms", 1)]
                          if scenario == "long" else [])
        for col, head, d in cols:
            cells = []
            for r in rows:
                s = r.get(col)
                if not s:
                    cells.append("–")
                    continue
                f = lambda x: f"{x:,.{d}f}"
                spread = f" ({f(s['min'])}–{f(s['max'])})" if r["rounds"] > 1 and f(s["min"]) != f(s["max"]) else ""
                cells.append(f(s["median"]) + spread)
            lines.append(f"| {head} | " + " | ".join(cells) + " |")
    return "\n".join(lines) + "\n"


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--quick", action="store_true", help="small sizes, one round, about a minute")
    p.add_argument("--db", default=os.environ.get("BENCH_DATABASE_URL",
                   "postgres://sinuelo:sinuelo@localhost:5432/postgres?sslmode=disable"),
                   help="a Postgres URL whose user may create databases (sinuelo_cmp_*)")
    p.add_argument("--bin", type=Path, default=ROOT / "bin" / "sinuelo")
    p.add_argument("--before-bin", type=Path, help="an older sinuelo binary, measured next to --bin in steps and long")
    p.add_argument("--setups", default=",".join(n for n in SETUPS if n not in BEFORE))
    p.add_argument("--scenarios", default="", help="comma-separated; default all")
    p.add_argument("--rounds", type=int, default=3)
    p.add_argument("--steps", type=int, default=10, help="tool calls per run, one per model reply")
    p.add_argument("--runs", type=int, default=10)
    p.add_argument("--long-steps", type=int, default=200)
    p.add_argument("--long-runs", type=int, default=1)
    p.add_argument("--fanout-runs", type=int, default=5)
    p.add_argument("--tool-ms", type=int, default=500)
    p.add_argument("--agents", type=int, default=50)
    p.add_argument("--delay-ms", type=int, default=1000, help="model delay of the *-delay scenarios; 0 skips them")
    p.add_argument("--delay-runs", type=int, default=2)
    p.add_argument("--timeout", type=float, default=600)
    p.add_argument("--out", type=Path, help="raw results (default results/<quick|full>-<time>.json)")
    p.add_argument("--report", type=Path, help="only print the tables of a raw results file")
    a = p.parse_args()
    if a.report:
        print(markdown(json.loads(a.report.read_text())["summary"]))
        return
    if a.quick:
        a.rounds, a.runs, a.long_steps, a.long_runs, a.fanout_runs, a.agents, a.delay_ms = 1, 2, 30, 1, 1, 10, 0
    a.logs = HERE / "results" / "logs"
    a.logs.mkdir(parents=True, exist_ok=True)
    out = a.out or HERE / "results" / f"{'quick' if a.quick else 'full'}-{time.strftime('%Y%m%d-%H%M%S')}.json"

    ctx = Context(a)
    ctx.model_url = f"http://127.0.0.1:{ctx.free_port()}"
    model = subprocess.Popen([sys.executable, "fake_model.py", ctx.model_url.rsplit(":", 1)[1]], cwd=HERE)
    all_names = a.setups.split(",")
    if a.before_bin:
        all_names += [n for n in BEFORE if n.removesuffix("-before") in all_names]
    todo = [s for s in scenarios(a) if not a.scenarios or s["name"] in a.scenarios.split(",")]
    cells: list[dict] = []
    env = environment(ctx)
    try:
        time.sleep(0.5)
        for r in range(a.rounds):
            for i, sc in enumerate(todo):
                names = [n for n in all_names if n not in BEFORE or sc["name"] in ("steps", "long")]
                # Rotate who goes first, so drift in the machine's load is shared.
                k = (r + i) % len(names)
                order = names[k:] + names[:k]
                if r % 2:
                    order.reverse()
                for name in order:
                    c = run_cell(ctx, sc, name, r, a.timeout)
                    c["round"] = r
                    cells.append(c)
                    print(f"round {r + 1}/{a.rounds} {sc['name']:<18} {name:<16} step p50 {c['gap_p50_ms']:8.1f} ms  "
                          f"total p50 {c['total_p50_ms']:8.0f} ms  {c['runs_per_s']:6.2f} runs/s  load {c['load1']:.1f}", flush=True)
                    out.write_text(json.dumps({"environment": env, "arguments": {k: str(v) for k, v in vars(a).items() if k != "db"},
                                               "summary": summarize(cells), "rounds": cells}, indent=1) + "\n")
    finally:
        model.kill()
        model.wait()
    print(markdown(summarize(cells)))
    print(f"raw results: {out}")


if __name__ == "__main__":
    main()
