"""Sinuelo with default settings: `sinuelo server`, one `sinuelo worker`, and
the tools in a Python SDK worker ("sdk"), in a TypeScript one ("ts", which also
starts the runs) or behind HTTP ("http")."""
from __future__ import annotations

import asyncio
import json
import os
import re
import subprocess
import sys
import time
import urllib.request

from .base import Setup

AGENT = "bench"


def IDEMPOTENT() -> bool:
    return os.environ.get("BENCH_IDEMPOTENT", "1") == "1"


def agent(variant: str):
    from sinuelo import Agent, http_tool, tool

    from tools import FUNCTIONS, MAX_TOKENS, MODEL, SCHEMAS, SYSTEM, description

    if variant == "sdk":
        tools = [tool(f, idempotent=IDEMPOTENT()) for f in FUNCTIONS.values()]
    else:
        tools = [http_tool(n, url=os.environ["BENCH_TOOL_URL"], description=description(n),
                           input_schema=SCHEMAS[n], idempotent=IDEMPOTENT()) for n in FUNCTIONS]
    return Agent(name=AGENT, model="anthropic:" + MODEL, instructions=SYSTEM, tools=tools, max_tokens=MAX_TOKENS)


async def client(variant: str):
    from sinuelo import Sinuelo

    api, definition = Sinuelo(), agent(variant)

    async def run_one(job):
        # As the README does it: start a run, wait for its result.
        run = await api.run(definition, job["message"])
        result = await run.wait()
        if result.status != "COMPLETED":
            raise RuntimeError(f"run {result.id}: {result.status} {result.error}")

    return run_one


class Sinuelo(Setup):
    def __init__(self, ctx, variant: str, before: bool = False):
        super().__init__(ctx)
        self.variant, self.name = variant, "sinuelo-" + variant + ("-before" if before else "")
        self.bin = str(ctx.before_bin if before else ctx.sinuelo_bin)

    def data_tables(self):
        return ["runs", "run_events", "steps", "tasks", "approvals"]

    def start(self, env):
        port, tool_port = self.ctx.free_port(), self.ctx.free_port()
        url = f"http://127.0.0.1:{port}"
        env.update(SINUELO_DATABASE_URL=env["BENCH_DSN"], SINUELO_HTTP_ADDR=f"127.0.0.1:{port}", SINUELO_URL=url,
                   SINUELO_LOG_FORMAT="json", BENCH_TOOL_URL=f"http://127.0.0.1:{tool_port}/tool")
        sinuelo = self.bin
        subprocess.run([sinuelo, "migrate"], env=env, check=True, capture_output=True)
        out = subprocess.run([sinuelo, "tenant", "create", "--name", "bench"], env=env, check=True,
                             capture_output=True, text=True).stdout
        env["SINUELO_API_KEY"] = re.search(r"api_key:\s+(\S+)", out).group(1)
        self.url, self.key = url, env["SINUELO_API_KEY"]
        self.spawn("server", [sinuelo, "server"], env)
        self.spawn("worker", [sinuelo, "worker"], env)
        self._wait(lambda: urllib.request.urlopen(url + "/health", timeout=1).status == 200, "server")
        if self.variant == "ts":  # its worker and runner register the agent themselves
            self.spawn("toolworker", ["node", "setups/sinuelo_ts.mjs", "worker"], env)
            self.start_runner("", env, ["node", "setups/sinuelo_ts.mjs", "runner"])
            return
        self._register(agent_config(env, self.variant))
        if self.variant == "sdk":
            self.spawn("toolworker", [sys.executable, "-m", "setups.sinuelo"], env)
        else:
            self.spawn("toolserver", [sys.executable, "tool_server.py", str(tool_port)], env)
        self.start_runner("sinuelo:" + self.variant, env)

    def _register(self, cfg):
        req = urllib.request.Request(self.url + "/v1/agents", data=json.dumps(cfg).encode(),
                                     headers={"Authorization": "Bearer " + self.key})
        urllib.request.urlopen(req, timeout=10).read()

    def _wait(self, ok, what):
        for _ in range(200):
            try:
                if ok():
                    return
            except OSError:
                pass
            time.sleep(0.05)
        raise RuntimeError(f"{self.name}: {what} did not start; see {self.ctx.logs}")


def agent_config(env, variant):
    os.environ["BENCH_TOOL_URL"] = env["BENCH_TOOL_URL"]
    return {"name": AGENT, "configuration": agent(variant).configuration()}


if __name__ == "__main__":  # the Python tool worker, as sinuelo.serve() runs it
    from sinuelo import Sinuelo as Client

    Client().serve(agent("sdk"))
