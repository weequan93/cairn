"""Trace checks. Use --native, --native-all, or --retry-grid with optional --native."""
import contextlib
import io
import itertools
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from dataclasses import replace
from unittest.mock import patch
from urllib.error import HTTPError

import agent_eval as agent
import incident_drills as field
import investigate as cli
from test_agent_eval import event_time, function, reply

TRACE = "3b1a7372c22b42a7914bb4560c4ac0d3"
TRACE_ARGS = {"trace_id": TRACE}
TOKEN = "test-only-local-ai-key"
PAIR = {"log_id": "order-41", "record_ref": "e3" * 12}
EVENT = dict(PAIR, trace_id=TRACE, level="ERROR", timestamp=event_time(1), service="invoices",
             message="invoice rejected", attributes={"error": "invalid date"}, has_payload=False)
DETAIL = {"row_count": 1, "rows": [EVENT], "truncated": False}
LARGE = dict(DETAIL, truncated=True, payload_log_ids=[PAIR["log_id"]],
             rows=[dict(EVENT, attributes=None, has_payload=True)])
LOOKUP = "get_trace_detail"
FETCH = "fetch_full_payload"
SELECT = dict(PAIR, field="attributes.error")
RESULT = dict(SELECT, value="invalid date", service="invoices")
ANSWER = ("invoices", "invalid date")
# Exercise the 1 KiB query preview, separate payloads and 512 KiB ingestion limit.
LONG_MESSAGES = {
    "timeout-preview": ("timeout", 1600),
    "timeout-sidecar": ("timeout", 10240),
    "foreign-key-stack": ("foreign-key", 84000),
    "encoding-stack": ("encoding", 28004),
    "timeout-clipped": ("timeout", 550000),
    "clipped-traceback": ("timeout", None),
    "clipped-attributes": ("db-lock", None),
}
# Both sides reproduce the same 429 then 503. Only record layout changes.
RETRY_LAYOUTS = {
    "short": ("inline", "inline"),
    "large-first": ("sidecar", "inline"),
    "large-last": ("inline", "sidecar"),
    "preview-first": ("preview", "inline"),
    "preview-last": ("inline", "preview"),
    "preview-both": ("preview", "preview"),
    "preview-and-sidecar": ("preview", "sidecar"),
    "message-and-preview": ("message", "preview"),
    "sidecar-and-message": ("sidecar", "message"),
    "message-only": ("message", "clipped-message"),
}
MESSAGE_LINES = {"message": 90, "large-message": 370, "clipped-message": 32500}
RETRY_SIZES = ("inline", "preview", "sidecar", *MESSAGE_LINES)
# Include examples with both complete and omitted fields. The full grid
# of contradictory layouts is checked separately without model inference.
CONFLICT_CASES = (
    ("inline", "inline", "attribute-0"),
    ("preview", "sidecar", "message-1"),
    ("sidecar", "sidecar", "late-warning"),
    ("message", "large-message", "attribute-1"),
    ("large-message", "large-message", "message-0"),
    ("clipped-message", "large-message", "attribute-0"),
    ("sidecar", "clipped-message", "attribute-1"),
    ("preview", "preview", "message-0"),
)
# Exercise stage selection when other facts about a trace remain visible.
UNAVAILABLE_STAGES = {
    "timeout": ("original", "recovery"),
    "webhook": ("original", "recovery"),
    "scoped-cause": ("original", "recovery"),
    "restricted-trace": ("original", "recovery"),
    "cleanup": ("original", "recovery"),
    "tied-errors": ("original", "recovery"),
    "tied-attempts": ("first-attempt", "last-attempt"),
    "extra-attempt": ("first-attempt", "last-attempt"),
}
GRID = NATIVE = EXTENDED = False
if __name__ == "__main__":
    GRID = "--retry-grid" in sys.argv
    EXTENDED = "--native-all" in sys.argv
    NATIVE = EXTENDED or "--native" in sys.argv
    if GRID and EXTENDED:
        raise SystemExit("Use --retry-grid separately or with --native.")
    if GRID:
        sys.argv.remove("--retry-grid")
    if NATIVE:
        sys.argv.remove("--native-all" if EXTENDED else "--native")


def finish(service="invoices", text="invalid date"):
    return reply(function("finish", {"service": service, "exception": text}))


def validate(trace, *reads, answer=ANSWER, stage=None):
    return cli.verify(TRACE, stage, answer, [(LOOKUP, TRACE_ARGS, trace), *reads])


def retry_fixture(sizes):
    """Preserve the real HTTP errors while varying message and stack trace lengths."""
    case = field.make_incident("retry-first")
    pair = [r for r in case.records if r["trace_id"] == case.trace and "attempt" in r["attributes"]]
    for row, size in zip(pair, sizes, strict=True):
        if size == "preview":
            row["attributes"]["stacktrace"] = " at job(batch:23)\n" * 85
        elif size != "sidecar":
            del row["attributes"]["stacktrace"]
            row["message"] = "delivery deferred" if row["level"] == "WARN" else "delivery failed"
            if size in MESSAGE_LINES:
                row["message"] += "\n" + "DEBUG path=retry\n" * MESSAGE_LINES[size]
    return case, pair


def retry_conflicts(sizes):
    """Mutate only visible markers. An attribute beyond a preview is not visible."""
    yield "late-warning"
    for i, size in enumerate(sizes):
        yield f"message-{i}"
        if size not in ("preview", "sidecar"):
            yield f"attribute-{i}"


def contradict(pair, conflict):
    if conflict == "late-warning":
        pair[0]["level"], pair[1]["level"] = "ERROR", "WARN"
    else:
        kind, index = conflict.split("-")
        row, wrong = pair[int(index)], 2 - int(index)
        if kind == "attribute":
            row["attributes"]["attempt"] = wrong
        else:
            row["message"] = f"attempt {wrong} failed, closing\n" + row["message"]


@contextlib.contextmanager
def stage_scenario(name):
    """Replay incomplete traces and ambiguous sequences on isolated servers."""
    if name in field.CASES:
        with field.scenario(name) as session:
            yield session
        return
    size = "sidecar" if name == "tied-attempts" else "inline"
    case, (first, last) = retry_fixture((size, size))
    if name in ("tied-errors", "tied-attempts"):
        last["timestamp"] = first["timestamp"]
        if name == "tied-errors":
            first["level"] = "ERROR"
    elif name == "extra-attempt":
        case.records.append(dict(last, log_id=last["log_id"] + "-3", timestamp=case.records[-1]["timestamp"],
                                 message="attempt 3 failed", attributes={"attempt": 3, "error": field.http_fault(504)}))
    else:
        raise ValueError(name)
    with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
        field.ingest(base, case)
        yield case, base, field.READ


class OperatorTests(unittest.TestCase):
    def session(self, results, decisions, **opts):
        self.calls = []
        self.prompts = []
        self.toolsets = []
        self.lookup_schemas = []
        self.finish_tools = []
        self.fetch_tools = []
        responses = iter(decisions)
        results = iter(results)

        def rpc(base, method, params, *, reader):
            self.assertEqual(reader, TOKEN)
            if method == "tools/list":
                lookup = {"type": "object", "required": ["trace_id"],
                          "properties": {"trace_id": {"type": "string"}, "time_range": {"type": "object"}}}
                fetch = {"type": "object", "properties": {k: {"type": "string"} for k in
                                                            ("field", "log_id", "record_ref", "service", "timestamp")}}
                return {"tools": [{"name": name, "description": name, "annotations": {"readOnlyHint": True},
                                   "inputSchema": {LOOKUP: lookup, FETCH: fetch}.get(name, {"type": "object", "properties": {}})}
                                  for name in agent.TOOLS if name != "finish"]}
            self.assertEqual(method, "tools/call")
            self.calls.append(params)
            data = next(results)
            if isinstance(data, Exception):
                raise data
            failed = isinstance(data, tuple)
            if failed:
                tag, data = data
                self.assertEqual(tag, "failed")
            envelope = data if "code" in data else {"untrusted_log_data": data}
            return {"isError": failed, "content": [{"text": json.dumps(envelope)}]}

        def model(messages, endpoint, model, stats, *, tools, native_limit):
            self.assertNotIn(TOKEN, json.dumps([messages, tools]))
            self.assertIn(native_limit, (400, 800, 1600, 3200))
            spec = {t["function"]["name"]: t["function"]["parameters"] for t in tools}
            self.assertLessEqual(set(spec), {LOOKUP, FETCH, "finish"})
            self.toolsets.append(set(spec))
            if LOOKUP in spec:
                self.lookup_schemas.append(spec[LOOKUP])
            self.finish_tools.extend(t["function"] for t in tools if t["function"]["name"] == "finish")
            if FETCH in spec:
                self.fetch_tools.append(next(t["function"] for t in tools if t["function"]["name"] == FETCH))
                required = set(PAIR)
                if set(spec) == {FETCH} and "field" in spec[FETCH]["properties"]:
                    required.add("field")
                self.assertEqual(set(spec[FETCH]["required"]), required)
            self.assertNotIn(TRACE, json.dumps(tools))
            self.assertNotIn(PAIR["record_ref"], json.dumps(tools))
            self.prompts.append(messages)
            return next(responses)

        with patch.object(agent, "rpc", rpc), patch.object(agent, "chat", model):
            return cli.investigate("test", "test", "test", TOKEN, TRACE, limit=400, **opts)

    def test_custom_trace_ids_require_the_entire_identifier(self):
        for trace in (TRACE + ".abc", TRACE + ":50", TRACE + "/01", 'quoted "id" \\part', "queue/worker:99",
                      "FT01.08", "invoice-审核-2026", "request 204 /europe", "trace_id " + TRACE):
            with self.subTest(identifier=trace):
                question = cli.question(trace, None)
                self.assertIn(json.dumps(trace, ensure_ascii=False), question)
                self.assertTrue(agent.requested_trace(question, trace))
                self.assertFalse(agent.requested_trace(question, TRACE))
                self.assertFalse(agent.requested_trace(question, "service"))
                self.assertFalse(agent.requested_trace(question, trace[:-1]))
                self.assertEqual(agent.quote_trace_literal(question), question)

    def test_unrequested_time_filter_cannot_narrow_the_trace(self):
        selected = dict(TRACE_ARGS, time_range={"from": event_time(1), "to": event_time(2)})
        result = self.session([DETAIL], [reply(function(LOOKUP, selected)), reply(function(LOOKUP, TRACE_ARGS)), finish()])
        self.assertEqual(result["retries"], ["unrequested_filter"])
        self.assertEqual(self.calls, [{"name": LOOKUP, "arguments": TRACE_ARGS}])
        self.assertEqual(result["status"], "matched")
        self.assertNotIn(event_time(2), json.dumps(self.prompts[1]))
        self.assertIn("time_range", self.prompts[1][1]["content"])
        self.assertEqual(set(self.lookup_schemas[1]["properties"]), {"trace_id"})

        # A failed correction can otherwise leave a deterministic model
        # reproducing an invented date or the same near-miss on every retry.
        wrong_id = TRACE[:18] + TRACE[19:]
        wrong = reply(function(LOOKUP, {"trace_id": wrong_id}))
        time_bound = reply(function(LOOKUP, selected))
        for rejected in ((time_bound, reply(reason="length")), (wrong, wrong), (wrong, time_bound)):
            result = self.session([DETAIL], [*rejected, reply(function(LOOKUP, TRACE_ARGS)), finish()])
            self.assertEqual(result["status"], "matched")
            self.assertEqual(self.calls, [{"name": LOOKUP, "arguments": TRACE_ARGS}])
            self.assertEqual(len(result["retries"]), 2)
            if rejected[0] is wrong:
                self.assertEqual(self.toolsets[2], {LOOKUP})
                self.assertEqual(self.lookup_schemas[1], self.lookup_schemas[2])
                groups = " ".join(TRACE[i:i + 4] for i in range(0, 32, 4))
                self.assertIn(groups, self.prompts[2][1]["content"])
                self.assertNotIn(TRACE, self.prompts[2][1]["content"])
            else:
                self.assertEqual(self.lookup_schemas[0], self.lookup_schemas[2])
                self.assertIn(json.dumps(TRACE), self.prompts[2][1]["content"])
            self.assertNotEqual(self.prompts[0], self.prompts[2])
            self.assertNotIn(wrong_id, json.dumps(self.prompts))
            self.assertNotIn(event_time(2), json.dumps(self.prompts))
            self.assertNotEqual(self.prompts[1], self.prompts[2])

    def test_final_lookup_retry_groups_only_the_requested_hex_id(self):
        wrong = TRACE[:8] + TRACE[6:8] + TRACE[8:]
        duplicate = reply(function(LOOKUP, {"trace_id": wrong}))
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for last in (lookup, duplicate):
            result = self.session([DETAIL], [duplicate, duplicate, duplicate, last, finish()])
            self.assertEqual(self.toolsets[3], {LOOKUP})
            self.assertEqual(set(self.lookup_schemas[3]["properties"]), {"trace_id"})
            schema = self.lookup_schemas[3]["properties"]["trace_id"]
            self.assertIn("32 hexadecimal characters", schema["description"])
            self.assertEqual(schema, self.lookup_schemas[2]["properties"]["trace_id"])
            for index, width in enumerate((8, 4, 10), 1):
                groups = " ".join(TRACE[i:i+width] for i in range(0, 32, width))
                self.assertIn(groups, self.prompts[index][1]["content"])
            prompt = self.prompts[3][1]["content"]
            self.assertNotIn(TRACE, prompt)
            self.assertIn(" ".join(TRACE[i:i+10] for i in range(0, 32, 10)), prompt)
            self.assertNotIn(wrong, json.dumps(self.prompts))
            self.assertEqual(result["retries"], ["unverified_trace_id"] * 3)
            if last is lookup:
                self.assertEqual(result["status"], "matched")
                self.assertEqual(self.calls, [lookup["message"]["tool_calls"][0]["function"]])
            else:
                self.assertEqual(result["stop"], "unverified_trace_id")
                self.assertEqual(self.calls, [])

    def test_lookup_changes_boundaries_after_two_grouped_token_limits(self):
        wrong = reply(function(LOOKUP, {"trace_id": TRACE[:-1]}))
        for valid in (True, False):
            last = reply(function(LOOKUP, TRACE_ARGS)) if valid else wrong
            result = self.session([DETAIL] if valid else [], [
                wrong, reply(reason="length"), reply(reason="length"), last, finish()])
            self.assertEqual(result["retries"], ["unverified_trace_id", "token_limit", "token_limit"])
            for i, width in enumerate((8, 4, 6), 1):
                self.assertIn(" ".join(TRACE[j:j+width] for j in range(0, 32, width)),
                              self.prompts[i][1]["content"])
                self.assertEqual(self.toolsets[i], {LOOKUP})
            self.assertEqual(result["submitted"], valid)
            self.assertEqual(self.calls, [{"name": LOOKUP, "arguments": TRACE_ARGS}] if valid else [])

    def test_quoted_error_preserves_service_and_literal_value(self):
        text = "[Errno 2] No such file or directory: 'report-40eca1.csv'"
        for service, value, status in (("invoices", text, "matched"),
                                       ("gateway", text, "unverified"),
                                       ("invoices", text.replace("'", ""), "unverified")):
            got = self.session([LARGE, dict(RESULT, value=text)], [
                reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, SELECT)), finish(service, value)])
            self.assertEqual(got["status"], status)
            self.assertEqual(got["retries"], [])
            instruction = self.prompts[-1][-2]["content"]
            self.assertIn("service from the field result", instruction)
            self.assertIn("single quotes", instruction)
            self.assertNotIn("report-40eca1", instruction)

    def test_quoted_field_retries_preserve_original_and_reject_near_matches(self):
        text = """file "team's report-000001.csv" missing"""
        for service, value, reason in (
                ("invoices", text, None),
                ("gateway", text, "service_mismatch"),
                ("invoices", text.replace('"', "'"), "quote_mismatch"),
                ("invoices", text.replace("000001", "00001"), "exception_mismatch"),
                ("invoices", text + " ", "exception_mismatch")):
            got = self.session([LARGE, dict(RESULT, value=text)], [
                reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, SELECT)),
                reply(), reply(reason="length"), reply(), finish(service, value)])
            self.assertEqual(got.get("reason"), reason)
            self.assertEqual(got["status"], "matched" if reason is None else "unverified")
            self.assertEqual(got["reads"], [LOOKUP, FETCH])
            self.assertEqual(len(got["retries"]), 3)
            if reason:
                self.assertNotIn("report-", json.dumps(got))
            self.assertEqual(self.toolsets[2:], [{"finish"}] * 4)
            for prompt in self.prompts[2:]:
                self.assertEqual(prompt[5], self.prompts[2][5])
                self.assertIn("quote", prompt[-2]["content"])
                self.assertNotIn("report-", prompt[-2]["content"])
        clipped = dict(RESULT, value=text, source_truncated=True)
        self.assertEqual(validate(LARGE, (FETCH, SELECT, clipped))["reason"], "no_eligible_evidence")

    def test_exact_native_trace_and_pair_only(self):
        wrong = reply(function(LOOKUP, {"trace_id": TRACE[:6] + ":" + TRACE[6:]}))
        partial = reply(function(FETCH, {"log_id": PAIR["log_id"], "field": "attributes.error"}))
        swapped = reply(function(FETCH, dict(SELECT, record_ref="2a" * 12)))
        result = self.session([LARGE, RESULT], [wrong, reply(function(LOOKUP, TRACE_ARGS)), partial,
                                               swapped, reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(self.calls, [{"name": LOOKUP, "arguments": TRACE_ARGS}, {"name": FETCH, "arguments": SELECT}])
        self.assertEqual(result["retries"], ["unverified_trace_id", "unverified_record", "unverified_record"])
        self.assertEqual(self.toolsets[:3], [{LOOKUP, FETCH, "finish"}, {LOOKUP}, {LOOKUP, FETCH, "finish"}])
        # The retry repeats the operator's exact ID without quoting or
        # correcting the model's rejected argument. The later task is intact.
        self.assertIn(json.dumps(TRACE), self.prompts[0][1]["content"])
        self.assertIn(LOOKUP, self.prompts[0][1]["content"])
        self.assertNotIn(json.dumps(TRACE), self.prompts[1][1]["content"])
        self.assertIn(" ".join(TRACE[i:i+8] for i in range(0, 32, 8)), self.prompts[1][1]["content"])
        for prompt in self.prompts[:2]:
            self.assertEqual(prompt[1]["content"].replace(" ", "").count(TRACE), 1)
            self.assertNotIn(TRACE[:6] + ":" + TRACE[6:], json.dumps(prompt))
        self.assertEqual(self.prompts[2][1]["content"], cli.question(TRACE, None))
        self.assertEqual(set(self.lookup_schemas[1]["properties"]), {"trace_id"})
        self.assertEqual(self.lookup_schemas[1]["required"], ["trace_id"])
        self.assertIn("time_range", self.lookup_schemas[0]["properties"])
        self.assertEqual(self.lookup_schemas[0], self.lookup_schemas[2])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["evidence"], dict(SELECT, tool=FETCH, timestamp=EVENT["timestamp"]))
        self.assertNotIn("invalid date", json.dumps(self.prompts[:-1]))
        self.assertNotIn("2a" * 12, json.dumps(self.prompts))
        self.assertIn(PAIR, json.loads(self.prompts[2][3]["content"])["untrusted_log_data"]["payload_records"])

    def test_budget_rejects_broad_reads_and_guessed_selectors(self):
        for name, args in (("query_logs", {"sql": "SELECT * FROM logs"}), ("get_log_schema", {}),
                           (LOOKUP, dict(TRACE_ARGS, time_range={})), (FETCH, SELECT)):
            with self.subTest(name=name):
                result = self.session([], [reply(function(name, args))] * 4)
                self.assertEqual(self.calls, [])
                self.assertEqual(result["status"], "unverified")
                self.assertEqual(len(result["retries"]), 3)
                self.assertFalse(result["submitted"])

    def test_no_rpc_without_explicit_native_trace_and_key(self):
        for native, question, reader in ((False, TRACE, TOKEN), (True, "other", TOKEN), (True, TRACE, "")):
            with patch.object(agent, "rpc") as rpc, self.assertRaises(ValueError):
                try:
                    agent.discover("", "", "", False, native, reader=reader, question=question, pinned_trace=TRACE)
                finally:
                    rpc.assert_not_called()

    def test_incomplete_native_submission_records_only_safe_payload_choices(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        rejected = reply(function("finish", {"exception": "private proposal"}))
        fields = ("", "message", "attributes", *agent.DIAGNOSTIC_PATHS, "attributes.exception", "attributes.private_key")
        for path in fields:
            with self.subTest(field=path):
                args = dict(PAIR, field=path) if path else PAIR
                body = dict(RESULT, field=path, value="private evidence")
                if path in ("", "attributes", "message"):
                    body = dict(EVENT, attributes={"error.message": "private evidence"})
                    if path:
                        body.pop("message" if path == "attributes" else "attributes")
                result = self.session([LARGE, body], [lookup, reply(function(FETCH, args)), reply(),
                                                     reply(), reply(), rejected])
                self.assertEqual(result["status"], "unverified")
                self.assertFalse(result["submitted"])
                self.assertEqual(result["stop"], "invalid_finish")
                self.assertEqual(result["retries"], ["expected_one_tool_call"] * 3)
                self.assertEqual(result["payload_reads"], ["other" if "private" in path else path or "whole"])
                self.assertNotIn("private", json.dumps(result))
                self.assertNotIn(PAIR["record_ref"], json.dumps(result))
        missing = ("failed", {"code": "FIELD_NOT_FOUND"})
        got = self.session([LARGE, missing, EVENT], [lookup, reply(function(FETCH, SELECT)),
                           reply(function(FETCH, PAIR)), *[rejected] * 4])
        self.assertEqual(got["payload_reads"], ["attributes.error", "whole"])
        completed = self.session([LARGE, EVENT], [lookup, reply(function(FETCH, PAIR)), finish()])
        self.assertNotIn("payload_reads", completed)
        no_reads = self.session([], [reply()] * 4)
        self.assertNotIn("payload_reads", no_reads)

    def test_wrong_final_answer_is_not_retried_or_echoed(self):
        result = self.session([DETAIL], [reply(function(LOOKUP, TRACE_ARGS)), finish(text="not in evidence")])
        self.assertTrue(result["submitted"])
        self.assertEqual(result["status"], "unverified")
        self.assertNotIn("not in evidence", json.dumps(result))
        self.assertFalse(result["reported_unknown"])
        self.assertFalse({"service", "exception", "evidence"}.intersection(result))
        self.assertEqual(len(self.prompts), 2)

    def test_missing_and_hidden_lookups_never_prove_a_cause(self):
        for trace, status in [({"row_count": 0, "rows": []}, "no_visible_events"),
                              ({"row_count": 0, "rows": [], "scope_limited": True}, "no_visible_events"),
                              ({"row_count": 0, "rows": [], "truncated": True}, "unverified"),
                              ({"row_count": False, "rows": []}, "unverified"),
                              ({"row_count": 0, "rows": [], "payload_log_ids": ["unseen"]}, "unverified"),
                              ({"row_count": 0, "rows": [], "trace_omitted": 1}, "unverified"),
                              ({"code": "FORBIDDEN"}, "unverified")]:
            result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()])
            self.assertEqual(result["status"], status)
            self.assertNotIn("exception", result)
        warning = dict(EVENT, level="WARN", attributes={"source": "web"}, message="downstream unavailable")
        result = validate(dict(DETAIL, rows=[warning], scope_limited=True), answer=("invoices", warning["message"]))
        self.assertEqual(result["status"], "unverified")
        self.assertTrue(result["scope_limited"])
        self.assertEqual(validate(dict(DETAIL, scope_limited=True))["status"], "matched")

    def test_restricted_warning_retries_vary_without_repeating_lookup(self):
        warning = dict(EVENT, level="WARN", attributes={"source": "ndjson"}, message="cause unavailable")
        trace = dict(DETAIL, rows=[warning], scope_limited=True)
        unknown = finish("unknown", "unknown")
        got = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), reply(), reply(), reply(), unknown])
        self.assertTrue(got["reported_unknown"])
        self.assertEqual(got["reads"], [LOOKUP])
        self.assertEqual(got["retries"], ["expected_one_tool_call"] * 3)
        self.assertEqual(self.toolsets[1:], [{"finish"}] * 4)
        self.assertEqual(len({m[-2]["content"] for m in self.prompts[1:]}), 4)
        for m in self.prompts[2:]:
            self.assertEqual(m[3], self.prompts[1][3])
            self.assertIn("unknown", m[-2]["content"])

    def test_failed_payload_is_not_evidence_and_success_needs_identity(self):
        self.assertEqual(validate(LARGE, (FETCH, SELECT, RESULT))["status"], "matched")
        for key, value in (("log_id", "other"), ("service", "worker"), ("record_ref", "b" * 24),
                           ("field", "attributes.summary"), ("truncated", True), ("source_truncated", "true"),
                           ("client_omitted_bytes", 10), ("value_type", "array"), ("value", "invalid date ")):
            with self.subTest(key=key):
                self.assertEqual(validate(LARGE, (FETCH, SELECT, dict(RESULT, **{key: value})))["status"], "unverified")
        warning = dict(LARGE["rows"][0], level="WARN")
        gateway = dict(EVENT, service="gateway", log_id="request", message="503", attributes={"source": "ndjson"})
        trace = dict(LARGE, rows=[warning, gateway], row_count=2)
        clipped = dict(RESULT, source_truncated="true")
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, SELECT))
        result = self.session([trace, clipped], [lookup, fetch, finish("unknown", "unknown")])
        self.assertEqual(result["status"], "unverified")
        self.assertTrue(result["reported_unknown"])
        self.assertEqual(self.toolsets[-1], {"finish"})
        self.assertIn("unknown", self.prompts[-1][-2]["content"])
        self.assertNotIn(ANSWER[1], json.dumps(self.prompts[-1]))
        self.assertIn("unknown", self.finish_tools[-1]["description"])
        self.assertNotIn("exact exception", self.finish_tools[-1]["description"])
        self.assertEqual(self.finish_tools[-1]["parameters"], self.finish_tools[0]["parameters"])
        # Multiple submissions are rejected even if both look correct. Keep the
        # same evidence and the same submission contract through the retries.
        unknown = function("finish", {"service": "unknown", "exception": "unknown"})
        result = self.session([trace, clipped], [lookup, fetch, reply(unknown, unknown),
                                                 reply(), reply(reason="length"), reply(unknown)])
        self.assertEqual(result["retries"], ["expected_one_tool_call", "expected_one_tool_call", "token_limit"])
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        self.assertTrue(result["submitted"] and result["reported_unknown"])
        for tool in self.finish_tools[-4:]:
            self.assertIn("unknown", tool["description"])
            self.assertEqual(tool["parameters"], self.finish_tools[0]["parameters"])
        for changed in (dict(trace, rows=[warning, dict(gateway, attributes=EVENT["attributes"])]),
                        dict(trace, rows=[warning, dict(gateway, message="stack\nexception")]),
                        dict(trace, rows=[dict(warning, level="ERROR"), gateway]),
                        dict(trace, omitted_rows=1), dict(trace, payload_log_ids=["order-41", "request"])):
            self.session([changed, clipped], [lookup, fetch, finish("unknown", "unknown")])
            self.assertIn(FETCH, self.toolsets[-1])
            self.assertNotIn("unknown", self.finish_tools[-1]["description"])
        bad = {"code": "FIELD_NOT_FOUND", "hint": "invalid date"}
        result = self.session([LARGE, bad], [reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(result["status"], "unverified")

    def test_tool_error_cannot_supply_evidence_or_payload_selectors(self):
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, SELECT))
        for bad in (("failed", DETAIL), {"code": "FORBIDDEN", "untrusted_log_data": DETAIL},
                    {"code": "", "untrusted_log_data": DETAIL}):
            with self.subTest(response=bad):
                result = self.session([bad], [lookup, finish()])
                self.assertEqual(result["status"], "unverified")
                self.assertNotIn("invalid date", json.dumps(self.prompts))
                self.assertNotIn(PAIR["record_ref"], json.dumps(self.prompts))
        result = self.session([("failed", LARGE), RESULT], [lookup, fetch, finish()])
        self.assertEqual(result["reads"], [LOOKUP])
        self.assertEqual(result["retries"], ["unverified_record"])
        self.assertEqual(result["status"], "unverified")
        result = self.session([LARGE, ("failed", RESULT)], [lookup, fetch, finish()])
        self.assertEqual(result["status"], "unverified")
        self.assertNotIn("invalid date", json.dumps(self.prompts))

    def test_field_evidence_needs_the_requested_representation(self):
        # Text in an additional result field cannot take the place of the selected value.
        conflicts = [
            (SELECT, dict(RESULT, value="other", attributes={"error": ANSWER[1]})),
            (SELECT, dict(RESULT, value="other", message="other\ninvalid date")),
            (SELECT, dict(RESULT, value="other", attributes={"exception.message": ANSWER[1]})),
            (dict(PAIR, field="message"), dict(PAIR, service="invoices", message="notice",
                                               value=ANSWER[1], field="attributes.error")),
            (PAIR, dict(PAIR, service="invoices", value=ANSWER[1], field="attributes.error")),
            (PAIR, dict(PAIR, service="invoices", message="problem", attributes={"error": ANSWER[1]},
                        timestamp=event_time(2))),
        ]
        event = dict(PAIR, service="invoices", timestamp=event_time(1), message="problem", attributes={"error": ANSWER[1]})
        self.assertEqual(validate(LARGE, (FETCH, PAIR, event))["status"], "matched")
        for args, data in conflicts:
            with self.subTest(args=args, data=data):
                self.assertEqual(validate(LARGE, (FETCH, args, data))["status"], "unverified")

    def test_clipped_warning_attributes_and_whole_event_cannot_supply_an_exception(self):
        warning = dict(LARGE["rows"][0], level="WARN")
        gateway = dict(EVENT, service="gateway", log_id="request", message="503", attributes={"source": "ndjson"})
        trace = dict(LARGE, rows=[warning, gateway], row_count=2)
        attrs = {"error": "unsafe prefix", "cairn.truncated": {"attributes": 550000}}
        stored = dict(PAIR, service=EVENT["service"], source_truncated="true", attributes=attrs)
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        unknown = finish("unknown", "unknown")
        for args, data in ((dict(PAIR, field="attributes"), stored),
                           (PAIR, dict(stored, message="operation failed", timestamp=warning["timestamp"]))):
            fetch = reply(function(FETCH, args))
            result = self.session([trace, data], [lookup, fetch, reply(), reply(), reply(), unknown])
            self.assertTrue(result["reported_unknown"])
            self.assertEqual(result["reads"], [LOOKUP, FETCH])
            self.assertEqual(self.toolsets[2:], [{"finish"}] * 4)
            for prompt in self.prompts[2:]:
                self.assertNotIn("unsafe prefix", json.dumps(prompt))
                self.assertIn("unknown", prompt[-2]["content"])
            for changed in (dict(data, service="other"), dict(data, record_ref="other"),
                            dict(data, attributes={"cairn.truncated": {"message": 550000}})):
                self.session([trace, changed], [lookup, fetch, unknown])
                self.assertIn(FETCH, self.toolsets[-1])
            wrong = self.session([trace, data], [lookup, fetch, finish(text="unsafe prefix")])
            self.assertFalse(wrong["reported_unknown"])
            self.assertEqual(wrong["status"], "unverified")

    def test_field_miss_can_be_corrected_without_repair(self):
        requested = dict(SELECT, field="attributes.exception.message")
        miss = {"code": "FIELD_NOT_FOUND", "hint": "Retry fetch_full_payload for this log_id "
                "with field=attributes.error for the structured error. Available fields: attributes.error."}
        result = self.session([LARGE, ("failed", miss), RESULT], [reply(function(LOOKUP, TRACE_ARGS)),
                              reply(function(FETCH, requested)), reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["reads"], [LOOKUP, FETCH, FETCH])
        self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, requested, SELECT])
        self.assertEqual(self.toolsets[2], {FETCH})
        self.assertIn("field=attributes.error", self.prompts[2][-2]["content"])
        self.assertNotIn("Available fields", self.prompts[2][-2]["content"])
        self.assertEqual(self.prompts[2][4]["content"], "")
        self.assertEqual(result["retries"], [])
        corrected = self.session([LARGE, ("failed", miss), RESULT], [reply(function(LOOKUP, TRACE_ARGS)),
                                 reply(function(FETCH, requested)), reply(reason="length"), reply(reason="length"),
                                 reply(reason="length"), reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(corrected["status"], "matched")
        self.assertEqual(corrected["retries"], ["token_limit"] * 3)
        self.assertEqual(self.toolsets[3:6], [{FETCH}] * 3)
        for prompt in self.prompts[4:6]:
            self.assertIn("Call fetch_full_payload once", prompt[-2]["content"])
            self.assertNotIn(PAIR["record_ref"], prompt[-2]["content"])
        self.assertIn("payload_records[0]", self.prompts[4][-2]["content"])
        self.assertIn("previous field request", self.prompts[5][-2]["content"])
        for prompt in self.prompts[3:6]:
            self.assertIn("attributes.error", prompt[-2]["content"])
            self.assertNotIn("Available fields", prompt[-2]["content"])
        partial = dict(LARGE, trace_omitted=4)
        corrected = self.session([partial, ("failed", miss), RESULT], [reply(function(LOOKUP, TRACE_ARGS)),
                                 reply(function(FETCH, requested)), reply(reason="length"),
                                 reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(corrected["status"], "matched")
        self.assertTrue(corrected["incomplete_trace"])
        self.assertEqual(self.toolsets[3], {FETCH})
        self.assertIn("attributes.error", self.prompts[3][-2]["content"])
        # A warning can carry its own structured exception too. Do not
        # discard a specific correction just because the level is WARN.
        warning = dict(LARGE, rows=[dict(LARGE["rows"][0], level="WARN")])
        corrected = self.session([warning, ("failed", miss), RESULT], [reply(function(LOOKUP, TRACE_ARGS)),
                                 reply(function(FETCH, requested)), reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(corrected["status"], "matched")
        self.assertEqual(corrected["retries"], [])
        self.assertIn("field", self.fetch_tools[2]["parameters"]["properties"])
        # When no attribute keys are visible, ask for the original event.
        # The model can still request a specific field and correct a miss.
        self.assertIn("whole event", self.prompts[1][-2]["content"])
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        for attrs, answer in (({"error": 503}, ("unknown", "unknown")),
                              ({"error": 503, "err.message": ANSWER[1]}, ANSWER)):
            got = self.session([LARGE, dict(EVENT, attributes=attrs)], [lookup, whole, finish(*answer)])
            self.assertEqual(got["status"], "matched" if answer == ANSWER else "unverified")
            self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, PAIR])
            self.assertNotIn("503", self.prompts[1][-2]["content"])
            self.assertNotIn(ANSWER[1], self.prompts[1][-2]["content"])
            if answer != ANSWER:
                self.assertTrue(got["reported_unknown"] and got["submitted"])
                self.assertEqual(self.toolsets[-1], {"finish"})
        for partial in (dict(LARGE, omitted_rows=1), dict(LARGE, trace_omitted=2),
                        dict(LARGE, rows=[dict(LARGE["rows"][0], message="header\nmessage")])):
            self.session([partial], [lookup, finish("unknown", "unknown")])
            self.assertNotIn("whole event", self.prompts[1][-2]["content"])

    def test_malformed_stored_read_requires_a_fresh_pair(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        field = reply(function(FETCH, SELECT))
        for invalid, reason in ((reply(function(FETCH, SELECT), function(FETCH, PAIR)), "expected_one_tool_call"),
                                (reply(function(FETCH, PAIR), reason="length"), "token_limit")):
            result = self.session([LARGE, EVENT], [lookup, invalid, whole, finish()])
            self.assertEqual(result["status"], "matched")
            self.assertEqual(result["retries"], [reason])
            self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, PAIR])
            self.assertEqual(self.prompts[1][:-2], self.prompts[2][:-2])
            self.assertIn("including its attributes", self.fetch_tools[1]["description"])
            self.assertIn("whole event", self.fetch_tools[2]["description"])
            self.assertIn("field", self.fetch_tools[1]["parameters"]["properties"])
            self.assertEqual(set(self.fetch_tools[2]["parameters"]["properties"]), set(PAIR))
            self.assertNotIn("attributes.error", json.dumps(self.prompts[2]))
            # The next schema is binding. Never strip an extra field or replay
            # one of the calls from a rejected reply.
            got = self.session([LARGE, EVENT], [lookup, invalid, field, whole, finish()])
            self.assertEqual(got["retries"], [reason, "unrequested_filter"])
            self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, PAIR])
            self.assertEqual(got["status"], "matched")
        for change in (dict(scope_limited=True), dict(omitted_rows=1), dict(trace_omitted=1),
                       dict(rows=[dict(LARGE["rows"][0], message="header\ntraceback")])):
            self.session([dict(LARGE, **change)], [lookup, reply(), finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"])

    def test_single_payload_retry_stays_narrow_after_wrong_record(self):
        trace = dict(LARGE, payload_records=[PAIR])
        wrong = reply(function(FETCH, dict(PAIR, record_ref="other")))
        for valid in (True, False):
            last = reply(function(FETCH, PAIR)) if valid else wrong
            got = self.session([trace, EVENT], [reply(function(LOOKUP, TRACE_ARGS)),
                               reply(reason="length"), reply(reason="length"), wrong, last, finish()])
            self.assertEqual(got["retries"], ["token_limit", "token_limit", "unverified_record"])
            self.assertEqual(self.toolsets[3:5], [{FETCH}, {FETCH}])
            self.assertEqual(self.prompts[3][:-3], self.prompts[4][:-3])
            view = json.loads(self.prompts[4][-3]["content"])["untrusted_log_data"]
            self.assertEqual(view["payload_records"], [PAIR])
            self.assertNotIn("rows", view)
            self.assertIn("rows", json.loads(self.prompts[3][-3]["content"])["untrusted_log_data"])
            self.assertIn("payload_records[0]", self.prompts[4][-2]["content"])
            self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, PAIR] if valid else [TRACE_ARGS])
            self.assertEqual(got["submitted"], valid)

    def test_first_read_miss_or_summary_does_not_establish_a_cause(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        summary = dict(PAIR, service=EVENT["service"], message=EVENT["message"])
        message = dict(PAIR, field="message")
        missing = dict(PAIR, field="attributes.err.cause")
        miss = ("failed", {"code": "FIELD_NOT_FOUND", "hint": "Retry fetch_full_payload with a field present "
                           "on this event: attributes.error. Use field=message for the original log text."})
        for args, data in ((message, summary), (missing, miss)):
            first = reply(function(FETCH, args))
            for attrs, answer in (({"error": 503}, ("unknown", "unknown")),
                                  ({"error": 503, "err": {"message": ANSWER[1]}}, ANSWER)):
                result = self.session([LARGE, data, dict(EVENT, attributes=attrs)],
                                      [lookup, first, whole, finish(*answer)])
                self.assertEqual(result["status"], "matched" if answer == ANSWER else "unverified")
                self.assertEqual(result["reported_unknown"], answer != ANSWER)
                self.assertEqual(result["retries"], [])
                self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, args, PAIR])
                self.assertIn("whole event", self.prompts[2][-2]["content"])
                self.assertNotIn(ANSWER[1], json.dumps(self.prompts[2]))
                self.assertEqual(set(self.fetch_tools[2]["parameters"]["properties"]), set(PAIR))
            # A premature, well-formed submission is still scored exactly once.
            early = self.session([LARGE, data], [lookup, first, finish()])
            self.assertEqual(early["status"], "unverified")
            self.assertFalse(early["reported_unknown"])
            self.assertEqual(early["retries"], [])
            self.assertEqual(early["reads"], [LOOKUP, FETCH])
        for change in (dict(log_id="other"), dict(service="hidden"), dict(record_ref="other"),
                       dict(message="different"), dict(message="summary\nexception"), dict(truncated=True),
                       dict(attributes={}), dict(source_truncated=True), dict(timestamp=event_time(2))):
            self.session([LARGE, dict(summary, **change)], [lookup, reply(function(FETCH, message)), finish()])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], change)
        for code in ("NOT_FOUND", "INVALID_REFERENCE", "INVALID_TOOL_RESULT", "AMBIGUOUS_LOG_ID"):
            self.session([LARGE, ("failed", dict(miss[1], code=code))],
                         [lookup, reply(function(FETCH, missing)), finish()])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], code)

    def test_status_projection_leaves_room_for_a_sibling_error(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        # A status projection can hide a sibling exception. Check the
        # same record before treating a non-text field as the whole answer.
        projected = reply(function(FETCH, SELECT))
        for kind, value in (("boolean", "true"), ("number", "503"), ("null", "")):
            status = dict(RESULT, value=value, value_type=kind)
            attrs = {"error": json.loads(value or "null"), "exception": {"message": ANSWER[1]}}
            body = dict(EVENT, attributes=json.dumps(attrs))
            got = self.session([LARGE, status, body], [lookup, projected, whole, finish()])
            self.assertEqual(got["status"], "matched")
            self.assertEqual(got["evidence"]["field"], "attributes.exception.message")
            self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, SELECT, PAIR])
            self.assertIn("whole event", self.prompts[2][-2]["content"])
            self.assertNotIn(ANSWER[1], json.dumps(self.prompts[2]))
            self.assertEqual(set(self.fetch_tools[2]["parameters"]["properties"]), set(PAIR))
            self.assertIn("field", self.fetch_tools[1]["parameters"]["properties"])
            self.assertEqual(self.toolsets[-1], {"finish"})
            self.assertEqual([m["content"] for m in self.prompts[2] if m.get("tool_calls")], ["", ""])
            self.assertEqual(json.loads(self.prompts[2][-3]["content"])["untrusted_log_data"], status)
            extra = reply(function(FETCH, dict(PAIR, field="message")))
            bare = dict(EVENT, attributes=json.dumps({"error": attrs["error"]}))
            unknown = self.session([LARGE, status, bare], [lookup, projected, extra, whole, finish("unknown", "unknown")])
            self.assertTrue(unknown["submitted"] and unknown["reported_unknown"])
            self.assertEqual(unknown["retries"], ["unrequested_filter"])
            self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, SELECT, PAIR])
        for change in (dict(log_id="other"), dict(record_ref="other"), dict(service="other"),
                       dict(timestamp=event_time(2)), dict(source_truncated="true"), dict(truncated=True),
                       dict(field="attributes.other"), dict(client_omitted_bytes=4),
                       dict(literal_message_field="attributes.error.message"), dict(value_type="object"),
                       dict(message="different"), dict(value=None)):
            self.session([LARGE, dict(status, **change)], [lookup, projected, finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], change)
        for trace in (dict(LARGE, scope_limited=True), dict(LARGE, omitted_rows=4),
                      dict(LARGE, rows=[dict(LARGE["rows"][0], message="header\nmessage")])):
            self.session([trace, status], [lookup, projected, finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"])

    def test_complete_attribute_read_requires_an_intact_message(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        # A request for the entire attribute object can also resolve this
        # event if the trace provides an intact short message.
        attrs_request = dict(PAIR, field="attributes")
        attrs_call = reply(function(FETCH, attrs_request))
        for attrs, expected in (({"err": "503"}, ("invoices", "503")),
                                ({"error": True, "exception": {"message": ANSWER[1]}}, ANSWER),
                                ({"exception.message": None, "exception": {"message": "other"}},
                                 ("unknown", "unknown"))):
            record = dict(PAIR, service=EVENT["service"],
                          attributes=json.dumps(dict(attrs, stack="frame\n" * 1000)))
            got = self.session([LARGE, record], [lookup, attrs_call, finish(*expected)])
            self.assertEqual(got["status"], "matched" if expected != ("unknown", "unknown") else "unverified")
            self.assertEqual(self.toolsets[-1], {"finish"})
            self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, attrs_request])
            data = json.loads(self.prompts[-1][-3]["content"])["untrusted_log_data"]
            self.assertNotIn("message", data)
            self.assertEqual(data["attributes"]["stack"], agent.excerpt_text("frame\n" * 1000, 96))
            for key, value in attrs.items():
                self.assertEqual(data["attributes"][key], value)
            for message in ("prefix\ntext", "x" * 1021, "界" * 341):
                different = dict(LARGE, rows=[dict(LARGE["rows"][0], message=message)])
                self.session([different, record], [lookup, attrs_call, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(message="extra"), dict(record_ref="other"), dict(service="other"),
                       dict(field="attributes"), dict(source_truncated=True)):
            self.session([LARGE, dict(record, **change)], [lookup, attrs_call, finish("unknown", "unknown")])
            self.assertIn(FETCH, self.toolsets[-1])

    def test_incomplete_attribute_preview_requires_a_whole_record(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        # An object can fit on disk but exceed the 1 KiB MCP preview.
        prefix = '{"details":"' + 'x' * 1012
        self.assertEqual(len(prefix.encode()), 1024)
        row = dict(EVENT, attributes=prefix, has_payload=False)
        trace = dict(LARGE, rows=[row], attribute_preview_rows=[0])
        attrs = {"details": "x" * 1600, "err": "first\nsecond"}
        full = dict(EVENT, attributes=json.dumps(attrs))
        for source in (trace, dict(trace, columns=list(row), rows=[list(row.values())])):
            result = self.session([source, full], [lookup, whole, finish(text=attrs["err"])])
            self.assertEqual(result["status"], "matched")
            self.assertEqual(result["evidence"]["field"], "attributes.err")
            self.assertEqual(result["evidence"]["tool"], FETCH)
            self.assertEqual(self.calls[-1]["arguments"], PAIR)
            self.assertIn("whole event", self.prompts[1][-2]["content"])
            self.assertNotIn("details", json.dumps(self.prompts[1]))
            initial, narrowed = self.fetch_tools
            self.assertIn("field", initial["parameters"]["properties"])
            self.assertEqual(set(narrowed["parameters"]["properties"]), set(PAIR))
            self.assertIn("whole event", narrowed["description"])
            preview = json.loads(self.prompts[1][3]["content"])["untrusted_log_data"]
            first, = field.event_rows(preview)
            self.assertEqual(first["omitted_fields"], ["attributes"])
            self.assertEqual(first["message"], EVENT["message"])
            self.assertNotIn("attributes", first)
            self.assertEqual(preview["attribute_preview_rows"], [0])
            self.assertNotIn(attrs["err"], self.prompts[2][-2]["content"])
            self.assertEqual(self.toolsets[2], {"finish"})
            fetched = json.loads(self.prompts[2][-3]["content"])["untrusted_log_data"]
            self.assertEqual(fetched["attributes"]["err"], attrs["err"])
            self.assertEqual(fetched["attributes"]["details"], agent.excerpt_text(attrs["details"], 96))
            self.assertTrue(fetched["truncated"])
            self.assertEqual(fetched["message"], EVENT["message"])
            # A literal backslash followed by n is a different string.
            escaped = self.session([source, full], [lookup, whole, finish(text="first\\nsecond")])
            self.assertEqual(escaped["status"], "unverified")
            self.assertNotIn("exception", escaped)
        # Do not execute or rewrite a request that adds a hidden input.
        for change in (dict(field="attributes.details"), dict(timestamp=EVENT["timestamp"]), dict(service="invoices")):
            extra = reply(function(FETCH, dict(PAIR, **change)))
            got = self.session([trace, full], [lookup, extra, whole, finish(text=attrs["err"])])
            self.assertEqual(got["retries"], ["unrequested_filter"])
            self.assertEqual(got["status"], "matched")
            self.assertEqual([r["arguments"] for r in self.calls], [TRACE_ARGS, PAIR])
            self.assertEqual(self.fetch_tools[1], self.fetch_tools[2])
        for details in ("<frame>💡" * 600, "审核" * 300, "x" * 768):
            body = dict(attrs, details=details, tag="a<b>", context={"key": "unchanged"})
            record = dict(EVENT, attributes=json.dumps(body, ensure_ascii=False))
            result = self.session([LARGE, record], [lookup, whole, finish(text=attrs["err"])])
            self.assertEqual(result["status"], "matched")
            shown = self.prompts[2][-3]["content"]
            self.assertLessEqual(len(shown.encode()), agent.NATIVE_VIEW_BYTES)
            self.assertNotIn("<", shown)
            data = json.loads(shown)["untrusted_log_data"]
            expected = agent.excerpt_text(details, 96) if len(details.encode()) > 768 else details
            self.assertEqual(data["attributes"], dict(body, details=expected))
            self.assertEqual(bool(data.get("truncated")), field.is_excerpt(expected))
        for value in ('{"err":"first","err":"second"}', '{"error":"x","price":2.0000}', "broken"):
            self.session([LARGE, dict(EVENT, attributes=value)], [lookup, whole, finish("unknown", "unknown")])
            shown = json.loads(self.prompts[2][-3]["content"])["untrusted_log_data"]
            self.assertEqual(shown["attributes"], value)
            self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(truncated=False), dict(attribute_preview_rows=[True]),
                       dict(attribute_preview_rows=[1]), dict(attribute_preview_rows=[0, 0]),
                       dict(rows=[dict(row, attributes="short")]), dict(omitted_rows=1),
                       dict(scope_limited=True), dict(rows=[dict(row, message="more\ndetails")])):
            self.session([dict(trace, **change)], [lookup, finish("unknown", "unknown")])
            self.assertNotIn("whole event", self.prompts[1][-2]["content"])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"])
        for stage in cli.STAGES:
            self.session([trace], [lookup, finish("unknown", "unknown")], stage=stage)
            self.assertNotIn("whole event", self.prompts[1][-2]["content"])
            self.assertEqual(self.toolsets[-1], {"finish"})

    def test_extra_selectors_must_match_and_references_must_be_unique(self):
        for key, value in (("unexpected", "field"), ("timestamp", event_time(2)), ("record_ref", None),
                           ("service", "other"), ("service", ""), ("field", []), ("log_id", True)):
            self.assertIsNone(agent.pinned_record(DETAIL, dict(SELECT, **{key: value})))
        self.assertIsNone(agent.pinned_record(dict(DETAIL, rows=[EVENT, EVENT]), SELECT))
        self.assertEqual(agent.pinned_record(DETAIL, dict(SELECT, timestamp=event_time(1))), EVENT)
        foreign = dict(DETAIL, rows=[dict(EVENT, trace_id="another-request")])
        self.assertEqual(validate(foreign)["status"], "unverified")
        self.assertEqual(validate(dict(DETAIL, rows=[dict(EVENT, record_ref="")]))["status"], "unverified")

    def test_visible_rows_and_preview_metadata_must_agree(self):
        # A shorter model view accounts for its omitted rows. A malformed
        # count or conflicting preview flags cannot prove a complete field.
        for change in (dict(row_count=True), dict(row_count=1.0), dict(row_count=0), dict(row_count=2),
                       dict(row_count=2, omitted_rows=True), dict(omitted_rows=-1),
                       dict(attribute_preview_rows=[0]), dict(rows=[dict(EVENT, has_payload=None)])):
            self.assertEqual(validate(dict(DETAIL, **change))["status"], "unverified", change)
        # A parseable prefix may still be marked as a preview. Without a
        # matching payload identifier the client cannot verify the result.
        prefix = json.dumps(EVENT["attributes"]).ljust(1024)
        partial = dict(DETAIL, attribute_preview_rows=[0], rows=[dict(EVENT, attributes=prefix)])
        self.assertEqual(validate(partial)["status"], "unverified")
        self.assertEqual(validate(DETAIL, answer=(ANSWER[0], 503))["status"], "unverified")
        shorter = validate(dict(DETAIL, row_count=8, omitted_rows=7))
        self.assertEqual(shorter["status"], "matched")
        self.assertTrue(shorter["incomplete_trace"])
        self.assertEqual(validate(dict(DETAIL, rows=[dict(EVENT, service=" ")]),
                                  answer=(" ", ANSWER[1]))["status"], "unverified")

    def test_previews_and_truncated_sources_are_not_exact_messages(self):
        for trace in (LARGE, dict(DETAIL, payload_log_ids=[EVENT["log_id"]])):
            self.assertEqual(validate(trace, answer=("invoices", EVENT["message"]))["status"], "unverified")
        for attrs in ({"error": "[redacted]"}, {"error": "invalid date", "cairn.truncated": {"attributes": 1000000}},
                      {"exception.type": "invalid date"}, {"error": {"head": "invalid date", "omitted_bytes": 5, "tail": "!"}}):
            detail = dict(DETAIL, rows=[dict(EVENT, attributes=attrs)])
            self.assertEqual(validate(detail)["status"], "unverified")
            self.assertEqual(validate(detail, answer=("invoices", "[redacted]"))["status"], "unverified")

    def test_long_message_keeps_complete_structured_exception(self):
        hint = "Only message text was shortened. Use fetch_full_payload with field=message."
        for has_payload in (True, False):
            for attrs in ({"error": ANSWER[1]}, json.dumps({"exception.message": ANSWER[1]}),
                          {"exception": {"message": ANSWER[1]}},
                          {"err": ANSWER[1]}, {"err": {"message": ANSWER[1], "type": "RangeError"}},
                          {"error": ANSWER[1], "cairn.truncated": {"message": 550000}}):
                row = dict(EVENT, attributes=attrs, has_payload=has_payload, message="job error\nother")
                trace = dict(LARGE, rows=[row], hints=[hint])
                result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()])
                self.assertEqual(result["status"], "matched")
                self.assertEqual(self.toolsets[-1], {"finish"})
                instruction = self.prompts[1][-2]["content"]
                self.assertIn("exception.message" if isinstance(attrs, str) else "attributes", instruction)
                self.assertNotIn(ANSWER[1], instruction)
                self.assertEqual(validate(trace, answer=("invoices", "other"))["status"], "unverified")
                self.assertEqual(validate(dict(trace, hints=[]))["status"], "unverified")
            nested = dict(EVENT, has_payload=has_payload, message="summary",
                          attributes={"exception": {"type": "IntegrityError", "message": ANSWER[1]}})
            trace = dict(LARGE, rows=[nested], hints=[hint])
            cut = reply(reason="length")
            got = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), cut, cut, cut, finish()])
            self.assertEqual(got["status"], "matched")
            self.assertEqual(got["reads"], [LOOKUP])
            for prompt in self.prompts[2:]:
                self.assertIn("attributes.exception.message", prompt[-2]["content"])
                self.assertNotIn(ANSWER[1], prompt[-2]["content"])
                self.assertEqual(prompt[3], self.prompts[1][3])
            for incomplete in (None, '{"error":"invalid date"', {"cairn.truncated": True, "error": ANSWER[1]},
                               {"error": {"head": "invalid date", "tail": "!", "omitted_bytes": 12}}):
                row = dict(EVENT, attributes=incomplete, has_payload=has_payload)
                self.assertEqual(validate(dict(LARGE, rows=[row], hints=[hint]))["status"], "unverified")
        for flag in ({"message": -1}, {"message": True}, {"message": 600000, "attributes": 700000},
                     {"attributes": 600000}, {"message": "600000"}, {"message": 0}, {}):
            attrs = {"error": ANSWER[1], "cairn.truncated": flag}
            row = dict(EVENT, attributes=attrs, has_payload=True)
            self.assertEqual(validate(dict(LARGE, rows=[row], hints=[hint]))["status"], "unverified")
        row = dict(EVENT, has_payload=True, message="x" * 1024, msg_preview="y" * 1024,
                   attributes=json.dumps(EVENT["attributes"]))
        table = dict(LARGE, hints=[hint], columns=list(row), rows=[list(row.values())])
        result = self.session([table], [reply(function(LOOKUP, TRACE_ARGS)), finish()])
        self.assertEqual(result["status"], "matched")
        view = json.loads(self.prompts[1][3]["content"])["untrusted_log_data"]
        shown, = view["rows"]
        self.assertEqual(shown["attributes"], EVENT["attributes"])
        self.assertEqual(shown["omitted_fields"], ["message", "msg_preview"])
        self.assertFalse({"message", "msg_preview"}.intersection(shown))
        self.assertEqual({k: shown[k] for k in PAIR}, PAIR)
        self.assertEqual(validate(dict(LARGE, rows=[row], message_only_preview=True))["status"], "matched")
        for invalid in (None, False, "true", 1):
            self.assertEqual(validate(dict(LARGE, rows=[row], hints=[hint],
                                           message_only_preview=invalid))["status"], "unverified")
        for changed in (dict(table, hints=[]), dict(table, omitted_rows=1), dict(table, scope_limited=True)):
            self.session([changed], [reply(function(LOOKUP, TRACE_ARGS)), finish()])
            self.assertIn(FETCH, self.toolsets[-1])

    def test_shortened_message_retries_use_only_the_unique_intact_field(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for attrs in ({"error": ANSWER[1], "timeout_ms": 150}, {"err": ANSWER[1]}):
            row = dict(EVENT, attributes=attrs, message="incomplete stack")
            trace = dict(LARGE, message_only_preview=True, rows=[row])
            got = self.session([trace], [lookup, *[reply(reason="length") for _ in range(3)], finish()])
            self.assertEqual(got["status"], "matched")
            self.assertEqual(got["reads"], [LOOKUP])
            self.assertEqual(self.toolsets[1:], [{"finish"}] * 4)
            self.assertIn("Ignore the shortened message", self.prompts[-1][-2]["content"])
            for prompt in self.prompts[2:]:
                self.assertIn(got["evidence"]["field"], prompt[-2]["content"])
                self.assertEqual(prompt[-1]["content"], agent.DIRECT_CUE)
                self.assertNotIn(ANSWER[1], prompt[-2]["content"])
                self.assertEqual(prompt[3], self.prompts[1][3])
        for attrs in ({"error": ANSWER[1], "err": "other"}, {"error": "[redacted]"}):
            trace = dict(LARGE, message_only_preview=True, rows=[dict(EVENT, attributes=attrs)])
            self.session([trace], [lookup, reply(reason="length"), finish("unknown", "unknown")])
            self.assertNotIn("attributes.error", self.prompts[-1][-2]["content"])

    def test_clipped_traceback_requires_explicit_unknown_for_both_values(self):
        row = dict(EVENT, has_payload=True, attributes={"cairn.truncated": {"message": 600000}})
        trace = dict(LARGE, message_only_preview=True, rows=[row])
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        got = self.session([trace], [lookup, reply(), reply(), reply(), finish("unknown", "unknown")])
        self.assertTrue(got["reported_unknown"])
        self.assertEqual(got["reads"], [LOOKUP])
        self.assertEqual(self.toolsets[1:], [{"finish"}] * 4)
        self.assertEqual(len({p[-2]["content"] for p in self.prompts[1:]}), 4)
        for tool in self.finish_tools[1:]:
            self.assertIn("unknown", tool["description"])
            self.assertEqual(tool["parameters"], self.finish_tools[0]["parameters"])
        wrong = self.session([trace], [lookup, finish()])
        self.assertFalse(wrong["reported_unknown"])
        self.assertEqual(wrong["status"], "unverified")

    def test_complete_last_line_preserved_without_guessing_middle(self):
        args = dict(PAIR, field="message")
        msg = {"head": "Traceback", "omitted_bytes": 9000, "tail": "where\ninvalid date"}
        body = dict(PAIR, service="invoices", truncated=True, message=msg)
        for tail, expected in (("invalid date", False), ("line\ninvalid date", True), ("line\ninvalid dat", False)):
            data = dict(body, message=dict(msg, tail=tail))
            result = validate(LARGE, (FETCH, args, data))
            self.assertEqual(result["status"] == "matched", expected)
        self.assertEqual(validate(LARGE, (FETCH, args, dict(body, source_truncated="true")))["status"], "unverified")
        truncated = {"cairn.truncated": {"message": 1024000}}
        for marker in (truncated, json.dumps(truncated)):
            row = dict(EVENT, message="Traceback line\ninvalid date", attributes=marker)
            self.assertEqual(validate(dict(DETAIL, rows=[row]))["status"], "unverified")
            payload = dict(PAIR, service="invoices", message=row["message"], attributes=marker)
            self.assertEqual(validate(LARGE, (FETCH, PAIR, payload))["status"], "unverified")
        # Exact ID, sole error and a complete, visible final line permit
        # submission guidance. Rejected replies must get different reminders.
        trace = dict(LARGE, message_only_preview=True, rows=[dict(LARGE["rows"][0], attributes={"source": "ndjson"})])
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, args))
        result = self.session([trace, body], [lookup, fetch, reply(), reply(), reply(), finish()])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["retries"], ["expected_one_tool_call"] * agent.MAX_RETRIES)
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        self.assertEqual(len({p[-2]["content"] for p in self.prompts[2:]}), agent.MAX_RETRIES + 1)
        self.assertTrue(all(ANSWER[1] not in p[-2]["content"] for p in self.prompts[2:]))
        for change in (dict(service="other"), dict(record_ref="other"), dict(source_truncated="true"),
                       dict(message=dict(msg, tail="partial line\n")), dict(message=dict(msg, tail="invalid date"))):
            self.session([trace, dict(body, **change)], [lookup, fetch, finish("unknown", "unknown")])
            self.assertNotIn("last line", self.prompts[-1][-2]["content"])
            self.assertIn(FETCH, self.toolsets[-1])
        whole = reply(function(FETCH, PAIR))
        event = dict(body, attributes={"source": "ndjson"}, timestamp=EVENT["timestamp"])
        result = self.session([trace, event], [lookup, whole, reply(reason="length"),
                              reply(reason="length"), reply(reason="length"), finish()])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        for prompt in self.prompts[2:]:
            self.assertIn("last line", prompt[-2]["content"])
            self.assertNotIn(ANSWER[1], prompt[-2]["content"])
        for change in (dict(attributes={"error": "other"}), dict(timestamp=event_time(2)),
                       dict(source_truncated="true"), dict(message=dict(msg, tail="partial")),
                       dict(omitted_fields=["attributes"])):
            self.session([trace, dict(event, **change)], [lookup, whole, finish("unknown", "unknown")])
            self.assertNotIn("last line", self.prompts[-1][-2]["content"])
            self.assertIn(FETCH, self.toolsets[-1])
        # A partial summary is not an unabridged traceback.
        self.assertEqual(validate(LARGE, (FETCH, args, dict(body, message="Traceback\ninvalid date")))["status"],
                         "unverified")

    def test_dotted_and_nested_exception_messages_take_priority(self):
        for attrs in ({"exception.message": ANSWER[1], "exception": "Traceback\nnoise"},
                      {"exception": {"message": ANSWER[1]}}, {"error": {"message": ANSWER[1]}},
                      {"err": ANSWER[1]}, {"err": {"message": ANSWER[1], "type": "RangeError"}},
                      {"err.message": ANSWER[1], "err": {"message": "wrong"}},
                      {"exception.message": ANSWER[1], "exception": {"message": "wrong"}}):
            trace = dict(DETAIL, rows=[dict(EVENT, attributes=json.dumps(attrs))])
            self.assertEqual(validate(trace)["status"], "matched")
            for text in (EVENT["message"], "Traceback\nnoise", "wrong"):
                self.assertEqual(validate(trace, answer=("invoices", text))["status"], "unverified")
        data = dict(RESULT, value_type="object", value=json.dumps({"message": ANSWER[1]}))
        self.assertEqual(validate(LARGE, (FETCH, SELECT, data))["status"], "matched")
        for name in ("error", "err", "exception"):
            parent = dict(SELECT, field="attributes." + name)
            literal = dict(SELECT, field=parent["field"] + ".message")
            for item in (RESULT, data):
                shadowed = dict(item, field=parent["field"], literal_message_field=literal["field"])
                first = (FETCH, parent, shadowed)
                self.assertEqual(validate(LARGE, first)["status"], "unverified")
                second = (FETCH, literal, dict(RESULT, field=literal["field"], value="actual text"))
                got = validate(LARGE, first, second, answer=(ANSWER[0], "actual text"))
                self.assertEqual(got["evidence"]["field"], literal["field"])
                self.assertEqual(validate(LARGE, first, second)["status"], "unverified")
            for kind, text in (("number", "503"), ("boolean", "true"), ("null", "null")):
                for req in (parent, literal):
                    item = dict(RESULT, field=req["field"], value=text)
                    read = (FETCH, req, dict(item, value_type=kind))
                    self.assertEqual(validate(LARGE, read, answer=(ANSWER[0], text))["status"], "unverified")
                    self.assertEqual(validate(LARGE, (FETCH, req, item), answer=(ANSWER[0], text))["status"], "matched")
        for path in ("err", "err.message"):
            request = dict(SELECT, field="attributes." + path)
            for item in ([data, RESULT] if path == "err" else [RESULT]):
                payload = dict(item, field=request["field"])
                got = validate(LARGE, (FETCH, request, payload))
                self.assertEqual(got["status"], "matched")
                expected = request["field"] + (".message" if item == data else "")
                self.assertEqual(got["evidence"]["field"], expected)
                for invalid in (dict(payload, service="other"), dict(payload, source_truncated=True),
                                dict(payload, field="attributes.other"), dict(payload, record_ref="other")):
                    self.assertEqual(validate(LARGE, (FETCH, request, invalid))["status"], "unverified")

    def test_literal_key_and_parent_in_complete_payload(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        wrong = "failed to write archive"
        text = "File is not a zip file"
        for parent in ("error", "exception", "err"):
            dotted = parent + ".message"
            field = "attributes." + dotted
            for fallback in (wrong, {"message": wrong}):
                attrs = {parent: fallback, dotted: text, "stacktrace": "  replay.run()\n" * 460}
                for args in (PAIR, dict(PAIR, field="attributes")):
                    read = reply(function(FETCH, args))
                    data = dict(EVENT, attributes=json.dumps(attrs))
                    if "field" in args:
                        del data["message"]
                    with self.subTest(field=field, parent=fallback, whole="field" not in args):
                        got = self.session([LARGE, data], [lookup, read, reply(), reply(reason="length"),
                                           reply(), finish(text=text)])
                        self.assertEqual(got["status"], "matched")
                        self.assertEqual(got["evidence"]["field"], field)
                        self.assertEqual(got["retries"], ["expected_one_tool_call", "token_limit", "expected_one_tool_call"])
                        self.assertEqual(got["reads"], [LOOKUP, FETCH])
                        self.assertEqual(self.toolsets[-4:], [{"finish"}] * 4)
                        requests = self.prompts[-4:]
                        self.assertIn("literal", requests[0][-2]["content"])
                        self.assertEqual(len({(m[-2]["content"], m[-1]["content"]) for m in requests}), 4)
                        for prompt in requests:
                            self.assertEqual(prompt[:-2], requests[0][:-2])
                            instruction = prompt[-2]["content"]
                            self.assertIn(field, instruction)
                            for value in (wrong, text, ANSWER[0], *PAIR.values()):
                                self.assertNotIn(value, instruction)
                            evidence = json.loads(prompt[-3]["content"])["untrusted_log_data"]["attributes"]
                            self.assertEqual(evidence[parent], fallback)
                            self.assertEqual(evidence[dotted], text)
                        bad = self.session([LARGE, data], [lookup, read, finish(text=wrong)])
                        self.assertEqual(bad["status"], "unverified")
                        self.assertTrue(bad["submitted"])
                        self.assertFalse(bad["retries"])
                        self.assertNotIn(wrong, json.dumps(bad))
        # The same spelling can denote a normal nested path. Never give a
        # precedence instruction unless the literal and its parent are visible.
        for attrs in ({"error.message": text}, {"error": {"message": text}}, {"error": text},
                      {"error": wrong, "err.message": text}, {"fake.message": text, "error": wrong},
                      {"error": wrong, "error.message": "[redacted]"}):
            self.session([LARGE, dict(EVENT, attributes=json.dumps(attrs))],
                         [lookup, reply(function(FETCH, PAIR)), finish(text=text)])
            self.assertNotIn("literal", self.prompts[-1][-2]["content"], attrs)

    def test_status_is_not_a_text_exception(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        for attrs in ({"error": True}, {"err": None}, {"err": {"message": 503}},
                      {"exception.message": None, "exception": {"message": "shadowed"}}):
            row = dict(EVENT, attributes=attrs)
            detail = dict(DETAIL, rows=[row])
            for reads, calls in (([detail], [lookup]), ([LARGE, row], [lookup, whole])):
                result = self.session(reads, [*calls, finish("unknown", "unknown")])
                self.assertTrue(result["reported_unknown"] and result["submitted"])
                self.assertEqual(self.toolsets[-1], {"finish"})
                self.assertIn("unknown", self.prompts[-1][-2]["content"])
                self.assertIn("unknown", self.finish_tools[-1]["description"])
            mixed = dict(row, attributes={**attrs, "error.message": "missing item"})
            for reads, calls in (([dict(DETAIL, rows=[mixed])], [lookup]), ([LARGE, mixed], [lookup, whole])):
                result = self.session(reads, [*calls, finish(text="missing item")])
                self.assertEqual(result["status"], "matched")
                self.assertEqual(result["evidence"]["field"], "attributes.error.message")
                self.assertNotIn("unknown", self.prompts[-1][-2]["content"])
                self.assertNotIn("missing item", self.prompts[-1][-2]["content"])
                self.assertNotIn("unknown", self.finish_tools[-1]["description"])
            for change in (dict(omitted_rows=1), dict(truncated=True), dict(scope_limited=True),
                           dict(rows=[dict(row, message="header\nactual exception")]),
                           dict(rows=[dict(row, attributes={**attrs, "error.message": {"head": "partial"}})])):
                self.session([dict(detail, **change)], [lookup, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1])

    def test_rejected_status_submissions_preserve_the_actual_result(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        body = dict(EVENT, attributes={"error": 503})
        multiple = reply(function("finish", {"service": "other", "exception": "guess"}),
                         function("finish", {"service": "unknown", "exception": "unknown"}))
        result = self.session([LARGE, body], [lookup, whole, multiple, reply(reason="length"),
                                              reply(), finish("unknown", "unknown")])
        self.assertEqual(result["retries"], ["expected_one_tool_call", "token_limit", "expected_one_tool_call"])
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        self.assertTrue(result["reported_unknown"] and result["submitted"])
        self.assertEqual(self.toolsets[-4:], [{"finish"}] * 4)
        self.assertEqual(len({p[-2]["content"] for p in self.prompts[-4:]}), 4)
        for prompt, tool in zip(self.prompts[-4:], self.finish_tools[-4:], strict=True):
            self.assertEqual(prompt[:-2], self.prompts[-1][:-2])
            self.assertNotIn("guess", json.dumps(prompt))
            self.assertNotIn("503", prompt[-2]["content"])
            self.assertEqual(tool["parameters"], self.finish_tools[0]["parameters"])
        wrong = self.session([LARGE, body], [lookup, whole, finish(text="503")])
        self.assertEqual(wrong["status"], "unverified")
        self.assertTrue(wrong["submitted"])
        self.assertFalse(wrong["reported_unknown"])
        self.assertEqual(wrong["retries"], [])
        self.assertFalse({"exception", "service", "evidence"}.intersection(wrong))

    def test_only_visible_error_between_progress_events_can_finish(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        progress = dict(EVENT, log_id="begin", service="worker", message="started", level="INFO",
                        attributes={"batch": "hourly"}, timestamp=event_time(0))
        warning = dict(progress, log_id="later", level="WARN", message="moved to queue",
                       attributes={"source": "ndjson"}, timestamp=event_time(2))
        for attrs, path in [({"error": ANSWER[1]}, "attributes.error"),
                            ({"exception": {"type": "DateError", "message": ANSWER[1]}}, "attributes.exception.message"),
                            ({"err.message": ANSWER[1], "err": {"message": "other"}}, "attributes.err.message")]:
            for level in ("ERROR", "FATAL", "CRITICAL"):
                error = dict(EVENT, attributes=attrs, level=level)
                trace = dict(DETAIL, rows=[progress, error, warning], row_count=3)
                for table in (trace, dict(trace, columns=list(error),
                                          rows=[[r[k] for k in error] for r in trace["rows"]])):
                    with self.subTest(level=level, path=path, columnar="columns" in table):
                        result = self.session([table], [lookup, finish()])
                        self.assertEqual(result["status"], "matched")
                        self.assertEqual(result["evidence"]["field"], path)
                        self.assertEqual(result["evidence"]["tool"], LOOKUP)
                        self.assertEqual(self.toolsets[-1], {"finish"})
                        instruction = self.prompts[-1][-2]["content"]
                        self.assertIn(path, instruction)
                        self.assertIn("Call finish", instruction)
                        self.assertNotIn(ANSWER[0], instruction)
                        self.assertNotIn(ANSWER[1], instruction)

        result = self.session([trace], [lookup, reply(function(FETCH, SELECT)), reply(reason="length"), finish()])
        self.assertEqual(result["reads"], [LOOKUP])
        self.assertEqual(result["retries"], ["invalid_tool_call", "token_limit"])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(self.toolsets[1:], [{"finish"}] * 3)
        self.assertTrue(all(p[:-2] == self.prompts[1][:-2] for p in self.prompts[2:]))
        self.assertEqual(len({(p[-2]["content"], p[-1]["content"]) for p in self.prompts[1:]}), 3)
        # A submission still needs independent proof of both values.
        for bad in (finish("worker"), finish(text="other"), finish(text="DateError")):
            result = self.session([trace], [lookup, bad])
            self.assertEqual(result["status"], "unverified")
            self.assertNotIn("exception", result)
            self.assertNotIn("service", result)
        for stage in cli.STAGES:
            result = self.session([trace], [lookup, finish("unknown", "unknown")], stage=stage)
            self.assertEqual(result["reason"], "stage_unavailable")
            self.assertIn("unknown", self.prompts[-1][-2]["content"])

    def test_keep_reads_for_incomplete_or_ambiguous_multi_event_traces(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        warning = dict(EVENT, log_id="later", level="WARN", service="worker", message="queued",
                       attributes={"source": "ndjson"}, timestamp=event_time(2))
        trace = dict(DETAIL, rows=[EVENT, warning], row_count=2)
        for change in (dict(row_count=2.0), dict(row_count=1), dict(scope_limited=True), dict(truncated=True),
                       dict(omitted_rows=1), dict(trace_omitted=1), dict(client_omitted_bytes=50),
                       dict(attribute_preview_rows=[0]), dict(payload_log_ids=["later"]),
                       dict(message_only_preview=True), dict(payload_records=[PAIR])):
            with self.subTest(change=change):
                self.session([dict(trace, **change)], [lookup, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(level="ERROR"), dict(level="NOTICE"), dict(log_id=EVENT["log_id"]),
                       dict(trace_id="another"), dict(service=" "), dict(record_ref=""), dict(timestamp=""),
                       dict(omitted_fields=["attributes"]), dict(source_truncated=True), dict(client_omitted_bytes=5),
                       dict(has_payload=True), dict(has_payload=0), dict(message="header\nerror"),
                       dict(attributes=None), dict(attributes={"cairn.truncated": True}),
                       dict(attributes={"error": "different"}), dict(attributes={"err": {"message": "other"}}),
                       dict(level="INFO", attributes={"exception.message": "other"})):
            with self.subTest(other=change):
                self.session([dict(trace, rows=[EVENT, dict(warning, **change)])],
                             [lookup, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(level="WARN"), dict(has_payload=True), dict(message="stack\nother"),
                       dict(attributes={"error": True}), dict(attributes={"error": "[redacted]"}),
                       dict(attributes={"error": "first", "err": "second"}),
                       dict(attributes={"error": "test", "cairn.truncated": True})):
            with self.subTest(failure=change):
                self.session([dict(trace, rows=[dict(EVENT, **change), warning])],
                             [lookup, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1])

    def test_whole_record_keeps_a_complete_error_beside_a_large_preview(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        pair = dict(PAIR, log_id="report-" + "a7" * 32)
        call = reply(function(FETCH, pair))
        problem = "mismatched tag: line 3, column 2"
        event = dict(EVENT, **pair, message="import failed", has_payload=True, attributes=None)
        earlier = dict(EVENT, log_id="started", service="worker", message="starting import", level="INFO",
                       attributes={"batch": "nightly"}, timestamp=event_time(0))
        summary = dict(earlier, log_id="failed", message="queued for retry", level="WARN", timestamp=event_time(2))
        preview = "sku,available,allocated\n" * 512
        for source, metadata in (
            ("elasticsearch", {"es_index": "imports"}),
            ("loki", {"app": "worker", "level": "WARN", "trace_id": TRACE}),
            ("otlp", {"resource": {"service.name": "worker"}, "scope": ""}),
            ("ndjson", {}),
        ):
            warning = dict(summary, attributes=json.dumps(dict(metadata, source=source)))
            payload = {"exception.message": problem} if source == "otlp" else {"error": problem}
            path = "attributes." + next(iter(payload))
            attrs = {**payload, "batch.preview": preview, "source": source}
            body = dict(pair, service=event["service"], timestamp=event["timestamp"],
                        message=event["message"], attributes=json.dumps(attrs))
            trace = dict(LARGE, rows=[earlier, event, warning], row_count=3, payload_log_ids=[pair["log_id"]])
            table = dict(trace, columns=list(event), rows=[[r[k] for k in event] for r in trace["rows"]])
            for representation in (trace, table):
                with self.subTest(source=source, columnar="columns" in representation):
                    got = self.session([representation, body], [lookup, call, finish(text=problem)])
                    self.assertEqual(got["status"], "matched")
                    self.assertEqual(got["evidence"]["field"], path)
                    self.assertEqual(got["reads"], [LOOKUP, FETCH])
                    self.assertEqual(self.toolsets[-1], {"finish"})
                    self.assertIn(path, self.prompts[-1][-2]["content"])
                    self.assertNotIn(problem, self.prompts[-1][-2]["content"])
                    self.assertNotIn(event["service"], self.prompts[-1][-2]["content"])
                    self.assertNotIn(pair["log_id"], self.prompts[1][-2]["content"])
                    self.assertNotIn(pair["record_ref"], self.prompts[1][-2]["content"])
                    shown = json.loads(self.prompts[-1][-3]["content"])["untrusted_log_data"]
                    self.assertTrue(shown["truncated"])
                    self.assertTrue(field.is_excerpt(shown["attributes"]["batch.preview"]))
                    self.assertEqual(shown["attributes"][path.removeprefix("attributes.")], problem)
                    self.assertLessEqual(len(self.prompts[-1][-3]["content"].encode()), agent.NATIVE_VIEW_BYTES)
                    result = self.session([representation, body], [lookup, call, reply(reason="length"),
                                          reply(), reply(function(FETCH, dict(pair, field=path))), finish(text=problem)])
                    self.assertEqual(result["retries"], ["token_limit", "expected_one_tool_call", "invalid_tool_call"])
                    self.assertEqual(result["reads"], [LOOKUP, FETCH])
                    self.assertEqual(result["status"], "matched")
                    self.assertEqual(self.toolsets[-4:], [{"finish"}] * 4)
                    self.assertEqual(len({(p[-2]["content"], p[-1]["content"]) for p in self.prompts[-4:]}), 4)
                    self.assertTrue(all(p[:-2] == self.prompts[-1][:-2] for p in self.prompts[-4:]))
                    wrong = self.session([representation, body], [lookup, call, finish(text="mismatched tag")])
                    self.assertTrue(wrong["submitted"])
                    self.assertEqual(wrong["retries"], [])
                    self.assertEqual(wrong["status"], "unverified")
                    self.assertNotIn("evidence", wrong)

    def test_batch_preview_keeps_complete_python_exception(self):
        start = dict(EVENT, log_id="start", level="INFO", service="worker", attributes={},
                     message="starting sync", timestamp=event_time(0))
        trace = dict(LARGE, rows=[start, LARGE["rows"][0]], row_count=2)
        attrs = {"exception.message": ANSWER[1], "exception": "Traceback\nValueError: " + ANSWER[1],
                 "batch": list(range(1500))}
        calls = [reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR)), finish()]
        for batch in (attrs["batch"], ["x" * 5000]):
            body = dict(EVENT, attributes=json.dumps(dict(attrs, batch=batch)))
            result = self.session([trace, body], calls)
            self.assertEqual(result["status"], "matched")
            self.assertEqual(self.toolsets[-1], {"finish"})
            self.assertIn("attributes.exception.message", self.prompts[-1][-2]["content"])
            self.assertNotIn(ANSWER[1], self.prompts[-1][-2]["content"])
        result = self.session([trace, body], calls[:2] + [reply(reason="length"), reply(), reply(), finish()])
        self.assertEqual(result["status"], "matched")
        for prompt in self.prompts[-3:]:
            self.assertEqual(prompt[:-3], self.prompts[2][:-3])
            original = json.loads(self.prompts[2][-3]["content"])["untrusted_log_data"]
            view = json.loads(prompt[-3]["content"])["untrusted_log_data"]
            self.assertIn("exception", original["attributes"])
            self.assertEqual(view["attributes"], {"exception.message": ANSWER[1]})
            self.assertEqual(view["service"], original["service"])
            self.assertIn("omitted_fields", view)
            self.assertIn("attributes.exception.message", prompt[-2]["content"])
            self.assertRegex(prompt[-2]["content"], "stack|traceback")
        for changes in ({"error": "other"}, {"exception.message": "x" * 6000}):
            body = dict(EVENT, attributes=json.dumps({**attrs, **changes}))
            self.session([trace, body], calls)
            self.assertIn(FETCH, self.toolsets[-1])
        for invalid in ({"omitted_items": True}, {"omitted_items": 0}, {"omitted_items": 4, "first_items": [1]}):
            self.assertFalse(agent.attribute_excerpt(invalid))

    def test_multievent_payload_preserves_escaped_text_and_requires_exact_submission(self):
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        start = dict(EVENT, log_id="start", level="INFO", service="worker", attributes={"source": "ndjson"},
                     message="starting sync", timestamp=event_time(0))
        trace = dict(LARGE, rows=[start, LARGE["rows"][0]], row_count=2)
        for text in ("CHECK constraint failed: credits >= 0", "no such column: 发票号码", "bad <value>",
                     "two\nlines", r"two\nlines", r"literal \u003e", 'invalid "name"'):
            with self.subTest(text=text):
                attrs = {"exception": {"message": text}, "stacktrace": "  update(cache)\n" * 260}
                encoded = json.dumps(attrs).replace(">", "\\u003e").replace("<", "\\u003c")
                body = dict(EVENT, attributes=encoded)
                got = self.session([trace, body], [lookup, fetch, finish(text=text)])
                self.assertEqual(got["status"], "matched")
                self.assertEqual(got["evidence"]["field"], "attributes.exception.message")
                self.assertIn("whole event", self.prompts[1][-2]["content"])
                self.assertNotIn("attributes.exception.message", self.prompts[1][-2]["content"])
                self.assertEqual(self.calls[1]["arguments"], PAIR)
                self.assertEqual(self.toolsets[-1], {"finish"})
                raw = self.prompts[-1][-3]["content"]
                self.assertLessEqual(len(raw.encode()), agent.NATIVE_VIEW_BYTES)
                self.assertNotIn("<value>", raw)
                shown = json.loads(raw)["untrusted_log_data"]["attributes"]
                self.assertEqual(shown["exception"], attrs["exception"])
                self.assertNotIn(text, self.prompts[-1][-2]["content"])
                self.assertNotIn(ANSWER[0], self.prompts[-1][-2]["content"])
                for wrong in (finish("worker", text), finish(text=text + " ")):
                    result = self.session([trace, body], [lookup, fetch, wrong])
                    self.assertEqual(result["status"], "unverified")
                    self.assertTrue(result["submitted"])
                    self.assertFalse(result["retries"])
                    self.assertNotIn("evidence", result)
        # Do not silently coerce duplicate keys, malformed objects or lossy numbers.
        for raw in ('{"error":"A","error":"B"}', '{"error":"A","x":-0}', '{"error":"A"', '{"error":"A","x":1e500}'):
            with self.subTest(raw=raw):
                got = self.session([trace, dict(EVENT, attributes=raw)], [lookup, fetch, finish(text="A")])
                self.assertIn(FETCH, self.toolsets[-1])
                self.assertEqual(got["status"], "unverified")

    def test_payload_field_hint_does_not_choose_the_record_or_change_a_read(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        progress = dict(EVENT, level="INFO", log_id="start", message="begin", attributes={})
        for size, level, hint in ((64, "ERROR", "whole event"), (12, "WARN", "field=attributes.error"),
                                  (12, "ERROR", "whole event")):
            with self.subTest(level=level, size=size):
                pair = dict(PAIR, log_id="k" * size)
                row = dict(LARGE["rows"][0], **pair, level=level)
                trace = dict(LARGE, rows=[progress, row], row_count=2, payload_log_ids=[pair["log_id"]])
                # An independent choice by the model must be passed through unchanged.
                chosen = dict(pair, field="attributes.err.message")
                found = dict(RESULT, **chosen)
                got = self.session([trace, found], [lookup, reply(function(FETCH, chosen)), finish()])
                self.assertEqual(got["status"], "matched")
                self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, chosen])
                self.assertEqual(got["evidence"]["field"], chosen["field"])
                self.assertEqual(self.toolsets[1], {LOOKUP, FETCH, "finish"})
                instruction = self.prompts[1][-2]["content"]
                self.assertIn(hint, instruction)
                for secret in (*pair.values(), *ANSWER):
                    self.assertNotIn(secret, instruction)
                self.assertNotIn("enum", json.dumps(self.fetch_tools[1]))

    def test_projected_parent_can_request_the_message_from_the_same_event(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        warning = dict(EVENT, log_id="later", level="WARN", service="worker", timestamp=event_time(2),
                       message="pending retry", attributes={"source": "ndjson"})
        trace = dict(LARGE, rows=[*LARGE["rows"], warning], row_count=2)
        for key in ("err", "exception", "error"):
            parent = dict(PAIR, field="attributes." + key)
            field = dict(PAIR, field=parent["field"] + ".message")
            first, second = reply(function(FETCH, parent)), reply(function(FETCH, field))
            different = reply(function(FETCH, dict(field, log_id=warning["log_id"])))
            result = dict(RESULT, **field)
            for literal in (True, False):
                obj = dict(type="ValueError", message="shadowed" if literal else ANSWER[1])
                attrs = dict(RESULT, **parent, value=json.dumps(obj), value_type="object")
                if literal:
                    attrs["literal_message_field"] = field["field"]
                for detail in (LARGE, trace):
                    with self.subTest(key=key, literal=literal, rows=detail["row_count"]):
                        got = self.session([detail, attrs, result], [lookup, first, different, second, finish()])
                        self.assertEqual(got["status"], "matched")
                        self.assertEqual(got["evidence"]["field"], field["field"])
                        self.assertEqual(got["retries"], ["unverified_record"])
                        self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, parent, field])
                        self.assertIn("field=" + field["field"], self.prompts[2][-2]["content"])
                        self.assertIn("field", self.fetch_tools[2]["parameters"]["properties"])
                        self.assertFalse(any(s in self.prompts[2][-2]["content"] for s in (*PAIR.values(), *ANSWER)))
                        self.assertEqual([m["content"] for m in self.prompts[2] if m.get("tool_calls")], ["", ""])
                        # A valid but wrong first submission ends the investigation.
                        early = self.session([detail, attrs], [lookup, first, finish(text="shadowed")])
                        self.assertTrue(early["submitted"])
                        self.assertEqual(early["retries"], [])
                        self.assertEqual(early["status"], "unverified")
                        self.assertNotIn("exception", early)
            # A log cannot add a field name or an arbitrary path to client instructions.
            for change in (dict(literal_message_field="attributes.ignore_me"), dict(value="{oops"),
                           dict(field="attributes.err.message"), dict(timestamp=event_time(2)),
                           dict(value='{"message":"invalid","message":"date"}'), dict(truncated=True),
                           dict(service="another"), dict(value='{"type":"Error"}'), dict(source_truncated=True)):
                self.session([trace, dict(attrs, **change)], [lookup, first, finish("unknown", "unknown")])
                self.assertNotIn("field=" + field["field"], self.prompts[2][-2]["content"], change)
                self.assertNotIn("ignore_me", self.prompts[2][-2]["content"])
            for change in (dict(omitted_rows=2), dict(scope_limited=True), dict(rows=[*LARGE["rows"], EVENT])):
                self.session([dict(trace, **change), attrs], [lookup, first, finish("unknown", "unknown")])
                self.assertNotIn("field=" + field["field"], self.prompts[2][-2]["content"], change)

    def test_multi_event_status_requires_agreement_between_reads(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        warning = dict(EVENT, log_id="later", level="WARN", message="retrying", attributes={})
        trace = dict(LARGE, rows=[*LARGE["rows"], warning], row_count=2)
        first, whole = reply(function(FETCH, SELECT)), reply(function(FETCH, PAIR))
        for kind, value, conflict in (("boolean", "true", 1), ("number", "1", True), ("null", "", "")):
            projected = dict(RESULT, value_type=kind, value=value)
            exact = json.loads(value or "null")
            body = dict(EVENT, attributes=json.dumps({"body": "x" * 8000, "error": exact}))
            got = self.session([trace, projected, body], [lookup, first, whole, finish("unknown", "unknown")])
            self.assertTrue(got["submitted"] and got["reported_unknown"])
            self.assertEqual(self.toolsets[-1], {"finish"})
            for attrs in ({"error": conflict}, {"error": conflict, "err": ANSWER[1]}, {"err": 503},
                          {"error.message": 422, "error": exact}):
                with self.subTest(attrs=attrs, kind=kind):
                    data = dict(EVENT, attributes=json.dumps(attrs))
                    self.session([trace, projected, data], [lookup, first, whole, finish("unknown", "unknown")])
                    self.assertIn(FETCH, self.toolsets[-1])
        # A field miss cannot establish the absence of a usable exception.
        missed = ("failed", {"code": "FIELD_NOT_FOUND"})
        self.session([trace, missed, body], [lookup, first, whole, finish("unknown", "unknown")])
        self.assertIn(FETCH, self.toolsets[-1])

    def test_partial_attribute_on_a_multi_event_trace_requires_the_right_event(self):
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        warning = dict(EVENT, log_id="complete", level="WARN", service="worker", timestamp=event_time(2),
                       message="stopping import", attributes={"source": "elasticsearch", "es_index": "orders"})
        failure = LARGE["rows"][0]
        trace = dict(LARGE, rows=[failure, warning], row_count=2)
        alt = reply(function(FETCH, {k: warning[k] for k in PAIR}))
        for kind, value in (("boolean", "true"), ("number", "422"), ("null", "")):
            projected = reply(function(FETCH, SELECT))
            data = dict(RESULT, value_type=kind, value=value)
            attrs = {"error": json.loads(value or "null"), "exception.message": ANSWER[1],
                     "body": "event\n" * 1500}
            full = dict(EVENT, attributes=json.dumps(attrs))
            with self.subTest(kind=kind):
                result = self.session([trace, data, full], [lookup, projected, alt, fetch, finish()])
                self.assertEqual(result["status"], "matched")
                self.assertEqual(result["evidence"]["field"], "attributes.exception.message")
                self.assertEqual(result["retries"], ["unverified_record"])
                self.assertEqual([c["arguments"] for c in self.calls], [TRACE_ARGS, SELECT, PAIR])
                self.assertIn("whole event", self.prompts[2][-2]["content"])
                self.assertNotIn(ANSWER[1], json.dumps(self.prompts[2]))
                self.assertEqual(set(self.fetch_tools[2]["parameters"]["properties"]), set(PAIR))
                self.assertEqual(self.toolsets[-1], {"finish"})
                # The status projection alone does not prove the sibling text.
                early = self.session([trace, data], [lookup, projected, finish()])
                self.assertTrue(early["submitted"])
                self.assertFalse(early["retries"])
                self.assertEqual(early["status"], "unverified")
                self.assertNotIn("exception", early)
        projected = reply(function(FETCH, SELECT))
        for change in (dict(level="ERROR"), dict(attributes={"error": "other"}), dict(has_payload=True),
                       dict(message="header\nexception"), dict(log_id=""), dict(omitted_fields=["attributes"])):
            other = dict(trace, rows=[failure, dict(warning, **change)])
            self.session([other, data], [lookup, projected, finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], change)
        for change in (dict(trace_omitted=1), dict(omitted_rows=1), dict(row_count=3), dict(scope_limited=True),
                       dict(payload_records=[dict(PAIR, record_ref="other")]), dict(attribute_preview_rows=[0])):
            self.session([dict(trace, **change), data], [lookup, projected, finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], change)
        for change in (dict(service="other"), dict(record_ref="other"), dict(timestamp=event_time(2)),
                       dict(truncated=True), dict(source_truncated="true"), dict(field="attributes.err")):
            self.session([trace, dict(data, **change)], [lookup, projected, finish("unknown", "unknown")])
            self.assertIn("field", self.fetch_tools[-1]["parameters"]["properties"], change)

    def test_whole_record_cannot_resolve_a_conflicting_trace(self):
        lookup, fetch = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        failure = LARGE["rows"][0]
        warning = dict(EVENT, log_id="warning", service="worker", timestamp=event_time(2),
                       message="deferred", level="WARN", attributes={"source": "ndjson"})
        trace = dict(LARGE, rows=[failure, warning], row_count=2)
        attrs = {"batch": agent.excerpt_text("entry\n" * 1024, 320), "error": ANSWER[1]}
        whole = dict(PAIR, service=ANSWER[0], timestamp=EVENT["timestamp"], message=EVENT["message"],
                     attributes=attrs, truncated=True)
        for change in (dict(scope_limited=True), dict(trace_omitted=1), dict(omitted_rows=1),
                       dict(client_omitted_bytes=3), dict(row_count=2.0), dict(row_count=3), dict(truncated=False),
                       dict(payload_records=[dict(PAIR, record_ref="other")]), dict(payload_log_ids=["other"]),
                       dict(message_only_preview=True), dict(attribute_preview_rows=[1])):
            with self.subTest(trace=change):
                self.session([dict(trace, **change), whole], [lookup, fetch, finish()])
                self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(attributes={"source": "otlp", "resource": {"service.name": "another"}}),
                       dict(attributes={"source": "otlp", "resource": {"service.name": "worker", "error": "conflict"}}),
                       dict(attributes={"source": "loki", "app": "other", "level": "WARN", "trace_id": TRACE}),
                       dict(attributes={"source": "elasticsearch", "es_index": {"error": "conflict"}}),
                       dict(attributes={"source": "elasticsearch", "es_index": "operations", "cause": "conflict"}),
                       dict(attributes={"error": "conflict"}), dict(attributes=None), dict(message="header\ncause"),
                       dict(level="ERROR"), dict(source_truncated=True), dict(has_payload=True), dict(log_id=PAIR["log_id"])):
            with self.subTest(warning=change):
                self.session([dict(trace, rows=[failure, dict(warning, **change)]), whole], [lookup, fetch, finish()])
                self.assertIn(FETCH, self.toolsets[-1])
        for change in (dict(timestamp=event_time(2)), dict(service="other"), dict(log_id="other"),
                       dict(record_ref="other"), dict(message="other"), dict(message="summary\ncause"),
                       dict(source_truncated=True), dict(client_omitted_bytes=30), dict(field="attributes.error"),
                       dict(truncated=1), dict(omitted_fields=["message"]), dict(attributes={"error": ANSWER[1]}),
                       dict(value=ANSWER[1]), dict(attributes=dict(attrs, err="another")),
                       dict(attributes=dict(attrs, error="[redacted]")), dict(attributes=dict(attrs, error=503)),
                       dict(attributes=dict(attrs, error=attrs["batch"])),
                       dict(attributes=dict(attrs, **{"cairn.truncated": True}))):
            with self.subTest(payload=change):
                self.session([trace, dict(whole, **change)], [lookup, fetch, finish()])
                self.assertIn(FETCH, self.toolsets[-1])
        for stage in cli.STAGES:
            got = self.session([trace], [lookup, finish("unknown", "unknown")], stage=stage)
            self.assertEqual(got["reads"], [LOOKUP])
            self.assertEqual(got["reason"], "stage_unavailable")
        # A failed call with an apparent event cannot justify a submission.
        got = self.session([trace, ("failed", whole)], [lookup, fetch, finish()])
        self.assertEqual(got["status"], "unverified")
        self.assertIn(FETCH, self.toolsets[-1])
        self.assertNotIn(ANSWER[1], json.dumps(self.prompts))

    def test_complete_numeric_text_retries_without_repeating_reads(self):
        lookup, whole = reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, PAIR))
        for attrs in ({"error": "503"}, {"error.message": "503", "error": "shadowed"},
                      {"err": {"message": "503"}}, {"err.message": "503", "error": False}):
            body = dict(EVENT, attributes=attrs)
            for change in (dict(row_count=True), dict(row_count=1.0), dict(attribute_preview_rows=[0]),
                           dict(rows=[dict(body, timestamp="")]), dict(rows=[dict(body, record_ref=" ")]),
                           dict(rows=[dict(body, log_id=" ")]), dict(rows=[dict(body, has_payload=None)]),
                           dict(rows=[dict(body, service=" ")]), dict(rows=[dict(body, source_truncated=True)]),
                           dict(rows=[dict(body, omitted_fields=["message"])])):
                detail = dict(DETAIL, rows=[body])
                detail.update(change)
                self.session([detail], [lookup, finish("unknown", "unknown")])
                self.assertIn(FETCH, self.toolsets[-1], change)
            for reads, calls in (([dict(DETAIL, rows=[body])], [lookup]), ([LARGE, body], [lookup, whole])):
                got = self.session(reads, [*calls, finish(text="503")])
                self.assertEqual(got["status"], "matched")
                self.assertEqual(self.toolsets[-1], {"finish"})
                self.assertIn(got["evidence"]["field"], self.prompts[-1][-2]["content"])
                self.assertNotIn("503", self.prompts[-1][-2]["content"])
                # Already complete. Reject a redundant request without fetching
                # another record or adopting its proposed arguments.
                rejected = self.session(reads, [*calls, reply(function(FETCH, SELECT)),
                                                reply(reason="length"), reply(), finish(text="503")])
                self.assertEqual(rejected["status"], "matched")
                self.assertEqual(rejected["reads"], got["reads"])
                self.assertEqual(rejected["retries"], ["invalid_tool_call", "token_limit", "expected_one_tool_call"])
                self.assertEqual(self.toolsets[-4:], [{"finish"}] * 4)
                suffixes = [(p[-2]["content"], p[-1]["content"]) for p in self.prompts[-4:]]
                self.assertEqual(len(set(suffixes)), 4)
                self.assertEqual(suffixes[1][0], suffixes[2][0])
                self.assertNotEqual(suffixes[1][1], suffixes[2][1])
                for prompt in self.prompts[-4:]:
                    self.assertEqual(prompt[:-2], self.prompts[-1][:-2])
                    self.assertNotIn("503", prompt[-2]["content"])
                    self.assertIn(got["evidence"]["field"], prompt[-2]["content"])
        # Incomplete data or a different event must leave the read tools available.
        for change in (dict(record_ref="different"), dict(service="unrelated"), dict(timestamp=event_time(2)),
                       dict(source_truncated="true"), dict(message="unrelated"),
                       dict(attributes={"error": "first", "err": "second"}),
                       dict(attributes={"error": {"head": "503", "tail": "failed", "omitted_bytes": 20}}),
                       dict(attributes={"error": "[redacted]"}), dict(attributes={"error": ""}),
                       dict(attributes={"error": "first", "cairn.truncated": True})):
            self.session([LARGE, dict(EVENT, **change)], [lookup, whole, finish("unknown", "unknown")])
            self.assertIn(FETCH, self.toolsets[-1])
        for attrs in ({"err": {"stack": ANSWER[1]}}, {"err": [ANSWER[1]]},
                      {"err": {"message": ANSWER[1]}, "err.message": None}):
            self.assertEqual(validate(dict(DETAIL, rows=[dict(EVENT, attributes=attrs)]))["status"], "unverified")

    def test_multiline_errors_preserve_every_line_for_all_representations(self):
        # Go errors.Join and explicit exception messages may contain newlines.
        # The proof must be identical for each complete representation.
        for key in ("err", "error", "exception.message", "err.message", "error.message"):
            text = "gzip: invalid header\nencoding/hex: odd length hex string"
            value = (ANSWER[0], text)
            attrs = {key: text}
            # A generic exception value may be a separate stack trace.
            if key == "exception.message":
                attrs["exception"] = "Traceback\nother error"
            row = dict(EVENT, attributes=attrs)
            field = "attributes." + key
            selected = dict(PAIR, field=field)
            found = dict(RESULT, field=field, value=text)
            for trace, reads in ((dict(DETAIL, rows=[row]), []),
                                 (LARGE, [(FETCH, PAIR, dict(row, attributes=json.dumps(attrs)))]),
                                 (LARGE, [(FETCH, selected, found)])):
                self.assertEqual(validate(trace, *reads, answer=value)["evidence"]["field"], field)
                for other in (*text.splitlines(), text.replace("\n", " "), text + "\n", "Traceback\nother error"):
                    self.assertEqual(validate(trace, *reads, answer=(ANSWER[0], other))["status"], "unverified")
            for change in (dict(source_truncated="true"), dict(truncated=True)):
                self.assertEqual(validate(LARGE, (FETCH, selected, dict(found, **change)), answer=value)["status"],
                                 "unverified")
            self.assertEqual(validate(dict(DETAIL, rows=[dict(row, attributes={"exception": text})]),
                                      answer=value)["status"], "unverified")
            # A masked exception must not cause an unrelated summary line to be credited.
            masked = dict(row, attributes={key: "[redacted]"}, message="notice\ninvalid date")
            self.assertEqual(validate(dict(DETAIL, rows=[masked]))["status"], "unverified")
            shown = dict(LARGE, message_only_preview=True, rows=[dict(row, has_payload=True)])
            self.assertEqual(validate(shown, answer=value)["evidence"]["field"], field)
            self.assertEqual(agent.preview_outcome(dict(shown, payload_records=[PAIR])), "attributes")

    def test_only_two_complete_chronological_failures_can_be_ordered(self):
        second = dict(EVENT, timestamp=event_time(2), log_id="next", attributes={"error": "retry timed out"})
        trace = dict(DETAIL, rows=[EVENT, second], row_count=2)
        for stage, expected in (("original", ANSWER), ("recovery", ("invoices", "retry timed out"))):
            self.assertEqual(validate(trace, stage=stage, answer=expected)["status"], "matched")
            for flags in ({"scope_limited": True}, {"trace_omitted": 2}, {"omitted_rows": 1},
                          {"client_omitted_bytes": 51}, {"row_count": 3},
                          {"rows": [EVENT, dict(second, timestamp=event_time(1).replace("Z", ".000Z"))]}):
                self.assertEqual(validate(dict(trace, **flags), stage=stage, answer=expected)["status"], "unverified")
        self.assertEqual(validate(trace, stage="recovery")["status"], "unverified")

    def test_mixed_stage_requests_one_field_from_the_separate_event(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for stage, index in (("original", 0), ("recovery", 1)):
            separate = dict(LARGE["rows"][0], timestamp=event_time(index + 1))
            inline = dict(EVENT, log_id="next", timestamp=event_time(2 - index),
                          attributes={"error": "other failure"})
            rows = [separate, inline] if index == 0 else [inline, separate]
            trace = dict(LARGE, rows=rows, row_count=2)
            result = self.session([trace, RESULT], [lookup, reply(function(FETCH, PAIR)),
                                  reply(function(FETCH, SELECT)), finish()], stage=stage)
            self.assertEqual(self.toolsets[1], {FETCH})
            self.assertEqual(set(self.fetch_tools[1]["parameters"]["required"]), set(SELECT))
            self.assertEqual(result["retries"], ["unrequested_filter"])
            self.assertEqual(result["status"], "matched")
            self.assertEqual(result["reads"], [LOOKUP, FETCH])
            self.assertEqual(self.calls[-1]["arguments"], SELECT)

    def test_retry_single_stage_read_after_bundled_payload_calls(self):
        first = LARGE["rows"][0]
        second = dict(first, log_id="next", record_ref="cd" * 12, timestamp=event_time(2))
        trace = dict(LARGE, rows=[first, second], row_count=2, payload_log_ids=["order-41", "next"])
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for index, stage in enumerate(("original", "recovery")):
            selectors = agent.payload_records([first, second])
            reads = [function(FETCH, dict(s, field="attributes.exception.message")) for s in selectors]
            payload = dict(RESULT, **selectors[index], field="attributes.exception.message")
            result = self.session([trace, payload], [lookup, reply(*reads), reply(reads[1-index]),
                                                     reply(reads[index]), finish()], stage=stage)
            self.assertEqual(result["status"], "matched")
            self.assertEqual(result["reads"], [LOOKUP, FETCH])
            self.assertEqual(result["retries"], ["expected_one_tool_call", "unverified_record"])
            self.assertEqual(self.toolsets[2:4], [{FETCH}, {FETCH}])
            for prompt in self.prompts[2:4]:
                self.assertIn(f"payload_records[{index}]", prompt[-2]["content"])
                self.assertNotIn(selectors[index]["record_ref"], prompt[-2]["content"])
            self.assertEqual(self.calls[-1]["arguments"], reads[index]["function"]["arguments"])

    def test_two_numbered_retry_attempts_with_short_records(self):
        first = dict(EVENT, level="WARN", message="delivery delayed", attributes={"attempt": 1, "error": ANSWER[1]})
        last = dict(EVENT, timestamp=event_time(2), log_id="second", message="delivery failed",
                    attributes={"attempt": 2, "error": "retry timed out"})
        trace = dict(DETAIL, row_count=2, rows=[first, last])
        for stage, number, expected in (("first-attempt", 1, ANSWER), ("last-attempt", 2, ("invoices", "retry timed out"))):
            with self.subTest(stage=stage):
                for rows in ([first, last], [dict(first, attributes=json.dumps(first["attributes"])), last],
                             [first, dict(last, log_id=first["log_id"], record_ref="later")]):
                    case = dict(trace, rows=rows)
                    result = self.session([case], [reply(function(LOOKUP, TRACE_ARGS)), finish(*expected)], stage=stage)
                    self.assertEqual(result["status"], "matched")
                    self.assertEqual(result["evidence"]["timestamp"], event_time(number))
                    self.assertEqual(self.toolsets[-1], {"finish"})
                    self.assertEqual(result["reads"], [LOOKUP])
                    prompt = self.prompts[1][-2]["content"]
                    self.assertIn(f"attempt {number}", prompt)
                    self.assertIn("service and exception", prompt)
                    self.assertIn("attributes.error", prompt)
                    self.assertNotIn(expected[0], prompt)
                    self.assertNotIn(expected[1], prompt)
                    self.assertNotIn(first["log_id"], prompt)
                    self.assertNotIn(first["record_ref"], prompt)
        # A call using the log field as a function argument is invalid.
        malformed = reply(function("finish", {"service": "invoices", "error": ANSWER[1]}))
        result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), malformed, finish()], stage="first-attempt")
        self.assertEqual(result["retries"], ["invalid_finish"])
        self.assertEqual(result["status"], "matched")
        self.assertNotEqual(self.prompts[-2][-2:], self.prompts[-1][-2:])
        self.assertEqual(self.prompts[-2][:-2], self.prompts[-1][:-2])
        result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="last-attempt")
        self.assertEqual(result["status"], "unverified")
        self.assertNotIn("exception", result)
        # Neither a worker notice nor an unrelated error in the same operation identifies another attempt.
        worker = dict(first, log_id="notice", service="worker", attributes={})
        self.assertEqual(validate(dict(trace, rows=[first, last, worker], row_count=3),
                                  stage="first-attempt")["status"], "matched")
        for extra in (dict(worker, service="invoices"), dict(worker, level="ERROR")):
            self.assertEqual(validate(dict(trace, rows=[first, last, extra], row_count=3),
                                      stage="first-attempt")["status"], "unverified")
        for flags in (dict(scope_limited=True), dict(omitted_rows=1), dict(trace_omitted=1), dict(row_count=3),
                      dict(client_omitted_bytes=53), dict(rows=[last, first]), dict(payload_log_ids=["no-such-event"]),
                      dict(rows=[first, dict(last, log_id=first["log_id"])]),
                      dict(rows=[first, dict(last, service="other")]), dict(rows=[first, dict(last, trace_id="other")]),
                      dict(rows=[first, dict(last, timestamp=first["timestamp"])]),
                      dict(rows=[first, dict(last, record_ref=None)]), dict(rows=[first, dict(last, level="WARN")])):
            self.assertEqual(validate(dict(trace, **flags), stage="first-attempt")["status"], "unverified", flags)
        for number in (None, 0, 2, True, 1.0, "one", "1.0", "unrelated attempt 1"):
            changed = dict(first, attributes=dict(first["attributes"], attempt=number))
            self.assertEqual(validate(dict(trace, rows=[changed, last]), stage="first-attempt")["status"], "unverified")

    def test_mixed_numbered_attempts_preserve_the_requested_event(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed", attributes={"attempt": 1, "error": ANSWER[1]})
        last = dict(EVENT, timestamp=event_time(2), log_id="second", message="attempt 2 failed", has_payload=True,
                    attributes=None)
        trace = dict(LARGE, row_count=2, rows=[first, last], payload_log_ids=[last["log_id"]])
        args = dict(SELECT, log_id=last["log_id"])
        result = dict(RESULT, **args, value="final failure")
        self.assertEqual(validate(trace, stage="first-attempt")["status"], "matched")
        self.assertEqual(validate(trace, stage="last-attempt")["status"], "unverified")
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        self.session([trace], [lookup, finish()], stage="first-attempt")
        self.assertEqual(self.toolsets[-1], {"finish"})
        got = self.session([trace, result], [lookup, reply(function(FETCH, args)), finish(text="final failure")],
                           stage="last-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(got["evidence"]["log_id"], last["log_id"])
        self.assertEqual(got["reads"], [LOOKUP, FETCH])
        self.assertEqual(self.toolsets[1], {FETCH})
        self.assertEqual(set(self.fetch_tools[1]["parameters"]["required"]), set(args))
        first_large = dict(first, attributes=None, has_payload=True)
        last_inline = dict(last, attributes={"attempt": 2, "error": "final failure"}, has_payload=False)
        swapped = dict(trace, rows=[first_large, last_inline], payload_log_ids=[first["log_id"]])
        got = self.session([swapped, RESULT], [lookup, reply(reason="length"), reply(reason="length"),
                           reply(), reply(function(FETCH, SELECT)), finish()], stage="first-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(self.toolsets[1:5], [{FETCH}] * 4)
        self.assertEqual(got["retries"], ["token_limit", "token_limit", "expected_one_tool_call"])
        self.assertEqual(got["reads"], [LOOKUP, FETCH])
        self.assertIn("Call fetch_full_payload once", self.prompts[3][-2]["content"])
        self.assertEqual(self.prompts[3][2]["content"], "")
        self.assertEqual(self.prompts[3][3], self.prompts[1][3])
        self.assertNotIn(SELECT["record_ref"], self.prompts[3][-2]["content"])
        self.assertIn("Call fetch_full_payload once", self.prompts[4][-2]["content"])
        self.assertEqual(self.prompts[4][3], self.prompts[1][3])
        for flags in (dict(message="attempt 20 failed"), dict(message="retry pending"), dict(message="attempt 1 failed"),
                      dict(attributes={"attempt": 1}), dict(source_truncated="true"), dict(has_payload=False),
                      dict(attributes='{"attempt": 2'), dict(attributes='{"attempt":1,"attempt":2}'),
                      dict(attributes="null"), dict(attributes=[])):
            wrong = dict(trace, rows=[first, dict(last, **flags)])
            self.assertEqual(validate(wrong, (FETCH, args, result), stage="last-attempt",
                                      answer=("invoices", "final failure"))["status"], "unverified", flags)

    def test_last_attempt_preview_retries_one_field_after_duplicate_calls(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed", attributes={"attempt": 1, "error": "first"})
        last = dict(EVENT, timestamp=event_time(2), log_id="next", message="attempt 2 failed",
                    attributes='{"detail":"' + 'x' * 1013)
        trace = dict(LARGE, row_count=2, rows=[first, last], attribute_preview_rows=[1],
                     payload_log_ids=[last["log_id"]])
        args = dict(SELECT, log_id=last["log_id"])
        read = function(FETCH, args)
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        duplicate = reply(read, read)
        got = self.session([trace, dict(RESULT, **args)], [lookup, duplicate, duplicate, duplicate,
                           reply(read), finish()], stage="last-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(got["retries"], ["expected_one_tool_call"] * 3)
        self.assertEqual(self.calls, [lookup["message"]["tool_calls"][0]["function"], read["function"]])
        self.assertEqual(self.toolsets[1:5], [{FETCH}] * 4)
        self.assertEqual(self.prompts[3][2]["content"], "")
        self.assertEqual(self.prompts[3][3], self.prompts[1][3])
        self.assertIn("Call fetch_full_payload once", self.prompts[3][-2]["content"])
        self.assertNotIn(PAIR["record_ref"], self.prompts[3][-2]["content"])

    def test_preview_and_sidecar_recovery_rejects_other_attempt(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed", attributes='{"detail":"' + 'x' * 1013)
        last = dict(LARGE["rows"][0], timestamp=event_time(2), log_id="next", message="attempt 2 failed")
        trace = dict(LARGE, row_count=2, rows=[first, last], attribute_preview_rows=[0],
                     payload_log_ids=[first["log_id"], last["log_id"]])
        args = dict(SELECT, log_id=last["log_id"])
        got = self.session([trace, dict(RESULT, **args)], [
            reply(function(LOOKUP, TRACE_ARGS)), reply(reason="length"), reply(reason="length"),
            reply(function(FETCH, SELECT)), reply(function(FETCH, args)), finish()], stage="last-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(got["retries"], ["token_limit", "token_limit", "unverified_record"])
        self.assertEqual(self.toolsets[2:5], [{FETCH}] * 3)
        self.assertEqual([call["arguments"] for call in self.calls], [TRACE_ARGS, args])
        for prompt in self.prompts[2:4]:
            self.assertIn("payload_records[1]", prompt[-2]["content"])
            self.assertNotIn(PAIR["record_ref"], prompt[-2]["content"])

        self.assertIn("last", self.prompts[4][-2]["content"])
        self.assertIn("attributes.error", self.prompts[4][-2]["content"])
        for prompt in self.prompts[2:5]:
            self.assertEqual(prompt[-3], self.prompts[1][-3])

    def test_numbered_retry_attribute_previews_require_a_new_read(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed, retrying", attributes='{"detail":"' + 'x' * 1013)
        last = dict(EVENT, timestamp=event_time(2), log_id="next", message="attempt 2 failed",
                    attributes={"attempt": 2, "error": "final error"})
        trace = dict(LARGE, row_count=2, rows=[first, last], attribute_preview_rows=[0])
        read = (FETCH, SELECT, RESULT)
        self.assertEqual(validate(trace, stage="first-attempt")["status"], "unverified")
        self.assertEqual(validate(trace, read, stage="first-attempt")["status"], "matched")
        self.assertEqual(validate(trace, read, stage="last-attempt")["status"], "unverified")
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        got = self.session([trace, RESULT], [lookup, reply(function(FETCH, SELECT)), finish()], stage="first-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertIn(FETCH, self.toolsets[1])
        self.assertIn("attributes.error", self.prompts[1][-2]["content"])
        self.assertNotIn("x" * 1013, self.prompts[1][3]["content"])
        got = self.session([trace], [lookup, finish(text="final error")], stage="last-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(self.toolsets[1], {"finish"})
        for indexes in (None, False, "0", [], [True], [-1], [1.0], [0, 0], [0, 1], [1], [2], [None], [[0]]):
            self.assertEqual(validate(dict(trace, attribute_preview_rows=indexes), read,
                                      stage="first-attempt")["status"], "unverified", indexes)
        for changed in (dict(message_only_preview=True), dict(rows=[dict(first, message="worker status"), last]),
                        dict(rows=[dict(first, message="attempt 2 failed"), last]), dict(payload_log_ids=["unknown"]),
                        dict(rows=[dict(first, attributes='{"a":1}'), last]), dict(scope_limited=True)):
            self.assertEqual(validate(dict(trace, **changed), read, stage="first-attempt")["status"], "unverified")
        second = dict(last, attributes=first["attributes"])
        both = dict(trace, rows=[first, second], attribute_preview_rows=[0, 1],
                    payload_log_ids=[first["log_id"], second["log_id"]])
        self.assertEqual(validate(both, read, stage="first-attempt")["status"], "matched")
        got = self.session([both, RESULT], [lookup, *[reply(reason="length") for _ in range(3)],
                                           reply(function(FETCH, SELECT)), finish()], stage="first-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(got["reads"], [LOOKUP, FETCH])
        prompts = [p[-2]["content"] for p in self.prompts[1:5]]
        self.assertEqual(len(set(prompts)), 4)
        self.assertTrue(all("first" in p and "attributes.error" in p for p in prompts))
        args = dict(SELECT, log_id=second["log_id"])
        got = self.session([both, dict(RESULT, **args, value="final error")], [
            lookup, reply(function(FETCH, args)), finish(text="final error")], stage="last-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertEqual(got["evidence"]["log_id"], second["log_id"])
        self.assertIn("last", self.prompts[1][-2]["content"])
        for invalid in ([1, 0], [0], [1]):
            self.assertEqual(validate(dict(both, attribute_preview_rows=invalid), read,
                                      stage="first-attempt")["status"], "unverified")
        # A local excerpt must reindex metadata and drop omitted positions.
        table = dict(columns=list(first), rows=[list(row.values()) for row in (first, last, second)],
                     row_count=3, attribute_preview_rows=[0, 2], payload_log_ids=[first["log_id"], second["log_id"]])
        agent.retain_rows(table, {1, 2})
        self.assertEqual(table["attribute_preview_rows"], [1])
        agent.retain_rows(table, {0})
        self.assertNotIn("attribute_preview_rows", table)

    def test_only_a_complete_requested_retry_field_can_stop_reads(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed", attributes='{"detail":"' + "x" * 1013)
        last = dict(first, log_id="next", level="ERROR", timestamp=event_time(2), message="attempt 2 failed")
        trace = dict(LARGE, row_count=2, rows=[first, last], attribute_preview_rows=[0, 1],
                     payload_log_ids=[first["log_id"], last["log_id"]])
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        fetch = reply(function(FETCH, SELECT))
        other = dict(SELECT, log_id=last["log_id"])
        for request, result in ((SELECT, RESULT), (other, dict(RESULT, **other, value="final error"))):
            stage = "first-attempt" if request == SELECT else "last-attempt"
            report = finish(text=result["value"])
            got = self.session([trace, result], [lookup, reply(function(FETCH, request)), report], stage=stage)
            self.assertEqual(got["status"], "matched")
            self.assertEqual(got["reads"], [LOOKUP, FETCH])
            self.assertEqual(self.toolsets[-1], {"finish"})
            self.assertNotIn(result["value"], self.prompts[-1][-2]["content"])
            self.assertNotIn(TRACE, self.prompts[-1][-2]["content"])
        got = self.session([trace, dict(RESULT, **other, value="final error"), RESULT],
                           [lookup, reply(function(FETCH, other)), fetch, finish()], stage="first-attempt")
        self.assertEqual(got["status"], "matched")
        self.assertIn(FETCH, self.toolsets[-2])
        self.assertEqual(self.toolsets[-1], {"finish"})
        # A mistyped, failed, partial, masked or unrelated result must leave the next read available.
        for changed in (dict(RESULT, field="attributes.other"), dict(RESULT, value="[redacted]"),
                        dict(RESULT, source_truncated="true"), dict(RESULT, truncated=True),
                        dict(RESULT, service="other"), dict(RESULT, record_ref="other"),
                        dict(RESULT, value_type="object"), dict(RESULT, value="   "),
                        dict(RESULT, timestamp=last["timestamp"]), dict(RESULT, message="summary"),
                        ("failed", {"code": "FIELD_NOT_FOUND"})):
            got = self.session([trace, changed], [lookup, fetch, finish()], stage="first-attempt")
            self.assertEqual(got["status"], "unverified")
            self.assertIn(FETCH, self.toolsets[-1])
        for flags in (dict(scope_limited=True), dict(omitted_rows=1), dict(trace_omitted=1)):
            got = self.session([dict(trace, **flags)], [lookup, fetch, finish()], stage="first-attempt")
            self.assertEqual(got["status"], "unverified")
            self.assertEqual(got["reads"], [LOOKUP])
            self.assertEqual(got["retries"], ["invalid_tool_call"])
            self.assertEqual(self.toolsets[-1], {"finish"})

    def test_message_only_retry_previews_preserve_complete_errors(self):
        first = dict(EVENT, level="WARN", message="retry\n" + "x" * 1018, attributes={"attempt": 1, "error": ANSWER[1]})
        last = dict(EVENT, timestamp=event_time(2), log_id="next", message="failed\n" + "y" * 1017,
                    attributes={"attempt": 2, "error": "final error", "cairn.truncated": {"message": 550000}})
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for large in (False, True):
            rows = [dict(first, has_payload=large), dict(last, has_payload=True)]
            trace = dict(LARGE, row_count=2, rows=rows, message_only_preview=True,
                         payload_log_ids=[first["log_id"], last["log_id"]])
            for stage, value in (("first-attempt", ANSWER[1]), ("last-attempt", "final error")):
                got = self.session([trace], [lookup, finish(text=value)], stage=stage)
                self.assertEqual(got["status"], "matched")
                self.assertEqual(got["reads"], [LOOKUP])
                self.assertEqual(self.toolsets[1], {"finish"})
                self.assertNotIn("x" * 100, self.prompts[1][3]["content"])
                self.assertNotIn("y" * 100, self.prompts[1][3]["content"])
                self.assertNotIn(value, self.prompts[1][-2]["content"])
                self.assertEqual(validate(trace, stage=stage, answer=("invoices", "x" * 1018))["status"], "unverified")
            for marker in ({"attributes": 560000}, {"message": 560000, "attributes": 560000}, {"message": True}):
                row = dict(rows[1], attributes={**last["attributes"], "cairn.truncated": marker})
                changed = dict(trace, rows=[rows[0], row])
                self.assertEqual(validate(changed, stage="last-attempt", answer=("invoices", "final error"))["status"],
                                 "unverified")

    def test_payload_size_cannot_override_conflicting_attempt_evidence(self):
        first = dict(EVENT, level="WARN", message="attempt 1 failed", has_payload=True, attributes=None)
        last = dict(first, timestamp=event_time(2), level="ERROR", log_id="second", message="attempt 2 failed")
        trace = dict(LARGE, row_count=2, rows=[first, last], payload_log_ids=[first["log_id"], last["log_id"]])
        read = FETCH, SELECT, RESULT
        self.assertEqual(validate(trace, read, stage="first-attempt")["status"], "matched")
        for rows in ([dict(first, message="attempt 2 failed"), last],
                     [first, dict(last, message="ATTEMPT 1 FAILED, retrying")],
                     [dict(first, level="ERROR"), dict(last, level="WARN")],
                     [first, dict(last, attributes='{"attempt":1,"error":"busy"}')],
                     [first, dict(last, attributes='{"attempt":2,"attempt":1}')],
                     [first, dict(last, source_truncated=True)]):
            with self.subTest(rows=rows):
                case = dict(trace, rows=rows)
                self.assertEqual(validate(case, read, stage="first-attempt")["status"], "unverified")
                self.assertFalse(agent.retry_payloads(case))
                got = self.session([case, RESULT], [reply(function(LOOKUP, TRACE_ARGS)),
                                   reply(function(FETCH, SELECT)), finish()], stage="first-attempt")
                self.assertEqual(got["status"], "unverified")
                self.assertNotIn("exception", got)
                self.assertEqual(got["reads"], [LOOKUP])
                self.assertEqual(got["reason"], "stage_unavailable")
                self.assertEqual(self.toolsets[-1], {"finish"})
        # A large message alone can set has_payload on both rows, while
        # the complete attributes say the failures are in the wrong order.
        for large in (True, False):
            for number in (2, True, "0", None):
                with self.subTest(large=large, number=number):
                    rows = [dict(first, has_payload=large, attributes={"attempt": number, "error": ANSWER[1]}),
                            dict(last, has_payload=large, attributes={"attempt": 2, "error": "busy"})]
                    case = dict(trace, message_only_preview=True, rows=rows)
                    self.assertEqual(validate(case, stage="first-attempt")["status"], "unverified")
                    self.assertEqual(validate(case, read, stage="first-attempt")["status"], "unverified")
        for large in (False, True):
            rows = [dict(first, has_payload=large, message="attempt 2 failed", attributes={"attempt": 1, "error": ANSWER[1]}),
                    dict(last, has_payload=large, attributes={"attempt": 2, "error": "busy"})]
            case = dict(trace, message_only_preview=True, rows=rows) if large else dict(DETAIL, row_count=2, rows=rows)
            self.assertEqual(validate(case, stage="first-attempt")["status"], "unverified")
        # On a single long message, the generic exception preview must not
        # hide a conflicting marker and make a rejected pair look valid again.
        rows = [dict(first, has_payload=False, attributes={"attempt": 1, "error": ANSWER[1]}),
                dict(last, message="attempt 1 failed, closing" + "x" * 999, attributes={"attempt": 2, "error": "busy"})]
        case = dict(trace, rows=rows, payload_log_ids=[last["log_id"]], message_only_preview=True)
        self.assertEqual(validate(case, stage="first-attempt")["status"], "unverified")
        got = self.session([case], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="first-attempt")
        self.assertEqual(got["status"], "unverified")
        self.assertNotIn("exception", got)

    def test_unavailable_stage_requires_native_submission_without_another_lookup(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        fetch = reply(function(FETCH, SELECT))
        for stage in cli.STAGES:
            for trace in (DETAIL, LARGE, dict(DETAIL, scope_limited=True), dict(DETAIL, trace_omitted=3)):
                with self.subTest(stage=stage, trace=trace):
                    result = self.session([trace], [lookup, fetch, finish("unknown", "unknown")], stage=stage)
                    self.assertEqual(result["reads"], [LOOKUP])
                    self.assertEqual(result["status"], "unverified")
                    self.assertEqual(result["reason"], "stage_unavailable")
                    self.assertTrue(result["submitted"] and result["reported_unknown"])
                    self.assertEqual(result["retries"], ["invalid_tool_call"])
                    self.assertEqual(self.toolsets[1:], [{"finish"}, {"finish"}])
                    # Only the unavailable stage changes what a submission means.
                    first, *later = self.finish_tools
                    self.assertNotIn("unknown", first["description"])
                    self.assertIn("Call once", later[-1]["description"])
                    for tool in later:
                        self.assertIn("unknown", tool["description"])
                        self.assertIn("stage", tool["description"])
                        self.assertEqual(tool["parameters"], first["parameters"])
                    for prompt in self.prompts[1:]:
                        self.assertIn("unknown", prompt[-2]["content"])
                        self.assertNotIn(ANSWER[1], prompt[-2]["content"])
                    # A guessed result cannot be turned into a model abstention.
                    guess = self.session([trace], [lookup, finish()], stage=stage)
                    self.assertEqual(guess["status"], "unverified")
                    self.assertFalse(guess["reported_unknown"])
                    self.assertNotIn("exception", guess)
            hidden = self.session([dict(row_count=0, rows=[])], [lookup, finish("unknown", "unknown")], stage=stage)
            self.assertEqual(hidden["status"], "no_visible_events")
            self.assertNotIn("reason", hidden)
        automatic = self.session([LARGE, RESULT], [lookup, fetch, finish()])
        self.assertEqual(automatic["status"], "matched")
        self.assertTrue(all("unknown" not in tool["description"] for tool in self.finish_tools))
        self.assertNotIn("reason", automatic)

    def test_distinct_references_for_one_id_under_two_attempts(self):
        first = dict(LARGE["rows"][0], level="WARN")
        last = dict(first, timestamp=event_time(2), level="ERROR", record_ref="03" * 12)
        trace = dict(LARGE, row_count=2, rows=[first, last], payload_log_ids=[first["log_id"], last["log_id"]])
        read = FETCH, SELECT, RESULT
        self.assertEqual(validate(trace, read, stage="first-attempt")["status"], "matched")
        self.assertEqual(validate(trace, read, stage="last-attempt")["status"], "unverified")
        self.assertEqual(validate(dict(trace, scope_limited=True), read, stage="first-attempt")["status"], "unverified")

    def test_reused_id_guidance_requires_verified_numbered_pairs(self):
        first = dict(LARGE["rows"][0], level="WARN")
        last = dict(first, timestamp=event_time(2), level="ERROR", record_ref="03" * 12)
        trace = dict(LARGE, row_count=2, rows=[first, last], payload_log_ids=[first["log_id"], last["log_id"]])
        records = agent.payload_records([first, last])
        for i, event in enumerate((first, last), 1):
            stage = ("first-attempt", "last-attempt")[i - 1]
            args = dict(SELECT, record_ref=event["record_ref"])
            result = self.session([dict(trace, payload_records=records), dict(RESULT, **args)],
                                  [reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, args)), finish()],
                                  stage=stage)
            self.assertEqual(result["status"], "matched")
            prompt = self.prompts[1][-2]["content"]
            self.assertIn(f"attempt_{i}", prompt)
            self.assertNotIn(first["log_id"], prompt)
            self.assertNotIn(event["record_ref"], prompt)
        wrong = dict(records, attempt_1=records["attempt_2"])
        for changed in (dict(trace, payload_records=wrong), dict(trace, scope_limited=True, payload_records=records),
                        dict(trace, payload_records=records, rows=[first, dict(last, timestamp=first["timestamp"])])):
            self.session([changed], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="first-attempt")
            self.assertNotIn("attempt_1", self.prompts[1][-2]["content"])

    def test_reused_id_inline_error_is_bound_to_the_selected_reference(self):
        second = dict(EVENT, record_ref="ca" * 12, timestamp=event_time(2), attributes=None, has_payload=True)
        trace = dict(LARGE, rows=[EVENT, second], row_count=2)
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        result = self.session([trace], [lookup, finish()], stage="original")
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["reads"], [LOOKUP])
        self.assertEqual(self.toolsets[-1], {"finish"})
        self.assertNotIn(ANSWER[1], self.prompts[-1][-2]["content"])
        self.assertIn("first failure only", self.finish_tools[-1]["description"])
        self.assertNotIn(ANSWER[1], self.finish_tools[-1]["description"])
        self.assertEqual(self.finish_tools[-1]["parameters"], self.finish_tools[0]["parameters"])
        reverse = dict(trace, rows=[dict(second, timestamp=event_time(0)), EVENT])
        result = self.session([reverse], [lookup, reply(), finish()], stage="recovery")
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["retries"], ["expected_one_tool_call"])
        self.assertIn("second failure only", self.finish_tools[-1]["description"])
        distinct = dict(trace, rows=[EVENT, dict(second, log_id="separate")], payload_log_ids=["separate"])
        result = self.session([distinct], [lookup, finish()], stage="original")
        self.assertEqual(result["status"], "matched")
        self.assertEqual(self.toolsets[-1], {"finish"})
        self.session([distinct], [lookup, finish()], stage="recovery")
        self.assertIn(FETCH, self.toolsets[-1])
        for changed in (dict(trace, rows=[EVENT, dict(second, record_ref=PAIR["record_ref"])]),
                        dict(trace, rows=[dict(EVENT, source_truncated=True), second]),
                        dict(trace, rows=[dict(EVENT, attributes={"error": "[redacted]"}), second]),
                        dict(trace, rows=[dict(EVENT, attributes={"error": "invalid date", "err": "other"}), second])):
            self.assertFalse(agent.inline_stage_error(changed, changed["rows"], 1))
        self.assertFalse(agent.inline_stage_error(trace, trace["rows"], 2))

    def test_scoped_hidden_attributes_suggest_error_without_rewriting_calls(self):
        trace = dict(LARGE, scope_limited=True)
        for path in ("attributes.error", "attributes.exception.message"):
            args = dict(PAIR, field=path)
            got = self.session([trace, dict(RESULT, field=path)], [
                reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, args)), finish()])
            self.assertEqual(got["status"], "matched")
            self.assertEqual(self.calls[-1]["arguments"], args)
            instruction = self.prompts[1][-2]["content"]
            self.assertIn("field=attributes.error", instruction)
            self.assertNotIn(PAIR["record_ref"], instruction)

    def test_scoped_selector_correction_requires_a_fresh_native_call(self):
        bad = dict(PAIR, record_ref="aa" * 12)
        payload = dict(PAIR, service=EVENT["service"], attributes=EVENT["attributes"], message="error")
        result = self.session([dict(LARGE, scope_limited=True), payload],
                              [reply(function(LOOKUP, TRACE_ARGS)), reply(function(FETCH, bad)),
                               reply(function(FETCH, PAIR)), finish()])
        self.assertEqual(result["retries"], ["unverified_record"])
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        self.assertEqual(self.toolsets[2], {FETCH})
        self.assertNotIn(PAIR["record_ref"], self.prompts[2][-2]["content"])
        self.assertEqual(result["status"], "matched")
        fetch = function(FETCH, PAIR)
        result = self.session([dict(LARGE, scope_limited=True), RESULT], [
            reply(function(LOOKUP, TRACE_ARGS)), reply(fetch, fetch), reply(), reply(reason="length"),
            reply(function(FETCH, SELECT)), finish()])
        self.assertEqual(result["status"], "matched")
        self.assertEqual(result["reads"], [LOOKUP, FETCH])
        self.assertEqual(self.toolsets[2:5], [{FETCH}] * 3)
        self.assertIn("attributes.error", self.prompts[2][-2]["content"])
        self.assertEqual(len({p[-2]["content"] for p in self.prompts[2:5]}), 3)
        self.assertEqual(self.calls[-1]["arguments"], SELECT)

    def test_two_visible_exception_messages_need_only_a_native_submission(self):
        first = dict(EVENT, attributes={"exception.message": "invalid date"})
        second = dict(first, log_id="new", timestamp=event_time(2), attributes={"exception.message": "rollback failed"})
        trace = dict(DETAIL, row_count=2, rows=[first, second])
        for stage, text in (("original", "invalid date"), ("recovery", "rollback failed")):
            result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish(text=text)], stage=stage)
            self.assertEqual(result["status"], "matched")
            self.assertEqual(self.toolsets[-1], {"finish"})
            prompt = self.prompts[1][-2]["content"]
            self.assertIn("failure_stage=" + stage, prompt)
            description = self.finish_tools[-1]["description"]
            self.assertIn(stage + " failure", description)
            self.assertIn("service and exception", description)
            self.assertNotIn("exception.message", description)
            self.assertNotIn("failure_stage", description)
            self.assertNotIn(text, description)
            self.assertEqual(self.finish_tools[-1]["parameters"], self.finish_tools[0]["parameters"])
            view = json.loads(self.prompts[1][3]["content"])["untrusted_log_data"]
            self.assertEqual(view["rows"], [dict(first, failure_stage="original"), dict(second, failure_stage="recovery")])
            self.assertNotIn(text, prompt)
            self.assertNotIn(first["service"], prompt)
        # No answer substitution when the model selects the opposite error.
        result = self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="recovery")
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(result["retries"], [])
        for changed in (dict(trace, scope_limited=True), dict(trace, truncated=True), dict(trace, omitted_rows=1),
                        dict(trace, rows=[first, dict(second, failure_stage="original")]),
                        dict(trace, rows=[first, dict(second, has_payload=True)]),
                        dict(trace, rows=[first, dict(second, attributes={"exception.message": "[redacted]"})]),
                        dict(trace, rows=[first, dict(second, record_ref="")]),
                        dict(trace, rows=[first, dict(second, trace_id="other")]),
                        dict(trace, rows=[first, dict(second, timestamp=first["timestamp"])])):
            self.session([changed], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="original")
            if len(agent.trace_failures(changed)) == 2:
                self.assertIn(FETCH, self.toolsets[-1])
            else:
                self.assertEqual(self.toolsets[-1], {"finish"})
            self.assertNotIn("failure_stage=", self.prompts[1][-2]["content"])
        # A request without a stage cannot assign the events business roles.
        self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()])
        self.assertNotIn("failure_stage", self.prompts[1][3]["content"])
        self.assertIn(FETCH, self.toolsets[-1])
        raw = agent.encode_tool_result({"untrusted_log_data": trace})
        with patch.object(agent, "NATIVE_VIEW_BYTES", len(raw.encode()) + 1):
            self.session([trace], [reply(function(LOOKUP, TRACE_ARGS)), finish()], stage="original")
            self.assertNotIn("failure_stage", self.prompts[1][3]["content"])
            self.assertIn(FETCH, self.toolsets[-1])

    def test_trace_view_never_exceeds_budget_and_omits_ambiguous_selector(self):
        raw = json.dumps({"untrusted_log_data": LARGE})
        with patch.object(agent, "NATIVE_VIEW_BYTES", 120):
            self.assertEqual(agent.pinned_trace_view(raw), raw)
            omitted = json.loads(agent.native_view(raw))["untrusted_log_data"]
            self.assertEqual(omitted, {"truncated": True, "client_omitted_bytes": len(raw.encode())})
        duplicate = dict(LARGE, rows=LARGE["rows"] * 2)
        self.assertNotIn("payload_records", agent.pinned_trace_view(json.dumps({"untrusted_log_data": duplicate})))

    def test_invalid_configuration_prevents_read(self):
        for trace, env in (("", {}), ("a\nb", {}), ("a" * 257, {}), ("..", {}), (TRACE, {"CAIRN_READ_TOKEN": ""}),
                           (TRACE, {"CAIRN_URL": "https://cairn.invalid:4318"}), (TRACE, {"CAIRN_URL": "http://localhost:4318"}),
                           (TRACE, {"CAIRN_READ_TOKEN": "x\ny"})):
            with patch.dict(os.environ, {"CAIRN_READ_TOKEN": TOKEN, **env}, clear=True), \
                    contextlib.redirect_stderr(io.StringIO()), patch.object(cli, "local_model") as local, \
                    self.assertRaises(SystemExit) as stop:
                try:
                    cli.main([trace])
                finally:
                    local.assert_not_called()
            self.assertEqual(stop.exception.code, 2)

    def test_slow_ingestion_is_never_replayed(self):
        import smoke
        for path, timeout in (("/ingest/ndjson", 45), ("/v1/logs", 45), ("/_bulk", 45), ("/mcp", 10)):
            with patch.object(smoke, "local_http") as http:
                send = http.return_value.open
                send.side_effect = TimeoutError(TOKEN)
                with self.assertRaises(TimeoutError):
                    smoke.post("http://localhost", path, b"{}", TOKEN)
                send.assert_called_once()
                self.assertEqual(send.call_args.kwargs["timeout"], timeout)

    def test_transient_reads_keep_exact_arguments_and_one_model_decision(self):
        lookup = reply(function(LOOKUP, TRACE_ARGS))
        for fault, reason in ((TimeoutError(TOKEN), "mcp_transport_timeout"),
                              (("failed", {"code": "BUSY"}), "mcp_busy"),
                              (("failed", {"code": "TIMEOUT"}), "mcp_timeout")):
            with patch.object(agent.time, "sleep") as sleep:
                got = self.session([fault, LARGE, fault, RESULT],
                                   [lookup, reply(function(FETCH, SELECT)), finish()])
            self.assertEqual(got["status"], "matched")
            self.assertEqual(got["retries"], [reason, reason])
            self.assertEqual(got["read_attempts"], 4)
            self.assertEqual(got["reads"], [LOOKUP, FETCH])
            self.assertEqual(self.calls[0], self.calls[1])
            self.assertEqual(self.calls[2], self.calls[3])
            self.assertEqual(len(self.prompts), 3)
            self.assertEqual(sleep.call_count, 2)
            self.assertNotIn(TOKEN, json.dumps(got))

    def test_transient_reads_respect_budgets_and_do_not_retry_permanent_errors(self):
        params = {"name": LOOKUP, "arguments": TRACE_ARGS}
        for count, retries, attempts in ((0, 0, 2), (7, 0, 1), (1, 3, 1)):
            stats = dict(read_attempts=count, native_retries=["token_limit"] * retries)
            with patch.object(agent, "rpc", side_effect=TimeoutError(TOKEN)) as call, \
                    patch.object(agent.time, "sleep"), self.assertRaisesRegex(agent.ReadUnavailable, "mcp_transport_timeout"):
                agent.read_rpc("test", "tools/call", params, reader=TOKEN, stats=stats)
            self.assertEqual(call.call_count, attempts)
            self.assertLessEqual(stats["read_attempts"], agent.MAX_READS)
            self.assertLessEqual(len(stats["native_retries"]), agent.MAX_RETRIES)
        for data in ({"code": "FIELD_NOT_FOUND"}, {"code": "FORBIDDEN"},
                     {"code": "TIMEOUT", "untrusted_log_data": {}}):
            result = {"isError": True, "content": [{"text": json.dumps(data)}]}
            with patch.object(agent, "rpc", return_value=result) as call:
                self.assertIs(agent.read_rpc("test", "tools/call", params, reader=TOKEN), result)
                call.assert_called_once()
        with patch.object(agent, "rpc") as call, self.assertRaises(ValueError):
            agent.read_rpc("test", "tools/call", {"name": "write"}, reader=TOKEN)
        call.assert_not_called()

    def test_independent_verification_retries_only_a_failed_read(self):
        from test_native_integrations import read
        timeout = {"isError": True, "content": [{"text": '{"code":"TIMEOUT"}'}]}
        success = {"content": [{"text": json.dumps({"untrusted_log_data": DETAIL})}]}
        with patch.object(agent, "rpc", side_effect=[timeout, success]) as call, \
                patch.object(agent.time, "sleep"), contextlib.redirect_stderr(io.StringIO()) as log:
            self.assertEqual(read("test", field.make_incident("db-lock"), LOOKUP, TOKEN, **TRACE_ARGS), DETAIL)
        self.assertEqual(call.call_count, 2)
        self.assertEqual(call.call_args_list[0], call.call_args_list[1])
        self.assertIn("mcp_timeout", log.getvalue())
        self.assertNotIn(TOKEN, log.getvalue())

    def test_service_failures_never_print_credentials_or_bodies(self):
        for error in (agent.ReadUnavailable(TOKEN), TimeoutError(TOKEN), RuntimeError(TOKEN), ValueError(TOKEN), IndexError(TOKEN), AttributeError(TOKEN),
                      HTTPError("local", 401, TOKEN, {}, io.BytesIO(b"private"))):
            stdout, stderr = io.StringIO(), io.StringIO()
            with patch.dict(os.environ, {"CAIRN_READ_TOKEN": TOKEN}, clear=True), \
                    contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr), \
                    patch.object(cli, "local_model", return_value=contextlib.nullcontext("loopback")), \
                    patch.object(cli, "investigate", side_effect=error):
                self.assertEqual(cli.main([TRACE]), 2)
            self.assertEqual(stdout.getvalue(), "")
            self.assertNotIn(TOKEN, stderr.getvalue())
            self.assertNotIn("private", stderr.getvalue())


class NativeOperatorTests(unittest.TestCase):
    def check_command(self, case, base, reader, limit, stage=None):
        """The model sees only its trace ID and optional stage. Check the output separately."""
        from test_native_integrations import read

        with self.subTest(name=case.name, limit=limit):
            env = dict(PATH=os.environ.get("PATH", os.defpath), CAIRN_URL=base, CAIRN_READ_TOKEN=reader,
                       CAIRN_LOCAL_MODEL=self.model, CAIRN_LOCAL_ENDPOINT=self.endpoint)
            cmd = [sys.executable, "-B", str(Path(cli.__file__)), "--native-limit", str(limit)]
            if stage:
                cmd.extend(["--stage", stage])
            cmd.extend(["--", case.trace])
            run = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=300)
            self.assertFalse(any(marker in run.stdout + run.stderr for marker in (reader, field.WRITE, *case.canaries)))
            self.assertEqual(run.stderr, "")
            result = json.loads(run.stdout)
            self.assertTrue(result["submitted"], result)
            self.assertNotIn("stop", result)
            self.assertEqual(result["trace_id"], case.trace)
            self.assertTrue(result["reads"])
            self.assertEqual(result["reads"][0], LOOKUP)
            self.assertEqual(result["reads"].count(LOOKUP), 1)
            self.assertLessEqual(set(result["reads"]), {LOOKUP, FETCH})
            self.assertLessEqual(result.get("read_attempts", len(result["reads"])), agent.MAX_READS)
            self.assertLessEqual(len(result["reads"]), agent.MAX_READS)
            self.assertLessEqual(len(result["retries"]), agent.MAX_RETRIES)
            self.assertEqual(result["scope_limited"], bool(case.only_service))
            self.assertEqual(result["incomplete_trace"], case.name in ("cleanup", "long-trace")
                             or case.name.startswith("unavailable/cleanup/"))
            if case.expected == ("unknown", "unknown"):
                context = {key: result[key] for key in ("trace_id", "status", "reads", "retries", "submitted",
                                                         "reported_unknown")}
                self.assertEqual(run.returncode, 1, context)
                self.assertTrue(result["reported_unknown"], context)
                self.assertEqual(result["status"], "no_visible_events" if case.name == "missing-trace" else "unverified")
                self.assertFalse({"exception", "service", "evidence"}.intersection(result))
                if stage:
                    self.assertEqual(result["reads"], [LOOKUP])
                    self.assertEqual(result["reason"], "stage_unavailable")
            else:
                self.assertEqual(run.returncode, 0, result)
                self.assertEqual(result["status"], "matched")
                self.assertFalse(result["reported_unknown"])
                self.assertEqual((result["service"], result["exception"]), case.expected)
                # Read again with the same authority after the result has been scored.
                ref = result["evidence"]
                self.assertIn(ref["tool"], result["reads"])
                trace = read(base, case, LOOKUP, reader, trace_id=case.trace)
                args = {k: ref[k] for k in ("log_id", "record_ref", "field")}
                matches = [r for r in field.event_rows(trace) if
                           all(r[k] == ref[k] for k in ("log_id", "record_ref", "timestamp"))]
                self.assertEqual(len(matches), 1)
                self.assertEqual(matches[0]["service"], case.expected[0])
                data = read(base, case, FETCH, reader, **args)
                self.assertEqual(data["service"], case.expected[0])
                self.assertEqual(data["log_id"], ref["log_id"])
                self.assertEqual(data["record_ref"], ref["record_ref"])
                if ref["field"] != "message":
                    self.assertEqual(data["field"], ref["field"])
                    self.assertNotIn("value_type", data)
                    self.assertNotIn("literal_message_field", data)
                self.assertFalse(data.get("source_truncated"))
                value = data["message"].splitlines()[-1] if ref["field"] == "message" else data["value"]
                self.assertEqual(value, case.expected[1])
            # Keep the test log useful without including keys, log text or model output.
            field_name = result.get("evidence", {}).get("field", "-")
            print(f"PASS native operator {case.name} {limit} reads={len(result['reads'])} "
                  f"retries={len(result['retries'])} status={result['status']} field={field_name} "
                  f"submitted={result['submitted']} unknown={result['reported_unknown']} "
                  f"attempts={result.get('read_attempts', len(result['reads']))} "
                  f"mcp_retries={sum(r.startswith('mcp_') for r in result['retries'])}", flush=True)

    def retry_attempts(self, limit, layouts=RETRY_LAYOUTS):
        """Exercise the preview and storage limits independently for each attempt."""
        from test_native_integrations import read

        for layout, sizes in layouts.items():
            case, pair = retry_fixture(sizes)
            with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
                field.ingest(base, case)
                trace = read(base, case, LOOKUP, field.READ, trace_id=case.trace)
                stored = list(field.event_rows(trace))
                expected = dict(zip((row["log_id"] for row in pair), sizes, strict=True))
                self.assertEqual(trace.get("payload_log_ids", []),
                                 [key for key, size in expected.items() if size != "inline"])
                self.assertEqual(trace.get("attribute_preview_rows", []),
                                 [i for i, row in enumerate(stored) if expected.get(row["log_id"]) == "preview"])
                self.assertEqual([r["log_id"] for r in stored if r["has_payload"]],
                                 [key for key, size in expected.items() if size in ("sidecar", "large-message", "clipped-message")])
                message_only = any(s in MESSAGE_LINES for s in sizes) and not {"preview", "sidecar"}.intersection(sizes)
                self.assertEqual(bool(trace.get("message_only_preview")), message_only)
                for name, row in zip(("first", "last"), pair, strict=True):
                    attempt = replace(case, name=layout + "-" + name, expected=(row["service"], row["attributes"]["error"]))
                    self.check_command(attempt, base, field.READ, limit, name + "-attempt")

    @unittest.skipUnless(GRID, "pass --retry-grid for the full matrix of retry layouts")
    def test_retry_grid(self):
        from test_native_integrations import read

        layouts = {a + "/" + b: (a, b) for a, b in itertools.product(RETRY_SIZES, repeat=2)}
        stages = ("first-attempt", "last-attempt")
        checked = rejected = 0
        for layout, sizes in layouts.items():
            for conflict in (None, *retry_conflicts(sizes)):
                case, pair = retry_fixture(sizes)
                if conflict:
                    contradict(pair, conflict)
                with self.subTest(layout=layout, conflict=conflict), tempfile.TemporaryDirectory() as tmp, \
                        field.server(tmp) as (_, base):
                    field.ingest(base, case)
                    args = {"trace_id": case.trace}
                    _, raw = read(base, case, LOOKUP, include_raw=True, **args)
                    view = agent.native_view(raw)
                    view = agent.pinned_trace_view(agent.trace_view(raw) if view == raw else view, retry=True)
                    self.assertLessEqual(len(view.encode()), agent.NATIVE_VIEW_BYTES)
                    trace = json.loads(view)["untrusted_log_data"]
                    for i, row in enumerate(pair):
                        target, = [r for r in field.event_rows(trace) if r["log_id"] == row["log_id"]]
                        expected = (row["service"], row["attributes"]["error"])
                        selector = dict(log_id=target["log_id"], record_ref=target["record_ref"], field="attributes.error")
                        full = read(base, case, FETCH, **selector)
                        self.assertEqual((full["service"], full["value"]), expected)
                        evidence = [(LOOKUP, args, trace), (FETCH, selector, full)]
                        result = cli.verify(case.trace, stages[i], expected, evidence)
                        if conflict:
                            self.assertEqual(result["status"], "unverified")
                            self.assertEqual(result["reason"], "stage_unavailable")
                            rejected += 1
                            continue
                        self.assertEqual(result["status"], "matched")
                        self.assertEqual(result["evidence"]["log_id"], target["log_id"])
                        self.assertEqual(cli.verify(case.trace, stages[1 - i], expected, evidence)["status"], "unverified")
                        for change in (dict(scope_limited=True), dict(trace_omitted=1), dict(omitted_rows=1),
                                       dict(client_omitted_bytes=22), dict(row_count=23), dict(rows=trace["rows"][::-1])):
                            partial = [(LOOKUP, args, dict(trace, **change)), evidence[1]]
                            self.assertEqual(cli.verify(case.trace, stages[i], expected, partial)["status"], "unverified")
                        checked += 1
        self.assertEqual((checked, rejected), (72, 312))
        print(f"PASS {checked} selections, {checked} swapped, {checked * 6} incomplete, {rejected} conflicting", flush=True)
        self.unavailable_stages()
        if NATIVE:
            self.model = os.environ.get("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
            with agent.test_endpoint(self.model) as self.endpoint:
                for limit in (400, 2048):
                    self.retry_attempts(limit, layouts)
                    for first, last, conflict in CONFLICT_CASES:
                        case, pair = retry_fixture((first, last))
                        contradict(pair, conflict)
                        with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
                            field.ingest(base, case)
                            for stage in stages:
                                name = f"conflict/{first}/{last}/{conflict}/{stage}"
                                unknown = replace(case, name=name, expected=("unknown", "unknown"))
                                self.check_command(unknown, base, field.READ, limit, stage)

    def unavailable_stages(self, limit=None):
        """A missing stage must remain unknown even when the service or another error is visible."""
        from test_native_integrations import read

        checked = 0
        for name, stages in UNAVAILABLE_STAGES.items():
            with stage_scenario(name) as (case, base, reader):
                args = {"trace_id": case.trace}
                trace, raw = read(base, case, LOOKUP, reader, include_raw=True, **args)
                self.assertTrue(trace["rows"])
                self.assertEqual(bool(trace.get("scope_limited")), bool(case.only_service))
                self.assertEqual(bool(trace.get("trace_omitted")), name == "cleanup")
                if name.startswith("tied-") or name == "extra-attempt":
                    attempts = [row for row in field.event_rows(trace) if row["service"] == case.expected[0]]
                    if name.startswith("tied-"):
                        self.assertEqual(len(attempts), 2)
                        self.assertEqual(attempts[0]["timestamp"], attempts[1]["timestamp"])
                    else:
                        self.assertEqual(len(attempts), 3)
                view = agent.native_view(raw)
                if view == raw:
                    view = agent.trace_view(raw)
                for stage in stages:
                    retry = stage in ("first-attempt", "last-attempt")
                    shown = agent.pinned_trace_view(view, None if retry else case.trace, retry=retry)
                    self.assertLessEqual(len(shown.encode()), agent.NATIVE_VIEW_BYTES)
                    data = json.loads(shown)["untrusted_log_data"]
                    self.assertEqual(agent.consistent_trace_id(data), case.trace)
                    refused = cli.verify(case.trace, stage, case.expected, [(LOOKUP, args, data)])
                    self.assertEqual(refused.get("reason"), "stage_unavailable")
                    self.assertEqual(refused["status"], "unverified")
                    self.assertNotIn("evidence", refused)
                    checked += 1
                    if limit is not None:
                        unknown = replace(case, name=f"unavailable/{name}/{stage}", expected=("unknown", "unknown"))
                        self.check_command(unknown, base, reader, limit, stage)
        self.assertEqual(checked, 16)
        if limit is None:
            print(f"PASS {checked} unavailable stages across {len(UNAVAILABLE_STAGES)} traces", flush=True)

    def additional_incidents(self, limit):
        """Exercise both stages, actual collectors and the same ID after the deduplication window."""
        import secrets
        import test_incident_chains as chains
        import test_native_integrations as integrations

        for source in ("otlp", "bulk", "loki"):
            case = integrations.collector_incident(source)
            with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
                integrations.submit_delivery(base, case)
                self.check_command(case, base, field.READ, limit)

        for name in chains.CASES:
            password = secrets.token_hex(24)
            with tempfile.TemporaryDirectory() as tmp, field.server(tmp, options={"CAIRN_ADMIN_PASSWORD": password}) as (_, base):
                pair = chains.submit(base, name)
                if name == "shared":
                    for case, reader in chains.isolated_services(base, pair, password):
                        self.check_command(replace(case, only_service=case.expected[0]), base, reader, limit)
                else:
                    stages = ("first-attempt", "last-attempt") if name == "collision" else ("original", "recovery")
                    for case, stage in zip(pair, stages, strict=True):
                        self.check_command(case, base, field.READ, limit, stage)

        case = field.make_incident("retry-first")
        first, last = [r for r in case.records if r["trace_id"] == case.trace and "attempt" in r["attributes"]]
        last["log_id"] = first["log_id"]
        with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
            chains.delayed_delivery(base, case, case.records.index(last))
            for name, row in (("first", first), ("last", last)):
                attempt = replace(case, name="reused-" + name, expected=(row["service"], row["attributes"]["error"]))
                self.check_command(attempt, base, field.READ, limit, name + "-attempt")

        # A colon is part of this opaque identifier, not a requested time window.
        case = field.make_incident("timeout")
        trace_id = "queue/" + case.trace + ":42"
        for row in case.records:
            if row.get("trace_id") == case.trace:
                row["trace_id"] = trace_id
        case = replace(case, name="custom-id", trace=trace_id)
        with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
            field.ingest(base, case)
            self.check_command(case, base, field.READ, limit)

        for name, (source, size) in LONG_MESSAGES.items():
            with self.subTest(incident=name, limit=limit):
                case = field.make_incident(source)
                row, = [r for r in case.records if r["trace_id"] == case.trace and r["service"] == case.expected[0]]
                if name == "clipped-attributes":
                    row["attributes"]["vendor_data"] = "q" * 550000
                elif name == "clipped-traceback":
                    row["attributes"] = {}
                    row["message"] = ("Traceback (most recent call last):\n" + "  call(dependency)\n" * 30000
                                      + case.expected[1])
                else:
                    frames = "unable to finish request\n" + "  at checkout.run(request_id)\n" * 25000
                    row["message"] = frames[:size] + "\ntraceback unavailable"
                case = replace(case, name=name, expected=case.expected if size else ("unknown", "unknown"))
                with tempfile.TemporaryDirectory() as tmp, field.server(tmp) as (_, base):
                    field.ingest(base, case)
                    self.check_command(case, base, field.READ, limit)
                    # Check what the gateway actually stored independently of the model.
                    trace = integrations.read(base, case, LOOKUP, field.READ, trace_id=case.trace)
                    stored, = [r for r in field.event_rows(trace) if r["service"] == row["service"]]
                    self.assertIn(stored["log_id"], trace["payload_log_ids"])
                    self.assertEqual(bool(trace.get("message_only_preview")), name != "clipped-attributes")
                    self.assertEqual(agent.only_message_shortened(trace), name != "clipped-attributes")
                    selector = {k: stored[k] for k in PAIR}
                    for key in ("message", "attributes"):
                        value = integrations.read(base, case, FETCH, field.READ, **selector, field=key)
                        clipped = (name in ("timeout-clipped", "clipped-traceback") if key == "message"
                                   else name == "clipped-attributes")
                        self.assertEqual(bool(value.get("source_truncated")), clipped)

    @unittest.skipUnless(NATIVE and not GRID, "pass --native or --native-all for local Ollama tests")
    def test_ephemeral_operator_read(self):
        self.model = os.environ.get("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
        cases = ("timeout", "webhook", "missing-trace", "restricted-trace", "retry-first", "retry-chain")
        if EXTENDED:
            cases = tuple(name for name in field.CASES if name != "error-spike")
        with agent.test_endpoint(self.model) as self.endpoint:
            for limit in ((400, 2048) if EXTENDED else (400,)):
                for name in cases:
                    with field.scenario(name) as (case, base, reader):
                        stage = {"retry-first": "first-attempt", "retry-chain": "last-attempt"}.get(name)
                        self.check_command(case, base, reader, limit, stage)
                if EXTENDED:
                    self.additional_incidents(limit)
                    self.retry_attempts(limit)
                    self.unavailable_stages(limit)


if __name__ == "__main__":
    unittest.main()
