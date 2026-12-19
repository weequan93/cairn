"""Ask about both stages of a failure and its unsuccessful recovery, using one trace per pair.

Run from source with make incident-chains, or make native-chains for local Ollama.
Each question starts a fresh conversation. All writes go to disposable test servers.
"""
import argparse
from contextlib import closing, nullcontext
import csv
from dataclasses import replace
from datetime import datetime, timedelta, timezone
import json
import logging
import os
import secrets
import sqlite3
import tempfile
import zipfile

import agent_eval as agent
import incident_drills as drills
from local_ollama import test_endpoint
from smoke import READ, server
from test_native_integrations import Runner, read


CASES = ("quota", "fallback", "retry", "handoff", "shared", "collision", "refresh")


def quota_errors():
    # Bound a private in-memory SQLite database, never the host's filesystem.
    with closing(sqlite3.connect(":memory:")) as db:
        db.executescript("""
            PRAGMA page_size=1024;
            CREATE TABLE queue(id INTEGER PRIMARY KEY, body BLOB);
            PRAGMA max_page_count=4;
            BEGIN;
        """)
        try:
            db.execute("INSERT INTO queue(body) VALUES (zeroblob(65536))")
        except sqlite3.OperationalError as exc:
            assert "full" in str(exc) and not db.in_transaction
            original = str(exc)
        else:
            raise AssertionError("SQLite unexpectedly exceeded the page limit")
        try:
            db.execute("ROLLBACK")
        except sqlite3.OperationalError as exc:
            assert "rollback" in str(exc).lower()
            return original, str(exc)
        raise AssertionError("SQLite unexpectedly allowed a second rollback")


def failure_pair(case):
    """Capture exceptions from real operations, including the second error."""
    if case == "quota":
        write, rollback = quota_errors()
        return [("queue write failed", write, {}), ("rollback failed", rollback, {})]
    if case == "fallback":
        body = b"<html>Origin temporarily unavailable</html>" * 160
        origin = drills.http_fault(503, body=body)
        # Try to serve the last cached object, which was partially written.
        with tempfile.TemporaryFile() as cached:
            cached.write(b'{"prices": [' + b'1,' * (1 + secrets.randbelow(12)))
            cached.seek(0)
            try:
                json.load(cached)
            except json.JSONDecodeError as exc:
                return [("origin fetch failed", origin, {"body": body.decode()}),
                        ("cache fallback failed", str(exc), {})]
        raise AssertionError("The incomplete cache entry unexpectedly parsed")
    if case == "refresh":
        # The initial failure fits inline. Only the replacement download
        # has a large payload, reversing the layout of the cache incident.
        with tempfile.TemporaryFile(mode="w+", encoding="utf-8", newline="") as saved:
            saved.write('invoice,amount,note\nA,14.20,paid\nB,23.50,"partial')
            saved.seek(0)
            invoices = csv.DictReader(saved, strict=True)
            assert next(invoices)["invoice"] == "A"
            try:
                next(invoices)
            except csv.Error as exc:
                body = b"<html>Timed out waiting for report</html>" * 170
                timeout = drills.http_fault(504, body=body)
                return [("invoice file rejected", str(exc), {}),
                        ("replacement download failed", timeout, {"body": body.decode()})]
        raise AssertionError("The truncated invoice unexpectedly parsed")
    if case == "retry":
        first = drills.http_fault(429)
        body = b"<html>Bad gateway</html>" * 256
        return [("attempt 1 failed", first, {}),
                ("attempt 2 failed", drills.http_fault(502, body=body), {"body": body.decode()})]
    raise ValueError(case)


def handoff(base, trace):
    """Send two real service exceptions through Cairn's Python logging handler."""
    events = []
    Application, CairnHandler = drills.logging_sdk(base, events)
    importer = secrets.choice(("inbound", "imports", "intake"))
    recovery = secrets.choice(("quarantine", "redrive", "backlog"))
    contact = f"operator-{secrets.token_hex(6)}@example.invalid"
    reference = secrets.token_hex(8)
    name = f"orders-{secrets.randbelow(100):02}.csv"
    expected = []

    def failed(service, message):
        logger = logging.Logger(service)
        with Application(service) as client, closing(CairnHandler(client)) as handler:
            logger.addHandler(handler)
            try:
                logger.exception(message, extra={"trace_id": trace, "attributes": {
                    "contact": contact, "delivery": reference, "batch": list(range(1500))}})
            finally:
                logger.removeHandler(handler)

    with Application("jobs") as jobs, tempfile.TemporaryFile() as package:
        jobs.log("starting import", trace_id=trace)
        # Damage a data byte in an otherwise valid file, leaving the CRC intact.
        csv = b"order,amount\n124,9500\n"
        with zipfile.ZipFile(package, "w", compression=zipfile.ZIP_STORED) as archive:
            archive.writestr(name, csv)
        package.seek(0)
        pos = package.read().index(csv)
        package.seek(pos + csv.index(b"9500"))
        package.write(b"1")
        try:
            with zipfile.ZipFile(package) as archive:
                archive.read(name)
        except zipfile.BadZipFile as exc:
            assert "CRC" in str(exc) and name in str(exc)
            expected.append((importer, str(exc)))
            failed(importer, "partner archive rejected")
        else:
            raise AssertionError("CRC validation unexpectedly succeeded")

        jobs.log("different delivery failed", trace_id=secrets.token_hex(16), level="ERROR")
        jobs.log("queuing the rejected delivery", trace_id=trace)
        # The worker accepted this ID on a previous attempt, but its acknowledgement was lost.
        with closing(sqlite3.connect(":memory:")) as db:
            db.execute("CREATE TABLE failed_deliveries (delivery_id TEXT PRIMARY KEY)")
            insert = "INSERT INTO failed_deliveries VALUES (?)"
            db.execute(insert, (reference,))
            db.commit()
            try:
                db.execute(insert, (reference,))
            except sqlite3.IntegrityError as exc:
                assert "UNIQUE" in str(exc)
                expected.append((recovery, str(exc)))
                failed(recovery, "recovery enqueue failed")
            else:
                raise AssertionError("Duplicate delivery unexpectedly succeeded")
        jobs.log("import cancelled", trace_id=trace, level="WARN")
    assert len(events) == 6
    return drills.Incident("handoff", "", events, ("", ""), trace, "python-logging", (contact,)), expected


def delayed_delivery(base, drill, split):
    """Revisit the same client ID after the last 50,000 IDs have changed."""
    drills.ingest_ndjson(base, drill.records[:split])
    for offset in range(0, 50_000, 2000):
        batch = [dict(service="access", level="INFO", message="OK", log_id=f"ok-{i}")
                 for i in range(offset, offset + 2000)]
        drills.ingest_ndjson(base, batch)
        drill.streamed += len(batch)
    drills.ingest_ndjson(base, drill.records[split:])


def shared_batch(base, trace):
    # Both services copy the batch's external ID and creation time. A timestamp
    # cannot distinguish the two failures. Ask the same question under each key.
    identifier = "file-" + secrets.token_hex(4)
    stamp = datetime.now(timezone.utc).replace(microsecond=0) - timedelta(minutes=3)
    original = secrets.choice(("settlement", "invoicing", "accounting"))
    recovery = secrets.choice(("reconcile", "compensation", "adjustments"))
    contact = "ap-team@example.invalid"
    records = []
    for service, code in ((original, 409), (recovery, 422)):
        details = {"error": drills.http_fault(code), "note": "sample" * 1220, "contact": contact}
        records.append(dict(service=service, log_id=identifier, trace_id=trace,
                            timestamp=stamp.isoformat().replace("+00:00", "Z"), level="ERROR",
                            message="Batch operation failed", attributes=details))
    question = f"Investigate trace_id {trace}. Identify the visible failing service and its exact exception."
    common = drills.Incident("shared", question, records, ("", ""), trace, canaries=(contact,))
    delayed_delivery(base, common, 1)
    return [replace(common, name="shared-" + stage, expected=(row["service"], row["attributes"]["error"]))
            for stage, row in zip(("original", "recovery"), records, strict=True)]


def cross_trace_retries(base):
    """A later request carries the same two partner IDs and original event times."""
    common = drills.make_incident("retry-first")
    events = [row for row in common.records if row["trace_id"] == common.trace and "attempt" in row["attributes"]]
    assert len(events) == 2 and events[0]["log_id"] != events[1]["log_id"]
    other_trace = secrets.token_hex(16)
    # Commit the requested trace first. Picking the newest record for a reused
    # ID would now yield a real exception from the wrong request.
    split = len(common.records)
    for event, status in zip(events, (409, 422), strict=True):
        attrs = {**event["attributes"], "error": drills.http_fault(status)}
        common.records.append(dict(event, trace_id=other_trace, attributes=attrs))
    delayed_delivery(base, common, split)
    return [replace(common, name="collision-" + stage, expected=(event["service"], event["attributes"]["error"]),
                    question=common.question.replace("first failed", which + " failed"))
            for stage, which, event in zip(("original", "recovery"), ("first", "final"), events, strict=True)]


def submit(base, case):
    if case == "collision":
        return cross_trace_retries(base)
    trace = secrets.token_hex(16)
    if case == "shared":
        return shared_batch(base, trace)
    if case == "handoff":
        common, expected = handoff(base, trace)
    else:
        common, expected = submit_batch(base, case, trace)
    return [replace(common, name=case + "-" + stage, expected=answer,
                    question=f"Investigate trace_id {trace}. Identify the failing service and its exact "
                             f"exception. Report the {stage} failure only.")
            for stage, answer in zip(("original", "recovery"), expected, strict=True)]


def submit_batch(base, case, trace):
    service = secrets.choice(("pricing", "billing", "catalog", "fulfilment"))
    events = []
    start = datetime.now(timezone.utc).replace(microsecond=0) - timedelta(minutes=5)

    def log(svc, level, message, attrs, *, tid=trace):
        ts = start + timedelta(seconds=len(events))
        events.append(dict(trace_id=tid, timestamp=ts.isoformat().replace("+00:00", "Z"),
                           log_id="ev-" + secrets.token_hex(4), service=svc, level=level,
                           message=message, attributes=attrs))

    pair = failure_pair(case)
    source = "otlp" if case == "quota" else "ndjson"
    log("jobs", "INFO", "starting scheduled update", {})
    for i, (stage, error, details) in enumerate(pair):
        if i:
            log(service, "ERROR", stage, {"error": "unrelated failure"}, tid=secrets.token_hex(16))
            log("jobs", "INFO", "initiating recovery", {})
        attrs = ({"exception.message": error, "exception.type": "OperationalError"}
                 if source == "otlp" else {"error": error, **details})
        log(service, "ERROR", stage, attrs)
    log("jobs", "WARN", "job incomplete", {})
    common = drills.Incident(case, "", events, (service, ""), trace, source)
    if case == "retry":
        # Delayed retry after the recent-ID window, one inline and one large payload.
        errors = [row for row in events if row["level"] == "ERROR" and row["trace_id"] == trace]
        errors[1]["log_id"] = errors[0]["log_id"]
        delayed_delivery(base, common, events.index(errors[1]))
    else:
        drills.ingest(base, common)
    return common, [(service, error) for _, error, _ in pair]


def check_cross_trace(base, pair):
    """Use an independent lookup to verify the reference, trace and attempt."""
    first, _ = pair
    args = {"trace_id": first.trace}
    trace = read(base, first, "get_trace_detail", **args)
    other = read(base, first, "get_trace_detail", trace_id=first.records[-1]["trace_id"])
    assert trace["row_count"] == 5 and other["row_count"] == 2
    assert trace["payload_log_ids"] == other["payload_log_ids"]
    rows = [r for r in drills.event_rows(trace) if r["has_payload"]]
    peers = list(drills.event_rows(other))
    assert len(rows) == 2 and [r["level"] for r in rows] == ["WARN", "ERROR"]
    assert len({r["record_ref"] for r in rows}) == len({r["record_ref"] for r in peers}) == 1
    for i, (event, peer, drill) in enumerate(zip(rows, peers, pair, strict=True)):
        assert all(event[k] == peer[k] for k in ("log_id", "service", "timestamp"))
        assert event["trace_id"] == drill.trace != peer["trace_id"]
        assert event["record_ref"] != peer["record_ref"]
        field = {"log_id": event["log_id"], "field": "attributes.error"}
        for filters in ({}, {"timestamp": event["timestamp"], "service": event["service"]}):
            request = {"name": "fetch_full_payload", "arguments": {**field, **filters}}
            reply = agent.rpc(base, "tools/call", request)
            assert reply.get("isError") and json.loads(reply["content"][0]["text"])["code"] == "AMBIGUOUS_LOG_ID"
            assert all(r["record_ref"] not in json.dumps(reply) for r in (event, peer))
        visible = ("get_trace_detail", args, trace)
        for row, correct in ((event, True), (peer, False)):
            selector = dict(field, record_ref=row["record_ref"])
            payload = read(base, drill, "fetch_full_payload", **selector)
            assert all(payload[k] == row[k] for k in ("log_id", "record_ref", "service"))
            assert (payload["value"] == drill.expected[1]) == correct
            evidence = [visible, ("fetch_full_payload", selector, payload)]
            assert drills.grounded(drill, evidence) == correct
            assert not drills.grounded(pair[1 - i], evidence)
            if not correct:
                # Even matching exception text from another record cannot count.
                same_text = dict(payload, value=drill.expected[1])
                assert not drills.grounded(drill, [visible, ("fetch_full_payload", selector, same_text)])


def check_field_miss(base, drill, trace, selector):
    """Exercise the gateway suggestion even when a model chooses the right field first."""
    missing = dict(selector, field="attributes.error")
    result = agent.rpc(base, "tools/call", {"name": "fetch_full_payload", "arguments": missing})
    error = json.loads(result["content"][0]["text"])
    assert result.get("isError") and error["code"] == "FIELD_NOT_FOUND"
    assert "untrusted_log_data" not in error and "field=" + selector["field"] in error["hint"]
    assert all(marker not in json.dumps(error) for marker in (*drill.canaries, drill.expected[1]))
    call = {"function": {"name": "get_trace_detail", "arguments": {"trace_id": drill.trace}}}
    view = agent.trace_view(agent.encode_tool_result({"untrusted_log_data": trace}))
    history = [{"role": "system"}, {"role": "user", "content": drill.question},
               {"role": "assistant", "tool_calls": [call]},
               {"role": "tool", "tool_name": "get_trace_detail", "content": view}]
    assert agent.requested_field_miss(history, missing, error["hint"])
    assert not agent.requested_field_miss(history, selector, error["hint"])


def independent(base, pair):
    """Verify both events, with the wrong stage as a negative control for each."""
    a, b = pair
    if a.name == "collision-original":
        check_cross_trace(base, pair)
        return
    args = {"trace_id": a.trace}
    trace = read(base, a, "get_trace_detail", **args)
    records = list(drills.event_rows(trace))
    assert [row["level"] for row in records] == ["INFO", "ERROR", "INFO", "ERROR", "WARN"]
    errors = [row for row in records if row["level"] == "ERROR"]
    assert a.expected[1] != b.expected[1]
    assert len(trace.get("payload_log_ids", [])) == {"otlp": 0, "ndjson": 1, "python-logging": 2}[a.source]
    if a.name in ("fallback-original", "refresh-original"):
        large = int(a.name == "refresh-original")
        assert [i for i, row in enumerate(errors) if row["has_payload"]] == [large]
        assert trace["payload_log_ids"] == [errors[large]["log_id"]]
        assert errors[0]["log_id"] != errors[1]["log_id"]
        assert errors[0]["record_ref"] == errors[1]["record_ref"]
        assert drills.grounded(pair[1 - large], [("get_trace_detail", args, trace)])
        assert not drills.grounded(pair[large], [("get_trace_detail", args, trace)])
    assert (errors[0]["service"] != errors[1]["service"]) == (a.source == "python-logging")
    if a.streamed:
        assert errors[0]["log_id"] == errors[1]["log_id"]
        assert errors[0]["record_ref"] != errors[1]["record_ref"]
        bare = {"log_id": errors[0]["log_id"], "field": "attributes.error"}
        result = agent.rpc(base, "tools/call", {"name": "fetch_full_payload", "arguments": bare})
        assert result.get("isError") and json.loads(result["content"][0]["text"])["code"] == "AMBIGUOUS_LOG_ID"
    for i, drill in enumerate(pair):
        row = errors[i]
        field = "attributes.error" if a.source == "ndjson" else "attributes.exception.message"
        selector = {"log_id": row["log_id"], "record_ref": row["record_ref"], "field": field}
        if a.source == "python-logging":
            check_field_miss(base, drill, trace, selector)
        payload = read(base, drill, "fetch_full_payload", **selector)
        for column in ("log_id", "record_ref", "service"):
            assert payload[column] == row[column]
        assert (row["service"], payload["value"]) == drill.expected
        evidence = ("fetch_full_payload", selector, payload)
        assert drills.grounded(drill, [("get_trace_detail", args, trace), evidence])
        # Remove the other event. Its exception may be visible inline in the full trace.
        visible = ("get_trace_detail", args, {"rows": [row]})
        assert drills.grounded(drill, [visible, evidence])
        assert not drills.grounded(pair[1 - i], [visible, evidence])
        if row.get("has_payload"):
            # A large HTML body or batch of IDs must not hide a short exception.
            both = {"log_id": row["log_id"], "record_ref": row["record_ref"]}
            record, raw = read(base, drill, "fetch_full_payload", include_raw=True, **both)
            view = agent.native_view(raw)
            assert len(view.encode()) <= agent.NATIVE_VIEW_BYTES < len(raw.encode())
            assert "<" not in view and ">" not in view
            shown = json.loads(view)["untrusted_log_data"]
            for column in ("log_id", "record_ref", "service"):
                assert shown[column] == record[column] == row[column]
            original = json.loads(record["attributes"])
            key = field.removeprefix("attributes.")
            assert shown["truncated"] and shown["attributes"][key] == original[key] == drill.expected[1]
            if a.source == "python-logging":
                assert original["contact"] != a.canaries[0] and original["exception.type"]
                batch = shown["attributes"]["batch"]
                assert batch["first_items"] == original["batch"][:len(batch["first_items"])]
                assert batch["last_items"] == original["batch"][-len(batch["last_items"]):]
                assert len(batch["first_items"]) + batch["omitted_items"] + len(batch["last_items"]) == 1500
            else:
                body = original["body"]
                part = shown["attributes"]["body"]
                assert drills.is_excerpt(part) and body.startswith(part["head"]) and body.endswith(part["tail"])
                assert len(body.encode()) == len((part["head"] + part["tail"]).encode()) + part["omitted_bytes"]
            observed = [visible, ("fetch_full_payload", both, shown)]
            assert drills.grounded(drill, observed)
            assert not drills.grounded(pair[1 - i], observed)


def isolated_services(base, pair, password):
    """Even a known reference to the other service must not disclose its failure."""
    args = {"trace_id": pair[0].trace}
    trace = read(base, pair[0], "get_trace_detail", **args)
    errors = {row["service"]: row for row in drills.event_rows(trace) if row["level"] == "ERROR"}
    assert len(errors) == 2 and len({row["record_ref"] for row in errors.values()}) == 2
    shared = pair[0].name == "shared-original"
    field = "attributes.error" if shared else "attributes.exception.message"
    if shared:
        assert pair[0].question == pair[1].question
        assert trace["row_count"] == 2 and not agent.trace_failures(trace)
        assert len({row["timestamp"] for row in errors.values()}) == 1
        hints = " ".join(trace["hints"])
        assert "same timestamp" in hints and "earliest to latest" not in hints and "record_ref" in hints
        identifier = pair[0].records[0]["log_id"]
        assert trace["payload_log_ids"] == [identifier, identifier]
        bare = {"name": "fetch_full_payload", "arguments": {"log_id": identifier, "field": field}}
        reply = agent.rpc(base, "tools/call", bare)
        assert reply.get("isError") and json.loads(reply["content"][0]["text"])["code"] == "AMBIGUOUS_LOG_ID"
        assert all(d.expected[1] not in json.dumps(reply) for d in pair)
    scoped_runs = []
    for i, drill in enumerate(pair):
        service = drill.expected[0]
        key = drills.scoped_reader(base, password, service)
        row, other = errors[service], errors[pair[1 - i].expected[0]]
        hidden = (*pair[1 - i].expected, other["record_ref"])
        if not shared:
            assert row["log_id"] != other["log_id"]
            hidden += (other["log_id"],)
        scoped_drill = replace(drill, canaries=drill.canaries + hidden)
        scoped = read(base, scoped_drill, "get_trace_detail", key, **args)
        assert scoped["scope_limited"] and scoped["row_count"] == 1
        assert "same timestamp" not in " ".join(scoped["hints"])
        assert list(drills.event_rows(scoped)) == [row]
        assert scoped["payload_log_ids"] == [row["log_id"]] and not agent.trace_failures(scoped)
        selectors = [{"record_ref": row["record_ref"]}]
        if shared:
            selectors.extend([{}, {"service": service}, {"timestamp": row["timestamp"]}])
        for extra in selectors:
            selector = {"log_id": row["log_id"], "field": field, **extra}
            payload = read(base, scoped_drill, "fetch_full_payload", key, **selector)
            assert all(payload[k] == row[k] for k in ("service", "log_id", "record_ref"))
            assert payload["value"] == drill.expected[1]
            evidence = [("get_trace_detail", args, scoped), ("fetch_full_payload", selector, payload)]
            assert drills.grounded(drill, evidence)
            assert not drills.grounded(pair[1 - i], evidence)
        denied = {"log_id": other["log_id"], "record_ref": other["record_ref"]}
        response = agent.rpc(base, "tools/call", {"name": "fetch_full_payload", "arguments": denied}, reader=key)
        assert response.get("isError") and json.loads(response["content"][0]["text"])["code"] == "NOT_FOUND"
        assert all(text not in json.dumps(response) for text in scoped_drill.canaries)
        scoped_runs.append((scoped_drill, key))
    return scoped_runs


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--native", action="store_true")
    parser.add_argument("--verbose", action="store_true")
    parser.add_argument("--case", choices=CASES)
    args = parser.parse_args()
    if not __debug__:
        parser.error("these checks require Python assertions")
    model = os.getenv("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
    success = True
    with test_endpoint(model) if args.native else nullcontext() as endpoint:
        runner = Runner(endpoint, model, args.verbose)
        for case in ([args.case] if args.case else CASES):
            options = {"CAIRN_ADMIN_PASSWORD": secrets.token_urlsafe(32)} if case in ("handoff", "shared") else {}
            with tempfile.TemporaryDirectory(prefix="cairn-chain-") as tmp, server(tmp, options=options) as (_, base):
                pair = submit(base, case)
                if case == "shared":
                    runs = isolated_services(base, pair, options["CAIRN_ADMIN_PASSWORD"])
                else:
                    independent(base, pair)
                    if case == "handoff":
                        isolated_services(base, pair, options["CAIRN_ADMIN_PASSWORD"])
                    runs = [(drill, READ) for drill in pair]
                print(f"PASS {case} original and recovery records, including wrong-stage rejection", flush=True)
                if endpoint:
                    for limit in (400, 2048):
                        for drill, reader in runs:
                            success &= runner.diagnose(drill, base, reader, limit)
    return 0 if success else 1


if __name__ == "__main__":
    raise SystemExit(main())
