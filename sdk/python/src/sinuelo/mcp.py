"""Tools of an MCP server (Model Context Protocol) as Sinuelo tools.

``mcp_tools`` lists a server's tools once, here, when the agent is defined, so
that the names and schemas are part of the agent's version. The Go worker makes
the calls; this process only needs to be able to list them.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
from typing import Any, Iterable, Mapping
from urllib.parse import parse_qsl, urlsplit

import httpx

from .errors import ConfigError, McpError
from .tools import Tool

_VERSION = "2026-07-28"  # the revision without a handshake
_LEGACY_VERSION = "2025-11-25"  # what initialize asks for
_CLIENT = {"name": "sinuelo", "version": "1"}
_MAX_PAGES = 100
_SECRET_PARAM = re.compile(r"key|token|secret|passw|auth|credential|sig", re.IGNORECASE)


async def mcp_tools(
    url: str,
    *,
    headers: Mapping[str, str] | None = None,
    public_headers: Mapping[str, str] | None = None,
    discovery_headers: Mapping[str, str] | None = None,
    only: Iterable[str] | None = None,
    idempotent: Iterable[str] = (),
    requires_approval: Iterable[str] = (),
    prefix: str = "",
    timeout_ms: int | None = None,
    retry: dict[str, Any] | None = None,
) -> list[Tool]:
    """List the tools of an MCP server (Streamable HTTP) as Sinuelo tools.

    ``headers`` are for secrets. Each value must be ``"env:NAME"``: that text is
    registered with the agent, and the Go worker reads the variable (bind it to
    the server's host in SINUELO_TOOL_ENV). To list the tools, this process
    reads the same variable from its own environment, or takes the value from
    ``discovery_headers``, which is never registered. ``public_headers`` are
    registered as they are, readable by anyone who can read the agent.

    ``only``, ``idempotent`` and ``requires_approval`` take the server's tool
    names. Tools are not idempotent unless listed here: what the server says
    about them (``annotations``) is ignored. ``prefix`` goes before each name,
    to tell two servers apart.
    """
    headers, public = dict(headers or {}), dict(public_headers or {})
    _check_url(url)
    send = {**public, **_resolve(headers), **(discovery_headers or {})}
    if len({k.lower() for k in [*headers, *public]}) != len(headers) + len(public):
        raise ConfigError("a header is in both headers and public_headers")
    for k, v in public.items():
        if v.startswith("env:"):
            raise ConfigError(f"public_headers[{k!r}] reads a variable; put it in headers")

    # Tools that only run as MCP tasks cannot be called by the worker.
    listed = {t["name"]: t for t in await _list_tools(url, send)
              if (t.get("execution") or {}).get("taskSupport") != "required"}
    wanted = {"only": only, "idempotent": idempotent, "requires_approval": requires_approval}
    for arg, names in wanted.items():
        if isinstance(names, str):
            raise ConfigError(f"{arg} takes a list of tool names, not one string")
        wanted[arg] = None if names is None else set(names)
    selected = list(listed) if wanted["only"] is None else [n for n in listed if n in wanted["only"]]
    # A misspelled name must not silently leave a tool without its approval.
    for arg, names in wanted.items():
        missing = sorted((names or set()) - set(selected))
        if missing:
            raise ConfigError(f"{arg}: no such tool {', '.join(missing)}",
                              hint=f"the server has: {', '.join(listed) or 'no tools'}")

    out: dict[str, Tool] = {}
    for original in selected:
        t = listed[original]
        name = _tool_name(prefix + original)
        if name in out:
            other = out[name].executor["tool"]  # type: ignore[index]
            raise ConfigError(f"MCP tools {other!r} and {original!r} are both named {name!r}; leave one out with only")
        schema = dict(t.get("inputSchema") or {})
        schema.pop("$schema", None)
        if schema.setdefault("type", "object") != "object":
            raise ConfigError(f"MCP tool {original!r} takes {schema['type']!r}, not an object; leave it out with only")
        executor: dict[str, Any] = {"type": "mcp", "url": url, "tool": original}
        if headers or public:
            executor["headers"] = {**public, **headers}
        if timeout_ms:
            executor["timeout_ms"] = timeout_ms
        out[name] = Tool(
            name=name,
            description=t.get("description") or t.get("title") or original,
            input_schema=schema,
            idempotent=original in wanted["idempotent"],
            requires_approval=original in wanted["requires_approval"],
            retry=retry,
            executor=executor,
        )
    return list(out.values())


def _check_url(url: str) -> None:
    """The URL is stored with the agent in the clear."""
    parts = urlsplit(url)
    if parts.scheme not in ("http", "https"):
        raise ConfigError("the MCP server url must start with http:// or https://")
    secret = [k for k, _ in parse_qsl(parts.query) if _SECRET_PARAM.search(k)]
    if parts.username or parts.password or secret:
        raise ConfigError("the MCP server url carries a credential, which would be stored with the agent",
                          hint='send it as a header: headers={"Authorization": "env:NAME"}')


def _resolve(headers: Mapping[str, str]) -> dict[str, str]:
    """The values of the env:NAME headers in this process, where it has them."""
    out = {}
    for key, value in headers.items():
        if not value.startswith("env:"):
            # The value is not echoed: it is probably a secret.
            raise ConfigError(f'headers[{key!r}] must be "env:NAME", so that no secret is stored with the agent',
                              hint="a value that is not secret goes in public_headers")
        if os.environ.get(value[4:]):
            out[key] = os.environ[value[4:]]
    return out


def _tool_name(name: str) -> str:
    """A name that Sinuelo and the model providers accept: [a-zA-Z0-9_-]{1,64}."""
    clean = re.sub(r"[^a-zA-Z0-9_-]", "_", name)
    if len(clean) <= 64:
        return clean
    return f"{clean[:55]}_{hashlib.sha256(name.encode()).hexdigest()[:8]}"


class _SessionExpired(Exception):
    pass


class _Server:
    """One session with a server, to list its tools."""

    def __init__(self, http: httpx.AsyncClient, url: str):
        self.http, self.url = http, url
        self.headers: dict[str, str] = {}
        self.modern = False
        self.ids = 0

    async def open(self) -> None:
        res, reply = await self.post("initialize", {
            "protocolVersion": _LEGACY_VERSION, "capabilities": {}, "clientInfo": _CLIENT})
        code = (reply or {}).get("error", {}).get("code")
        # A server without the handshake rejects it.
        if res.status_code in (400, 404, 405) or code in (-32601, -32022):
            self.modern = True
            return
        result = self.result(res, reply)
        self.headers["MCP-Protocol-Version"] = str(result.get("protocolVersion"))
        if session := res.headers.get("Mcp-Session-Id"):
            self.headers["Mcp-Session-Id"] = session
        await self.post("notifications/initialized", None, notification=True)

    async def list_tools(self) -> list[dict[str, Any]]:
        tools: list[dict[str, Any]] = []
        cursor = None
        for _ in range(_MAX_PAGES):
            params: dict[str, Any] = {} if cursor is None else {"cursor": cursor}
            if self.modern:
                params["_meta"] = {"io.modelcontextprotocol/protocolVersion": _VERSION,
                                   "io.modelcontextprotocol/clientCapabilities": {},
                                   "io.modelcontextprotocol/clientInfo": _CLIENT}
            result = self.result(*await self.post("tools/list", params))
            tools += result.get("tools") or []
            cursor = result.get("nextCursor")
            if not cursor:
                return tools
        raise McpError(f"the MCP server's tool list has more than {_MAX_PAGES} pages")

    async def close(self) -> None:
        if "Mcp-Session-Id" in self.headers:
            try:
                await self.http.delete(self.url, headers=self.headers)
            except httpx.HTTPError:
                pass

    async def post(self, method: str, params: Any, notification: bool = False) -> tuple[httpx.Response, dict | None]:
        msg: dict[str, Any] = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        headers = {**self.headers, "Accept": "application/json, text/event-stream"}
        if self.modern:
            headers |= {"MCP-Protocol-Version": _VERSION, "Mcp-Method": method}
        if not notification:
            self.ids += 1
            msg["id"] = self.ids
        async with self.http.stream("POST", self.url, json=msg, headers=headers) as res:
            if res.status_code == 404 and "Mcp-Session-Id" in self.headers:
                raise _SessionExpired
            if not notification and res.is_success and res.headers.get("content-type", "").startswith("text/event-stream"):
                data: list[str] = []
                async for line in res.aiter_lines():
                    if line.startswith("data:"):
                        data.append(line[5:].removeprefix(" "))
                    elif not line and data:
                        reply = _decode("\n".join(data))
                        data = []
                        # Server requests and notifications are skipped.
                        if reply and "method" not in reply and reply.get("id") == msg["id"]:
                            return res, reply
                return res, None
            return res, _decode(await res.aread())

    def result(self, res: httpx.Response, reply: dict | None) -> dict[str, Any]:
        if 300 <= res.status_code < 400:
            raise McpError(f"the MCP server answered {res.status_code}, a redirect; use its final URL")
        if reply and "error" in reply:
            raise McpError(f"the MCP server answered: {reply['error'].get('message')}")
        if not res.is_success:
            hint = "check headers / discovery_headers" if res.status_code in (401, 403) else None
            raise McpError(f"the MCP server answered {res.status_code}", hint=hint)
        if not reply or not isinstance(reply.get("result"), dict):
            raise McpError("the URL did not answer like an MCP server (Streamable HTTP)")
        return reply["result"]


def _decode(raw: str | bytes) -> dict | None:
    try:
        value = json.loads(raw)
    except ValueError:
        return None
    return value if isinstance(value, dict) and ("result" in value or "error" in value or "method" in value) else None


async def _list_tools(url: str, headers: dict[str, str]) -> list[dict[str, Any]]:
    # Redirects are not followed: the headers would go to another server.
    async with httpx.AsyncClient(headers=headers, timeout=30.0) as http:
        for again in (False, True):
            server = _Server(http, url)
            try:
                await server.open()
                tools = await server.list_tools()
                await server.close()
                return tools
            except _SessionExpired:
                if again:
                    raise McpError("the MCP server dropped two sessions in a row") from None
            except httpx.HTTPError as e:
                raise McpError(f"can't reach the MCP server ({type(e).__name__})") from None
    raise AssertionError("unreachable")
