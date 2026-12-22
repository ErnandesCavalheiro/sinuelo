from __future__ import annotations

import inspect
import typing
from dataclasses import dataclass, field
from typing import Any, Callable

from pydantic import TypeAdapter, create_model


@dataclass(frozen=True)
class ToolContext:
    """Passed to tools that declare a parameter annotated with ToolContext."""

    run_id: str
    step_key: str
    idempotency_key: str  # stable across retries: forward it to the systems you call
    attempt: int
    task_id: str


@dataclass
class Tool:
    name: str
    description: str
    input_schema: dict[str, Any]
    fn: Callable[..., Any] | None = None
    idempotent: bool = False
    requires_approval: bool = False
    retry: dict[str, Any] | None = None
    queue: str = "default"
    executor: dict[str, Any] | None = None  # http and mcp tools: run by the Go worker
    _ctx_param: str | None = None
    _args_model: Any = field(default=None, repr=False)

    def config(self) -> dict[str, Any]:
        cfg: dict[str, Any] = {
            "name": self.name,
            "description": self.description,
            "input_schema": self.input_schema,
            "executor": self.executor or {"type": "worker", "queue": self.queue},
            "idempotent": self.idempotent,
        }
        if self.retry:
            cfg["retry"] = self.retry
        if self.requires_approval:
            cfg["requires_approval"] = True
        return cfg

    async def invoke(self, args: dict[str, Any], ctx: ToolContext) -> Any:
        if self.fn is None:
            raise RuntimeError(f"tool {self.name} has no local implementation")
        parsed = self._args_model.model_validate(args or {})
        kwargs = {k: getattr(parsed, k) for k in type(parsed).model_fields}
        if self._ctx_param:
            kwargs[self._ctx_param] = ctx
        result = self.fn(**kwargs)
        if inspect.isawaitable(result):
            result = await result
        return TypeAdapter(Any).dump_python(result, mode="json")


def _build(fn: Callable[..., Any], name: str | None, description: str | None) -> Tool:
    hints = typing.get_type_hints(fn)
    sig = inspect.signature(fn)
    fields: dict[str, Any] = {}
    ctx_param = None
    for pname, p in sig.parameters.items():
        ann = hints.get(pname, Any)
        if ann is ToolContext:
            ctx_param = pname
            continue
        default = ... if p.default is inspect.Parameter.empty else p.default
        fields[pname] = (ann, default)
    model = create_model(f"{fn.__name__}_args", **fields)  # type: ignore[call-overload]
    schema = model.model_json_schema()
    schema.pop("title", None)
    for prop in schema.get("properties", {}).values():
        prop.pop("title", None)
    doc = inspect.getdoc(fn) or ""
    return Tool(
        name=name or fn.__name__,
        description=description or doc.split("\n\n")[0] or fn.__name__,
        input_schema=schema,
        fn=fn,
        _ctx_param=ctx_param,
        _args_model=model,
    )


def tool(
    fn: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    description: str | None = None,
    idempotent: bool = False,
    requires_approval: bool = False,
    retry: dict[str, Any] | None = None,
    queue: str = "default",
):
    """Turn a function into a tool run by Python tool workers.

    The input schema comes from the type hints and the description from the
    docstring. Tools are non-idempotent by default: after an ambiguous failure
    Sinuelo will not call them again blindly.
    """

    def wrap(f: Callable[..., Any]) -> Tool:
        t = _build(f, name, description)
        t.idempotent, t.requires_approval, t.retry, t.queue = idempotent, requires_approval, retry, queue
        return t

    return wrap(fn) if fn is not None else wrap


def http_tool(
    name: str,
    *,
    url: str,
    description: str,
    input_schema: dict[str, Any],
    idempotent: bool = False,
    requires_approval: bool = False,
    headers: dict[str, str] | None = None,
    timeout_ms: int | None = None,
    retry: dict[str, Any] | None = None,
) -> Tool:
    """A tool the Go worker calls directly over HTTP (no Python worker needed).

    Header values like "env:CRM_TOKEN" are read from the Go worker's environment,
    so secrets never travel through runs. The worker must bind each variable to
    the host of the tool in SINUELO_TOOL_ENV ("NAME=host[:port],..."); by
    default no variable is readable.
    """
    executor: dict[str, Any] = {"type": "http", "url": url}
    if headers:
        executor["headers"] = headers
    if timeout_ms:
        executor["timeout_ms"] = timeout_ms
    return Tool(name=name, description=description, input_schema=input_schema, idempotent=idempotent,
                requires_approval=requires_approval, retry=retry, executor=executor)


def sleep_tool(name: str = "sleep", description: str | None = None) -> Tool:
    """Built-in tool that lets the model pause the run (minutes, days).

    The run is parked in the database while it sleeps; no process holds it.
    """
    return Tool(name=name, description=description or "Pause this task for the given number of seconds, then continue.",
                input_schema={"type": "object", "properties": {"seconds": {"type": "number"}}, "required": ["seconds"]},
                idempotent=True, executor={"type": "sleep"})
