import unittest

from cost_baseline import aggregate, summarize


class CostBaselineTests(unittest.TestCase):
    def test_aggregate_is_additive(self):
        result = aggregate([
            {"events": 10, "input_bytes": 1000, "stored_bytes": 500, "seconds": 2},
            {"events": 20, "input_bytes": 3000, "stored_bytes": 1500, "seconds": 4},
        ])
        self.assertEqual(result["runs"], 2)
        self.assertEqual(result["events"], 30)
        self.assertEqual(result["input_bytes"], 4000)
        self.assertEqual(result["stored_bytes"], 2000)
        self.assertEqual(result["events_per_second"], 5.0)

    def test_invalid_sample_is_rejected(self):
        with self.assertRaises(ValueError):
            summarize({"events": 1, "input_bytes": 1, "stored_bytes": 1, "seconds": 0})

    def test_release_matrix_platforms_are_explicit(self):
        from test_release_matrix import PLATFORMS
        self.assertEqual(PLATFORMS, ("darwin-arm64", "linux-arm64", "linux-amd64"))


if __name__ == "__main__":
    unittest.main()
