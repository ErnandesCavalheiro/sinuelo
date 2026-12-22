"""A fake Anthropic Messages API, shared by every setup.

The reply depends only on the conversation: the first user message says which
scenario it is ("bench scenario=steps steps=10 delay_ms=0 id=..."), and the
number of assistant turns already in the request says which reply comes next.
The server also records, per conversation, when each request arrived and when
each reply was sent, so every setup is timed by the same clock from outside.

    GET  /_stats   what was recorded since the last reset
    POST /_reset   forget it
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import re
import sys
import time

import httpserver

PAD = "Looking that up."
calls: dict[str, list[dict]] = {}  # conversation id -> one entry per request


def reply_for(body: dict) -> tuple[str, int, dict]:
    first = body["messages"][0]["content"]
    if isinstance(first, list):
        first = " ".join(b.get("text", "") for b in first if b.get("type") == "text")
    p = dict(re.findall(r"(\w+)=([\w-]+)", first))
    conv, scenario = p["id"], p["scenario"]
    turn = sum(1 for m in body["messages"] if m["role"] == "assistant")
    uses: list[tuple[str, dict]] = []
    if scenario == "fanout" and turn == 0:
        uses = [("slow_lookup", {"n": i, "delay_ms": int(p["tool_ms"])}) for i in range(int(p["calls"]))]
    elif scenario == "steps" and turn < int(p["steps"]):
        uses = [("lookup", {"n": turn})]
    if uses:
        content = [{"type": "text", "text": PAD}] + [
            {"type": "tool_use", "id": f"toolu_{conv}_{turn}_{i}", "name": name, "input": args}
            for i, (name, args) in enumerate(uses)
        ]
        stop = "tool_use"
    else:
        content, stop = [{"type": "text", "text": "All items were looked up."}], "end_turn"
    return conv, int(p["delay_ms"]), {
        "id": f"msg_{conv}_{turn}", "type": "message", "role": "assistant", "model": body["model"],
        "content": content, "stop_reason": stop, "stop_sequence": None,
        "usage": {"input_tokens": 1, "output_tokens": 1},
    }


# ---- what a provider-side prompt cache would do with these requests ----
#
# Sizes are bytes of normalized JSON, a stand-in for tokens. A breakpoint
# (cache_control on a block, or top-level for the last block) writes the prefix
# up to it; a later breakpoint reads the longest written prefix found at most
# 20 blocks before it. Minimum cacheable sizes and expiry are ignored.

def blocks_of(body: dict):
    def norm(b):
        b = {k: v for k, v in b.items() if k != "cache_control" and v is not None}
        if b.get("type") == "tool_result" and isinstance(b.get("content"), str):
            b["content"] = [{"type": "text", "text": b["content"]}]
        if isinstance(b.get("content"), list):
            b["content"] = [{k: v for k, v in c.items() if k != "cache_control" and v is not None} for c in b["content"]]
        return b

    def marked(b):
        return "cache_control" in b or (
            isinstance(b.get("content"), list) and any("cache_control" in c for c in b["content"]))

    def listed(x):
        return [{"type": "text", "text": x}] if isinstance(x, str) else (x or [])

    for t in body.get("tools", []):
        yield "tool", norm(t), marked(t)
    for b in listed(body.get("system")):
        yield "system", norm(b), marked(b)
    for m in body["messages"]:
        for b in listed(m["content"]):
            yield m["role"], norm(b), marked(b)


def cache_split(body: dict, written: set[bytes]) -> tuple[int, int, int]:
    """(bytes read from cache, bytes written to it, bytes outside it)."""
    h, total, hashes, sizes, marks = hashlib.sha256(), 0, [], [], []
    for i, (role, block, mark) in enumerate(blocks_of(body)):
        raw = json.dumps([role, block], sort_keys=True, separators=(",", ":")).encode()
        h.update(raw)
        total += len(raw)
        hashes.append(h.digest())
        sizes.append(total)
        if mark:
            marks.append(i)
    if body.get("cache_control") and hashes:
        marks.append(len(hashes) - 1)
    read = 0
    for m in marks:
        for j in range(m, max(m - 20, -1), -1):
            if hashes[j] in written:
                read = max(read, sizes[j])
                break
    for m in marks:
        written.add(hashes[m])
    end = sizes[max(marks)] if marks else 0
    return read, max(end - read, 0), total - end


def stats() -> dict:
    written: set[bytes] = set()
    order = sorted(((c["arrived_ns"], conv, i) for conv, cs in calls.items() for i, c in enumerate(cs)))
    split = {(conv, i): cache_split(json.loads(calls[conv][i]["raw"]), written) for _, conv, i in order}
    out = {}
    for conv, cs in calls.items():
        out[conv] = [{
            "arrived_ns": c["arrived_ns"], "sent_ns": c.get("sent_ns"), "bytes": len(c["raw"]),
            "cache_read": split[conv, i][0], "cache_write": split[conv, i][1], "uncached": split[conv, i][2],
        } for i, c in enumerate(cs)]
    return out


async def handle(method: str, path: str, body: bytes):
    if path == "/_reset":
        calls.clear()
        return 200, {}, None
    if path == "/_stats":
        return 200, stats(), None
    arrived = time.monotonic_ns()
    if not path.startswith("/v1/messages"):
        return 404, {"error": path}, None
    conv, delay_ms, reply = reply_for(json.loads(body))
    entry = {"arrived_ns": arrived, "raw": body}
    calls.setdefault(conv, []).append(entry)
    if delay_ms:
        # +-20%, fixed by the reply: a model never takes exactly the same time, and
        # an exact one would line up with any polling interval in a setup.
        spread = hashlib.sha256(reply["id"].encode()).digest()[0] / 255
        await asyncio.sleep(delay_ms * (0.8 + 0.4 * spread) / 1000)

    def sent():
        entry["sent_ns"] = time.monotonic_ns()

    return 200, reply, sent


if __name__ == "__main__":
    asyncio.run(httpserver.serve(int(sys.argv[1]), handle))
