"""Investigate an existing local Cairn trace with native Ollama calls and an AI read key."""
import argparse
import json
import os
import re
import sys
from urllib.error import HTTPError

import agent_eval as agent
from incident_drills import empty_result, event_rows, fixture_time, is_excerpt
from local_ollama import local_model, loopback_url

STAGES = {
    "original": "Report the original failure only.",
    "recovery": "Report the recovery failure only.",
    "first-attempt": "Report the first failed attempt only.",
    "last-attempt": "Report the final failed attempt only.",
}


def question(trace_id, stage):
    literal = trace_id if re.fullmatch(r"[0-9a-fA-F]{32}", trace_id) else json.dumps(trace_id, ensure_ascii=False)
    base = f"Investigate trace_id {literal}. Identify the failing service and its exact exception message."
    # No event IDs, exception fields, expected diagnoses or fixture data.
    return base + (" " + STAGES[stage] if stage else "")


def diagnostic_fields(data, attrs):
    """Respect literal OTLP keys before nested paths."""
    if attrs:
        for path, value in agent.diagnostic_attributes(attrs):
            if agent.diagnostic_text(path, value):
                yield path, value
    if agent.diagnostic_field(data) and not data.get("truncated"):
        if data.get("value_type") == "object" and data["field"] in ("attributes.error", "attributes.err", "attributes.exception"):
            value = agent.decode_attributes(data["value"])
            path = data["field"] + ".message"
            if value and agent.diagnostic_text(path, value.get("message")):
                yield path, value["message"]
        elif not data.get("value_type") and agent.diagnostic_text(data["field"], data["value"]):
            yield data["field"], data["value"]


def candidates(trace, stage, visible):
    if not stage:
        return visible
    pair = agent.stage_pair(trace, attempts=stage in ("first-attempt", "last-attempt"))
    if not pair:
        return []
    return [pair[0 if stage in ("original", "first-attempt") else 1]]


def record_evidence(trace, row, reads):
    """Require a visible event and check each returned field against its native request."""
    selector = {k: row.get(k) for k in ("log_id", "record_ref")}
    if (agent.pinned_record(trace, selector) != row or not fixture_time(row.get("timestamp"))
            or row.get("source_truncated") or row.get("client_omitted_bytes")):
        return
    structured = []
    messages = []
    for name, args, data in reads:
        if name == "get_trace_detail":
            data = row
            if type(row.get("has_payload")) is not bool:
                continue
            ambiguous = row["log_id"] in (trace.get("payload_log_ids") or [])
            if ambiguous and not row["has_payload"]:
                pair = agent.trace_failures(trace)
                if len(pair) == 2 and row in pair and agent.inline_stage_error(trace, pair, pair.index(row) + 1):
                    ambiguous = False
                    data = {"attributes": row["attributes"]}
            if row["has_payload"] or ambiguous:
                if not agent.only_message_shortened(trace):
                    continue
                # The gateway confirms the other fields are intact. Drop the
                # shortened message entirely, even if it ends on a newline.
                data = {"attributes": row.get("attributes")}
        elif name != "fetch_full_payload" or not agent.pinned_payload(trace, row, args, data):
            continue
        if data.get("source_truncated") or data.get("client_omitted_bytes"):
            continue
        attrs = data.get("attributes")
        if isinstance(attrs, str):
            attrs = agent.decode_attributes(attrs)
        if not isinstance(attrs, dict):
            attrs = {}
        # A whole-record read from an older server may carry only the original
        # ingestion marker. Never treat the end of a clipped body as a final line.
        if "cairn.truncated" in attrs and not (name == "get_trace_detail" and "message" not in data
                                              and agent.only_message_shortened(trace)
                                              and agent.message_only_marker(attrs)):
            continue
        structured.extend((name, field, value) for field, value in diagnostic_fields(data, attrs))
        if row["level"] in ("ERROR", "FATAL", "CRITICAL"):
            message = data.get("message")
            if is_excerpt(message):
                message = message["tail"]
            elif data.get("truncated"):
                continue
            if isinstance(message, str) and "\n" in message.rstrip("\r\n"):
                # A complete final traceback line must start after a visible newline.
                messages.append((name, "message", message.rstrip("\r\n").rsplit("\n", 1)[1]))
    # Never treat a summary, status, masked placeholder or worker warning as an exception.
    yield from structured or messages


QUOTE_REMOVAL = str.maketrans("", "", "\"'‘’“”")


def verify(trace_id, stage, answer, evidence):
    """Check the model's selection against the exact masked results that it received."""
    if not evidence or evidence[0][:2] != ("get_trace_detail", {"trace_id": trace_id}):
        return {"status": "unverified"}
    trace = evidence[0][2]
    result = {"scope_limited": bool(trace.get("scope_limited")),
              "incomplete_trace": bool(trace.get("omitted_rows") or trace.get("trace_omitted")
                                       or trace.get("client_omitted_bytes"))}
    if empty_result(trace):
        return {**result, "status": "no_visible_events"}
    if agent.consistent_trace_id(trace) != trace_id:
        return {**result, "status": "unverified"}
    visible = list(event_rows(trace))
    rows = candidates(trace, stage, visible)
    if stage and not rows:
        return {**result, "status": "unverified", "reason": "stage_unavailable"}
    # The gateway counts returned rows. Only client-side excerpts remove
    # rows from this count. Server-side trace_omitted is separate.
    count, omitted = trace.get("row_count"), trace.get("omitted_rows", 0)
    previews = agent.attribute_previews(trace, visible)
    if (type(count) is not int or type(omitted) is not int or omitted < 0 or count != len(visible) + omitted
            or previews is None or any(visible[i]["log_id"] not in (trace.get("payload_log_ids") or [])
                                       for i in previews)):
        return {**result, "status": "unverified"}
    service, text = answer
    if (answer == ("unknown", "unknown") or not isinstance(service, str) or not service.strip()
            or not isinstance(text, str) or not text.strip() or text.strip() == "[redacted]"):
        return {**result, "status": "unverified"}
    # Keep rejection diagnostics independent of the fixture and never return
    # unverified text. Only compare against evidence eligible for this stage.
    reason = "no_eligible_evidence"
    for row in rows:
        if row.get("level") not in ("ERROR", "CRITICAL", "FATAL", "WARN"):
            continue
        for name, field, value in record_evidence(trace, row, evidence):
            if row.get("service") != service:
                if reason == "no_eligible_evidence":
                    reason = "service_mismatch"
                continue
            if text == value:
                return {**result, "status": "matched", "service": service, "exception": text,
                        "evidence": {"tool": name, "field": field,
                                     **{k: row[k] for k in ("log_id", "record_ref", "timestamp")}}}
            # These comparisons only classify a rejection. Equality above is
            # the sole success path, even for whitespace and punctuation.
            if reason != "quote_mismatch":
                reason = ("quote_mismatch" if text.translate(QUOTE_REMOVAL) == value.translate(QUOTE_REMOVAL)
                          else "exception_mismatch")
    return {**result, "status": "unverified", "reason": reason}


def investigate(base, endpoint, model, reader, trace_id, stage=None, limit=2048):
    evidence = []
    answer, calls, stats = agent.discover(base, endpoint, model, False, True, limit,
        question=question(trace_id, stage), evidence=evidence, reader=reader, pinned_trace=trace_id)
    checked = verify(trace_id, stage, answer, evidence)
    outcome = {"trace_id": trace_id, **checked, "reads": calls, "retries": stats["native_retries"],
               "submitted": stats["native_finish"], "reported_unknown": answer == ("unknown", "unknown")}
    if stats.get("read_attempts", len(calls)) > len(calls):
        outcome["read_attempts"] = stats["read_attempts"]
    if stats.get("stop"):
        outcome["stop"] = stats["stop"]
        # Distinguish a partial lookup from an entire event on a failed run.
        # Never echo arbitrary model-supplied paths, references or payloads.
        if stats["payload_fields"]:
            known = ("message", "attributes", "attributes.exception", *agent.DIAGNOSTIC_PATHS)
            outcome["payload_reads"] = [path if path in known else "whole" if not path else "other"
                                        for path in stats["payload_fields"]]
    return outcome


def main(argv=None):
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("trace_id", help="trace ID from the Cairn console")
    cli.add_argument("--stage", choices=STAGES, help="choose one of two visible failures or retry attempts")
    cli.add_argument("--native-limit", type=int, choices=(400, 2048), default=2048, help="tokens per model turn")
    args = cli.parse_args(argv)
    trace_id = args.trace_id
    if (not trace_id or trace_id in (".", "..") or trace_id != trace_id.strip() or not trace_id.isprintable()
            or len(trace_id.encode()) > 256):
        cli.error("Provide a single printable trace ID of up to 256 bytes.")
    reader = os.getenv("CAIRN_READ_TOKEN", "")
    if not reader or not reader.isascii() or not reader.isprintable() or " " in reader:
        cli.error("Set CAIRN_READ_TOKEN to a scoped AI read key in the environment.")
    try:
        base = loopback_url(os.getenv("CAIRN_URL", "http://127.0.0.1:4318"), "Cairn")
    except ValueError:
        cli.error("CAIRN_URL must be a loopback HTTP origin with an explicit port.")
    model = os.getenv("CAIRN_LOCAL_MODEL", "qwen3:4b")
    try:
        with local_model(model, os.getenv("CAIRN_LOCAL_ENDPOINT")) as endpoint:
            result = investigate(base, endpoint, model, reader, trace_id, args.stage, args.native_limit)
    except agent.ReadUnavailable as exc:
        code = str(exc)
        if code not in ("mcp_transport_timeout", "mcp_busy", "mcp_timeout", "call_limit"):
            code = "read_failed"
        print(f"Cairn read unavailable ({code}). Check local service load.", file=sys.stderr)
        return 2
    except TimeoutError:
        print("Local request timed out.", file=sys.stderr)
        return 2
    except HTTPError as exc:
        exc.close()
        print(f"Local request failed with HTTP {exc.code}. Check the AI read key and local services.", file=sys.stderr)
        return 2
    except (OSError, ValueError, RuntimeError, KeyError, TypeError, IndexError, AttributeError, RecursionError):
        # Never echo upstream bodies, model output, environment values or unverified log text.
        print("Investigation unavailable. Check Cairn, the local Ollama model and the AI read key.", file=sys.stderr)
        return 2
    print(json.dumps(result, ensure_ascii=True))
    return 0 if result["status"] == "matched" else 1


if __name__ == "__main__":
    sys.exit(main())
