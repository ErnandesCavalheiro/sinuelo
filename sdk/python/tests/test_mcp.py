"""mcp_tools against a fake MCP server in this process."""

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from sinuelo import ConfigError, McpError, mcp_tools
from sinuelo.mcp import _tool_name

SCHEMA = {"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
          "properties": {"q": {"type": "string"}}}
PAGES = [
    [{"name": "files.read", "description": "Read a file", "inputSchema": SCHEMA,
      "annotations": {"readOnlyHint": True, "idempotentHint": True}}],
    [{"name": "delete", "title": "Delete it", "inputSchema": {"type": "object"}},
     {"name": "research", "inputSchema": {"type": "object"}, "execution": {"taskSupport": "required"}}],
]


class FakeMCP(BaseHTTPRequestHandler):
    modern = False
    sse = False
    expire = 0  # tools/list requests to answer 404
    log: list = []

    def log_message(self, *a):
        pass

    def send(self, status, body=b"", headers=()):
        self.send_response(status)
        for k, v in headers:
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def reply(self, msg_id, headers=(), **field):
        body = json.dumps({"jsonrpc": "2.0", "id": msg_id, **field})
        kind = "application/json"
        if self.sse:
            kind = "text/event-stream"
            ping = json.dumps({"jsonrpc": "2.0", "id": msg_id, "method": "ping"})
            body = f": hi\r\n\r\ndata: {ping}\r\n\r\nid: 1\ndata: {body}\n\n"
        self.send(200, body.encode(), [("Content-Type", kind), *headers])

    def do_DELETE(self):
        self.log.append(("DELETE", dict(self.headers), {}))
        self.send(200)

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        cls = type(self)
        self.log.append((req["method"], dict(self.headers), req.get("params", {})))
        if self.headers.get("Authorization") != "Bearer real":
            return self.send(401)
        if req["method"] == "initialize":
            if self.modern:
                return self.send(400)
            return self.reply(req["id"], [("Mcp-Session-Id", f"s{len(self.log)}")],
                              result={"protocolVersion": "2025-06-18", "capabilities": {}})
        if req["method"] == "notifications/initialized":
            return self.send(202)
        if cls.expire:
            cls.expire -= 1
            return self.send(404)
        page = int(req["params"].get("cursor", 0))
        more = {"nextCursor": str(page + 1)} if page + 1 < len(PAGES) else {}
        self.reply(req["id"], result={"tools": PAGES[page], **more})


@pytest.fixture
def server(monkeypatch):
    monkeypatch.setenv("MCP_TOKEN", "Bearer real")
    handler = type("Handler", (FakeMCP,), {"log": []})
    s = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=s.serve_forever, daemon=True).start()
    s.url, s.handler = f"http://127.0.0.1:{s.server_port}/mcp", handler
    yield s
    s.shutdown()
    s.server_close()


AUTH = {"Authorization": "env:MCP_TOKEN"}


@pytest.mark.parametrize("modern,sse", [(False, False), (False, True), (True, False), (True, True)])
async def test_lists_every_page(server, modern, sse):
    server.handler.modern, server.handler.sse = modern, sse
    read, delete = await mcp_tools(server.url, headers=AUTH, public_headers={"X-Team": "a"}, prefix="fs_",
                                   requires_approval=["delete"], timeout_ms=5000)
    assert read.config() == {
        "name": "fs_files_read", "description": "Read a file",
        "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}},
        "executor": {"type": "mcp", "url": server.url, "tool": "files.read", "timeout_ms": 5000,
                     "headers": {"X-Team": "a", "Authorization": "env:MCP_TOKEN"}},
        "idempotent": False,  # whatever the server's annotations say
    }
    assert delete.description == "Delete it" and delete.config()["requires_approval"] is True
    assert "Bearer real" not in json.dumps([read.config(), delete.config()])
    methods = [m for m, _, _ in server.handler.log]
    if modern:
        assert methods == ["initialize", "tools/list", "tools/list"]
        _, headers, params = server.handler.log[-1]
        headers = {k.lower(): v for k, v in headers.items()}
        assert headers["mcp-protocol-version"] == "2026-07-28" and headers["mcp-method"] == "tools/list"
        assert params["_meta"]["io.modelcontextprotocol/protocolVersion"] == "2026-07-28"
    else:
        assert methods == ["initialize", "notifications/initialized", "tools/list", "tools/list", "DELETE"]


async def test_expired_session_starts_again(server):
    server.handler.expire = 1
    tools = await mcp_tools(server.url, headers=AUTH, only=["delete"], idempotent=["delete"])
    assert [(t.name, t.idempotent) for t in tools] == [("delete", True)]
    assert [m for m, _, _ in server.handler.log].count("initialize") == 2
    server.handler.expire = 2
    with pytest.raises(McpError, match="two sessions"):
        await mcp_tools(server.url, headers=AUTH)


async def test_discovery_headers_are_not_registered(server, monkeypatch):
    monkeypatch.delenv("MCP_TOKEN")
    with pytest.raises(McpError, match="401"):
        await mcp_tools(server.url, headers=AUTH)
    tools = await mcp_tools(server.url, headers=AUTH, discovery_headers={"Authorization": "Bearer real"})
    assert "Bearer real" not in json.dumps([t.config() for t in tools])


async def test_refuses_what_would_store_a_secret(server):
    for kwargs in [{"headers": {"Authorization": "Bearer real"}}, {"public_headers": {"A": "env:MCP_TOKEN"}},
                   {"headers": AUTH, "public_headers": {"authorization": "x"}}]:
        with pytest.raises(ConfigError) as e:
            await mcp_tools(server.url, **kwargs)
        assert "Bearer real" not in str(e.value)
    for url in ["http://user:pw@host/mcp", "https://host/mcp?apiKey=abc", "ftp://host"]:
        with pytest.raises(ConfigError):
            await mcp_tools(url)
    assert server.handler.log == []


async def test_names_must_exist(server):
    for kwargs in [{"only": ["nope"]}, {"requires_approval": ["Delete"]},
                   {"only": ["delete"], "idempotent": ["files.read"]}, {"requires_approval": "delete"}]:
        with pytest.raises(ConfigError):
            await mcp_tools(server.url, headers=AUTH, **kwargs)


async def test_colliding_names(server, monkeypatch):
    monkeypatch.setattr("sinuelo.mcp._tool_name", lambda _: "same")
    with pytest.raises(ConfigError, match="both named"):
        await mcp_tools(server.url, headers=AUTH)


def test_tool_names():
    # The TypeScript SDK checks the same values.
    assert _tool_name("admin.tools/list é") == "admin_tools_list__"
    assert _tool_name("a" * 64) == "a" * 64
    assert _tool_name("a" * 65) == "a" * 55 + "_635361c4"
