"""Asynchronous Cairn ingestion and Python logging adapter. Standard library only."""
from __future__ import annotations

from collections import deque
from datetime import datetime, timezone
from http.client import HTTPException
from ipaddress import ip_address
import json
import logging
import math
import os
from threading import Condition, Thread
import time
import traceback
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
from uuid import uuid4

__all__ = ["Client", "CairnHandler", "DeliveryError"]


class DeliveryError(Exception):
    """Logs could not be queued or delivered. Raised by flush() and close()."""


_MAX_WAIT = 30
# While someone waits for a flush, this many failures in a row end the wait.
_FLUSH_TRIES = 4


def _plain(value):
    """Turn what JSON does not know into text or a list."""
    if hasattr(value, "isoformat"):
        return value.isoformat()
    if isinstance(value, (set, frozenset)):
        return list(value)
    if isinstance(value, (bytes, bytearray)):
        return bytes(value).decode("utf-8", "replace")
    try:
        return str(value)
    except Exception:
        return f"<{type(value).__name__}>"


def _clean(value, parents=()):
    """Copy a value without NaN, cycles and keys that are not text."""
    if isinstance(value, float) and not math.isfinite(value):
        return str(value)
    if isinstance(value, (dict, list, tuple, set, frozenset)):
        if id(value) in parents:
            return "<circular>"
        if len(parents) >= 20:
            return "<too deep>"
        parents = (*parents, id(value))
        if isinstance(value, dict):
            return {k if isinstance(k, str) else _plain(k): _clean(v, parents) for k, v in value.items()}
        return [_clean(v, parents) for v in value]
    if value is None or isinstance(value, (str, int, float)):
        return value
    return _plain(value)


def _encode(event):
    options = dict(ensure_ascii=False, separators=(",", ":"), allow_nan=False)
    try:
        text = json.dumps(event, default=_plain, **options)
    except (TypeError, ValueError, RecursionError):
        text = json.dumps(_clean(event), **options)
    return text.encode("utf-8", "replace") + b"\n"


class _EventTooLarge(DeliveryError):
    """Raised before enqueueing, so the handler can omit derived fields."""


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class Client:
    """Call flush() or close() to check delivery.

    While Cairn cannot be reached the queue is kept and sent later. log() does
    not raise when it is full: it returns "", and on_error, flush() and close()
    report the loss. on_error may run in another thread.
    """

    def __init__(self, service: str, *, url: str | None = None, token: str | None = None,
                 interval: float = .5, capacity: int = 2048, allow_http: bool = False,
                 on_error=None):
        url = url or os.environ.get("CAIRN_URL", "http://127.0.0.1:4318")
        parsed = urlsplit(url)
        if (parsed.scheme not in {"http", "https"} or not parsed.hostname or
                parsed.username is not None or parsed.query or parsed.fragment or
                parsed.path not in {"", "/"} or any(c in url for c in "?#\r\n\\")):
            raise ValueError("Provide an HTTP(S) origin")
        try:
            local = ip_address(parsed.hostname).is_loopback
        except ValueError:
            local = parsed.hostname == "localhost"
        if not local and parsed.scheme != "https" and not allow_http:
            raise ValueError("Use HTTPS for a remote endpoint")
        self._token = token or os.environ.get("CAIRN_WRITE_TOKEN")
        if not self._token or not service.strip() or len(service.encode()) > 128:
            raise ValueError("Set the service and write token")
        if not 0 < interval < 3600 or not 1 <= capacity <= 100_000:
            raise ValueError("Invalid capacity or flush interval")
        self._endpoint = url.rstrip("/") + "/ingest/ndjson"
        self._service = service
        self._http = build_opener(_NoRedirect, ProxyHandler({})) if local else build_opener(_NoRedirect)
        self._queue = deque()
        self._interval = interval
        self._capacity = capacity
        self._condition = Condition()
        self._queued_bytes = self._submitted = self._delivered = self._target = 0
        self._misses = self._urgent = 0
        self._closed = self._stopped = False
        self._failure = None
        self._on_error = on_error
        self._thread = Thread(target=self._run, name="cairn", daemon=True)
        self._thread.start()

    def log(self, message: str, **fields) -> str:
        """Queue one log and return its ID, or "" when it could not be queued.

        Fields: level, trace_id, attributes, log_id and timestamp.
        """
        try:
            return self._add(message, **fields)
        except _EventTooLarge as exc:
            self._lost(exc)
            return ""

    def _add(self, message: str, *, level: str = "INFO", trace_id: str = "",
            attributes: dict | None = None, log_id: str | None = None,
            timestamp: datetime | None = None) -> str:
        now = datetime.now(timezone.utc)
        event_id = log_id or f"{int(now.timestamp()*1000)}-{uuid4().hex}"
        event = dict(log_id=event_id, timestamp=(timestamp or now).astimezone(timezone.utc).isoformat(),
                     level=level, service=self._service, message=message,
                     trace_id=trace_id, attributes=attributes or {})
        raw = _encode(event)
        if len(raw) > 480 * 1024:
            raise _EventTooLarge("Event exceeds 480 KiB")
        with self._condition:
            if self._closed:
                raise DeliveryError("Client closed")
            full = len(self._queue) >= self._capacity or self._queued_bytes + len(raw) > 8 << 20
            if not full:
                self._submitted += 1
                self._queued_bytes += len(raw)
                self._queue.append((time.monotonic(), raw))
                self._condition.notify_all()
        if full:
            self._lost(DeliveryError("Queue full"))
            return ""
        return event_id

    def _lost(self, failure):
        with self._condition:
            self._failure = self._failure or failure
        if self._on_error:
            try:
                self._on_error(failure)
            except Exception:
                pass

    def _wait(self, timeout):
        # Holds the condition. Fails after several failed attempts in a row;
        # the logs stay queued.
        deadline = None if timeout is None else time.monotonic() + timeout
        target = self._target = self._submitted
        self._urgent += 1
        self._condition.notify_all()
        delivered, misses = self._delivered, self._misses
        while self._delivered < target:
            left = None if deadline is None else deadline - time.monotonic()
            if left is not None and left <= 0:
                raise TimeoutError("Cairn flush timed out")
            self._condition.wait(left)
            if self._delivered != delivered:
                delivered, misses = self._delivered, self._misses
            elif self._misses - misses >= _FLUSH_TRIES:
                raise DeliveryError(f"Cairn could not be reached, {target - self._delivered} logs are waiting")

    def _report(self):
        failure, self._failure = self._failure, None
        if failure:
            raise failure

    def flush(self, timeout: float | None = None):
        with self._condition:
            self._wait(timeout)
            self._report()

    def close(self, timeout: float | None = None):
        with self._condition:
            self._closed = True
            try:
                self._wait(timeout)
            except DeliveryError as exc:
                self._stopped = True
                left = self._submitted - self._delivered
                self._delivered = self._submitted
                self._queue.clear()
                self._condition.notify_all()
                raise DeliveryError(f"Cairn could not be reached, {left} logs were not sent") from exc
            self._report()

    def __enter__(self):
        return self

    def __exit__(self, *args):
        self.close()

    def _run(self):
        while True:
            with self._condition:
                self._condition.wait_for(lambda: self._queue or self._closed)
                if self._closed and not self._queue:
                    return
                deadline = self._queue[0][0] + self._interval
                self._condition.wait_for(
                    lambda: self._closed or self._target > self._delivered or
                    len(self._queue) >= 200 or self._queued_bytes >= 1 << 20,
                    max(0, deadline - time.monotonic()))
                lines = []
                size = 0
                while self._queue and len(lines) < 200 and size + len(self._queue[0][1]) <= 1 << 20:
                    _, raw = self._queue.popleft()
                    lines.append(raw)
                    size += len(raw)
                self._queued_bytes -= size
            failure = None
            try:
                self._send(b"".join(lines), len(lines))
            except Exception as exc:
                failure = exc if isinstance(exc, DeliveryError) else DeliveryError("Write failed")
            if failure:
                self._lost(failure)
            with self._condition:
                if self._stopped:
                    return
                self._delivered += len(lines)
                self._condition.notify_all()

    def _send(self, data: bytes, count: int):
        # Keeps trying while Cairn cannot be reached: the queue holds what is
        # logged meanwhile. Only a refusal, or close() giving up, ends it.
        key = str(uuid4())
        delay = 0.25
        urgent = self._urgent
        while not self._stopped:
            after = 0
            req = Request(self._endpoint, data=data, headers={
                "Authorization": "Bearer " + self._token,
                "Idempotency-Key": key,
                "Content-Type": "application/x-ndjson"})
            try:
                with self._http.open(req, timeout=10) as response:
                    ack = json.loads(response.read(65536))
                if ack["rejected"] or ack["accepted"] + ack["duplicates"] != count:
                    raise DeliveryError("Incomplete batch acknowledgement")
                if ack.get("truncated"):
                    raise DeliveryError("Server truncated fields in accepted records")
                return
            except HTTPError as exc:
                exc.close()
                if exc.code not in (408, 429) and exc.code < 500:
                    raise DeliveryError(f"HTTP {exc.code} from Cairn") from None
                retry = exc.headers.get("Retry-After", "")
                if retry.isdigit():
                    after = min(30, int(retry))
            except (OSError, URLError, HTTPException, json.JSONDecodeError, UnicodeDecodeError):
                pass
            with self._condition:
                self._misses += 1
                self._condition.notify_all()
                self._condition.wait_for(lambda: self._stopped or self._urgent != urgent, max(delay, after))
                hurried, urgent = self._urgent != urgent, self._urgent
            delay = 0.25 if hurried else min(delay * 2, _MAX_WAIT)


class CairnHandler(logging.Handler):
    """Attach to a logger. The caller owns and closes the shared Client."""

    def __init__(self, client: Client, level=logging.NOTSET):
        super().__init__(level)
        self.client = client

    def emit(self, record: logging.LogRecord):
        try:
            fields = {**getattr(record, "attributes", {}), "logger": record.name}
            original = None
            if record.exc_info and record.exc_info[1] is not None:
                error = record.exc_info[1]
                fields["exception"] = "".join(traceback.format_exception(*record.exc_info))
                # Keep the full traceback for humans and expose the exception
                # as individual fields for a bounded MCP read.
                original = fields.copy()
                cls = type(error)
                fields.setdefault("exception.type", f"{cls.__module__}.{cls.__qualname__}")
                if "exception.message" not in fields:
                    try:
                        fields["exception.message"] = str(error)
                    except Exception:
                        # Some exceptions cannot render themselves. The traceback
                        # above still carries Python's formatting fallback.
                        pass
            message = record.getMessage()
            options = dict(level=record.levelname, timestamp=datetime.fromtimestamp(record.created, timezone.utc),
                           trace_id=getattr(record, "trace_id", ""))
            try:
                self.client._add(message, attributes=fields, **options)
            except _EventTooLarge:
                if original is None:
                    raise
                self.client._add(message, attributes=original, **options)
        except Exception:
            self.handleError(record)

    def flush(self):
        self.client.flush()
