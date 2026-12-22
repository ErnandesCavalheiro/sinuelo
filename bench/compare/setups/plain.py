"""A plain loop on the provider's SDK: no framework, no durability."""
from __future__ import annotations

import asyncio

from anthropic import AsyncAnthropic

from tools import FUNCTIONS, MAX_TOKENS, MODEL, SCHEMAS, SYSTEM, description

from .base import Setup


async def client(_variant: str):
    api = AsyncAnthropic()
    tools = [{"name": n, "description": description(n), "input_schema": SCHEMAS[n]} for n in FUNCTIONS]
    system = [{"type": "text", "text": SYSTEM, "cache_control": {"type": "ephemeral"}}]

    async def run_one(job):
        messages = [{"role": "user", "content": job["message"]}]
        while True:
            reply = await api.messages.create(model=MODEL, max_tokens=MAX_TOKENS, system=system, tools=tools,
                                              messages=messages, cache_control={"type": "ephemeral"})
            messages.append({"role": "assistant", "content": reply.content})
            if reply.stop_reason != "tool_use":
                return
            uses = [b for b in reply.content if b.type == "tool_use"]
            outputs = await asyncio.gather(*(FUNCTIONS[u.name](**u.input) for u in uses))
            messages.append({"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": u.id, "content": o} for u, o in zip(uses, outputs)]})

    return run_one


class Plain(Setup):
    name = "plain"
    database = False

    def start(self, env):
        self.start_runner("plain", env)
