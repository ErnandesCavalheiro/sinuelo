from __future__ import annotations


class SinueloError(Exception):
    """Base class for SDK errors."""


class ApiError(SinueloError):
    def __init__(self, status: int, code: str, message: str):
        super().__init__(f"{status} {code}: {message}")
        self.status, self.code, self.message = status, code, message


class LeaseLost(ApiError):
    """The task's lease moved to another worker (or the run ended)."""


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
