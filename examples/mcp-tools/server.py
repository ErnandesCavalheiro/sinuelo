"""A minimal MCP server (Streamable HTTP, standard library only) for the example.

Any MCP server works in its place. It has the handshake of the 2025 revisions,
one tool that reads and one that moves money.
"""

import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ORDERS = {"A-1001": {"customer": "Carla Souza", "total": 129.90, "status": "delivered damaged"}}
REFUNDS: dict[str, str] = {}  # idempotency key -> receipt

TOOLS = [
    {"name": "orders.get", "description": "Look up an order.",
     "inputSchema": {"type": "object", "properties": {"order_id": {"type": "string"}}, "required": ["order_id"]}},
    {"name": "orders.refund", "description": "Refund an order.",
     "inputSchema": {"type": "object", "properties": {"order_id": {"type": "string"}}, "required": ["order_id"]}},
]


def call(name: str, args: dict, key: str) -> dict:
    order = ORDERS.get(args.get("order_id", ""))
    if order is None:
        # A tool error is an answer: the model reads it and carries on.
        return {"isError": True, "content": [{"type": "text", "text": "no such order"}]}
    if name == "orders.get":
        return {"content": [{"type": "text", "text": json.dumps(order)}], "structuredContent": order}
    if key not in REFUNDS:  # the same key is the same call: pay once
        REFUNDS[key] = f"refunded {order['total']:.2f} for {args['order_id']}"
        print(f"  [mcp server] {REFUNDS[key]}")
    return {"content": [{"type": "text", "text": REFUNDS[key]}]}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        msg = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        method, params = msg.get("method"), msg.get("params") or {}
        if "id" not in msg:  # a notification
            return self.answer(202)
        if method == "initialize":
            result = {"protocolVersion": "2025-11-25", "capabilities": {"tools": {}},
                      "serverInfo": {"name": "orders", "version": "1"}}
        elif method == "tools/list":
            result = {"tools": TOOLS}
        elif method == "tools/call":
            key = params.get("_meta", {}).get("sinuelo/idempotencyKey", "")
            result = call(params["name"], params.get("arguments", {}), key)
        else:
            return self.answer(200, {"jsonrpc": "2.0", "id": msg["id"],
                                     "error": {"code": -32601, "message": "method not found"}})
        self.answer(200, {"jsonrpc": "2.0", "id": msg["id"], "result": result})

    def answer(self, status: int, body: dict | None = None):
        data = json.dumps(body).encode() if body else b""
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


def serve(port: int) -> ThreadingHTTPServer:
    return ThreadingHTTPServer(("127.0.0.1", port), Handler)


if __name__ == "__main__":
    serve(8765).serve_forever()
