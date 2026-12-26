"""Run Python, Node, Java and Go adapters against a disposable Cairn instance."""
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading

from smoke import ROOT, WRITE, post, server, tool


class LoseAcknowledgement(BaseHTTPRequestHandler):
    """Commit, then lose the receipt three ways before returning an intact response."""

    def log_message(self, *args):
        pass

    def do_POST(self):
        assert self.path == "/ingest/ndjson"
        assert self.headers["Authorization"] == "Bearer " + WRITE
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        key = self.headers.get("Idempotency-Key")
        assert key
        receipt = post(self.server.base, self.path, raw, WRITE,
                       **{"Content-Type": "application/x-ndjson", "Idempotency-Key": key})
        batch, attempts = self.server.seen.get(key, (raw, 0))
        assert attempts < 4 and raw == batch
        self.server.seen[key] = (raw, attempts + 1)
        if attempts == 0:
            assert receipt["accepted"] == len(raw.splitlines())
            self.send_response(503)
            self.send_header("Retry-After", "1")
            body = b'{"code":"RETRY"}'
        else:
            assert not receipt["rejected"]
            assert receipt["duplicates"] == len(raw.splitlines())
            self.send_response(200)
            body = json.dumps(receipt).encode() if attempts == 3 else b'{"accepted":'
        self.send_header("Content-Type", "application/json")
        # First 200 closes early. The next response has a valid HTTP
        # length but truncated JSON (a response interrupted at a proxy).
        self.send_header("Content-Length", str(len(body) + (50 if attempts == 1 else 0)))
        self.end_headers()
        self.wfile.write(body)


def winston_exceptions(base):
    data = tool(base, "get_trace_detail", trace_id="sdk-winston")
    rows = [dict(zip(data["columns"], row)) for row in data["rows"]]
    assert len(rows) == 7
    assert all(row["level"] == "ERROR" and row["service"] == "sdk-node" for row in rows)
    events = {}
    for row in rows:
        record = tool(base, "fetch_full_payload", log_id=row["log_id"], record_ref=row["record_ref"])
        assert "operator@example.invalid" not in json.dumps([row, record])
        events[record["message"]] = json.loads(record["attributes"])
    direct = events["actual failure"]
    assert direct["exception.type"] == "Reported" and direct["exception.message"] == "custom detail"
    assert "actual failure" in direct["exception"]
    nested = events["invalid request"]["error"]
    assert nested["type"] == "TypeError" and nested["message"] == "missing [redacted]"
    assert nested["code"] == "BAD_INPUT" and "missing [redacted]" in nested["stack"]
    assert events["Error: unable to export"]["exception.message"] == "unable to export"
    combined = events["manifest rejected bad checksum"]
    assert combined["exception.message"] == "bad checksum" and combined["exception.type"] == "SyntaxError"
    assert "bad checksum" in combined["stack"] and "exception" not in combined
    assert combined["code"] == "INVALID_SUM"
    assert "hidden detail" not in json.dumps(events["content removed"])
    assert "exception.message" not in events["content removed"]
    assert events["large stack"]["err"] == {"type": "Error", "message": "could not persist"}
    assert events["large input"]["hint"] == "p" * (240 * 1024)
    assert events["large input"]["err"] == {}


def main():
    target = ROOT / "sdk/java/target"
    classpath = os.pathsep.join([str(target / "classes"), str(target / "test-classes"),
                                 (target / "classpath.txt").read_text().strip()])
    expected = {"go direct", "go slog", "python direct", "python logging",
                "node direct", "node pino", "node winston", "java direct", "java logback"}
    with tempfile.TemporaryDirectory() as tmp, server(tmp) as (_, base), \
            ThreadingHTTPServer(("127.0.0.1", 0), LoseAcknowledgement) as proxy:
        proxy.base = base
        proxy.seen = {}
        thread = threading.Thread(target=proxy.serve_forever, daemon=True)
        thread.start()
        env = {k: v for k, v in os.environ.items() if not k.startswith("CAIRN_")}
        env.update(CAIRN_WRITE_TOKEN=WRITE, CAIRN_URL=f"http://127.0.0.1:{proxy.server_port}",
                   PYTHONPATH=str(ROOT / "sdk/python"),
                   NODE_PATH=str(ROOT / "tests/node_modules"), NO_PROXY="localhost,127.0.0.1")
        env["PATH"] = str(ROOT / ".tools/go/bin") + os.pathsep + env.get("PATH", "")
        commands = [
            [sys.executable, "tests/sdk/example.py", "--test-exceptions"],
            ["node", "tests/sdk/example.cjs", "--test-exceptions"],
            ["java", "-cp", classpath, "dev.cairn.Example", "--test-exceptions"],
            ["go", "run", "./tests/sdk"],
            ["java", "-cp", classpath, "dev.cairn.Outage"],
        ]
        try:
            with ThreadPoolExecutor(max_workers=2) as pool:
                tasks = [pool.submit(subprocess.run, cmd, cwd=ROOT, env=env,
                                     timeout=40, check=True) for cmd in commands]
                for task in tasks:
                    task.result()
        finally:
            proxy.shutdown()
            thread.join()
        assert len(proxy.seen) >= 4
        assert all(attempts == 4 for _, attempts in proxy.seen.values())
        result = tool(base, "get_trace_detail", trace_id="sdk-check")
        events = [dict(zip(result["columns"], row)) for row in result["rows"]]
        assert len(events) == len(expected), events
        assert {e["message"] for e in events} == expected
        assert len({e["log_id"] for e in events}) == len(expected)
        for event in events:
            assert event["service"] == "sdk-" + event["message"].split()[0]
            assert json.loads(event["attributes"])["test"] is True, event
        errors = tool(base, "get_trace_detail", trace_id="sdk-errors")
        rows = [dict(zip(errors["columns"], row)) for row in errors["rows"]]
        kinds = {"sdk-python": "builtins.ValueError", "sdk-java": "java.lang.IllegalStateException"}
        assert len(rows) == 8
        assert {(r["service"], r["message"]) for r in rows} == {
            (service, label) for service in kinds for label in ("normal", "custom", "masked", "large")}
        for r in rows:
            def field(path):
                return tool(base, "fetch_full_payload", log_id=r["log_id"], field="attributes." + path)["value"]
            stack = field("exception")
            assert kinds[r["service"]].split(".")[-1] in stack
            if r["message"] == "large":
                assert r["log_id"] in errors["payload_log_ids"]
                assert "x" * (250 * 1024) in stack
            elif r["message"] == "masked":
                assert "operator@example.invalid" not in json.dumps(r) + stack
                assert "no account for [redacted]" in stack
                assert field("exception.message") == "no account for [redacted]"
            elif r["message"] == "normal":
                assert "invalid batch size" in stack
                assert field("exception.type") == kinds[r["service"]]
                assert field("exception.message") == "invalid batch size"
            else:
                assert "original cause" in stack
                assert field("exception.type") == "Reported"
                assert field("exception.message") == "approved summary"
        winston_exceptions(base)
    print("PASS four SDKs, five logging adapters, stable retries after 503, broken body and incomplete JSON")
    print("PASS Python and Logback exception fields, custom values, redaction and 250 KiB stack fallback over MCP")
    print("PASS Winston Error records, nested metadata, custom fields, redaction and size fallback over MCP")


if __name__ == "__main__":
    main()
