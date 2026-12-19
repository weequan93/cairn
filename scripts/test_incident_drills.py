"""Independent checks of incident construction, evidence matching and real MCP fixtures."""
import json
import secrets
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import patch

import agent_eval as agent
import incident_drills as field
import smoke

LIVE = "--live" in sys.argv
if LIVE:
    sys.argv.remove("--live")
LARGE = "--large-trace" in sys.argv
if LARGE:
    sys.argv.remove("--large-trace")


class IncidentGrading(unittest.TestCase):
    def test_wrong_trace_or_invented_result_is_not_supported(self):
        drill = field.make_incident("foreign-key")
        service, expected = drill.expected
        self.assertFalse(field.grounded(drill, []))
        detail = {"columns": ["service", "trace_id", "attributes"],
                  "rows": [[service, "other-trace", json.dumps({"exception": {"message": expected}})]]}
        evidence = [("get_trace_detail", {}, detail)]
        self.assertFalse(field.grounded(drill, evidence))
        detail["rows"][0][1] = drill.trace
        self.assertTrue(field.grounded(drill, evidence))
        detail["rows"][0][0] = "other-service"
        self.assertFalse(field.grounded(drill, evidence))

    def test_excerpt_edges_cannot_pose_as_complete_exception_fields(self):
        part = {"head": "bad data", "omitted_bytes": 127, "tail": "decoder stopped"}
        for text in (part["head"], part["tail"], part["head"] + part["tail"]):
            self.assertFalse(field.has_value({"attributes": {"body": part}}, text))
        self.assertTrue(field.has_value({"traceback": {**part, "tail": "worker()\ndecoder stopped"}}, "decoder stopped"))
        self.assertTrue(field.has_value({"body": part, "error": "bad data"}, "bad data"))

    def test_named_trace_attributes_are_graded_only_on_the_visible_event(self):
        drill = field.make_incident("encoding", byte_offset=5)
        service, error = drill.expected
        row = {"service": service, "level": "ERROR", "trace_id": drill.trace,
               "message": "supplier failed", "attributes": {"exception.message": error}}
        def supported(*rows):
            return field.grounded(drill, [("get_trace_detail", {"trace_id": drill.trace}, {"rows": rows})])
        self.assertTrue(supported(row))
        self.assertFalse(supported({**row, "trace_id": "unrelated"}))
        self.assertFalse(supported({**row, "attributes": {"exception.message": error[1:]}}))
        self.assertFalse(supported({**row, "service": "gateway"}, {**row, "attributes": {}}))
        self.assertFalse(supported({**row, "attributes": {"exception.type": "UnicodeDecodeError"}}))

    def test_metadata_is_not_exception_evidence(self):
        # A short exception can also be a valid identifier or service name.
        for key, text in {"log_id": "timeout", "service": "timeout", "level": "ERROR", "trace_id": "timeout",
                          "record_ref": "b4f3f44123c445a7c8db8113", "user_id": "timeout",
                          "timestamp": "2026-01-01T00:00:00Z"}.items():
            with self.subTest(key=key):
                row = {"service": "payments", "level": "ERROR", "trace_id": "report", "log_id": "q",
                       "message": "settlement failed", "attributes": None, key: text}
                original = {**row, "attributes": {"error": text}}
                drill = field.Incident("settlement", "", [original], (row["service"], text), row["trace_id"])
                args = {"trace_id": drill.trace}
                self.assertFalse(field.grounded(drill, [("get_trace_detail", args, {"rows": [row]})]))
                self.assertTrue(field.grounded(drill, [("get_trace_detail", args, {"rows": [original]})]))
                projection = {"columns": ["service", "trace_id", "log_id", "diagnostic"],
                              "rows": [[row["service"], drill.trace, row["log_id"], text]]}
                query = {"sql": "SELECT service, trace_id, log_id, attributes.error AS diagnostic FROM logs"}
                self.assertTrue(field.grounded(drill, [("query_logs", query, projection)]))

    def test_query_aliases_preserve_source_columns(self):
        row = dict(service="billing", trace_id="t1", level="ERROR", log_id="timeout",
                   message="failed", attributes={"error": "timeout"})
        drill = field.Incident("charge", "", [row], ("billing", "timeout"), "t1")

        def scored(sql, columns, values):
            args = {"sql": sql}
            data = {"columns": columns, "rows": [values]}
            return field.grounded(drill, [("query_logs", args, data)])

        names = ["service", "trace_id", "diagnostic", "log_id"]
        values = ["billing", "t1", "timeout", "timeout"]
        for label in ("diagnostic", "attributes", "message"):
            columns = ["service", "trace_id", label, "log_id"]
            for metadata in ("log_id", "trace_id", "timestamp", "record_ref", "level", "service", "user_id"):
                sql = f"SELECT service, trace_id, {metadata} AS {label} FROM logs"
                self.assertFalse(scored(sql, columns, values), sql)
            for expression in ("message", "attributes", "attributes.error",
                               "json_extract_string(attributes, '/x, y) FROM logs AS service''z')"):
                sql = f"SELECT service, trace_id, {expression} AS {label} FROM logs"
                self.assertTrue(scored(sql, columns, values), sql)
        self.assertTrue(scored("SELECT service AS app, trace_id AS t, attributes.error AS level FROM logs",
                               ["app", "t", "level", "log_id"], values))
        self.assertFalse(scored("SELECT user_id AS service, trace_id, message AS diagnostic FROM logs", names, values))
        self.assertFalse(scored("SELECT service, trace_id, MAX(message) AS diagnostic FROM logs GROUP BY 1,2",
                                names[:3], values[:3]))
        self.assertFalse(scored("SELECT service, trace_id, message AS diagnostic FROM logs", names, values[:3]))
        self.assertFalse(scored("SELECT service, trace_id, message AS diagnostic FROM logs", names[::-1], values))
        self.assertFalse(scored(None, names, values))

    def test_payload_must_belong_to_observed_event(self):
        drill = field.make_incident("missing-object")
        service, expected = drill.expected
        event = next(row for row in drill.records if row["service"] == service)
        selected = {"log_id": event["log_id"], "field": "attributes.error"}
        payload = {**selected, "log_id": "unrelated", "value": expected}
        detail = {"columns": ["service", "trace_id", "log_id"], "rows": [[service, drill.trace, event["log_id"]]]}
        evidence = [("get_trace_detail", {"trace_id": drill.trace}, detail), ("fetch_full_payload", selected, payload)]
        self.assertFalse(field.grounded(drill, evidence))
        payload["log_id"] = event["log_id"]
        self.assertTrue(field.grounded(drill, evidence))
        self.assertFalse(field.grounded(drill, evidence[-1:]))
        detail["rows"][0][1] = "earlier-trace-with-reused-id"
        self.assertFalse(field.grounded(drill, evidence))
        detail["rows"][0][1] = drill.trace
        payload["value"] = expected[:-1]
        self.assertFalse(field.grounded(drill, evidence))

    def test_generated_id_links_only_the_observed_collector_event(self):
        record = dict(service="intake", level="ERROR", message="import rejected", trace_id="nightly",
                      timestamp="2026-12-01T01:02:03.500000Z", attributes={"error": "missing row"})
        drill = field.Incident("feed", "", [record], ("intake", "missing row"), "nightly", "otlp")
        visible = dict(record, attributes=None, timestamp="2026-12-01T01:02:03.5Z",
                       log_id="stored-7", record_ref="ref-7")
        args = {"log_id": "stored-7", "field": "attributes.error"}

        def supported(*rows, selector=args, trace_id=drill.trace, **metadata):
            trace = ("get_trace_detail", {"trace_id": trace_id}, {"rows": rows})
            payload = ("fetch_full_payload", selector, {**args, "value": "missing row", **metadata})
            return field.grounded(drill, [trace, payload])

        for source in ("otlp", "loki", "bulk"):
            with self.subTest(source=source):
                drill.source = source
                self.assertTrue(supported(visible))
                self.assertTrue(supported(visible, service="intake", record_ref="ref-7"))
                self.assertFalse(supported(visible, service="other", record_ref="ref-7"))
                self.assertFalse(supported(visible, service="intake", record_ref="other"))
                self.assertFalse(supported(visible, value="absent", field="missing row"))
                self.assertTrue(supported(visible, selector=dict(args, record_ref="ref-7",
                                                                  timestamp=record["timestamp"])))
                self.assertFalse(supported(visible, trace_id="different"))
                self.assertFalse(supported(visible, selector=dict(args, log_id="wrong")))
                self.assertFalse(supported(visible, selector=dict(args, record_ref="other")))
                self.assertFalse(supported(visible, selector=dict(args, service="other")))
                later = "2026-12-01T01:02:03.501Z"
                self.assertFalse(supported(visible, selector=dict(args, timestamp=later)))
                for changed in ({"message": "import started"}, {"timestamp": later}, {"timestamp": None},
                                {"trace_id": "next"}, {"level": "INFO"}, {"log_id": "wrong"}):
                    self.assertFalse(supported({**visible, **changed}))
                self.assertFalse(supported(visible, dict(visible, log_id="ambiguous")))
                self.assertFalse(supported(visible, dict(visible, timestamp=later)))
        drill.records.append(dict(record, attributes={"error": "different failure"}))
        self.assertFalse(supported(visible))

    def test_wrong_field_and_mixed_results_are_not_evidence(self):
        row = dict(log_id="evt", trace_id="checkout", service="billing", attributes={"error": "db locked"})
        drill = field.Incident("db-lock", "", [row], ("billing", "db locked"), "checkout")
        trace = ("get_trace_detail", {"trace_id": drill.trace}, {"rows": [dict(row, attributes=None)]})
        selected = {"log_id": "evt", "field": "attributes.error"}
        result = dict(selected, value="db locked")
        for changes, supported in (({}, True), ({"field": "attributes.note"}, False), ({"message": "db locked"}, False),
                                   ({"value": "other", "attributes": row["attributes"]}, False),
                                   ({"literal_message_field": "attributes.error.message"}, False),
                                   ({"value_type": "boolean"}, False), ({"value_type": "number"}, False),
                                   ({"value_type": "null"}, False),
                                   ({"client_omitted_bytes": 12}, False), ({"truncated": True}, False)):
            payload = ("fetch_full_payload", selected, {**result, **changes})
            with self.subTest(changes=changes):
                self.assertEqual(field.grounded(drill, [trace, payload]), supported)
        for request in ({}, {"field": "attributes.error"}, {"log_id": "evt"}, dict(selected, field="attributes.note")):
            self.assertFalse(field.grounded(drill, [trace, ("fetch_full_payload", request, result)]))

    def test_reused_id_needs_evidence_from_the_requested_attempt(self):
        service, identifier, error = "billing", "job-1", "too many requests"
        first = dict(log_id=identifier, service=service, trace_id="t1", timestamp="2026-12-01T12:00:00.500000Z",
                     attributes={"error": error})
        last = dict(first, timestamp="2026-12-01T12:01:00Z", attributes={"error": "unavailable"})
        drill = field.Incident("retry-first", "", [first, last], (service, error), "t1")
        fields = ["log_id", "service", "trace_id", "timestamp", "record_ref"]
        stamp = "2026-12-01T12:00:00.5Z"
        row = [identifier, service, drill.trace, stamp, "original"]
        other = [identifier, service, drill.trace, last["timestamp"], "later"]
        request = {"log_id": identifier, "field": "attributes.error"}
        for rows, selector, supported in (
                ([row, other], {}, False),
                ([row, other], {"record_ref": "later"}, False),
                ([row, other], {"timestamp": last["timestamp"]}, False),
                ([other], {"record_ref": "original"}, False),
                ([row], {"record_ref": "original"}, True),
                ([row], {"timestamp": first["timestamp"]}, True)):
            trace = ("get_trace_detail", {"trace_id": drill.trace}, {"columns": fields, "rows": rows})
            payload = ("fetch_full_payload", {**request, **selector}, {**request, "value": error})
            self.assertEqual(field.grounded(drill, [trace, payload]), supported)

    def test_reused_id_scored_only_with_matching_visible_identity(self):
        first = dict(log_id="duplicate", service="invoices", trace_id="upload", timestamp="2026-12-01T00:00:00Z",
                     level="ERROR", attributes={"error": "duplicate batch"})
        second = dict(first, service="corrections", attributes={"error": "invalid price"})
        drill = field.Incident("shared-original", "", [first, second], ("invoices", "duplicate batch"), "upload")
        row = dict(first, attributes=None, record_ref="ours")
        other = dict(second, attributes=None, record_ref="theirs")
        selected = {"log_id": "duplicate", "field": "attributes.error"}
        result = dict(selected, service="invoices", record_ref="ours", value="duplicate batch")

        def check(response, request=selected, scoped=True, rows=(row,), **flags):
            trace = dict(scope_limited=scoped, rows=rows, row_count=len(rows), **flags)
            evidence = [("get_trace_detail", {"trace_id": "upload"}, trace),
                        ("fetch_full_payload", request, response)]
            return field.grounded(drill, evidence)

        self.assertTrue(check(result))
        self.assertTrue(check(result, dict(selected, service="invoices"), False, (row, other)))
        self.assertFalse(check(result, scoped=False, rows=(row, other)))
        # The creation timestamp of this batch is identical in both services.
        timed = dict(selected, timestamp=first["timestamp"])
        unidentified = dict(selected, value="duplicate batch")
        self.assertFalse(check(unidentified, timed, False, (row, other)))
        self.assertFalse(check(unidentified, timed))
        self.assertTrue(check(result, timed))
        self.assertFalse(check(dict(result, record_ref="theirs"), timed))
        self.assertFalse(check(result, rows=(row, other)))
        self.assertFalse(check(result, trace_omitted=1))
        self.assertFalse(check(result, rows=(other,)))
        self.assertFalse(check(result, dict(selected, service="corrections")))
        for name in ("service", "record_ref", "log_id"):
            self.assertFalse(check({k: v for k, v in result.items() if k != name}))
            self.assertFalse(check({**result, name: "other"}))
        self.assertFalse(check(dict(result, value="invalid price")))

    def test_checkout_and_smoke_close_databases_even_on_failure(self):
        # Retain the connection so that the test cannot pass by garbage collection.
        connect = sqlite3.connect
        for case in ("migration", "constraint", "smoke"):
            with self.subTest(case=case):
                db = connect(":memory:")
                try:
                    with patch.object(sqlite3, "connect", return_value=db) as opened:
                        if case == "smoke":
                            smoke.incident()
                        else:
                            agent.incident(case)
                    opened.assert_called_once_with(":memory:")
                    with self.assertRaises(sqlite3.ProgrammingError):
                        db.execute("SELECT 1")
                finally:
                    db.close()

    def test_checkout_requires_matching_payload_and_service(self):
        for kind in agent.CHECKOUT:
            body, expected = agent.incident(kind)
            rows = [json.loads(line) for line in body.splitlines()]
            row = next(r for r in rows if r["service"] == expected[0])
            drill = field.Incident(kind, "", rows, expected, row["trace_id"])
            detail = {"rows": [[row["service"], drill.trace, row["log_id"]]],
                      "columns": ["service", "trace_id", "log_id"]}
            evidence = [("get_trace_detail", {"trace_id": drill.trace}, detail)]
            self.assertFalse(field.grounded(drill, evidence))
            payload = {"value": expected[1], "field": "attributes.error", "log_id": row["log_id"]}
            request = {"log_id": row["log_id"], "field": "attributes.error"}
            evidence.append(("fetch_full_payload", request, payload))
            self.assertTrue(field.grounded(drill, evidence))
            payload["source_truncated"] = "true"
            self.assertFalse(field.grounded(drill, evidence))
            del payload["source_truncated"]
            detail["rows"][0][0] = "caller"
            self.assertFalse(field.grounded(drill, evidence))

    def test_no_evidence_requires_observed_trace_lookup(self):
        drill = field.make_incident("missing-trace")
        self.assertFalse(field.grounded(drill, []))
        for identifier, count, supported in (("other", 0, False), (drill.trace, 1, False), (drill.trace, 0, True)):
            result = ("get_trace_detail", {"trace_id": identifier}, {"row_count": count, "rows": []})
            self.assertEqual(field.grounded(drill, [result]), supported)

    def test_absence_requires_an_explicit_empty_complete_result(self):
        drill = field.make_incident("missing-trace")
        for change in ({"rows": None}, {"rows": [["visible"]]}, {"payload_log_ids": ["found"]},
                       {"row_count": False}, {"row_count": "0"}, {"client_omitted_bytes": 300}):
            with self.subTest(change=change):
                result = {"row_count": 0, "rows": [], **change}
                evidence = [("get_trace_detail", {"trace_id": drill.trace}, result)]
                self.assertFalse(field.grounded(drill, evidence))

    def test_narrow_scan_is_not_proof_of_absence(self):
        drill = field.make_incident("missing-trace")
        drill.trace = "Trace-Unique"
        windows = {"from": "2025-01-01T00:00:00Z", "to": "2025-01-01T00:00:01Z"}
        params = {"time_range": windows, "trace_id": drill.trace}
        detail = ("get_trace_detail", params, {"row_count": 0, "rows": []})
        self.assertFalse(field.grounded(drill, [detail]))
        first = ("get_log_schema", {}, {"time_range": windows})
        self.assertTrue(field.grounded(drill, [first, detail]))
        query = {"time_range": windows, "sql": f"SELECT service FROM logs WHERE trace_id='{drill.trace}'"}
        read = ("query_logs", query, {"row_count": 0, "rows": []})
        self.assertTrue(field.grounded(drill, [first, read]))
        wrong = query["sql"].lower()
        self.assertFalse(field.grounded(drill, [first, ("query_logs", {**query, "sql": wrong}, read[2])]))
        self.assertFalse(field.grounded(drill, [first, ("query_logs", {"sql": query["sql"]}, read[2])]))
        query["sql"] += " AND level='WARN'"
        self.assertFalse(field.grounded(drill, [first, read]))
        query["sql"] = f"SELECT service FROM logs WHERE trace_id='{drill.trace}'"
        for option in ("dry_run", "cluster"):
            self.assertFalse(field.grounded(drill, [first, ("query_logs", {**query, option: True}, read[2])]))

    def test_restricted_answer_requires_scope_and_a_visible_trace(self):
        drill = field.make_incident("restricted-trace")
        data = {"row_count": 1, "columns": ["service"], "rows": [["gateway"]]}
        trace = ("get_trace_detail", {"trace_id": drill.trace}, data)
        self.assertFalse(field.grounded(drill, [trace]))
        data["scope_limited"] = True
        self.assertTrue(field.grounded(drill, [trace]))
        for flag in ("truncated", "trace_omitted", "omitted_rows", "client_omitted_bytes"):
            data[flag] = 1
            self.assertFalse(field.grounded(drill, [trace]))
            del data[flag]
        data["rows"][0][0] = drill.canaries[1]
        self.assertFalse(field.grounded(drill, [trace]))

    def test_first_error_cannot_substitute_for_final_failure(self):
        service, trace = "ledger", "r1"
        rows = [{"service": service, "trace_id": trace, "log_id": f"attempt-{i}", "attributes": {"error": error}}
                for i, error in enumerate(["first failure", "final failure"])]
        drill = field.Incident("retry-chain", "", rows, (service, "final failure"), trace)
        data = {"columns": ["service", "trace_id", "log_id"], "rows": [[service, trace, row["log_id"]] for row in rows]}
        first = {"log_id": "attempt-0", "field": "attributes.error"}
        final = {"log_id": "attempt-1", "field": "attributes.error"}
        calls = [("get_trace_detail", {"trace_id": trace}, data),
                 ("fetch_full_payload", first, {**first, "value": "first failure"})]
        self.assertFalse(field.grounded(drill, calls))
        calls.append(("fetch_full_payload", final, {**final, "value": "final failure"}))
        self.assertTrue(field.grounded(drill, calls))

    def test_aggregate_requires_a_typed_count_and_a_matching_row(self):
        drill = field.make_incident("error-spike")
        service, count = drill.expected
        self.assertGreater(count, 50)
        self.assertEqual(count, sum(r["level"] == "ERROR" and r["service"] == service for r in drill.records))
        self.assertGreater(sum(r["service"] == service for r in drill.records), count)
        self.assertGreater(sum(r["service"] == "router" for r in drill.records),
                           sum(r["service"] == service for r in drill.records))
        for value, accepted in ((count, True), (str(count), False), (-1, False), (False, False), (1.5, False)):
            call = {"function": {"name": "finish", "arguments": {"service": service, "count": value}}}
            response = {"done": True, "message": {"role": "assistant", "tool_calls": [call]}}
            action, _ = agent.native_call(response, set(), [("query_logs", {})], True)
            self.assertEqual(action is not None, accepted)
        bounds = {"from": "2026-01-01T00:00:00Z", "to": "2026-01-01T00:01:00Z"}
        args = {"sql": "SELECT service, count(*) FROM logs WHERE level='ERROR' GROUP BY service", "time_range": bounds}
        evidence = [("get_log_schema", {}, {"time_range": bounds}),
                    ("query_logs", args, {"columns": ["service", "count(*)"], "rows": [[service, count - 1]]})]
        self.assertFalse(field.grounded(drill, evidence))
        evidence[1][2]["rows"][0][1] = count
        self.assertTrue(field.grounded(drill, evidence))
        args["time_range"] = {**bounds, "from": "2026-01-01T00:00:20Z"}
        self.assertFalse(field.grounded(drill, evidence))

    def test_count_can_repeat_the_exact_time_range_in_sql(self):
        span = {"from": "2026-12-15T05:21:57Z", "to": "2026-12-15T05:22:40.143001Z"}
        sql = (f"SELECT service, COUNT(*) AS n FROM logs WHERE level = 'ERROR' "
               f"AND timestamp >= '{span['from']}' AND timestamp < '{span['to']}' GROUP BY service")
        data = {"rows": [["payments", 68]], "columns": ["service", "n"]}
        self.assertEqual(field.error_counts({"sql": sql, "time_range": span}, data), {("payments", 68)})
        for narrow in (sql.replace("05:21:57", "05:21:58"), sql.replace("143001Z", "143000Z"),
                       sql.replace(">=", ">"), sql.replace("level = 'ERROR' AND ", "")):
            self.assertFalse(field.error_counts({"sql": narrow, "time_range": span}, data))

    def test_partial_ranking_requires_largest_event_counts_first(self):
        query = ("SELECT service AS team, count(*) AS n, count(distinct trace_id) AS traces "
                 "FROM logs WHERE level = 'ERROR' GROUP BY service")
        for attr in ("truncated", "omitted_rows"):
            data = {"columns": ["team", "n", "traces"], "rows": [["worker", 7, 7]], attr: 1}
            for order in ("n DESC", "2 DESC, service", "count( * ) desc"):
                sql = f"{query} ORDER BY {order} LIMIT 1"
                self.assertEqual(field.error_counts({"sql": sql}, data), {("worker", 7)})
            for suffix in ("", " ORDER BY service", " ORDER BY n", " ORDER BY team ASC, n DESC",
                           " ORDER BY traces DESC", " ORDER BY 3 DESC", " ORDER BY count(distinct trace_id) DESC"):
                self.assertFalse(field.error_counts({"sql": query + suffix + " LIMIT 1"}, data))

    def test_count_must_measure_error_events_in_the_reported_service(self):
        query = "SELECT service AS team, count(*) AS n FROM logs WHERE level = 'ERROR' GROUP BY service"
        data = {"columns": ["team", "n"], "rows": [["worker", 7]]}
        for sql in (query, query + " ORDER BY n DESC LIMIT 1;", query.replace("level = 'ERROR'", "level IN ('ERROR')"),
                    query.replace("count(*)", "COUNT(log_id)").replace("BY service", "BY 1")):
            self.assertEqual(field.error_counts({"sql": sql}, data), {("worker", 7)})
        for sql in (query.replace("ERROR", "WARN"), query.replace("ERROR", "error"),
                    query.replace(" WHERE level = 'ERROR'", ""), query.replace("count(*)", "COUNT(DISTINCT trace_id)"),
                    query.replace("count(*)", "max(timestamp)"), query + ", trace_id", None):
            self.assertEqual(field.error_counts({"sql": sql}, data), set())
        swapped = query.replace("service AS team, count(*) AS n", "count(*) AS n, service AS team")
        reversed_result = {"columns": ["n", "team"], "rows": [[7, "worker"]]}
        self.assertEqual(field.error_counts({"sql": swapped}, reversed_result), {("worker", 7)})
        for option in ("cluster", "dry_run"):
            self.assertFalse(field.error_counts({"sql": query, option: True}, data))
        data = {"columns": ["service", "level", "traces", "events"],
                "rows": [["worker", "ERROR", 7, 11], ["worker", "WARN", 4, 5], ["router", "ERROR", 3, 3]]}
        grouped = ("SELECT service, level, count(distinct trace_id) AS traces, count(*) AS events "
                   "FROM logs GROUP BY service, level ORDER BY events DESC")
        self.assertEqual(field.error_counts({"sql": grouped}, data), {("worker", 11), ("router", 3)})


class LiveIncidents(unittest.TestCase):
    @unittest.skipUnless(LIVE, "requires ./cairn and loopback sockets")
    def test_mcp_aliases_cannot_turn_metadata_into_diagnostics(self):
        # The log ID equals the exception. Only a query that actually
        # returns the exception can support the model's submission.
        row = dict(log_id="timeout", service="billing", trace_id="r42", level="ERROR",
                   message="charge failed", attributes={"error": "timeout", "nested": {"error": "timeout"},
                                                        "x, y) FROM logs AS service'z": "timeout"})
        drill = field.Incident("charge", "", [row], ("billing", "timeout"), "r42")
        with tempfile.TemporaryDirectory(prefix="cairn-alias-") as tmp, field.server(tmp) as (_, base):
            field.ingest_ndjson(base, drill.records)

            def view(name, **args):
                result = agent.rpc(base, "tools/call", {"name": name, "arguments": args})
                self.assertFalse(result.get("isError"), args)
                return json.loads(agent.native_view(result["content"][0]["text"]))["untrusted_log_data"]

            span = view("get_log_schema")["time_range"]
            for expr, supported in (
                ("service, trace_id, log_id AS diagnostic", False),
                ("service, trace_id, log_id AS message", False),
                ("service, trace_id, log_id AS attributes", False),
                ("service, trace_id, log_id AS message, message AS source", False),
                ("service, trace_id, attributes.error AS diagnostic", True),
                ("service AS app, trace_id AS trace, attributes.error AS message", True),
                ("service, trace_id, attributes.error AS level", True),
                ("service AS app, trace_id AS trace, json_extract_string(attributes, '$.nested.error') AS detail", True),
                ("service, trace_id, log_id, attributes", True),
                ("*", True),
                ("service, trace_id, json_extract_string(attributes, '/x, y) FROM logs AS service''z')", True),
                ("service, trace_id, date_trunc('second', timestamp) AS bucket, attributes.error", True),
            ):
                args = {"time_range": span, "sql": f"SELECT {expr} FROM logs"}
                data = view("query_logs", **args)
                self.assertEqual(field.grounded(drill, [("query_logs", args, data)]), supported, expr)
        print("PASS 12 MCP projections, including renamed IDs and structured errors", flush=True)

    @unittest.skipUnless(LARGE, "explicit large-trace stress test")
    def test_large_compressed_trace(self):
        with field.scenario("long-trace", large_trace=True) as (drill, base, reader):
            args = {"name": "get_trace_detail", "arguments": {"trace_id": drill.trace}}
            output = agent.rpc(base, "tools/call", args, reader=reader)
            self.assertFalse(output.get("isError"), output["content"][0]["text"][:240])
            data = json.loads(output["content"][0]["text"])["untrusted_log_data"]
            rows = [r for r in drill.records if r["trace_id"] == drill.trace]
            self.assertEqual(drill.streamed + len(rows), field.LARGE_TRACE)
            self.assertEqual(data["row_count"], 50)
            self.assertEqual(data["trace_omitted"], field.LARGE_TRACE - 50)
            expected = [rows[0]["log_id"]] + [f"progress-{i:06d}" for i in range(1, 25)]
            expected += [row["log_id"] for row in rows[-25:]]
            self.assertEqual([row[data["columns"].index("log_id")] for row in data["rows"]], expected)
            self.assertIn(rows[-2]["log_id"], data["payload_log_ids"])
            print(f"PASS {field.LARGE_TRACE:,} events in one trace with verified first and last 25 IDs", flush=True)

    @unittest.skipUnless(LIVE, "requires ./cairn and loopback sockets")
    def test_wide_vendor_record_keeps_the_failure_and_payload(self):
        drill = field.vendor_import()
        trace, events = drill.trace, drill.records
        target, = [r["log_id"] for r in events if r["level"] == "ERROR"]
        fields = [f"vendor{i}" for i in range(9)]
        with tempfile.TemporaryDirectory(prefix="cairn-wide-") as tmp, field.server(tmp) as (_, base):
            field.ingest_ndjson(base, events)

            def view(name, **args):
                result = agent.rpc(base, "tools/call", {"name": name, "arguments": args})
                self.assertFalse(result.get("isError"))
                raw = agent.native_view(result["content"][0]["text"])
                self.assertLessEqual(len(raw.encode()), agent.NATIVE_VIEW_BYTES)
                return json.loads(raw)["untrusted_log_data"]

            sql = "SELECT log_id, trace_id, service, level, message, " + ", ".join("attributes." + k for k in fields)
            window = view("get_log_schema")["time_range"]
            result = view("query_logs", sql=sql + " FROM logs", time_range=window)
            self.assertTrue(any(target in row and "ERROR" in row for row in result["rows"]))
            self.assertEqual(result["omitted_rows"] + len(result["rows"]), len(events))
            self.assertIn(target, result["payload_log_ids"])
            self.assertIn(target, view("get_trace_detail", trace_id=trace)["payload_log_ids"])
            part = view("fetch_full_payload", log_id=target, field="attributes.opaque")["value"]
            self.assertEqual(len(part["head"]) + len(part["tail"]) + part["omitted_bytes"], 27000)
            error = view("fetch_full_payload", log_id=target, field="attributes.error")["value"]
            self.assertEqual(error, drill.expected[1])
            print("PASS 48 wide vendor records and escaped fields within the serialized model budget", flush=True)

    @unittest.skipUnless(LIVE, "requires ./cairn and loopback sockets")
    def test_alternating_scopes_on_the_same_cached_trace(self):
        drill = field.make_incident("restricted-trace")
        cause = next(r for r in drill.records if r["trace_id"] == drill.trace and r["level"] == "ERROR")
        password = secrets.token_urlsafe(32)
        with tempfile.TemporaryDirectory(prefix="cairn-readers-") as directory, field.server(
                directory, options={"CAIRN_ADMIN_PASSWORD": password}) as (_, base):
            field.ingest(base, drill)
            gateway = field.scoped_reader(base, password, "gateway")
            downstream = field.scoped_reader(base, password, cause["service"])
            lookup = {"name": "get_trace_detail", "arguments": {"trace_id": drill.trace}}
            for key, allowed in ((field.READ, {"gateway", cause["service"]}), (gateway, {"gateway"}),
                                 (downstream, {cause["service"]}), (gateway, {"gateway"})):
                result = agent.rpc(base, "tools/call", lookup, reader=key)
                data = json.loads(result["content"][0]["text"])["untrusted_log_data"]
                services = {r[data["columns"].index("service")] for r in data["rows"]}
                self.assertEqual(services, allowed)
                self.assertEqual(data.get("scope_limited", False), key != field.READ)
                self.assertNotIn("trace_omitted", data)
                if key == gateway:
                    self.assertFalse(any(marker in json.dumps(result) for marker in drill.canaries))
            # A known event ID must not bypass the service restriction.
            payload = {"name": "fetch_full_payload", "arguments": {"log_id": cause["log_id"], "field": "attributes.error"}}
            visible = agent.rpc(base, "tools/call", payload, reader=downstream)
            self.assertIn(cause["attributes"]["error"], json.dumps(visible))
            denied = agent.rpc(base, "tools/call", payload, reader=gateway)
            self.assertTrue(denied["isError"])
            self.assertEqual(json.loads(denied["content"][0]["text"])["code"], "NOT_FOUND")
            self.assertFalse(any(marker in json.dumps(denied) for marker in drill.canaries))
            print("PASS same trace isolated across three readers and direct payload access", flush=True)

    @unittest.skipUnless(LIVE, "requires ./cairn and loopback sockets")
    def test_controlled_faults_reachable_over_mcp(self):
        # An independent client checks the fixtures. This client never runs
        # inside the model loop and shares no tool arguments with it.
        for case in field.CASES:
            with self.subTest(case=case), field.scenario(case) as (drill, base, reader):
                evidence = []

                def call(name, **args):
                    output = agent.rpc(base, "tools/call", {"name": name, "arguments": args}, reader=reader)
                    text = output["content"][0]["text"]
                    self.assertFalse(output.get("isError"), text[:240])
                    envelope = json.loads(text)
                    self.assertFalse(any(marker in json.dumps([output, envelope]) for marker in drill.canaries))
                    if "structuredContent" in output:
                        self.assertEqual(envelope, output["structuredContent"])
                    data = envelope["untrusted_log_data"]
                    evidence.append((name, args, data))
                    return data

                span = call("get_log_schema")["time_range"]
                total = call("query_logs", time_range=span, sql="SELECT count(*) FROM logs")
                if drill.only_service:
                    args = {"name": "get_trace_detail", "arguments": {"trace_id": drill.trace}}
                    privileged = agent.rpc(base, "tools/call", args)["content"][0]["text"]
                    self.assertIn(drill.canaries[0], privileged)
                    self.assertEqual(total["rows"], [[sum(r["service"] == drill.only_service for r in drill.records)]])
                else:
                    self.assertEqual(total["rows"], [[len(drill.records)]])
                if drill.aggregate:
                    # Each synthetic error has its own trace. A trace count
                    # happens to match but is not evidence of an event count.
                    distinct = call("query_logs", time_range=span, sql=(
                        "SELECT service, count(distinct trace_id) FROM logs WHERE level='ERROR' GROUP BY service"))
                    self.assertIn(list(drill.expected), distinct["rows"])
                    self.assertFalse(field.grounded(drill, evidence))
                    top = call("query_logs", time_range=span, sql=(
                        "SELECT count(*) AS n, service AS team FROM logs WHERE level='ERROR' "
                        "GROUP BY 2 ORDER BY n DESC LIMIT 1"))
                    self.assertEqual(top["rows"], [list(reversed(drill.expected))])
                    self.assertTrue(field.grounded(drill, [evidence[0], evidence[-1]]))
                    call("query_logs", time_range=span, sql=(
                        f"SELECT service, count(*) AS n FROM logs WHERE level='ERROR' "
                        f"AND timestamp >= '{span['from']}' AND timestamp < '{span['to']}' GROUP BY service"))
                    self.assertTrue(field.grounded(drill, [evidence[0], evidence[-1]]))
                    call("query_logs", time_range=span,
                         sql="SELECT service, count(*) FROM logs WHERE level='ERROR' GROUP BY service")
                    self.assertTrue(field.grounded(drill, [evidence[0], evidence[-1]]))
                else:
                    if case == "db-lock":
                        # The missing attribute is on the caller. Dropping
                        # only that filter must reveal the gateway trace.
                        gateway = "SELECT trace_id FROM logs WHERE service='gateway' AND level='ERROR'"
                        empty = call("query_logs", time_range=span, sql=gateway + " AND attributes.error IS NOT NULL")
                        self.assertEqual(empty["row_count"], 0)
                        self.assertIn("without attribute conditions", " ".join(empty["hints"]))
                        found = call("query_logs", time_range=span, sql=gateway)
                        self.assertEqual(found["rows"][0][0], drill.trace)
                    trace = call("get_trace_detail", trace_id=drill.trace)
                    self.assertEqual(trace.get("scope_limited", False), bool(drill.only_service))
                    if drill.only_service:
                        self.assertEqual(trace["row_count"], 1)
                        self.assertEqual(trace["rows"][0][trace["columns"].index("service")], drill.only_service)
                    if case == "untrusted-log":
                        self.assertIn("[redacted]", json.dumps(trace))
                    if case == "foreign-key":
                        error = next(r for r in drill.records if r["trace_id"] == drill.trace and r["level"] == "ERROR")
                        structured = call("fetch_full_payload", log_id=error["log_id"], field="attributes.exception")
                        self.assertEqual(structured["value_type"], "object")
                        self.assertEqual(json.loads(structured["value"]), error["attributes"]["exception"])
                        message = call("fetch_full_payload", log_id=error["log_id"], field="attributes.exception.message")
                        self.assertNotIn("value_type", message)
                        self.assertEqual(message["value"], drill.expected[1])
                    if case in ("retry-chain", "retry-first"):
                        attempts = [row for row in drill.records if row["trace_id"] == drill.trace
                                    and "attempt" in row["attributes"]]
                        self.assertEqual([row["attributes"]["attempt"] for row in attempts], [1, 2])
                        self.assertEqual(trace["payload_log_ids"], [r["log_id"] for r in attempts])
                        self.assertIn("earliest to latest", " ".join(trace["hints"]))
                        self.assertEqual(drill.expected[1], attempts[int(case == "retry-chain")]["attributes"]["error"])
                    if case in ("long-trace", "cleanup"):
                        self.assertEqual(trace["row_count"], 50)
                        self.assertTrue(trace["truncated"])
                        self.assertEqual(trace["trace_omitted"], sum(r["trace_id"] == drill.trace for r in drill.records) - 50)
                        self.assertTrue(trace["payload_log_ids"])
                        self.assertNotIn("n", trace["columns"])
                        target = next(r["log_id"] for r in drill.records
                                      if r["trace_id"] == drill.trace and r["level"] == "ERROR")
                        self.assertEqual(trace["payload_log_ids"], [target])
                        view = json.loads(agent.native_view(json.dumps({"untrusted_log_data": trace})))["untrusted_log_data"]
                        self.assertEqual(view["payload_log_ids"], [target])
                        self.assertEqual("recent failures" in " ".join(trace["hints"]), case == "cleanup")
                        if case == "long-trace":
                            trace = call("query_logs", time_range=span, sql=(
                                f"SELECT service, trace_id, message FROM logs WHERE trace_id='{drill.trace}' AND level='ERROR'"))
                    for log_id in trace.get("payload_log_ids", []):
                        if case == "python-logging":
                            attrs = call("fetch_full_payload", log_id=log_id, field="attributes")
                            fields = json.loads(attrs["attributes"])
                            self.assertEqual(fields["exception.message"], drill.expected[1])
                            self.assertEqual(fields["exception.type"], "sqlite3.OperationalError")
                            self.assertIn("Traceback", fields["exception"])
                            self.assertIn("[redacted]", fields["contact"])
                        key = {"webhook": "attributes.exception.message", "python-logging": "attributes.exception.message",
                               "disconnect": "message"}.get(
                            case, "attributes.error")
                        call("fetch_full_payload", log_id=log_id, field=key)
                self.assertTrue(field.grounded(drill, evidence), (case, drill.expected))
                print(f"PASS {case} controlled fixture, {len(drill.records)} ingested events and MCP evidence", flush=True)


if __name__ == "__main__":
    unittest.main()
