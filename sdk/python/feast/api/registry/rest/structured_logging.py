"""Structured JSON logging for the Data Registry.

A per-request event written by ASGI middleware, plus a JSON formatter for every
Python logger (Feast, Uvicorn, third-party) in Data Registry mode.
"""

from __future__ import annotations

import copy
import json
import logging
import os
import re
import sys
import threading
import time
from datetime import datetime, timezone
from typing import Any
from uuid import uuid4

from starlette.datastructures import MutableHeaders
from starlette.types import ASGIApp, Message, Receive, Scope, Send

_REQUEST_ID_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}\Z")
_STDOUT_LOCK = threading.Lock()
# Kubernetes probe path; not user traffic, so not logged (the request metrics skip it too).
_EXCLUDED_PATHS = frozenset({"/healthz"})

LOG_LEVEL_ENV = "DATA_REGISTRY_LOG_LEVEL"
_LEVELS = {
    "DEBUG": logging.DEBUG,
    "INFO": logging.INFO,
    "WARNING": logging.WARNING,
    "WARN": logging.WARNING,
    "ERROR": logging.ERROR,
}
_DEFAULT_LEVEL = logging.INFO
_logger = logging.getLogger(__name__)


def _utc_iso(epoch_seconds: float | None = None) -> str:
    """UTC ISO 8601 timestamp with millisecond precision and a ``Z`` suffix."""
    moment = (
        datetime.now(timezone.utc)
        if epoch_seconds is None
        else datetime.fromtimestamp(epoch_seconds, timezone.utc)
    )
    return moment.isoformat(timespec="milliseconds").replace("+00:00", "Z")


def _service_name() -> str:
    return os.getenv("OTEL_SERVICE_NAME", "feast-data-registry")


class JsonLogFormatter(logging.Formatter):
    """Format a log record as one single-line JSON object.

    Fields: ``timestamp`` (UTC), ``severity``, ``service``, ``logger``,
    ``message`` and, when the record carries an exception, ``exception`` (the
    formatted traceback). JSON encoding keeps newlines, quotes and control
    characters in a message from splitting or forging log lines.
    """

    def format(self, record: logging.LogRecord) -> str:
        try:
            message = record.getMessage()
        except Exception:
            message = str(record.msg)
        event: dict[str, Any] = {
            "timestamp": _utc_iso(record.created),
            "severity": record.levelname,
            "service": _service_name(),
            "logger": record.name,
            "message": message,
        }
        if record.exc_info:
            event["exception"] = self.formatException(record.exc_info)
        elif record.exc_text:
            event["exception"] = record.exc_text
        if record.stack_info:
            event["stack"] = self.formatStack(record.stack_info)
        return json.dumps(event, ensure_ascii=False, separators=(",", ":"))


def _is_console_handler(handler: logging.Handler) -> bool:
    return type(handler) is logging.StreamHandler and handler.stream in (
        sys.stdout,
        sys.stderr,
    )


def configure_json_logging() -> None:
    """Send every Python logger's output through :class:`JsonLogFormatter`.

    Replaces the formatter on the root logger's plain console handlers (the
    ones ``logging.basicConfig`` creates) and adds a stdout handler if there is
    none. Other handlers, such as test capture handlers, are left alone.
    """
    root = logging.getLogger()
    formatter = JsonLogFormatter()
    handlers = [h for h in root.handlers if _is_console_handler(h)]
    for handler in handlers:
        handler.setFormatter(formatter)
    if not root.handlers:
        handler = logging.StreamHandler(sys.stdout)
        handler.setFormatter(formatter)
        root.addHandler(handler)


def _uvicorn_json_log_config() -> dict[str, Any]:
    """Uvicorn's default logging config with its formatters swapped for JSON."""
    from uvicorn.config import LOGGING_CONFIG

    config = copy.deepcopy(LOGGING_CONFIG)
    for name in ("default", "access"):
        config["formatters"][name] = {"()": f"{__name__}.JsonLogFormatter"}
    config["handlers"]["default"]["stream"] = "ext://sys.stdout"
    return config


def configured_log_level(warn: bool = False) -> int:
    """Read ``DATA_REGISTRY_LOG_LEVEL`` (default INFO); invalid values fall back to INFO.

    Only the caller passing ``warn=True`` logs the invalid-value warning, so it
    appears once at startup.
    """
    raw = os.getenv(LOG_LEVEL_ENV, "").strip().upper()
    if not raw:
        return _DEFAULT_LEVEL
    if raw not in _LEVELS:
        if warn:
            _logger.warning(
                "Invalid %s=%r; using INFO. Accepted: %s",
                LOG_LEVEL_ENV,
                raw,
                ", ".join(_LEVELS),
            )
        return _DEFAULT_LEVEL
    return _LEVELS[raw]


def apply_log_level(*extra_loggers: logging.Logger) -> None:
    """Apply ``DATA_REGISTRY_LOG_LEVEL`` to Feast and Uvicorn loggers, if set.

    When unset, the loggers keep the level chosen by ``--log-level`` (the
    FeatureStore CR ``logLevel``); the variable only overrides it when explicit.
    """
    if not os.getenv(LOG_LEVEL_ENV, "").strip():
        return
    level = configured_log_level()
    for lg in (
        logging.getLogger("feast"),
        logging.getLogger("uvicorn"),
        *extra_loggers,
    ):
        lg.setLevel(level)


def uvicorn_log_kwargs() -> dict[str, Any]:
    """Uvicorn settings for Data Registry mode, else ``{}``.

    The structured request event replaces Uvicorn's text access log, so the
    access log is disabled to avoid two records per request. Uvicorn's own
    messages (startup, errors) are formatted as JSON like every other logger.
    """
    if os.getenv("DATA_REGISTRY_ENABLED", "").lower() != "true":
        return {}
    kwargs: dict[str, Any] = {
        "access_log": False,
        "log_config": _uvicorn_json_log_config(),
    }
    if os.getenv(LOG_LEVEL_ENV, "").strip():
        kwargs["log_level"] = logging.getLevelName(configured_log_level()).lower()
    return kwargs


def _request_id(scope: Scope) -> str:
    """Use a safe incoming request ID, or generate one when it is absent."""
    for name, value in scope.get("headers", []):
        if name.lower() == b"x-request-id":
            try:
                candidate = value.decode("ascii")
            except UnicodeDecodeError:
                break  # reject, never "repair", a non-ASCII ID
            if _REQUEST_ID_PATTERN.fullmatch(candidate):
                return candidate
            break
    return uuid4().hex


def _active_trace_fields() -> dict[str, str]:
    """Return the active OpenTelemetry IDs when tracing is installed."""
    try:
        from opentelemetry import trace
    except ImportError:
        return {}

    span_context = trace.get_current_span().get_span_context()
    if not span_context.is_valid:
        return {}
    return {
        "trace_id": f"{span_context.trace_id:032x}",
        "span_id": f"{span_context.span_id:016x}",
    }


def _write_json_line(event: dict[str, Any]) -> None:
    """Write one compact JSON event to stdout without interleaving lines."""
    line = json.dumps(event, ensure_ascii=False, separators=(",", ":"))
    with _STDOUT_LOCK:
        sys.stdout.write(line + "\n")
        sys.stdout.flush()


class DataRegistryRequestLoggingMiddleware:
    """Emit one JSON access event per Data Registry HTTP request.

    Install only for Data Registry deployments. The event contains the request
    path but no request body, response body, query string, or credentials.
    """

    def __init__(self, app: ASGIApp, service_name: str | None = None):
        self.app = app
        # Request events are written straight to stdout, so the Python logger
        # level cannot filter them; compare severity to the configured level.
        self.min_level = configured_log_level(warn=True)
        self.service_name = service_name or _service_name()

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or scope.get("path") in _EXCLUDED_PATHS:
            await self.app(scope, receive, send)
            return

        method = scope.get("method", "UNKNOWN").upper()
        request_id = _request_id(scope)
        started_at = time.perf_counter()
        status_code = 500
        trace_fields: dict[str, str] = {}

        async def send_with_status(message: Message) -> None:
            nonlocal status_code, trace_fields
            if message["type"] == "http.response.start":
                status_code = message["status"]
                trace_fields = _active_trace_fields()
                # Return the ID so callers can quote it when reporting a problem.
                MutableHeaders(scope=message)["X-Request-ID"] = request_id
            await send(message)

        try:
            await self.app(scope, receive, send_with_status)
        finally:
            level = (
                logging.ERROR
                if status_code >= 500
                else logging.WARNING
                if status_code >= 400
                else logging.INFO
            )
            if level >= self.min_level:
                event: dict[str, Any] = {
                    "timestamp": _utc_iso(),
                    "severity": logging.getLevelName(level),
                    "event": "http_request",
                    "service": self.service_name,
                    "method": method,
                    "request_path": scope["path"],
                    "status": status_code,
                    "duration_ms": round((time.perf_counter() - started_at) * 1000, 3),
                    "request_id": request_id,
                }
                event.update(trace_fields or _active_trace_fields())
                try:
                    _write_json_line(event)
                except Exception:
                    # Logging failures must not change the Registry response.
                    pass
