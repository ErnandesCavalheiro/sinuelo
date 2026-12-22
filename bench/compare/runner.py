"""The client process of a setup: what an adopter's application would run.

It reads one JSON command per line on stdin, {"jobs": [...], "concurrency": n},
runs the jobs on the setup and answers with one line of timings. Timestamps are
CLOCK_MONOTONIC, comparable with the fake model's on the same machine.
"""
from __future__ import annotations

import asyncio
import importlib
import json
import sys
import time


async def main(setup: str) -> None:
    module = importlib.import_module("setups." + setup.split(":")[0])
    run_one = await module.client(setup.partition(":")[2])
    print("ready", flush=True)
    loop = asyncio.get_running_loop()
    while line := await loop.run_in_executor(None, sys.stdin.readline):
        cmd = json.loads(line)
        gate = asyncio.Semaphore(cmd["concurrency"])

        async def one(job):
            async with gate:
                start = time.monotonic_ns()
                await run_one(job)
                return {"id": job["id"], "start_ns": start, "done_ns": time.monotonic_ns()}

        print(json.dumps(await asyncio.gather(*(one(j) for j in cmd["jobs"]))), flush=True)


if __name__ == "__main__":
    asyncio.run(main(sys.argv[1]))
