"""Run a local incident drill against a freshly built ./cairn. Python 3.10+."""

from collections import deque
from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import secrets
import sqlite3
import subprocess
from tempfile import TemporaryDirectory
import time
import sys
import threading
from urllib.request import Request

from local_ollama import local_http

ROOT = Path(__file__).resolve().parents[1]
READ = secrets.token_hex(24)
WRITE = secrets.token_hex(24)


@contextmanager
def server(directory, *, options=None):
    env = {key: value for key, value in os.environ.items() if not key.startswith("CAIRN_")}
    env.update(CAIRN_READ_TOKEN=READ, CAIRN_WRITE_TOKEN=WRITE)
    env.update(options or {})
    with subprocess.Popen(
        [ROOT / "cairn", "-port", "0", "-data", directory],
        env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
    ) as process:
        try:
            first = process.stdout.readline()
            if not first:
                error = process.stderr.read().strip()
                detail = f": {error}" if error else ""
                raise RuntimeError(f"Cairn exited before reporting its address (status {process.poll()}){detail}")
            try:
                info = json.loads(first)
            except json.JSONDecodeError as exc:
                error = process.stderr.read().strip()
                detail = f": {error}" if error else ""
                raise RuntimeError(f"Invalid JSON in the Cairn startup message{detail}") from exc
            if not isinstance(info, dict) or not info.get("address"):
                error = process.stderr.read().strip()
                detail = ": " + (error or first.strip()) if (error or first.strip()) else ""
                raise RuntimeError(f"Missing address in the Cairn startup message{detail}")
            recent = deque(maxlen=12)
            def capture():
                for line in process.stdout:
                    recent.append(line)
            drain = threading.Thread(target=capture, daemon=True)
            drain.start()
            try:
                yield process, "http://" + info["address"]
            except BaseException:
                print("".join(recent), file=sys.stderr)
                raise
        finally:
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=10)
            if "drain" in locals():
                drain.join(timeout=1)


def post(base, path, body, key, **headers):
    req = Request(base + path, data=body, headers={
        "Authorization": "Bearer " + key,
        "Accept": "application/json, text/event-stream",
        **headers,
    })
    # Ingestion can be waiting for a durable commit under load. Allow
    # the server's write deadline, never replay an ambiguous write.
    timeout = 45 if path in ("/ingest/ndjson", "/v1/logs", "/_bulk") else 10
    with local_http().open(req, timeout=timeout) as response:
        return json.load(response)


def tool(base, name, **args):
    rpc = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
           "params": {"name": name, "arguments": args}}
    result = post(base, "/mcp", json.dumps(rpc).encode(), READ,
                  **{"Content-Type": "application/json"})["result"]
    if result.get("isError"):
        raise RuntimeError(result)
    data = json.loads(result["content"][0]["text"])["untrusted_log_data"]
    print("  ", name, "ok")
    return data


def incident():
    # Run a newer application query against an older local schema.
    with closing(sqlite3.connect(":memory:")) as db:
        db.execute("CREATE TABLE orders (id INTEGER PRIMARY KEY)")
        try:
            db.execute("SELECT shipment_status FROM orders")
        except sqlite3.OperationalError as error:
            diagnostic = str(error)
        else:
            raise AssertionError("expected a schema mismatch")
    rows = [
        dict(service="gateway", trace_id="other", level="INFO", message="health check"),
        dict(service="orders", trace_id="request-7", level="WARN",
             message="order lookup failed", log_id="db-event",
             attributes={"context": "x" * 5000, "error": diagnostic}),
        dict(service="gateway", trace_id="request-7", level="ERROR", message="HTTP 500"),
    ]
    return "\n".join(map(json.dumps, rows)).encode(), diagnostic


def main():
    body, expected = incident()
    headers = {"Content-Type": "application/x-ndjson", "Idempotency-Key": "drill"}
    with TemporaryDirectory(prefix="cairn-smoke-") as directory:
        with server(directory) as (process, base):
            start = time.monotonic()
            ack = post(base, "/ingest/ndjson", body, WRITE, **headers)
            assert ack["accepted"] == 3, ack
            schema = tool(base, "get_log_schema")
            assert set(schema["services"]) == {"gateway", "orders"}, schema
            print(f"Write through first MCP read took {time.monotonic() - start:.3f}s")
            process.kill()
            process.wait()
        with server(directory) as (_, base):
            retry = post(base, "/ingest/ndjson", body, WRITE, **headers)
            assert retry["duplicates"] == 3, retry
            window = tool(base, "get_log_schema")["time_range"]
            errors = tool(base, "query_logs", time_range=window,
                          sql="SELECT trace_id, count(*) FROM logs WHERE level='ERROR' GROUP BY 1")
            assert errors["row_count"] == 1 and errors["rows"][0][1] == 1, errors
            trace = tool(base, "get_trace_detail", trace_id=errors["rows"][0][0])
            events = [dict(zip(trace["columns"], row)) for row in trace["rows"]]
            assert len(events) == 2 and trace["truncated"], events
            assert trace["payload_log_ids"] == ["db-event"], trace
            event = next(e for e in events if e["has_payload"])
            payload = tool(base, "fetch_full_payload", log_id=event["log_id"], field="attributes")
            cause = json.loads(payload["attributes"])["error"]
            assert cause == expected, cause
            focus = tool(base, "fetch_full_payload", log_id=event["log_id"], field="attributes.error")
            assert focus["value"] == expected and "context" not in focus, focus
            print("Recovered the SQLite diagnostic after a forced restart:", cause)


if __name__ == "__main__":
    main()
