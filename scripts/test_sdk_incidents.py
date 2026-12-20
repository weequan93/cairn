"""Verify real Pino, Winston and Go slog errors via the trace command on a disposable server."""
import argparse
from contextlib import nullcontext
import json
import os
import secrets
import subprocess
import tempfile

import incident_drills as field
import investigate
from local_ollama import test_endpoint
from smoke import ROOT, READ, WRITE, server
from test_investigate import NativeOperatorTests
from test_native_integrations import read


# The Go and Node examples send errors from the runtimes and output each
# expected message separately to this parent process, never to the LLM.
FIELDS = {"pino": "err.message", "winston": "err.message", "winston-message": "exception.message",
          "winston-description": "exception.message", "slog": "err", "slog-joined": "err"}


def emit(base):
    traces = {name: secrets.token_hex(16) for name in FIELDS}
    env = {k: v for k, v in os.environ.items() if not k.startswith("CAIRN_")}
    env.update(CAIRN_URL=base, CAIRN_WRITE_TOKEN=WRITE, NO_PROXY="127.0.0.1,localhost")
    env.setdefault("NODE_PATH", str(ROOT / "tests/node_modules"))
    env["PATH"] = str(ROOT / ".tools/go/bin") + os.pathsep + env.get("PATH", "")
    for service, command in (
        ("sdk-node", ["node", "tests/sdk/example.cjs", "--test-incidents", json.dumps(traces)]),
        ("sdk-go", ["go", "run", "-mod=readonly", "./tests/sdk", "--test-incidents", traces["slog"], traces["slog-joined"]]),
    ):
        raw = subprocess.check_output(command, env=env, cwd=ROOT, timeout=60, text=True)
        for line in raw.splitlines():
            outcome = json.loads(line)
            name = outcome["name"]
            assert outcome["trace_id"] == traces.pop(name)
            assert bool(outcome["message"]) and (name in ("slog", "slog-joined")) == (service == "sdk-go")
            yield field.Incident(name, "", [], (service, outcome["message"]), outcome["trace_id"]), outcome.get("type")
    assert not traces


def check_fields(base, case, exception_type):
    args = {"trace_id": case.trace}
    data = read(base, case, "get_trace_detail", **args)
    row, = field.event_rows(data)
    assert row["service"] == case.expected[0] and row["level"] == "ERROR"
    selector = {key: row[key] for key in ("log_id", "record_ref")}
    assert all(selector.values())

    def fetch(path):
        request = dict(selector, field="attributes." + path)
        payload = read(base, case, "fetch_full_payload", **request)
        assert all(payload[k] == v for k, v in request.items()) and payload["service"] == case.expected[0]
        return request, payload

    path = FIELDS[case.name]
    request, payload = fetch(path)
    assert payload["value"] == case.expected[1] and not payload.get("source_truncated")
    if exception_type:
        assert fetch(path.removesuffix("message") + "type")[1]["value"] == exception_type
        path = {"winston-message": "exception", "winston-description": "stack"}.get(case.name, "err.stack")
        stack = fetch(path)[1]["value"]
        assert case.expected[1] in stack
    reads = [("get_trace_detail", args, data), ("fetch_full_payload", request, payload)]
    proof = investigate.verify(case.trace, None, case.expected, reads)
    assert proof["status"] == "matched" and proof["evidence"]["field"] == request["field"]
    assert investigate.verify(case.trace, None, (case.expected[0], case.expected[1] + " "), reads)["status"] == "unverified"
    if case.name == "slog-joined":
        lines = case.expected[1].split("\n")
        assert len(lines) == 2 and all(lines)
        whole = read(base, case, "fetch_full_payload", **selector)
        assert json.loads(whole["attributes"])["err"] == case.expected[1]
        for proof_reads in (reads[:1], reads, [reads[0], ("fetch_full_payload", selector, whole)]):
            assert investigate.verify(case.trace, None, case.expected, proof_reads)["status"] == "matched"
            for fragment in (*lines, " ".join(lines)):
                partial = investigate.verify(case.trace, None, (case.expected[0], fragment), proof_reads)
                assert partial["status"] == "unverified" and "evidence" not in partial
    print("PASS SDK exception", case.name, request["field"], flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--native", action="store_true", help="test the command at both generation limits")
    args = parser.parse_args()
    if not __debug__:
        parser.error("these checks require Python assertions")
    test = NativeOperatorTests()
    test.model = os.environ.get("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
    with test_endpoint(test.model) if args.native else nullcontext() as test.endpoint:
        for limit in ((400, 2048) if args.native else (None,)):
            with tempfile.TemporaryDirectory(prefix="cairn-sdk-") as tmp, server(tmp) as (_, base):
                for case, exception_type in emit(base):
                    check_fields(base, case, exception_type)
                    if args.native:
                        test.check_command(case, base, READ, limit)
    print(f"PASS {len(FIELDS)} SDK incidents" + (f" with {2 * len(FIELDS)} independent native submissions" if args.native else ""))


if __name__ == "__main__":
    main()
