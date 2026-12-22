from __future__ import annotations

import asyncio
import contextlib
import json
import os
from dataclasses import dataclass
from typing import Any, AsyncIterator, Callable, Iterator

import httpx

from .agent import Agent
from .errors import ConfigError, ConnectionFailed, NotFound, api_error

TERMINAL = {"COMPLETED", "FAILED", "CANCELLED"}


# How long to ask the server to hold a request that waits for a run.
_HOLD = 20.0
# How many at once per client. A held request keeps its connection, and httpx
# opens 100: the rest stay free for other calls. More waits than this poll.
_MAX_HELD = 50


def _poll_delays(longest: float) -> Iterator[float]:
    """Delays between status checks when the server does not hold the request:
    from 50 ms, a quarter longer each time, up to ``longest``."""
    delay = 0.05
    while True:
        yield min(delay, longest)
        delay = min(delay * 1.25, longest)


@dataclass
class RunResult:
    id: str
    status: str
    output: Any
    error: Any
    cost_usd: float
    steps_completed: int
    raw: dict[str, Any]

    @property
    def text(self) -> str | None:
        if isinstance(self.output, dict):
            return self.output.get("text") or self.output.get("message")
        return self.output if isinstance(self.output, str) else None


@dataclass
class ReplyChunk:
    """A piece of a reply being written, from Run.reply_stream()."""

    text: str
    #: Throw away what you have shown so far, then add ``text``.
    reset: bool = False


class Run:
    def __init__(self, client: "Sinuelo", data: dict[str, Any]):
        self._client, self.data = client, data

    @property
    def id(self) -> str:
        return self.data["id"]

    @property
    def status(self) -> str:
        return self.data["status"]

    def __repr__(self) -> str:
        return f"Run(id={self.id!r}, status={self.status!r})"

    async def refresh(self) -> "Run":
        self.data = await self._client._request("GET", f"/v1/runs/{self.id}")
        return self

    async def stream(self, after: int = 0, *, deltas: bool = False) -> AsyncIterator[dict[str, Any]]:
        """Yield journal events (SSE) until the run ends. Reconnects on drops.

        With ``deltas=True``, also yield the reply as it is written:
        ``{"type": "step.delta", "payload": {"step_key", "text", "first"?}}``
        (``first``: replace the text, otherwise append) and ``{"type":
        "step.reset", ...}`` (discard the text). These are not journal events
        and have no ``sequence``. A dropped connection also gives a reset.
        """
        params = {"deltas": "true"} if deltas else {}
        async for _, data in self._frames(after, params):
            yield data

    async def reply_stream(self) -> AsyncIterator[ReplyChunk]:
        """Yield the reply to the latest message as it is written, until it is
        complete (or the run ends).

        Apply each chunk with ``text = chunk.text if chunk.reset else text +
        chunk.text``: afterwards ``text`` is what reply() returns. A reset
        happens when a model call is retried or its worker dies, when the
        model starts another call (after using a tool), or when the connection
        drops. Text that could not be streamed arrives whole at the end.
        """
        shown, final = "", None
        async with contextlib.aclosing(self._frames(0, {"deltas": "true", "from": "turn"})) as frames:
            async for resp, data in frames:
                if "sinuelo-deltas" not in resp.headers:
                    break  # a server that does not stream replies
                kind, payload = data["type"], data.get("payload") or {}
                if kind == "step.delta":
                    reset = bool(payload.get("first")) and shown != ""
                    shown = payload["text"] if payload.get("first") else shown + payload["text"]
                    yield ReplyChunk(payload["text"], reset)
                elif kind == "step.reset":
                    if shown:
                        shown = ""
                        yield ReplyChunk("", True)
                elif kind == "AGENT_REPLIED":
                    final = payload.get("text", "")
                    break
                elif kind == "RUN_COMPLETED":
                    out = payload.get("output")
                    final = out.get("text") if isinstance(out, dict) else None
                    break
                elif kind in ("RUN_FAILED", "RUN_CANCELLED"):
                    await self.refresh()
                    return  # no reply to this message
        if final is None:
            final = await self.reply()  # no reply, or a server without streaming
        else:
            await self.refresh()
        # The journal has the last word on what the reply is.
        if final is not None and final != shown:
            more = final.startswith(shown)
            yield ReplyChunk(final[len(shown):] if more else final, not more)

    async def _frames(self, after: int, params: dict[str, str]) -> AsyncIterator[tuple[httpx.Response, dict[str, Any]]]:
        last, step = after, None
        resp: httpx.Response | None = None
        while True:
            try:
                headers = {"Accept": "text/event-stream"}
                if last:
                    headers["Last-Event-ID"] = str(last)
                async with self._client._http.stream(
                    "GET", f"/v1/runs/{self.id}/events", params=params, headers=headers,
                    timeout=httpx.Timeout(10.0, read=60.0),
                ) as resp:
                    if resp.status_code != 200:
                        await resp.aread()
                        self._client._raise(resp)
                    data_lines: list[str] = []
                    async for line in resp.aiter_lines():
                        if line.startswith("data: "):
                            data_lines.append(line[6:])
                        elif line == "" and data_lines:
                            data = json.loads("\n".join(data_lines))
                            data_lines = []
                            if "sequence" in data:
                                last = data["sequence"]
                            else:
                                step = data["payload"]["step_key"]
                            yield resp, data
                return  # server closes the stream once the run is terminal
            except (httpx.ReadTimeout, httpx.RemoteProtocolError, httpx.ConnectError):
                # Partial text is only good on the connection that sent it.
                if step is not None:
                    yield resp, {"type": "step.reset", "payload": {"step_key": step}}
                    step = None
                await asyncio.sleep(1)

    async def wait(self, poll_interval: float = 1.0, timeout: float | None = None) -> RunResult:
        """Wait until the run is COMPLETED, FAILED or CANCELLED.

        A SUSPENDED run (approval, reconciliation, limits) keeps waiting: it
        needs a human, and wait() returns once someone acts and the run ends.

        The server answers as soon as the run ends. ``poll_interval`` is the
        longest time between checks with an older server, which cannot.
        """
        await self._until("end", lambda: self.status in TERMINAL, poll_interval, timeout)
        d = self.data
        return RunResult(id=self.id, status=self.status, output=d.get("output"), error=d.get("error"),
                         cost_usd=d.get("cost_usd", 0.0), steps_completed=d.get("steps_completed", 0), raw=d)

    async def _until(self, until: str, done: Callable[[], bool], poll_interval: float, timeout: float | None) -> None:
        """Refresh until ``done()``. The server holds each request and answers
        as soon as the run gets there; one older than that answers at once,
        and is asked again after a delay."""
        delays = _poll_delays(poll_interval)
        now = asyncio.get_running_loop().time
        deadline = None if timeout is None else now() + timeout
        hold = _HOLD
        while True:
            wait = hold if deadline is None else min(hold, max(0.0, deadline - now()))
            if self._client._held >= _MAX_HELD:
                wait = 0.0
            started = now()
            try:
                await self._refresh(until, wait)
                hold = _HOLD
            except httpx.TransportError:
                if not wait:
                    raise
                # Dropped while held: a proxy's limit, or the server restarted.
                # Ask once without holding, which fails if the server is gone.
                hold = 0.0
            else:
                if done():
                    return
            if deadline is not None and now() >= deadline:
                raise TimeoutError(f"run {self.id} still {self.status}")
            if now() - started < wait / 2 or not wait:
                await asyncio.sleep(next(delays))

    async def _refresh(self, until: str, wait: float) -> None:
        if not wait:
            await self.refresh()
            return
        base = self._client._timeout
        self._client._held += 1
        try:
            self.data = await self._client._request(
                "GET", f"/v1/runs/{self.id}", params={"wait_seconds": round(wait, 3), "until": until},
                timeout=None if base is None else base + wait)
        finally:
            self._client._held -= 1

    async def cancel(self, reason: str = "") -> "Run":
        self.data = await self._client._request("POST", f"/v1/runs/{self.id}/cancel", json={"reason": reason})
        return self

    async def resume(self, **limits: Any) -> "Run":
        body = {"limits": limits} if limits else None
        self.data = await self._client._request("POST", f"/v1/runs/{self.id}/resume", json=body)
        return self

    # ---- Conversations (agents with conversation=True) ----

    @property
    def awaiting_message(self) -> bool:
        return self.status == "WAITING" and self.data.get("suspend_reason") == "message"

    async def reply(self, poll_interval: float = 0.5, timeout: float | None = None) -> str | None:
        """Wait for the agent's reply: until it waits for the next message or
        the run ends. A run SUSPENDED for an approval keeps waiting.
        ``poll_interval`` is as in wait()."""
        await self._until("reply", lambda: self.awaiting_message or self.status in TERMINAL, poll_interval, timeout)
        out = self.data.get("output")
        return out.get("text") if isinstance(out, dict) else None

    async def send(self, message: str, *, by: str = "") -> "Run":
        """Send the next message. Call it after reply(): the agent must be waiting."""
        self.data = await self._client._request("POST", f"/v1/runs/{self.id}/messages",
                                                json={"message": message, "from": by})
        return self

    async def end(self) -> "Run":
        """End the conversation: the run completes after the current reply."""
        self.data = await self._client._request("POST", f"/v1/runs/{self.id}/end")
        return self

    async def events(self, after: int = 0) -> list[dict[str, Any]]:
        return (await self._client._request("GET", f"/v1/runs/{self.id}/events", params={"after": after}))["data"]

    async def steps(self) -> list[dict[str, Any]]:
        return (await self._client._request("GET", f"/v1/runs/{self.id}/steps"))["data"]


class Runs:
    def __init__(self, client: "Sinuelo"):
        self._c = client

    async def get(self, run_id: str) -> Run:
        """A run by its id, or by the short id the CLI and UI show (like git)."""
        if len(run_id.replace("-", "")) < 32:
            found = (await self._c._request("GET", "/v1/runs", params={"id": run_id, "limit": 2}))["data"]
            if len(found) != 1:
                err = NotFound(404, "not_found", f"{len(found) or 'no'} runs match {run_id!r}")
                err.hint = "use more characters of the id" if found else "`sinuelo runs list` shows recent runs"
                raise err
            return Run(self._c, found[0])
        return Run(self._c, await self._c._request("GET", f"/v1/runs/{run_id}"))

    async def reconcile(self, run_id: str, step: str, outcome: str, output: Any = None, message: str = "") -> Run:
        """Resolve a step in UNKNOWN: outcome "completed" (with output), "failed" or "retry"."""
        body: dict[str, Any] = {"outcome": outcome}
        if output is not None:
            body["output"] = output
        if message:
            body["message"] = message
        return Run(self._c, await self._c._request("POST", f"/v1/runs/{run_id}/steps/{step}/reconcile", json=body))


class Approvals:
    def __init__(self, client: "Sinuelo"):
        self._c = client

    async def list(self, status: str | None = "pending", run_id: str | None = None) -> list[dict[str, Any]]:
        params = {k: v for k, v in {"status": status, "run_id": run_id}.items() if v}
        return (await self._c._request("GET", "/v1/approvals", params=params))["data"]

    async def _decide(self, approval: dict[str, Any] | str, run_id: str | None, decision: str, comment: str, by: str) -> Run:
        if isinstance(approval, dict):
            approval_id, run_id = approval["id"], approval["run_id"]
        else:
            approval_id = approval
            if run_id is None:
                match = [a for a in await self.list(status=None) if a["id"] == approval_id]
                if not match:
                    raise NotFound(404, "not_found", f"approval {approval_id} not found")
                run_id = match[0]["run_id"]
        body = {"decision": decision, "comment": comment, "decided_by": by}
        return Run(self._c, await self._c._request("POST", f"/v1/runs/{run_id}/approvals/{approval_id}", json=body))

    async def approve(self, approval: dict[str, Any] | str, *, run_id: str | None = None, comment: str = "", by: str = "") -> Run:
        return await self._decide(approval, run_id, "approve", comment, by)

    async def reject(self, approval: dict[str, Any] | str, *, run_id: str | None = None, comment: str = "", by: str = "") -> Run:
        return await self._decide(approval, run_id, "reject", comment, by)


DEV_FILE = os.path.join(".sinuelo", "dev.json")


def find_dev_credentials(start: str | None = None) -> tuple[dict[str, Any], str] | None:
    """Find the credentials `sinuelo dev` saved, looking up from ``start`` (cwd)."""
    d = os.path.abspath(start or os.getcwd())
    while True:
        path = os.path.join(d, DEV_FILE)
        if os.path.isfile(path):
            with open(path, encoding="utf-8") as f:
                return json.load(f), path
        parent = os.path.dirname(d)
        if parent == d:
            return None
        d = parent


class Sinuelo:
    """Client for a Sinuelo server.

    Credentials come from, in order: the arguments, SINUELO_API_KEY /
    SINUELO_URL, and the .sinuelo/dev.json that `sinuelo dev` writes (found
    from the current directory upwards). So in local development
    ``Sinuelo()`` just works.
    """

    def __init__(self, api_key: str | None = None, url: str | None = None, timeout: float = 30.0):
        api_key = api_key or os.environ.get("SINUELO_API_KEY")
        url = url or os.environ.get("SINUELO_URL")
        self.credentials_from = "arguments or environment"
        if not api_key:
            found = find_dev_credentials()
            if found:
                dev, path = found
                api_key, url = dev.get("api_key"), url or dev.get("url")
                self.credentials_from = path
        if not api_key:
            raise ConfigError("no Sinuelo API key",
                              "pass api_key=, set SINUELO_API_KEY, or run `sinuelo dev` (it saves one to .sinuelo/dev.json)")
        self.url = (url or "http://localhost:8090").rstrip("/")
        self._api_key, self._timeout = api_key, timeout
        self._held = 0  # requests the server holds, see Run._until
        self._http = self._new_http()
        self.runs = Runs(self)
        self.approvals = Approvals(self)

    def _new_http(self) -> httpx.AsyncClient:
        return httpx.AsyncClient(base_url=self.url, timeout=self._timeout,
                                 headers={"Authorization": f"Bearer {self._api_key}", "User-Agent": "sinuelo-python/0.1"})

    async def aclose(self) -> None:
        await self._http.aclose()

    async def __aenter__(self) -> "Sinuelo":
        return self

    async def __aexit__(self, *exc: Any) -> None:
        await self.aclose()

    # ---- HTTP ----

    def _raise(self, resp: httpx.Response) -> None:
        try:
            err = resp.json()["error"]
            code, msg = err.get("code", "error"), err.get("message", "")
        except Exception:
            code, msg = "error", resp.text
        raise api_error(resp.status_code, code, msg)

    async def _request(self, method: str, path: str, *, json: Any = None, params: Any = None,
                       headers: dict[str, str] | None = None, timeout: float | None = None) -> Any:
        kw: dict[str, Any] = {"params": params, "headers": headers}
        if json is not None:
            kw["json"] = json
        if timeout is not None:
            kw["timeout"] = timeout
        try:
            resp = await self._http.request(method, path, **kw)
        except (httpx.ConnectError, httpx.ConnectTimeout) as e:
            raise ConnectionFailed(self.url, e) from None  # the httpx chain is noise; kept on .cause
        if resp.status_code >= 400:
            self._raise(resp)
        if resp.status_code == 204 or not resp.content:
            return None
        return resp.json()

    # ---- agents & runs ----

    async def register(self, agent: Agent) -> dict[str, Any]:
        """Create or update the agent. Same configuration -> same version."""
        return await self._request("POST", "/v1/agents", json={"name": agent.name, "configuration": agent.configuration()})

    async def run(self, agent: Agent | str, input: str | dict[str, Any], *, idempotency_key: str | None = None,
                  register: bool = True, **limits: Any) -> Run:
        """Start a run. A string input becomes {"message": input}.

        With idempotency_key, calling again returns the same run instead of a new one.
        """
        body: dict[str, Any] = {"input": {"message": input} if isinstance(input, str) else input}
        if isinstance(agent, Agent):
            if register:
                await self.register(agent)
            body["agent_name"] = agent.name
            merged = {**agent.limits(), **{k: v for k, v in limits.items() if v is not None}}
        else:
            body["agent_name"] = agent
            merged = {k: v for k, v in limits.items() if v is not None}
        if merged:
            body["limits"] = merged
        headers = {"Idempotency-Key": idempotency_key} if idempotency_key else None
        return Run(self, await self._request("POST", "/v1/runs", json=body, headers=headers))

    def run_sync(self, agent: Agent | str, input: str | dict[str, Any], *, timeout: float | None = None,
                 **kwargs: Any) -> RunResult:
        """Blocking helper for scripts: start a run and wait for it to end."""

        async def main() -> RunResult:
            client = Sinuelo(api_key=self._api_key, url=self.url, timeout=self._timeout)
            async with client:
                run = await client.run(agent, input, **kwargs)
                return await run.wait(timeout=timeout)

        return asyncio.run(main())

    def serve(self, *agents: Agent, **kwargs: Any) -> None:
        """Blocking: register the agents and run their Python tools until Ctrl+C."""
        from ._console import install
        from .worker import ToolWorker

        install()

        async def main() -> None:
            worker = ToolWorker(self, list(agents), **kwargs)
            await worker.run()

        try:
            asyncio.run(main())
        except KeyboardInterrupt:
            pass  # the worker already said goodbye

    async def serve_async(self, *agents: Agent, **kwargs: Any) -> None:
        from .worker import ToolWorker

        await ToolWorker(self, list(agents), **kwargs).run()
