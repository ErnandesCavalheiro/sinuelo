from __future__ import annotations

import asyncio
import logging
import os
import socket
import traceback
import uuid
from typing import Any

import httpx

from .agent import Agent
from .client import Sinuelo
from .errors import ApiError, LeaseLost, ToolError
from .tools import Tool, ToolContext

log = logging.getLogger("sinuelo.worker")


class ToolWorker:
    """Long-polls the server for tool tasks and runs them.

    Outbound HTTP only: the worker needs no open port. Each task is
    heartbeated while it runs; if this process dies, the server notices the
    missing heartbeats and treats the call as ambiguous.
    """

    def __init__(self, client: Sinuelo, agents: list[Agent], *, concurrency: int = 10,
                 worker_id: str | None = None, register: bool = True, heartbeat_interval: float | None = None):
        self.client, self.agents, self.concurrency, self.register = client, agents, concurrency, register
        self.worker_id = worker_id or f"py-{socket.gethostname()}-{os.getpid()}-{uuid.uuid4().hex[:6]}"
        self.heartbeat_interval = heartbeat_interval
        self.tools: dict[str, Tool] = {}
        for a in agents:
            self.tools.update(a.local_tools())
        self.queues = sorted({t.queue for t in self.tools.values()}) or ["default"]
        self._stop = asyncio.Event()

    def stop(self) -> None:
        self._stop.set()

    async def run(self) -> None:
        if self.register:
            for a in self.agents:
                info = await self.client.register(a)
                log.info("agent registered", extra={"agent": a.name, "version": info.get("version")})
        if not self.tools:
            log.info("no Python tools to serve")
            return
        log.info("tool worker started", extra={"worker_id": self.worker_id, "tools": list(self.tools)})
        slots = asyncio.Semaphore(self.concurrency)
        running: set[asyncio.Task[None]] = set()
        # A separate connection pool for long polls keeps them from starving completions.
        poller = self.client._new_http()
        try:
            while not self._stop.is_set():
                await slots.acquire()
                try:
                    task = await self._poll(poller)
                except (httpx.HTTPError, ApiError) as e:
                    slots.release()
                    log.warning("poll failed: %s", e)
                    await self._sleep(2)
                    continue
                if task is None:
                    slots.release()
                    continue
                t = asyncio.create_task(self._execute(task))
                running.add(t)
                t.add_done_callback(lambda f: (running.discard(f), slots.release()))
        finally:
            await poller.aclose()
            if running:
                await asyncio.gather(*running, return_exceptions=True)

    async def _sleep(self, s: float) -> None:
        try:
            await asyncio.wait_for(self._stop.wait(), timeout=s)
        except asyncio.TimeoutError:
            pass

    async def _poll(self, http: httpx.AsyncClient) -> dict[str, Any] | None:
        stop = asyncio.create_task(self._stop.wait())
        req = asyncio.create_task(http.post("/v1/tasks/poll", timeout=40, json={
            "worker_id": self.worker_id, "queues": self.queues, "tools": list(self.tools), "wait_seconds": 20}))
        done, _ = await asyncio.wait({stop, req}, return_when=asyncio.FIRST_COMPLETED)
        if req not in done:
            req.cancel()
            return None
        stop.cancel()
        resp = req.result()
        if resp.status_code == 204:
            return None
        if resp.status_code >= 400:
            self.client._raise(resp)
        return resp.json()

    async def _execute(self, task: dict[str, Any]) -> None:
        tid, token = task["id"], task["fencing_token"]
        tool = self.tools[task["tool"]]
        ctx = ToolContext(run_id=task["run_id"], step_key=task["step_key"], idempotency_key=task["idempotency_key"],
                          attempt=task["attempt"], task_id=tid)
        lost = asyncio.Event()
        hb = asyncio.create_task(self._heartbeat(tid, token, lost))
        try:
            call = asyncio.create_task(tool.invoke(task["input"], ctx))
            lost_wait = asyncio.create_task(lost.wait())
            done, _ = await asyncio.wait({call, lost_wait}, return_when=asyncio.FIRST_COMPLETED)
            lost_wait.cancel()
            if call not in done:
                call.cancel()
                log.warning("lease lost; abandoning task %s", tid)
                return
            try:
                output = call.result()
            except ToolError as e:
                await self._report(tid, "fail", {"fencing_token": token, "kind": e.kind,
                                                 "error": {"code": e.code, "message": e.message},
                                                 "retry_after_seconds": e.retry_after or 0})
                return
            except Exception as e:  # unknown failure: may have had effects
                log.error("tool %s raised: %s", tool.name, traceback.format_exc())
                kind = "permanent" if _is_validation(e) else "ambiguous"
                await self._report(tid, "fail", {"fencing_token": token, "kind": kind,
                                                 "error": {"code": type(e).__name__, "message": str(e)}})
                return
            await self._report(tid, "complete", {"fencing_token": token, "output": output})
        finally:
            hb.cancel()

    async def _heartbeat(self, tid: str, token: int, lost: asyncio.Event) -> None:
        interval = self.heartbeat_interval
        while True:
            if interval is None:
                interval = 10.0
            await asyncio.sleep(interval)
            try:
                await self.client._request("POST", f"/v1/tasks/{tid}/heartbeat", json={"fencing_token": token})
            except LeaseLost:
                lost.set()
                return
            except Exception as e:
                log.warning("heartbeat failed: %s", e)

    async def _report(self, tid: str, what: str, body: dict[str, Any]) -> None:
        for attempt in range(5):
            try:
                await self.client._request("POST", f"/v1/tasks/{tid}/{what}", json=body)
                return
            except LeaseLost:
                log.warning("task %s: lease lost before %s", tid, what)
                return
            except ApiError as e:
                if e.status < 500:
                    log.error("task %s: %s rejected: %s", tid, what, e)
                    return
            except httpx.HTTPError as e:
                log.warning("task %s: %s failed (%s), retrying", tid, what, e)
            await asyncio.sleep(min(2 ** attempt, 10))


def _is_validation(e: Exception) -> bool:
    from pydantic import ValidationError

    return isinstance(e, ValidationError)
