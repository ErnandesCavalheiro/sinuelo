"""Readable worker output for people; plain logging records for machines.

`Sinuelo.serve()` installs this handler only when the application has not
configured logging itself, so it never fights a user's own setup.
"""

from __future__ import annotations

import logging
import os
import sys
import time

_ASCII = str.maketrans({"✓": "+", "✗": "x", "▶": ">", "·": "-", "…": "..."})
_TONES = {"ok": "32", "bad": "31", "warn": "33", "info": "36", "muted": "2"}


def _color() -> bool:
    if os.environ.get("NO_COLOR"):
        return False
    return hasattr(sys.stderr, "isatty") and sys.stderr.isatty()


class ConsoleHandler(logging.Handler):
    """Renders the worker's records as `time  run  subject  symbol msg · detail`."""

    def __init__(self) -> None:
        super().__init__()
        self.color = _color()
        if self.color and os.name == "nt":
            os.system("")  # turns on ANSI escapes in the Windows console

    def paint(self, code: str, s: str) -> str:
        return f"\033[{code}m{s}\033[0m" if self.color and code else s

    def emit(self, record: logging.LogRecord) -> None:
        try:
            ts = self.paint("2", time.strftime("%H:%M:%S", time.localtime(record.created)))
            run = getattr(record, "run", None)
            subject = getattr(record, "subject", None)
            symbol = getattr(record, "symbol", None)
            tone = getattr(record, "tone", None)
            detail = getattr(record, "detail", None)
            msg = record.getMessage()
            if getattr(record, "plain", False):
                line = msg if not msg.startswith("  ") else self.paint("2", msg[:11]) + msg[11:]
                if msg.startswith("sinuelo "):
                    line = "\n" + self.paint("1", msg)
            elif run and subject:
                line = f"{ts}  {self.paint('35', run[-8:])}  {subject:<22} "
                line += self.paint(_TONES.get(tone or "", ""), f"{symbol or '·'} {msg}")
                if detail:
                    line += self.paint("2", f" · {detail}")
            else:
                level = {logging.WARNING: self.paint("33", "warn"), logging.ERROR: self.paint("31", "error")}.get(
                    record.levelno, self.paint("2", "info"))
                line = f"{ts}  {level}  {msg}"
            if record.exc_info and record.levelno >= logging.ERROR:
                line += "\n" + self.paint("2", "".join(logging.Formatter().formatException(record.exc_info)))
            enc = getattr(sys.stderr, "encoding", None) or "utf-8"
            try:
                line.encode(enc)
            except UnicodeEncodeError:  # e.g. a cp1252 console or redirected output
                line = line.translate(_ASCII).encode(enc, "replace").decode(enc)
            print(line, file=sys.stderr, flush=True)
        except Exception:
            self.handleError(record)


def install() -> None:
    """Attach the console handler unless the app already configured logging."""
    root = logging.getLogger()
    log = logging.getLogger("sinuelo")
    if root.handlers or log.handlers:
        return
    log.addHandler(ConsoleHandler())
    log.setLevel(os.environ.get("SINUELO_LOG_LEVEL", "INFO").upper())
    log.propagate = False


def human_duration(seconds: float) -> str:
    if seconds < 1:
        return f"{seconds * 1000:.0f}ms"
    if seconds < 60:
        return f"{seconds:.1f}s"
    return f"{int(seconds // 60)}m{int(seconds % 60):02d}s"
