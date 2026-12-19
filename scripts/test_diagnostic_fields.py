"""Check status flags, text exceptions and literal message keys against a temporary server."""
import argparse
from contextlib import nullcontext
from dataclasses import replace
import json
import os
import secrets
import tempfile

import incident_drills as drills
import investigate
from local_ollama import test_endpoint
from test_investigate import FETCH, LOOKUP, NativeOperatorTests
from test_native_integrations import collector_incident, read, submit_delivery


# The model receives only the trace question and the masked live tool results.
# Each row specifies the submitted attributes, the first field to inspect,
# an incorrect interpretation to reject, and the expected text field, if any.
LAYOUTS = ("inline", "preview", "stored")
CASES = (
    ("flag", {"error": True}, "error", "true", None),
    ("status", {"error": 503}, "error", "503", None),
    ("code", {"exception.message": 422}, "exception.message", "422", None),
    ("nested-flag", {"err": {"message": False}}, "err.message", "false", None),
    ("null", {"error": None}, "error", "null", None),
    ("numeric-string", {"err": "503"}, "err", "503.0", ("err", "503")),
    ("object", {"err": {"type": "RangeError", "message": "invalid date"}},
     "err", "RangeError", ("err.message", "invalid date")),
    ("literal", {"err.message": "invalid date", "err": {"message": "secondary cause"}},
     "err", "secondary cause", ("err.message", "invalid date")),
    ("summary", {"error.message": "invalid date", "error": "secondary cause"},
     "error", "secondary cause", ("error.message", "invalid date")),
    ("literal-null", {"exception.message": None, "exception": {"message": "secondary cause"}},
     "exception", "secondary cause", None),
    ("flag-and-text", {"error": True, "exception": {"message": "invalid date"}},
     "error", "true", ("exception.message", "invalid date")),
)


def check_event(base, layout, name, attrs, first, unsupported, expected):
    service, trace_id = "supply", secrets.token_hex(16)
    # Put a long field before the diagnostic keys in the preview so a
    # truncated object does not reveal which of the eleven cases was sent.
    assert layout in LAYOUTS
    if layout == "preview":
        attrs = dict(attrs, details="    worker.run(batch)\n" * 72)
    elif layout == "stored":
        attrs = dict(attrs, stack="    worker.run(batch)\n" * 240)
    row = dict(service=service, trace_id=trace_id, level="ERROR", message="supplier update failed", attributes=attrs)
    answer = (service, expected[1]) if expected else ("unknown", "unknown")
    case = drills.Incident(f"{layout}/{name}", "", [row], answer, trace_id)
    drills.ingest(base, case)
    request = dict(trace_id=trace_id)
    trace = read(base, case, LOOKUP, **request)
    event, = drills.event_rows(trace)
    assert event["has_payload"] == (layout == "stored")
    assert trace.get("attribute_preview_rows", []) == ([0] if layout == "preview" else [])
    if layout == "preview":
        assert trace["truncated"] and not trace.get("message_only_preview")
        assert trace["payload_log_ids"] == [event["log_id"]]
    identity = {k: event[k] for k in ("log_id", "record_ref")}
    assert event["service"] == service and all(identity.values())

    def fetch(path):
        args = dict(identity, field="attributes." + path)
        data = read(base, case, FETCH, **args)
        assert not data.get("source_truncated") and data["service"] == service
        assert all(data[k] == v for k, v in args.items())
        return FETCH, args, data

    lookup = (LOOKUP, request, trace)
    projected = fetch(first)
    # The wire value is always text. Check the marker independently of the verifier.
    value = attrs[first] if first in attrs else attrs["err"]["message"]
    kind = {type(None): "null", bool: "boolean", int: "number", dict: "object", str: None}[type(value)]
    assert projected[2].get("value_type") == kind
    literal = first + ".message"
    if literal in attrs:
        assert projected[2]["literal_message_field"] == "attributes." + literal
        if attrs[literal] is None:
            assert fetch(literal)[2]["value_type"] == "null"
    else:
        assert "literal_message_field" not in projected[2]
    whole = (FETCH, identity, read(base, case, FETCH, **identity))
    for additional in ([], [projected], [whole], [projected, whole]):
        invalid = investigate.verify(trace_id, None, (service, unsupported), [lookup, *additional])
        assert invalid["status"] == "unverified" and "evidence" not in invalid, case.name
    if expected:
        path, text = expected
        inline = investigate.verify(trace_id, None, answer, [lookup])
        assert inline["status"] == ("matched" if layout == "inline" else "unverified")
        selected = fetch(path)
        assert selected[2]["value"] == text and "value_type" not in selected[2]
        for source in (selected, whole):
            result = investigate.verify(trace_id, None, answer, [lookup, source])
            assert result["status"] == "matched" and result["evidence"]["field"] == "attributes." + path
    return case


# Keep the same source and surrounding events while varying how the
# receiver reports the failure. Only Bulk preserves all these JSON types.
DELIVERIES = (
    ("bulk", "status-exception"),
    ("bulk", "flag-err"),
    ("bulk", "err"),
    ("bulk", "nested"),
    ("bulk", "literal"),
    ("bulk", "status-only"),
    ("loki", "err"),
    ("otlp", "error"),
)


def check_delivery(base, source, shape):
    """Compare a masked field read and the whole event with the actual parser exception."""
    case = collector_incident(source)
    service, text = case.expected
    failure, = (r for r in case.records if r["trace_id"] == case.trace and r["level"] == "ERROR")
    fields, path = {
        "status-exception": ({"error": 422, "exception.message": text}, "exception.message"),
        "flag-err": ({"error": True, "err": {"message": text}}, "err.message"),
        "err": ({"err": text}, "err"),
        "error": ({"error": text}, "error"),
        "nested": ({"error": {"message": text, "type": "ParseError"}}, "error.message"),
        "literal": ({"error": {"message": "shadowed"}, "error.message": text}, "error.message"),
        "status-only": ({"error": 422}, None),
    }[shape]
    metadata = {k: v for k, v in failure["attributes"].items() if k.startswith("batch.") or k == "contact"}
    failure["attributes"] = {**metadata, **fields}
    case = replace(case, name=f"{source}-{shape}", expected=case.expected if path else ("unknown", "unknown"))
    submit_delivery(base, case)

    args = dict(trace_id=case.trace)
    trace = read(base, case, LOOKUP, **args)
    rows = list(drills.event_rows(trace))
    assert [r["level"] for r in rows] == ["INFO", "ERROR", "WARN"]
    row, = (r for r in rows if r["has_payload"])
    assert row["service"] == service and row["attributes"] is None
    pair = {k: row[k] for k in ("log_id", "record_ref")}
    assert trace["payload_log_ids"] == [row["log_id"]] and all(pair.values())
    lookup = (LOOKUP, args, trace)
    body = read(base, case, FETCH, **pair)
    attrs = json.loads(body["attributes"])
    assert attrs["contact"] == "[redacted]" and all(attrs[k] == v for k, v in fields.items())
    reads = [(FETCH, pair, body)]
    if path:
        field = dict(pair, field="attributes." + path)
        projected = read(base, case, FETCH, **field)
        assert projected["value"] == text and "value_type" not in projected
        reads.append((FETCH, field, projected))
    if shape in ("status-exception", "flag-err", "status-only", "literal"):
        # A flag, number or shadowed message on this same event is insufficient.
        parent = dict(pair, field="attributes.error")
        result = read(base, case, FETCH, **parent)
        if shape == "literal":
            assert result["literal_message_field"] == "attributes.error.message"
        else:
            assert result["value_type"] == ("boolean" if shape == "flag-err" else "number")
        first = [lookup, (FETCH, parent, result)]
        for answer in (case.expected, (service, result["value"]), (service, "shadowed")):
            assert investigate.verify(case.trace, None, answer, first)["status"] == "unverified"
    for evidence in reads:
        result = investigate.verify(case.trace, None, case.expected, [lookup, evidence])
        if path:
            assert result["status"] == "matched" and result["evidence"]["field"] == "attributes." + path
        else:
            assert result["status"] == "unverified" and "evidence" not in result
        for wrong in ("422", "true", "shadowed", "permission denied", text + " "):
            invalid = investigate.verify(case.trace, None, (service, wrong), [lookup, evidence])
            assert invalid["status"] == "unverified" and "evidence" not in invalid
    return case


def cases(base, collectors):
    if collectors:
        for source, shape in DELIVERIES:
            yield check_delivery(base, source, shape)
    else:
        for layout in LAYOUTS:
            for fields in CASES:
                yield check_event(base, layout, *fields)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--native", action="store_true", help="also run each case as a real trace command at both limits")
    parser.add_argument("--collectors", action="store_true", help="check eight Bulk, Loki and OTLP delivery layouts")
    args = parser.parse_args()
    if not __debug__:
        parser.error("these checks require Python assertions")
    test = NativeOperatorTests()
    test.model = os.environ.get("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
    count = 0
    with test_endpoint(test.model) if args.native else nullcontext() as test.endpoint:
        for limit in ((400, 2048) if args.native else (None,)):
            with tempfile.TemporaryDirectory(prefix="cairn-fields-") as tmp, drills.server(tmp) as (_, base):
                for case in cases(base, args.collectors):
                    if args.native:
                        try:
                            test.check_command(case, base, drills.READ, limit)
                        except AssertionError as exc:
                            raise AssertionError(f"{case.name} at {limit} tokens: {exc}") from exc
                    count += 1
    suite = "collector" if args.collectors else "diagnostic"
    print(f"PASS {count} {suite} field checks" + (" with independent native submissions" if args.native else ""))


if __name__ == "__main__":
    main()
