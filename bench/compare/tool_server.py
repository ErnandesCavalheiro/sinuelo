"""The same tools behind HTTP, for Sinuelo's HTTP tool executor."""
import asyncio
import json
import sys

import httpserver
from tools import FUNCTIONS


async def handle(method, path, body):
    req = json.loads(body)
    return 200, await FUNCTIONS[req["tool"]](**req["input"]), None


asyncio.run(httpserver.serve(int(sys.argv[1]), handle))
