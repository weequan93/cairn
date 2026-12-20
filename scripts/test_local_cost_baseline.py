import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from local_cost_baseline import main, run_soaks


class LocalCostBaselineTests(unittest.TestCase):
    def test_run_soaks_rejects_failed_child(self):
        with patch("local_cost_baseline.subprocess.run", side_effect=RuntimeError("child failed")):
            with self.assertRaises(RuntimeError):
                run_soaks(1, 1, 10)

    def test_main_writes_aggregate_contract(self):
        sample = {"events": 10, "input_bytes": 100, "stored_bytes": 50, "seconds": 2,
                  "workload_bytes": {"write_bytes": 100}}
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "baseline.json"
            with patch("local_cost_baseline.run_soaks", return_value=[sample]), \
                    patch("sys.argv", ["local_cost_baseline.py", "--runs", "1", "--seconds", "2",
                                        "--batch-size", "10", "--output", str(output)]):
                main()
            result = json.loads(output.read_text())
            self.assertEqual(result["runs"], 1)
            self.assertEqual(result["sample_seconds"], 2.0)
            self.assertEqual(result["batch_size"], 10)
            self.assertEqual(result["events"], 10)
            self.assertEqual(result["workload_bytes"]["write_bytes"], 100)


if __name__ == "__main__":
    unittest.main()
