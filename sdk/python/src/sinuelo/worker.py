from __future__ import annotations

import asyncio
import logging
import os
import socket
import time
import uuid
from typing import Any

import httpx

from .agent import Agent
from .client import Sinuelo
from .errors import ApiError, LeaseLost, ToolError
from ._console import human_duration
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
        # Tasks are routed by (agent, tool): two agents may share a tool name
        # with different code, and each call must reach the right one.
        self.tools: dict[tuple[str, str], Tool] = {}
        for a in agents:
            for name, t in a.local_tools().items():
                self.tools[(a.name, name)] = t
        self.queues = sorted({t.queue for t in self.tools.values()}) or ["default"]
        self._stop = asyncio.Event()

    def stop(self) -> None:
        self._stop.set()

    async def run(self) -> None:
        versions: dict[str, Any] = {}
        if self.register:
            for a in self.agents:
                info = await self.client.register(a)
                versions[a.name] = info.get("version")
        self._banner(versions)
        if not self.tools:
            log.warning("these agents have no Python tools, so there is nothing for this worker to run")
            return
        slots = asyncio.Semaphore(self.concurrency)
        running: set[asyncio.Task[None]] = set()
        # A separate connection pool for long polls keeps them from starving completions.
        poller = self.client._new_http()
        down_since = 0.0
        try:
            while not self._stop.is_set():
                # Wait for one free slot, then take every other free one: a
                # single poll fetches a task for each (each lease starts at
                # once, so never ask for more than can start now).
                await slots.acquire()
                free = 1
                while not slots.locked():
                    await slots.acquire()
                    free += 1
                try:
                    tasks = await self._poll(poller, free)
                except (httpx.HTTPError, ApiError) as e:
                    for _ in range(free):
                        slots.release()
                    if not down_since:
                        down_since = time.monotonic()
                        log.warning("lost the Sinuelo server (%s); retrying every 2s", _short(e))
                    await self._sleep(2)
                    continue
                if down_since:
                    log.info("server is back after %s", human_duration(time.monotonic() - down_since))
                    down_since = 0.0
                for _ in range(free - len(tasks)):
                    slots.release()
                for task in tasks:
                    t = asyncio.create_task(self._execute(task))
                    running.add(t)
                    t.add_done_callback(lambda f: (running.discard(f), slots.release()))
        finally:
            await poller.aclose()
            if running:
                log.info("stopping: waiting for %d running tool call(s)", len(running))
                await asyncio.gather(*running, return_exceptions=True)
            log.info("tool worker stopped")

    def _banner(self, versions: dict[str, Any]) -> None:
        agents = ", ".join(f"{a.name} v{versions[a.name]}" if versions.get(a.name) else a.name for a in self.agents)
        tools = ", ".join(sorted({name for _, name in self.tools})) or "none"
        plain = {"extra": {"plain": True}}
        log.info("sinuelo tool worker · %s", self.worker_id, **plain)
        log.info("", **plain)
        log.info("  Server   %s  (key from %s)", self.client.url, self.client.credentials_from, **plain)
        log.info("  Agents   %s", agents or "none", **plain)
        log.info("  Tools    %s · queues %s · %d slots", tools, ", ".join(self.queues), self.concurrency, **plain)
        log.info("", **plain)
        log.info("  Ctrl+C stops after the calls in flight finish.", **plain)
        log.info("", **plain)

    def _serves(self) -> dict[str, list[str]]:
        serves: dict[str, list[str]] = {}
        for agent, name in self.tools:
            serves.setdefault(agent, []).append(name)
        return serves

    async def _sleep(self, s: float) -> None:
        try:
            await asyncio.wait_for(self._stop.wait(), timeout=s)
        except asyncio.TimeoutError:
            pass

    async def _poll(self, http: httpx.AsyncClient, max_tasks: int) -> list[dict[str, Any]]:
        stop = asyncio.create_task(self._stop.wait())
        req = asyncio.create_task(http.post("/v1/tasks/poll", timeout=40, json={
            "worker_id": self.worker_id, "queues": self.queues, "serves": self._serves(), "wait_seconds": 20,
            "max_tasks": max_tasks}))
        done, _ = await asyncio.wait({stop, req}, return_when=asyncio.FIRST_COMPLETED)
        if req not in done:
            req.cancel()
            return []
        stop.cancel()
        resp = req.result()
        if resp.status_code == 204:
            return []
        if resp.status_code >= 400:
            self.client._raise(resp)
        body = resp.json()
        return body["tasks"] if "tasks" in body else [body]  # a server without max_tasks sends one task

    async def _execute(self, task: dict[str, Any]) -> None:
        tid, token = task["id"], task["fencing_token"]
        tool = self.tools[(task["agent"], task["tool"])]
        ctx = ToolContext(run_id=task["run_id"], step_key=task["step_key"], idempotency_key=task["idempotency_key"],
                          attempt=task["attempt"], task_id=tid)
        lost = asyncio.Event()
        hb = asyncio.create_task(self._heartbeat(tid, token, lost))
        line = {"run": task["run_id"].replace("-", ""), "subject": tool.name}
        attempt = f"attempt {task['attempt']}" if task.get("attempt", 1) > 1 else None
        log.debug("started", extra={**line, "symbol": "▶", "tone": "info", "detail": attempt})
        started = time.monotonic()
        try:
            call = asyncio.create_task(tool.invoke(task["input"], ctx))
            lost_wait = asyncio.create_task(lost.wait())
            done, _ = await asyncio.wait({call, lost_wait}, return_when=asyncio.FIRST_COMPLETED)
            lost_wait.cancel()
            if call not in done:
                call.cancel()
                log.warning("lease lost", extra={**line, "symbol": "!", "tone": "warn",
                                                 "detail": "another worker owns this call now; abandoned"})
                return
            try:
                output = call.result()
            except ToolError as e:
                log.warning("failed", extra={**line, "symbol": "✗", "tone": "bad",
                                             "detail": f"{e.kind}: {e.message} · {human_duration(time.monotonic() - started)}"})
                await self._report(tid, "fail", {"fencing_token": token, "kind": e.kind,
                                                 "error": {"code": e.code, "message": e.message},
                                                 "retry_after_seconds": e.retry_after or 0})
                return
            except Exception as e:  # unknown failure: may have had effects
                kind = "permanent" if _is_validation(e) else "ambiguous"
                what = "bad input" if kind == "permanent" else "raised; treated as ambiguous"
                log.error("failed", exc_info=kind == "ambiguous", extra={
                    **line, "symbol": "✗", "tone": "bad", "detail": f"{type(e).__name__}: {_short(e)} ({what})"})
                await self._report(tid, "fail", {"fencing_token": token, "kind": kind,
                                                 "error": {"code": type(e).__name__, "message": str(e)}})
                return
            log.info("done", extra={**line, "symbol": "✓", "tone": "ok",
                                    "detail": human_duration(time.monotonic() - started)})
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


def _short(e: Exception, n: int = 160) -> str:
    s = " ".join(str(e).split())
    return s if len(s) <= n else s[: n - 1] + "…"


def _is_validation(e: Exception) -> bool:
    from pydantic import ValidationError

    return isinstance(e, ValidationError)
