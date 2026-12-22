from __future__ import annotations


class SinueloError(Exception):
    """Base class for SDK errors. ``hint`` says what to do about it, when known."""

    hint: str | None = None

    def __str__(self) -> str:
        msg = super().__str__()
        return f"{msg}\n  hint: {self.hint}" if self.hint else msg


class ConfigError(SinueloError):
    """The client is missing something it needs, such as an API key."""

    def __init__(self, message: str, hint: str | None = None):
        super().__init__(message)
        self.hint = hint


class ConnectionFailed(SinueloError):
    """The Sinuelo server could not be reached."""

    def __init__(self, url: str, cause: Exception):
        super().__init__(f"can't reach Sinuelo at {url} ({type(cause).__name__})")
        self.url, self.cause = url, cause
        self.hint = "is it running? start it locally with `sinuelo dev`; `sinuelo doctor` checks the setup"


class McpError(SinueloError):
    """An MCP server could not be listed (see ``mcp_tools``)."""

    def __init__(self, message: str, hint: str | None = None):
        super().__init__(message)
        self.hint = hint


class ApiError(SinueloError):
    """The server answered with an error. ``code`` is stable; match on it."""

    def __init__(self, status: int, code: str, message: str):
        super().__init__(f"{message} ({status} {code})")
        self.status, self.code, self.message = status, code, message
        self.hint = _HINTS.get(code)


class Unauthorized(ApiError):
    """The API key was rejected."""


class NotFound(ApiError):
    """The run, agent or approval does not exist (for this tenant)."""


class Conflict(ApiError):
    """The request does not fit the current state, e.g. resuming a finished run."""


class Unavailable(ApiError):
    """The server is up but its database is not; safe to retry."""


class LeaseLost(ApiError):
    """The task's lease moved to another worker (or the run ended)."""


_HINTS = {
    "unauthorized": "check SINUELO_API_KEY; `sinuelo dev` writes a working key to .sinuelo/dev.json",
    "unavailable": "the database is unreachable; the server will recover when it is back",
}

_BY_STATUS = {401: Unauthorized, 404: NotFound, 409: Conflict, 503: Unavailable}


def api_error(status: int, code: str, message: str) -> ApiError:
    if code == "lease_lost":
        return LeaseLost(status, code, message)
    return _BY_STATUS.get(status, ApiError)(status, code, message)


class ToolError(SinueloError):
    """Raise from a tool to control how Sinuelo treats the failure.

    kind:
      "permanent"     the call was rejected; the model sees the error and continues
      "not_processed" the call certainly had no effect; always safe to retry
      "ambiguous"     it may have taken effect; retried only if the tool is idempotent,
                      otherwise the run suspends for reconciliation
    Any other exception raised by a tool counts as "ambiguous".
    """

    kind = "ambiguous"

    def __init__(self, message: str, *, code: str = "tool_error", retry_after: float | None = None, kind: str | None = None):
        super().__init__(message)
        self.message, self.code, self.retry_after = message, code, retry_after
        if kind:
            self.kind = kind


class PermanentToolError(ToolError):
    kind = "permanent"


class NotProcessed(ToolError):
    kind = "not_processed"
