"""The smallest keep-alive HTTP/1.1 JSON server the harness needs."""
from __future__ import annotations

import asyncio
import json


async def serve(port: int, handle) -> None:
    async def client(reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
        try:
            while True:
                head = await reader.readuntil(b"\r\n\r\n")
                lines = head.decode("latin-1").split("\r\n")
                method, path, _ = lines[0].split(" ", 2)
                length = 0
                for line in lines[1:]:
                    k, _, v = line.partition(":")
                    if k.lower() == "content-length":
                        length = int(v)
                body = await reader.readexactly(length)
                status, payload, sent = await handle(method, path.split("?")[0], body)
                data = json.dumps(payload).encode()
                writer.write(b"HTTP/1.1 %d X\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s"
                             % (status, len(data), data))
                await writer.drain()
                if sent:
                    sent()
        except (asyncio.IncompleteReadError, ConnectionError):
            pass
        finally:
            writer.close()

    server = await asyncio.start_server(client, "127.0.0.1", port, limit=1 << 24, backlog=512)
    async with server:
        await server.serve_forever()
