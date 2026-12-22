"""End to end: the real sinuelo binary + Postgres + this SDK, with a fake Anthropic API.

Runs when SINUELO_E2E=1 (needs `docker compose up -d` and Go). The fake model
is stateless: without a tool_result in the conversation it calls the first
tool it was given; with one, it answers with the tool result's text.
"""

from __future__ import annotations

import asyncio
import json
import os
import re
import subprocess
import threading
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

from sinuelo import Agent, PermanentToolError, Sinuelo, ToolContext, mcp_tools, tool

pytestmark = pytest.mark.skipif(os.environ.get("SINUELO_E2E") != "1", reason="set SINUELO_E2E=1")

ROOT = Path(__file__).resolve().parents[3]
PORT = 8097


class FakeAnthropic(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        last = req["messages"][-1]
        results = [b for b in (last["content"] if isinstance(last["content"], list) else [])
                   if b.get("type") == "tool_result"]
        if results:
            r = results[0]
            content = r["content"] if isinstance(r["content"], str) else "".join(c.get("text", "") for c in r["content"])
            blocks = [{"type": "text", "text": f"error={r.get('is_error', False)} result={content}"}]
            stop = "end_turn"
        else:
            t = req["tools"][0]
            blocks = [{"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex[:8], "name": t["name"],
                       "input": {"seconds": 1} if t["name"] == "sleep" else {"customer_id": "42"}}]
            stop = "tool_use"
        body = json.dumps({"id": "msg_x", "type": "message", "role": "assistant", "model": req["model"],
                           "content": blocks, "stop_reason": stop, "stop_sequence": None,
                           "usage": {"input_tokens": 10, "output_tokens": 5}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@pytest.fixture(scope="module")
def server():
    fake = ThreadingHTTPServer(("127.0.0.1", 0), FakeAnthropic)
    threading.Thread(target=fake.serve_forever, daemon=True).start()
    exe = ROOT / "bin" / ("sinuelo.exe" if os.name == "nt" else "sinuelo")
    subprocess.run(["go", "build", "-o", str(exe), "./cmd/sinuelo"], cwd=ROOT, check=True)
    out = subprocess.run([str(exe), "tenant", "create", "--name", "sdk-e2e"], cwd=ROOT, check=True,
                         capture_output=True, text=True).stdout
    key = re.search(r"api_key:\s+(\S+)", out).group(1)
    env = {**os.environ, "SINUELO_HTTP_ADDR": f"127.0.0.1:{PORT}", "ANTHROPIC_API_KEY": "test",
           "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{fake.server_port}", "SINUELO_POLL_INTERVAL": "100ms"}
    proc = subprocess.Popen([str(exe), "dev"], cwd=ROOT, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    import httpx, time
    for _ in range(100):
        try:
            if httpx.get(f"http://127.0.0.1:{PORT}/health").status_code == 200:
                break
        except httpx.HTTPError:
            time.sleep(0.1)
    yield key
    proc.terminate()
    proc.wait(10)
    fake.shutdown()


calls: list[str] = []


@tool(idempotent=True)
async def get_customer(ctx: ToolContext, customer_id: str) -> dict:
    """Fetch a customer."""
    calls.append(ctx.idempotency_key)
    return {"customer_id": customer_id, "name": "Carla"}


@tool
async def lookup_missing(customer_id: str) -> dict:
    """Always says not found."""
    raise PermanentToolError(f"customer {customer_id} does not exist", code="not_found")


@tool(requires_approval=True)
def close_account(customer_id: str) -> str:
    """Close an account."""
    calls.append("closed:" + customer_id)
    return "closed"


def agent(name: str, t) -> Agent:
    return Agent(name=f"{name}-{uuid.uuid4().hex[:6]}", model="anthropic:claude-opus-5-5", tools=[t], max_steps=10)


async def with_worker(key: str, agents: list[Agent], body):
    async with Sinuelo(api_key=key, url=f"http://127.0.0.1:{PORT}") as s:
        from sinuelo.worker import ToolWorker

        w = ToolWorker(s, agents, heartbeat_interval=1)
        task = asyncio.create_task(w.run())
        try:
            return await body(s)
        finally:
            w.stop()
            await asyncio.wait_for(task, 30)


async def test_python_tool_roundtrip(server):
    a = agent("roundtrip", get_customer)

    async def body(s: Sinuelo):
        run = await s.run(a, "who is customer 42?", idempotency_key="e2e-" + uuid.uuid4().hex)
        res = await run.wait(poll_interval=0.2, timeout=30)
        assert res.status == "COMPLETED", res.raw
        assert "Carla" in json.dumps(res.output)
        assert calls[-1] == f"{run.id}:{[st for st in await run.steps() if st['type'] == 'TOOL_CALL'][0]['step_key']}"
        types = [e["type"] async for e in run.stream()]
        assert types[0] == "RUN_CREATED" and types[-1] == "RUN_COMPLETED" and "RUN_WAITING" in types

    await with_worker(server, [a], body)


async def test_idempotent_run_creation(server):
    a = agent("idem", get_customer)

    async def body(s: Sinuelo):
        k = "same-" + uuid.uuid4().hex
        r1 = await s.run(a, "hi", idempotency_key=k)
        r2 = await s.run(a, "hi", idempotency_key=k)
        assert r1.id == r2.id
        await r1.wait(poll_interval=0.2, timeout=30)

    await with_worker(server, [a], body)


async def test_permanent_error_goes_to_model(server):
    a = agent("perm", lookup_missing)

    async def body(s: Sinuelo):
        res = await (await s.run(a, "find 42")).wait(poll_interval=0.2, timeout=30)
        assert res.status == "COMPLETED"
        assert "error=True" in json.dumps(res.output) and "does not exist" in json.dumps(res.output)

    await with_worker(server, [a], body)


@pytest.mark.parametrize("approve", [True, False])
async def test_approval(server, approve):
    a = agent("approval", close_account)

    async def body(s: Sinuelo):
        run = await s.run(a, "close 42")
        for _ in range(100):
            await run.refresh()
            if run.status == "SUSPENDED":
                break
            await asyncio.sleep(0.1)
        assert run.data["suspend_reason"] == "approval_required"
        pending = await s.approvals.list(run_id=run.id)
        assert len(pending) == 1 and pending[0]["tool"] == "close_account"
        before = len(calls)
        if approve:
            await s.approvals.approve(pending[0], comment="ok", by="tester")
        else:
            await s.approvals.reject(pending[0]["id"], comment="no way", by="tester")
        res = await run.wait(poll_interval=0.2, timeout=30)
        assert res.status == "COMPLETED"
        if approve:
            assert calls[before:] == ["closed:42"]
        else:
            assert calls[before:] == [] and "no way" in json.dumps(res.output)

    await with_worker(server, [a], body)


async def test_cancel(server):
    a = agent("cancel", close_account)

    async def body(s: Sinuelo):
        run = await s.run(a, "close 42")
        await asyncio.sleep(1)
        await run.cancel("changed my mind")
        res = await run.wait(poll_interval=0.2, timeout=30)
        assert res.status == "CANCELLED"
        assert await s.approvals.list(run_id=run.id) == []  # pending approval was cancelled

    await with_worker(server, [a], body)


def test_run_sync(server):
    from sinuelo import sleep_tool

    a = Agent(name="sync-" + uuid.uuid4().hex[:6], model="anthropic:claude-opus-5-5", tools=[sleep_tool()])
    s = Sinuelo(api_key=server, url=f"http://127.0.0.1:{PORT}")
    res = s.run_sync(a, "take a nap", timeout=30)
    assert res.status == "COMPLETED" and "slept_until" in json.dumps(res.output)


class FakeMCP(BaseHTTPRequestHandler):
    """An MCP server without the handshake, with one tool."""

    def log_message(self, *a):
        pass

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        status, result = 200, None
        if req["method"] == "initialize":
            status = 400
        elif req["method"] == "tools/list":
            result = {"tools": [{"name": "crm.get", "inputSchema": {"type": "object"}}]}
        else:
            key = req["params"]["_meta"]["sinuelo/idempotencyKey"]
            who = req["params"]["arguments"]["customer_id"]
            result = {"content": [{"type": "text", "text": f"{self.headers['Authorization']} {who} {key}"}]}
        body = json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


async def test_mcp_tool(server):
    mcp = ThreadingHTTPServer(("127.0.0.1", 0), FakeMCP)
    threading.Thread(target=mcp.serve_forever, daemon=True).start()
    try:
        tools = await mcp_tools(f"http://127.0.0.1:{mcp.server_port}/mcp", public_headers={"Authorization": "public"})
        a = agent("mcp", tools[0])

        async with Sinuelo(api_key=server, url=f"http://127.0.0.1:{PORT}") as s:  # no tool worker
            run = await s.run(a, "who is customer 42?")
            res = await run.wait(poll_interval=0.2, timeout=30)
            assert res.status == "COMPLETED", res.raw
            step = [st for st in await run.steps() if st["type"] == "TOOL_CALL"][0]["step_key"]
            assert f"public 42 {run.id}:{step}" in res.output["text"], res.output
    finally:
        mcp.shutdown()
        mcp.server_close()


async def test_reply_stream(server):
    story = "one two three four five six seven eight nine ten"
    a = Agent(name=f"stream-{uuid.uuid4().hex[:6]}", model="script:stream", conversation=True,
              extra={"script": [{"text": story, "delay_ms": 200, "chunk_delay_ms": 80},
                                {"text": "bye now", "delay_ms": 100, "chunk_delay_ms": 80}]})

    async def read(run):
        text, chunks = "", 0
        async for chunk in run.reply_stream():
            text = chunk.text if chunk.reset else text + chunk.text
            chunks += 1
        return text, chunks

    async with Sinuelo(api_key=server, url=f"http://127.0.0.1:{PORT}") as s:
        run = await s.run(a, "hi")
        text, chunks = await read(run)
        assert text == story and chunks > 1 and run.awaiting_message
        await run.send("more")
        assert (await read(run))[0] == "bye now"
        await run.end()
