"""Check the optional recovery diagnosis scoring without a model or Docker."""
from collections import Counter
from contextlib import redirect_stderr, redirect_stdout
from datetime import datetime, timezone
from io import StringIO
import json
import unittest
from unittest.mock import patch

import benchmark


class RecoveryDiagnosis(unittest.TestCase):
    def test_independent_error_counters_do_not_change_the_workload(self):
        clock = datetime(2026, 1, 1, tzinfo=timezone.utc)
        counted, actual = Counter(), Counter()
        for start in range(0, 6003, 2001):
            data = benchmark.dataset(start, 2001, clock, 7, counted)
            self.assertEqual(data, benchmark.dataset(start, 2001, clock, 7))
            for line in data.splitlines():
                row = json.loads(line)
                if row["level"] == "ERROR":
                    actual[row["service"]] += 1
        self.assertEqual(counted, actual)
        self.assertEqual(max(actual.values()) - min(actual.values()), 1)

    def score(self, answer, counts, *, observed=True, sampled=False, verbose=False):
        def discover(base, url, model, verbose, native, limit, *, question, aggregate, evidence, reader):
            self.assertEqual(reader, "test-reader")
            self.assertTrue(native and aggregate)
            self.assertEqual(limit, 400)
            self.assertFalse(evidence)
            if verbose:
                print("MCP: get_log_schema OK None []")
            for value in (*counts, *map(str, counts.values()), reader):
                self.assertNotIn(value, question)
            if observed:
                span = {"from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z"}
                query = {"time_range": span, "cluster": sampled,
                         "sql": "SELECT service, count(*) FROM logs WHERE level='ERROR' GROUP BY service"}
                evidence.extend([
                    ("get_log_schema", {}, {"time_range": span}),
                    ("query_logs", query, {"columns": ["service", "count(*)"], "rows": list(counts.items())}),
                ])
            return answer, ["get_log_schema", "query_logs"], {"native_finish": True}

        with patch("local_ollama.test_endpoint"), patch("agent_eval.discover", side_effect=discover):
            return benchmark.native_recovery("unused", "test-reader", counts, 90_000, 400, verbose=verbose)

    def test_native_trace_keeps_the_report_machine_readable(self):
        for enabled in (True, False):
            output, diagnostics = StringIO(), StringIO()
            with redirect_stdout(output), redirect_stderr(diagnostics):
                result = self.score(("worker", 7), {"worker": 7}, verbose=enabled)
                print(json.dumps({"native": result}))
            self.assertTrue(json.loads(output.getvalue())["native"]["correct"])
            self.assertEqual(diagnostics.getvalue(), "MCP: get_log_schema OK None []\n" if enabled else "")
            self.assertNotIn("test-reader", output.getvalue() + diagnostics.getvalue())

    def test_one_event_lead_and_ties(self):
        totals = {"left-worker": 657, "right-worker": 658}
        self.assertFalse(self.score(("left-worker", 657), totals)["correct"])
        self.assertTrue(self.score(("right-worker", 658), totals)["correct"])
        totals["left-worker"] = 658
        for name in totals:
            self.assertTrue(self.score((name, 658), totals)["correct"])

    def test_a_guess_or_sample_is_insufficient(self):
        totals = {"red-worker": 109, "green-worker": 205}
        answer = ("green-worker", 205)
        self.assertFalse(self.score(answer, totals, observed=False)["correct"])
        self.assertFalse(self.score(answer, totals, sampled=True)["correct"])
        self.assertFalse(self.score(("green-worker", "205"), totals)["correct"])
        self.assertFalse(self.score(("other-worker", 205), totals)["correct"])


if __name__ == "__main__":
    unittest.main()
