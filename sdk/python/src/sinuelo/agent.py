from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any

from .tools import Tool


@dataclass
class Agent:
    name: str
    model: str  # "anthropic:claude-opus-5-5", "openai:gpt-4.1", "fake:echo"
    instructions: str = ""
    tools: list[Tool] = field(default_factory=list)
    max_tokens: int | None = None
    effort: str | None = None
    retry: dict[str, Any] | None = None
    # Default limits for runs of this agent; run() can override them.
    max_steps: int | None = None
    max_cost: float | None = None
    max_duration_seconds: int | None = None
    # Keep each run open after a reply: send more with run.send(), end with run.end().
    conversation: bool = False
    # How many tool calls of one model reply may run at once (runtime default: 10).
    # 1 runs them one at a time, in order, for tools that depend on each other.
    max_parallel_tools: int | None = None
    # How long to keep retrying while the model provider is rate limited or
    # overloaded (runtime default: 1 hour, unless `retry` is set; 0 counts
    # those errors against `retry`).
    rate_limit_max_wait_seconds: int | None = None
    extra: dict[str, Any] = field(default_factory=dict)  # passed through to the configuration

    def configuration(self) -> dict[str, Any]:
        cfg: dict[str, Any] = {"model": self.model, **self.extra}
        if self.instructions:
            cfg["instructions"] = self.instructions
        if self.tools:
            cfg["tools"] = [t.config() for t in self.tools]
        if self.max_tokens:
            cfg["max_tokens"] = self.max_tokens
        if self.effort:
            cfg["effort"] = self.effort
        if self.retry:
            cfg["retry"] = self.retry
        if self.conversation:
            cfg["conversation"] = True
        if self.max_parallel_tools is not None:
            cfg["max_parallel_tools"] = self.max_parallel_tools
        if self.rate_limit_max_wait_seconds is not None:
            cfg["rate_limit_max_wait_seconds"] = self.rate_limit_max_wait_seconds
        return cfg

    def limits(self) -> dict[str, Any]:
        out = {"max_steps": self.max_steps, "max_cost": self.max_cost, "max_duration_seconds": self.max_duration_seconds}
        return {k: v for k, v in out.items() if v is not None}

    def local_tools(self) -> dict[str, Tool]:
        return {t.name: t for t in self.tools if t.fn is not None}
