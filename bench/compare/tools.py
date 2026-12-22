"""The tools every setup runs: the same functions, wrapped by each framework."""
from __future__ import annotations

import asyncio
import os

MODEL = "claude-sonnet-4-5"
MAX_TOKENS = 16000
SYSTEM = "You are a catalog assistant. Look items up one at a time unless asked for several. " * 4


async def lookup(n: int) -> str:
    """Look up item n in the catalog."""
    if ledger := os.environ.get("BENCH_LEDGER"):  # crash.py: leave a trace of the effect
        with open(ledger, "a") as f:
            f.write(f"{n}\n")
        if str(n) == os.environ.get("BENCH_STALL_N"):
            await asyncio.sleep(4)
    return f"item {n}: " + "in stock, shelf B, restocked weekly. " * 6


async def slow_lookup(n: int, delay_ms: int) -> str:
    """Look up item n in a slow remote catalog."""
    await asyncio.sleep(delay_ms / 1000)
    return await lookup(n)


FUNCTIONS = {"lookup": lookup, "slow_lookup": slow_lookup}

# The schema for the setups that do not derive one from the function.
SCHEMAS = {
    "lookup": {"type": "object", "properties": {"n": {"type": "integer"}}, "required": ["n"]},
    "slow_lookup": {"type": "object", "properties": {"n": {"type": "integer"}, "delay_ms": {"type": "integer"}},
                    "required": ["n", "delay_ms"]},
}


def description(name: str) -> str:
    return FUNCTIONS[name].__doc__
