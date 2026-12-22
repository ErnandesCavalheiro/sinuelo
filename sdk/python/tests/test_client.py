import asyncio
import json

import httpx
import pytest

import sinuelo
from sinuelo.errors import api_error


@pytest.fixture
def no_env(monkeypatch, tmp_path):
    monkeypatch.delenv("SINUELO_API_KEY", raising=False)
    monkeypatch.delenv("SINUELO_URL", raising=False)
    monkeypatch.chdir(tmp_path)
    return tmp_path


def test_finds_dev_credentials_in_a_parent_directory(no_env, monkeypatch):
    (no_env / ".sinuelo").mkdir()
    (no_env / ".sinuelo" / "dev.json").write_text(json.dumps({"url": "http://localhost:9999", "api_key": "sk_dev"}))
    sub = no_env / "app" / "agents"
    sub.mkdir(parents=True)
    monkeypatch.chdir(sub)
    c = sinuelo.Sinuelo()
    assert c.url == "http://localhost:9999"
    assert c._api_key == "sk_dev"
    assert c.credentials_from.endswith("dev.json")


def test_environment_wins_over_dev_file(no_env, monkeypatch):
    (no_env / ".sinuelo").mkdir()
    (no_env / ".sinuelo" / "dev.json").write_text(json.dumps({"url": "http://localhost:9999", "api_key": "sk_dev"}))
    monkeypatch.setenv("SINUELO_API_KEY", "sk_env")
    assert sinuelo.Sinuelo()._api_key == "sk_env"


def test_missing_key_says_what_to_do(no_env):
    with pytest.raises(sinuelo.ConfigError) as e:
        sinuelo.Sinuelo()
    assert "sinuelo dev" in str(e.value)


def test_unreachable_server_is_one_clear_error(no_env):
    async def go():
        async with sinuelo.Sinuelo(api_key="sk", url="http://127.0.0.1:9") as c:
            await c._request("GET", "/v1/runs")

    with pytest.raises(sinuelo.ConnectionFailed) as e:
        asyncio.run(go())
    assert e.value.__cause__ is None and "sinuelo dev" in str(e.value)


def test_api_errors_are_typed():
    assert isinstance(api_error(401, "unauthorized", "bad key"), sinuelo.Unauthorized)
    assert isinstance(api_error(404, "not_found", "no run"), sinuelo.NotFound)
    assert isinstance(api_error(409, "lease_lost", "x"), sinuelo.LeaseLost)
    assert isinstance(api_error(503, "unavailable", "db down"), sinuelo.Unavailable)
    err = api_error(401, "unauthorized", "bad key")
    assert err.code == "unauthorized" and "hint:" in str(err)


@pytest.fixture
def no_sleep(monkeypatch):
    async def sleep(seconds):
        pass

    monkeypatch.setattr("sinuelo.client.asyncio.sleep", sleep)


class EndsAfter:
    """A client whose run completes once ``checks`` status checks were made.
    It answers at once, like a server that does not hold requests."""

    _timeout, _held = 30.0, 0

    def __init__(self, checks: int):
        self.left = checks

    async def _request(self, method, path, **kw):
        self.left -= 1
        return {"id": "r", "status": "RUNNING" if self.left > 0 else "COMPLETED"}


@pytest.mark.parametrize("call, longest", [("wait", 1.0), ("reply", 0.5)])
def test_waiting_checks_often_at_first_and_then_at_the_interval(monkeypatch, call, longest):
    delays = []

    async def sleep(seconds):
        delays.append(seconds)

    monkeypatch.setattr("sinuelo.client.asyncio.sleep", sleep)
    run = sinuelo.client.Run(EndsAfter(30), {"id": "r", "status": "PENDING"})
    asyncio.run(getattr(run, call)())
    assert len(delays) == 29 and delays[0] == 0.05
    assert delays == sorted(delays) and delays[-1] == longest
    # Never much longer than a quarter of the time already waited.
    assert all(d <= 0.05 + sum(delays[:i]) * 0.25 + 1e-9 for i, d in enumerate(delays))


def test_a_short_poll_interval_is_respected(monkeypatch):
    delays = []

    async def sleep(seconds):
        delays.append(seconds)

    monkeypatch.setattr("sinuelo.client.asyncio.sleep", sleep)
    asyncio.run(sinuelo.client.Run(EndsAfter(4), {"id": "r"}).wait(poll_interval=0.01))
    assert delays == [0.01] * 3


class Scripted:
    """Answers each status check with the next status or error."""

    _timeout, _held = 30.0, 0

    def __init__(self, *answers):
        self.answers, self.waits = list(answers), []

    async def _request(self, method, path, **kw):
        self.waits.append((kw.get("params") or {}).get("wait_seconds", 0))
        a = self.answers.pop(0)
        if isinstance(a, Exception):
            raise a
        return {"id": "r", "status": a}


def test_a_held_request_that_drops_is_followed_by_a_plain_one(no_sleep):
    c = Scripted(httpx.RemoteProtocolError("closed"), "RUNNING", "COMPLETED")
    asyncio.run(sinuelo.client.Run(c, {"id": "r"}).wait())
    assert c.waits == [20.0, 0, 20.0] and c._held == 0


def test_a_server_that_is_gone_ends_the_wait(no_sleep):
    c = Scripted(httpx.ReadTimeout("held"), httpx.ReadTimeout("plain"))
    with pytest.raises(httpx.ReadTimeout, match="plain"):
        asyncio.run(sinuelo.client.Run(c, {"id": "r"}).wait())


def test_waits_leave_connections_for_other_calls(no_sleep):
    c = Scripted("RUNNING", "COMPLETED")
    c._held = 50
    asyncio.run(sinuelo.client.Run(c, {"id": "r"}).wait())
    assert c.waits == [0, 0]


def test_wait_does_not_ask_to_be_held_past_its_timeout(no_sleep):
    c = Scripted("COMPLETED")
    asyncio.run(sinuelo.client.Run(c, {"id": "r"}).wait(timeout=3))
    assert 2.9 < c.waits[0] <= 3


def _reply_chunks(connections, headers={"Sinuelo-Deltas": "true"}, run=None):
    """reply_stream() against canned SSE connections; a connection may end in
    an error (True as its second item)."""
    seen = []

    class Body(httpx.AsyncByteStream):
        def __init__(self, frames, drop):
            self.frames, self.drop = frames, drop

        async def __aiter__(self):
            for f in self.frames:
                yield f"data: {json.dumps(f)}\n\n".encode()
            if self.drop:
                raise httpx.RemoteProtocolError("dropped")

    def handler(request):
        if request.headers.get("Accept") != "text/event-stream":
            return httpx.Response(200, json=run or {"id": "r", "status": "WAITING", "suspend_reason": "message",
                                                    "output": {"text": "Hello there"}})
        seen.append((dict(request.url.params), request.headers.get("Last-Event-ID")))
        return httpx.Response(200, headers=headers, stream=Body(*connections.pop(0)))

    async def go():
        c = sinuelo.Sinuelo(api_key="sk", url="http://sinuelo.test")
        c._http = httpx.AsyncClient(base_url=c.url, transport=httpx.MockTransport(handler))
        async with c:
            run = sinuelo.Run(c, {"id": "r", "status": "RUNNING"})
            return [(ch.text, ch.reset) async for ch in run.reply_stream()]

    return asyncio.run(go()), seen


def _delta(text, first=False):
    return {"type": "step.delta", "payload": {"step_key": "llm:1", "text": text, **({"first": True} if first else {})}}


def _event(seq, kind, **payload):
    return {"sequence": seq, "type": kind, "payload": payload}


def test_reply_stream_resets_on_retry_and_completes_the_text():
    chunks, seen = _reply_chunks([([
        _event(1, "RUN_CREATED"), _delta("Hal", first=True),
        {"type": "step.reset", "payload": {"step_key": "llm:1"}},
        _delta("Hello", first=True), _event(2, "AGENT_REPLIED", text="Hello there"),
    ], False)])
    assert chunks == [("Hal", False), ("", True), ("Hello", False), (" there", False)]
    assert seen == [({"deltas": "true", "from": "turn"}, None)]


def test_reply_stream_drops_partial_text_when_the_connection_drops():
    chunks, seen = _reply_chunks([
        ([_event(4, "STEP_STARTED"), _delta("Hel", first=True)], True),
        ([_delta("Hello th", first=True), _event(5, "AGENT_REPLIED", text="Hello there")], False),
    ])
    assert chunks == [("Hel", False), ("", True), ("Hello th", False), ("ere", False)]
    assert seen[1][1] == "4"


def test_reply_stream_replaces_text_that_differs_from_the_journal():
    chunks, _ = _reply_chunks([([_delta("Let me look.", first=True), _event(9, "AGENT_REPLIED", text="Found it")], False)])
    assert chunks == [("Let me look.", False), ("Found it", True)]


def test_reply_stream_without_server_support_gives_the_whole_reply():
    chunks, _ = _reply_chunks([([_event(1, "AGENT_REPLIED", text="an older turn")], False)], headers={})
    assert chunks == [("Hello there", False)]
