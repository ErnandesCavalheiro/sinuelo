"""A web chat on Sinuelo: the browser posts a message and gets 202 right away;
the agent's reply (made by a worker, as a job) arrives over SSE, shown as it is
written. Approvals arrive the same way and are decided with a button in the
chat.

    sinuelo dev                                         # terminal 1
    pip install -r examples/chat-web/requirements.txt
    python examples/chat-web/server.py                  # terminal 2
    open http://localhost:8000

No model key needed: the model is scripted (it ignores what you type and plays
its lines in order). The browser never talks to Sinuelo and never sees the
API key: this server is the only client, and it forwards just the events a
chat needs. Close the tab, or restart this server, mid-conversation: the
conversation lives in Sinuelo's journal, and reloading the page replays it.

    browser --POST /api/chats/{id}/messages--> server --run.send()--> Sinuelo
            <-------------- 202 ---------------
    browser --GET /api/chats/{id}/events (SSE)--> server --run.stream()--> Sinuelo
            <--- delta / reply / approval ------
"""

import asyncio
import json
from contextlib import asynccontextmanager
from pathlib import Path

import uvicorn
from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import FileResponse, StreamingResponse
from pydantic import BaseModel

from sinuelo import Agent, Conflict, NotFound, Sinuelo, ToolWorker, tool

ORDERS = {"A-1001": {"customer": "Carla Souza", "total": 129.90, "status": "delivered damaged"}}


@tool(idempotent=True)
async def get_order(order_id: str) -> dict:
    """Look up an order."""
    await asyncio.sleep(0.6)  # pretend it is a real system
    return ORDERS[order_id]


@tool(requires_approval=True)
async def issue_refund(order_id: str, amount: float) -> str:
    """Refund an order. Moves money: the customer must confirm."""
    await asyncio.sleep(0.6)
    return f"refunded {amount:.2f} for {order_id}"


assistant = Agent(
    name="refund-web-chat",
    model="script:refund-web-chat",  # swap for "anthropic:claude-opus-5-5" and drop the script
    instructions="You help customers with refunds.",
    conversation=True,
    tools=[get_order, issue_refund],
    extra={"script": [
        # chunk_delay_ms paces the words, as a real model streaming its reply does.
        {"text": "Hi! I can help with refunds. What's your order number?", "delay_ms": 700, "chunk_delay_ms": 60},
        {"text": "Let me look that up.", "tool_calls": [{"name": "get_order", "input": {"order_id": "A-1001"}}], "delay_ms": 500, "chunk_delay_ms": 60},
        {"text": "Order A-1001 was delivered damaged (R$ 129.90). Shall I refund it in full?", "delay_ms": 700, "chunk_delay_ms": 60},
        {"text": "Refunding now.", "tool_calls": [{"name": "issue_refund", "input": {"order_id": "A-1001", "amount": 129.90}}], "delay_ms": 500, "chunk_delay_ms": 60},
        {"text": "Done: {{result}}. Anything else?", "delay_ms": 700, "chunk_delay_ms": 60},
        {"text": "Glad I could help! You can end the chat now.", "delay_ms": 500, "chunk_delay_ms": 60},
    ]},
)

sinuelo = Sinuelo()


@asynccontextmanager
async def lifespan(app: FastAPI):
    worker = ToolWorker(sinuelo, [assistant])  # runs the tools; could be its own process
    serving = asyncio.create_task(worker.run())
    yield
    worker.stop()
    await serving
    await sinuelo.aclose()


app = FastAPI(lifespan=lifespan)


class Text(BaseModel):
    text: str


class Decision(BaseModel):
    approve: bool
    reason: str = ""


async def chat(chat_id: str):
    try:
        return await sinuelo.runs.get(chat_id)
    except NotFound:
        raise HTTPException(404, "no such chat")


@app.post("/api/chats", status_code=202)
async def start(body: Text):
    run = await sinuelo.run(assistant, body.text)
    return {"id": run.id}


@app.post("/api/chats/{chat_id}/messages", status_code=202)
async def send(chat_id: str, body: Text):
    run = await chat(chat_id)
    try:
        await run.send(body.text, by="customer")
    except Conflict:
        raise HTTPException(409, "the assistant is still answering; wait for its reply")
    return {"ok": True}


@app.post("/api/chats/{chat_id}/approvals/{approval_id}")
async def decide(chat_id: str, approval_id: str, body: Decision):
    await chat(chat_id)
    try:
        if body.approve:
            await sinuelo.approvals.approve(approval_id, run_id=chat_id, by="customer")
        else:
            await sinuelo.approvals.reject(approval_id, run_id=chat_id, by="customer",
                                           comment=body.reason or "the customer declined")
    except Conflict:
        raise HTTPException(409, "already decided")
    return {"ok": True}


@app.post("/api/chats/{chat_id}/end")
async def end(chat_id: str):
    await (await chat(chat_id)).end()
    return {"ok": True}


def to_chat_event(ev: dict) -> tuple[str, dict] | None:
    """Map a journal event, or a piece of the reply being written, to what the
    chat shows; None for everything else."""
    p = ev["payload"]
    match ev["type"]:
        case "step.delta":
            return "delta", {"text": p["text"], "first": p.get("first", False)}
        case "step.reset":
            return "reset", {}
        case "RUN_CREATED":
            msg = p["input"].get("message") if isinstance(p["input"], dict) else p["input"]
            return "user", {"text": msg}
        case "MESSAGE_RECEIVED":
            return "user", {"text": p["text"]}
        case "AGENT_REPLIED":
            return "reply", {"text": p["text"]}
        case "STEP_SCHEDULED" if p.get("step_type") == "TOOL_CALL":
            return "working", {"tool": p["name"]}
        case "APPROVAL_REQUESTED":
            args = p["input"].get("input", p["input"]) if isinstance(p["input"], dict) else p["input"]
            return "approval", {"id": p["approval_id"], "tool": p["tool"], "input": args}
        case "APPROVAL_DECIDED":
            return "decided", {"id": p["approval_id"], "decision": p["decision"]}
        case "RUN_COMPLETED":
            return "done", {}
        case "RUN_FAILED" | "RUN_CANCELLED":
            return "failed", {"message": (p.get("error") or {}).get("message") or p.get("reason") or "stopped"}
    return None


@app.get("/api/chats/{chat_id}/events")
async def events(chat_id: str, request: Request):
    run = await chat(chat_id)
    # EventSource sends Last-Event-ID on reconnect, so nothing is shown twice;
    # a fresh page load starts at 0 and replays the whole conversation.
    after = int(request.headers.get("last-event-id") or 0)

    async def stream():
        yield "retry: 1000\n\n"
        async for ev in run.stream(after=after, deltas=True):
            if await request.is_disconnected():
                return
            mapped = to_chat_event(ev)
            if mapped:
                kind, data = mapped
                # Deltas are not in the journal: no id, so a reconnect resumes
                # from the last real event.
                event_id = f"id: {ev['sequence']}\n" if "sequence" in ev else ""
                yield f"{event_id}event: {kind}\ndata: {json.dumps(data)}\n\n"

    return StreamingResponse(stream(), media_type="text/event-stream",
                             headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"})


@app.get("/")
async def page():
    return FileResponse(Path(__file__).with_name("index.html"))


if __name__ == "__main__":
    print("chat on http://localhost:8000")
    uvicorn.run(app, host="127.0.0.1", port=8000, log_level="warning")
