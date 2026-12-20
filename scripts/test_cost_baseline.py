import unittest

from cost_baseline import aggregate, normalize_prices, summarize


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

    def test_workload_categories_are_preserved_and_aggregated(self):
        samples = [{"events": 2, "input_bytes": 20, "stored_bytes": 10, "seconds": 1,
                    "workload_bytes": {"write_bytes": 20, "query_bytes": 4, "archive_bytes": 8}},
                   {"events": 3, "input_bytes": 30, "stored_bytes": 15, "seconds": 2,
                    "workload_bytes": {"write_bytes": 30, "backup_bytes": 7, "replica_bytes": 9}}]
        result = aggregate(samples)
        self.assertEqual(result["workload_bytes"]["write_bytes"], 50)
        self.assertEqual(result["workload_bytes"]["query_bytes"], 4)
        self.assertEqual(result["workload_bytes"]["backup_bytes"], 7)

    def test_negative_workload_bytes_are_rejected(self):
        with self.assertRaises(ValueError):
            summarize({"events": 1, "input_bytes": 1, "stored_bytes": 1, "seconds": 1,
                       "workload_bytes": {"network_bytes": -1}})

    def test_price_estimate_is_categorized_and_uses_decimal_gb(self):
        result = summarize({"events": 2, "input_bytes": 20, "stored_bytes": 10, "seconds": 1,
                            "workload_bytes": {"write_bytes": 1_000_000_000, "query_bytes": 500_000_000}},
                           {"currency": "USD", "unit": "GB", "prices_per_gb": {"write_bytes": 0.10, "query_bytes": 0.20}})
        self.assertEqual(result["estimated_cost"]["by_category"]["write_bytes"], 0.1)
        self.assertEqual(result["estimated_cost"]["by_category"]["query_bytes"], 0.1)
        self.assertEqual(result["estimated_cost"]["total"], 0.2)

    def test_price_estimate_survives_aggregate(self):
        result = aggregate([
            {"events": 1, "input_bytes": 10, "stored_bytes": 5, "seconds": 1,
             "workload_bytes": {"archive_bytes": 1_000_000_000}},
            {"events": 1, "input_bytes": 10, "stored_bytes": 5, "seconds": 1,
             "workload_bytes": {"archive_bytes": 500_000_000}},
        ], {"prices_per_gb": {"archive_bytes": 0.04}})
        self.assertEqual(result["estimated_cost"]["total"], 0.06)

    def test_invalid_prices_are_rejected(self):
        with self.assertRaises(ValueError):
            normalize_prices({"prices_per_gb": {"write_bytes": -1}})
        with self.assertRaises(ValueError):
            normalize_prices({"prices_per_gb": {"unknown": 1}})


if __name__ == "__main__":
    unittest.main()
