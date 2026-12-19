"""Asynchronous Cairn ingestion and Python logging adapter. Standard library only."""
from __future__ import annotations

from collections import deque
from datetime import datetime, timezone
from http.client import HTTPException
from ipaddress import ip_address
import json
import logging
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
    """A log could not be queued or an HTTP batch failed."""


class _EventTooLarge(DeliveryError):
    """Raised before enqueueing, so the handler can omit derived fields."""


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class Client:
    """Call flush() or close() to check delivery. A queue limit raises DeliveryError."""

    def __init__(self, service: str, *, url: str | None = None, token: str | None = None,
                 interval: float = .5, capacity: int = 2048, allow_http: bool = False):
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
        self._closed = False
        self._failure = None
        self._thread = Thread(target=self._run, name="cairn", daemon=True)
        self._thread.start()

    def log(self, message: str, *, level: str = "INFO", trace_id: str = "",
            attributes: dict | None = None, log_id: str | None = None,
            timestamp: datetime | None = None) -> str:
        now = datetime.now(timezone.utc)
        event_id = log_id or f"{int(now.timestamp()*1000)}-{uuid4().hex}"
        event = dict(log_id=event_id, timestamp=(timestamp or now).astimezone(timezone.utc).isoformat(),
                     level=level, service=self._service, message=message,
                     trace_id=trace_id, attributes=attributes or {})
        raw = json.dumps(event, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode() + b"\n"
        if len(raw) > 480 * 1024:
            raise _EventTooLarge("Event exceeds 480 KiB")
        with self._condition:
            if self._closed:
                raise DeliveryError("Client closed")
            if len(self._queue) >= self._capacity or self._queued_bytes + len(raw) > 8 << 20:
                raise DeliveryError("Queue full")
            self._submitted += 1
            self._queued_bytes += len(raw)
            self._queue.append((time.monotonic(), raw))
            self._condition.notify_all()
        return event_id

    def flush(self, timeout: float | None = None):
        with self._condition:
            target = self._target = self._submitted
            self._condition.notify_all()
            if not self._condition.wait_for(lambda: self._delivered >= target, timeout):
                raise TimeoutError("Cairn flush timed out")
            if self._failure:
                failure, self._failure = self._failure, None
                raise failure

    def close(self, timeout: float | None = None):
        with self._condition:
            self._closed = True
            self._condition.notify_all()
        self._thread.join(timeout)
        if self._thread.is_alive():
            raise TimeoutError("Cairn is still draining the queue")
        self.flush(0)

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
            with self._condition:
                self._failure = self._failure or failure
                self._delivered += len(lines)
                self._condition.notify_all()

    def _send(self, data: bytes, count: int):
        key = str(uuid4())
        for attempt in range(4):
            delay = 0.25 * (2**attempt)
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
                    delay = min(30, max(1, int(retry)))
            except (OSError, URLError, HTTPException, json.JSONDecodeError, UnicodeDecodeError):
                pass
            if attempt < 3:
                time.sleep(delay)
        raise DeliveryError("Retry limit reached")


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
                self.client.log(message, attributes=fields, **options)
            except _EventTooLarge:
                if original is None:
                    raise
                self.client.log(message, attributes=original, **options)
        except Exception:
            self.handleError(record)

    def flush(self):
        self.client.flush()
