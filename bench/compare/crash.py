"""What each setup does after a crash, observed rather than assumed.

A run of 4 tool calls (5 model calls). Each tool call leaves a line in a ledger
(its effect on the outside world). The application's processes are killed with
SIGKILL at a chosen moment and started again, against the same database.

    kill-in-tool    killed while the second tool call runs, after its effect
    kill-in-model   killed while the third model call is in flight
    store-stalled   the state tables stop accepting writes just before the first
                    reply arrives; 5 s later, killed. Shows whether execution
                    goes on ahead of what is persisted.
"""
from __future__ import annotations

import argparse
import json
import os
import select
import subprocess
import sys
import time
from pathlib import Path

import psycopg

from compare import BEFORE, HERE, ROOT, SETUPS, Context, environment, http, jobs

TOOL_CALLS = 4


def wait_for(cond, seconds: float) -> bool:
    end = time.time() + seconds
    while time.time() < end:
        if cond():
            return True
        time.sleep(0.02)
    return False


def case(ctx: Context, name: str, fault: str, idempotent: bool) -> dict:
    ledger = ctx.logs / f"ledger-{name}-{fault}.txt"
    ledger.write_text("")
    setup = SETUPS[name](ctx)
    dsn = ctx.fresh_database(name) if setup.database else ""
    env = setup.env(dsn)
    env.update(BENCH_LEDGER=str(ledger), BENCH_STALL_N="1" if fault == "kill-in-tool" else "",
               BENCH_IDEMPOTENT="1" if idempotent else "0")
    locker = None
    try:
        setup.start(env)
        http(ctx.model_url + "/_reset", "POST")
        delay = {"kill-in-tool": 0, "kill-in-model": 2000, "store-stalled": 1500}[fault]
        job = jobs(dict(name="crash", kind="steps", delay_ms=delay, script={"steps": TOOL_CALLS}), 1, fault)[0]

        def model_calls():
            return http(ctx.model_url + "/_stats").get(job["id"], [])

        def effects():
            return ledger.read_text().split()

        def send(j):
            setup.runner.stdin.write(json.dumps({"jobs": [j], "concurrency": 1}) + "\n")
            setup.runner.stdin.flush()

        def status():
            if not name.startswith("sinuelo"):
                return ""
            with psycopg.connect(dsn) as c:
                run = c.execute("SELECT status FROM runs").fetchone()
                unknown = c.execute("SELECT count(*) FROM steps WHERE status = 'UNKNOWN'").fetchone()[0]
            return (run[0] if run else "") + (" (step UNKNOWN)" if unknown else "")

        send(job)
        observed = {}
        if fault == "kill-in-tool":
            assert wait_for(lambda: "1" in effects(), 30), "second tool call never ran"
        elif fault == "kill-in-model":
            assert wait_for(lambda: len(model_calls()) >= 3, 60), "third model call never arrived"
        else:
            assert wait_for(lambda: len(model_calls()) >= 1, 30), "first model call never arrived"
            if setup.database:
                locker = psycopg.connect(dsn)
                tables = ["run_events"] if name.startswith("sinuelo") else setup.data_tables()
                locker.execute("LOCK TABLE " + ", ".join(tables) + " IN EXCLUSIVE MODE")
            time.sleep(5)
            observed = {"tool_effects_while_store_stalled": len(effects()),
                        "model_calls_while_store_stalled": len(model_calls())}
        if locker:
            # Drop the writes still waiting, as they would be lost with the machine.
            locker.execute("SELECT pg_terminate_backend(pid) FROM pg_stat_activity "
                           "WHERE datname = current_database() AND pid <> pg_backend_pid()")
        setup.crash_and_restart()
        if locker:
            locker.close()
            locker = None

        def finished():
            if name.startswith("sinuelo"):
                return status().startswith(("COMPLETED", "FAILED", "SUSPENDED"))
            return any(len(c) and c["sent_ns"] for c in model_calls()[TOOL_CALLS:])

        # Does anything happen with no one asking? Sinuelo's leases last 30 s.
        started = time.time()
        own = wait_for(finished, 75 if name.startswith("sinuelo") else 10)
        took = time.time() - started
        resumed = False
        if not own and not name.startswith("sinuelo"):
            send(dict(job, resume=True))
            resumed = bool(select.select([setup.runner.stdout], [], [], 60)[0] and setup.runner.stdout.readline())
        state = status()
        e = effects()
        return {"setup": name, "fault": fault, "tools_declared_idempotent": idempotent,
                "finished_without_action": own and not state.startswith("SUSPENDED"),
                "recovery_s": round(took, 1) if own else None,
                "needed": ("nothing" if own and not state.startswith("SUSPENDED") else
                           "a person reconciles the step" if state.startswith("SUSPENDED") else
                           "the application calls invoke(None) again" if name.startswith("langgraph") else
                           "the application starts over" if resumed else "not recovered"),
                "state": state, "model_calls": len(model_calls()), "model_calls_needed": TOOL_CALLS + 1,
                "tool_effects": len(e), "repeated_tool_effects": len(e) - len(set(e)), **observed}
    finally:
        if locker:
            locker.close()
        setup.stop()


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--db", default=os.environ.get("BENCH_DATABASE_URL",
                   "postgres://sinuelo:sinuelo@localhost:5432/postgres?sslmode=disable"))
    p.add_argument("--bin", type=Path, default=ROOT / "bin" / "sinuelo")
    # The TypeScript tools do not write the ledger of effects this check reads.
    p.add_argument("--setups", default=",".join(n for n in SETUPS if n != "sinuelo-ts" and n not in BEFORE))
    p.add_argument("--out", type=Path, default=HERE / "results" / "crash.json")
    a = p.parse_args()
    a.logs = HERE / "results" / "logs"
    a.logs.mkdir(parents=True, exist_ok=True)
    ctx = Context(a)
    ctx.model_url = f"http://127.0.0.1:{ctx.free_port()}"
    model = subprocess.Popen([sys.executable, "fake_model.py", ctx.model_url.rsplit(":", 1)[1]], cwd=HERE)
    results = []
    try:
        time.sleep(0.5)
        for name in a.setups.split(","):
            variants = [True, False] if name.startswith("sinuelo") else [True]
            for idempotent in variants:
                for fault in ("kill-in-tool", "kill-in-model", "store-stalled"):
                    if fault != "kill-in-tool" and not idempotent:
                        continue
                    if fault == "store-stalled" and name == "plain":
                        continue
                    r = case(ctx, name, fault, idempotent)
                    results.append(r)
                    print(json.dumps(r), flush=True)
                    a.out.write_text(json.dumps({"environment": environment(ctx), "cases": results}, indent=1) + "\n")
    finally:
        model.kill()
        model.wait()


if __name__ == "__main__":
    main()
