import asyncio
import json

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


class EndsAfter:
    """A client whose run completes once ``checks`` status checks were made."""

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
