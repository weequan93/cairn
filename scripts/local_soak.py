"""Run a repeatable local write/query/restart soak without Docker or Ollama."""
import argparse
import datetime as dt
import json
import os
import secrets
import time
from contextlib import contextmanager
from pathlib import Path
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener

from smoke import post, server

ROOT = Path(__file__).resolve().parents[1]


def timestamp(value):
    return value.isoformat(timespec="milliseconds").replace("+00:00", "Z")


def batch(start, size, now):
    rows = [json.dumps({
            "log_id": f"soak-{index}", "timestamp": timestamp(now),
            "service": ("api", "billing", "queue")[index % 3],
            "level": "ERROR" if index % 29 == 0 else "INFO",
            "trace_id": f"trace-{index % 101}",
            "message": "database timeout" if index % 29 == 0 else f"request {index}",
            "attributes": {"iteration": index, "host": f"node-{index % 7}"},
        }, separators=(",", ":")) for index in range(start, start + size)]
    return ("\n".join(rows) + "\n").encode()


def usage(base, password):
    opener = build_opener(ProxyHandler({}), HTTPCookieProcessor())
    request = Request(base + "/api/v1/login", data=json.dumps({
        "username": "admin", "password": password}).encode(),
        headers={"Content-Type": "application/json"})
    with opener.open(request, timeout=10) as response:
        response.read()
    with opener.open(base + "/api/v1/usage", timeout=10) as response:
        return json.load(response)


def run(duration, batch_size):
    write = secrets.token_hex(24)
    read = secrets.token_hex(24)
    password = secrets.token_hex(32)
    env = {"CAIRN_READ_TOKEN": read, "CAIRN_WRITE_TOKEN": write,
           "CAIRN_ADMIN_PASSWORD": password}
    with __import__("tempfile").TemporaryDirectory(prefix="cairn-soak-") as directory:
        started = time.monotonic()
        sent = 0
        input_bytes = 0
        query_bytes = 0
        network_bytes = 0
        queries = 0
        with server(directory, options=env) as (_, base):
            now = dt.datetime.now(dt.timezone.utc)
            while time.monotonic() - started < duration:
                body = batch(sent, batch_size, now)
                ack = post(base, "/ingest/ndjson", body, write,
                           **{"Content-Type": "application/x-ndjson",
                              "Idempotency-Key": f"soak-{sent}"})
                if ack.get("accepted") != batch_size or ack.get("rejected"):
                    raise RuntimeError(ack)
                sent += batch_size
                input_bytes += len(body)
                network_bytes += len(body)
                result = post(base, "/v1/query", json.dumps({
                    "sql": "SELECT count(*) FROM logs",
                    "time_range": {"from": timestamp(now - dt.timedelta(minutes=5)),
                                   "to": timestamp(now + dt.timedelta(minutes=5))},
                }).encode(), read, **{"Content-Type": "application/json"})
                if result["rows"][0][0] != sent:
                    raise RuntimeError(result)
                query_bytes += int(result.get("scanned_bytes", 0))
                queries += 1
        # Restart and verify the final count from the same private directory.
        with server(directory, options=env) as (_, base):
            result = post(base, "/v1/query", json.dumps({
                "sql": "SELECT count(*) FROM logs",
                "time_range": {"from": timestamp(now - dt.timedelta(minutes=5)),
                               "to": timestamp(now + dt.timedelta(minutes=5))},
            }).encode(), read, **{"Content-Type": "application/json"})
            if result["rows"][0][0] != sent:
                raise RuntimeError("restart lost records")
            stored = usage(base, password)
    elapsed = time.monotonic() - started
    output = {"events": sent, "input_bytes": input_bytes,
              "stored_bytes": stored.get("compressed_bytes", 0),
              "seconds": round(elapsed, 3), "queries": queries,
              "restarted": True, "source": "local soak",
              "workload_bytes": {
                  "write_bytes": input_bytes,
                  "query_bytes": query_bytes,
                  "archive_bytes": stored.get("compressed_bytes", 0),
                  "network_bytes": network_bytes,
                  "backup_bytes": 0,
                  "replica_bytes": 0,
              }}
    print(json.dumps(output, indent=2, sort_keys=True))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seconds", type=float, default=10, choices=tuple(i / 2 for i in range(2, 601)))
    parser.add_argument("--batch-size", type=int, default=100, choices=range(1, 1001))
    args = parser.parse_args()
    run(args.seconds, args.batch_size)
