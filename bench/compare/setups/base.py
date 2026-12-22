"""What a setup provides. To add one (DBOS, Temporal): write setups/<name>.py
with a `client(variant)` coroutine for runner.py and a Setup subclass, and list
it in SETUPS in compare.py. It gets the fake model's URL, a database of its own
and the tools in tools.py."""
from __future__ import annotations

import os
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
SDK = HERE.parents[1] / "sdk" / "python" / "src"
sys.path.insert(0, str(SDK))  # the orchestrator builds Sinuelo's agent definition


class Setup:
    name = ""  # as shown in results
    database = True

    def __init__(self, ctx):
        self.ctx = ctx  # compare.Context
        self.procs: list[subprocess.Popen] = []
        self.runner: subprocess.Popen | None = None

    # -- to override --
    def start(self, env: dict[str, str]) -> None:
        """Prepare the database and start every process, runner last."""
        raise NotImplementedError

    def data_tables(self) -> list[str]:
        """Tables holding per-run data: emptied after the warm-up, then measured."""
        return []

    # -- helpers --
    def env(self, dsn: str) -> dict[str, str]:
        env = dict(os.environ)
        env.update(BENCH_DSN=dsn, BENCH_MODEL_URL=self.ctx.model_url, ANTHROPIC_API_KEY="fake-key",
                   ANTHROPIC_BASE_URL=self.ctx.model_url, LANGSMITH_TRACING="false",
                   # The SDK of this checkout, not a copy installed in the virtualenv.
                   PYTHONPATH=os.pathsep.join([str(HERE), str(SDK)]))
        return env

    def spawn(self, name: str, argv: list[str], env: dict[str, str], **kw) -> subprocess.Popen:
        log = open(self.ctx.logs / f"{self.name}-{name}.log", "ab")
        kw.setdefault("stdout", log)
        p = subprocess.Popen(argv, env=env, cwd=HERE, stderr=log, **kw)
        p.respawn = lambda: self.spawn(name, argv, env, **{**kw, "stdout": kw["stdout"]})
        self.procs.append(p)
        return p

    def start_runner(self, spec: str, env: dict[str, str], argv: list[str] | None = None) -> None:
        self.runner = self.spawn("runner", argv or [sys.executable, "runner.py", spec], env,
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        if self.runner.stdout.readline().strip() != "ready":
            raise RuntimeError(f"{self.name}: runner did not start; see {self.ctx.logs}")

    def crash_and_restart(self, keep: str = "toolserver") -> None:
        """kill -9 every process but the outside world's, then start them again (crash.py)."""
        old, self.procs = self.procs, []
        for p in old:
            if p.args[-2:-1] == ["tool_server.py"] and keep == "toolserver":
                self.procs.append(p)
                continue
            p.kill()
            p.wait()
        for p in old:
            if p in self.procs:
                continue
            new = p.respawn()
            if p is self.runner:
                self.runner = new
                if new.stdout.readline().strip() != "ready":
                    raise RuntimeError(f"{self.name}: runner did not restart")

    def stop(self) -> None:
        for p in reversed(self.procs):
            p.kill()
            p.wait()
        self.procs = []
