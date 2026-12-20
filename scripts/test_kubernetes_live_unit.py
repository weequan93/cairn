import json
import unittest
from unittest.mock import patch

from test_kubernetes_live import ready_replacement, selected_context, valid_endpoint


class KubernetesLiveHelpers(unittest.TestCase):
    def test_endpoint_accepts_https_origin_only(self):
        self.assertTrue(valid_endpoint("https://cairn.example.test"))
        self.assertTrue(valid_endpoint("https://cairn.example.test/"))
        for value in (
            "http://cairn.example.test",
            "https://cairn.example.test/ingest",
            "https://cairn.example.test?token=secret",
            "https://",
        ):
            with self.subTest(value=value):
                self.assertFalse(valid_endpoint(value))

    def test_requested_context_does_not_read_default_context(self):
        with patch("test_kubernetes_live.output") as output:
            self.assertEqual(selected_context(["kubectl", "--context", "ci"], "ci"), "ci")
            output.assert_not_called()

    def test_ready_replacement_polls_until_ready(self):
        pending = {"items": [{"metadata": {"name": "new",}, "status": {"conditions": []}}]}
        ready = {"items": [{"metadata": {"name": "new"}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}]}
        with patch("test_kubernetes_live.output", side_effect=[json.dumps(pending), json.dumps(ready)]), patch("test_kubernetes_live.time.sleep"):
            names, error = ready_replacement(["kubectl"], "ns", "selector=x", "old", 9999999999)
        self.assertEqual(names, ["new"])
        self.assertIsNone(error)

    def test_ready_replacement_rejects_crash_loop(self):
        crashed = {"items": [{"metadata": {"name": "new"}, "status": {"containerStatuses": [{"state": {"waiting": {"reason": "CrashLoopBackOff"}}}]}}]}
        with patch("test_kubernetes_live.output", return_value=json.dumps(crashed)):
            names, error = ready_replacement(["kubectl"], "ns", "selector=x", "old", 9999999999)
        self.assertEqual(names, [])
        self.assertIn("CrashLoopBackOff", error)


if __name__ == "__main__":
    unittest.main()
