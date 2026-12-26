"""The Python client keeps its queue during an outage and accepts any attribute."""
from datetime import datetime, timezone
from decimal import Decimal
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import logging
from pathlib import Path
import sys
import threading
import unittest
from uuid import UUID

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "sdk/python"))
from cairn_logs import CairnHandler, Client, DeliveryError  # noqa: E402


class Collector(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        body = b""
        if not self.server.down:
            logs = [json.loads(line) for line in raw.splitlines()]
            self.server.logs.extend(logs)
            body = json.dumps({"accepted": len(logs), "duplicates": 0, "rejected": 0}).encode()
        self.send_response(503 if self.server.down else 200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class Delivery(unittest.TestCase):
    def setUp(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Collector)
        self.server.down, self.server.logs = True, []
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.errors = []

    def client(self, **options):
        return Client("api", url=f"http://127.0.0.1:{self.server.server_port}", token="t", interval=.01,
                      on_error=self.errors.append, **options)

    def test_outage(self):
        client = self.client()
        for i in range(450):
            client.log(f"m{i}")
        with self.assertRaisesRegex(DeliveryError, "450 logs are waiting"):
            client.flush()
        self.server.down = False
        client.flush()
        self.assertEqual(len({log["log_id"] for log in self.server.logs}), 450)
        self.assertEqual(self.errors, [])
        self.server.down = True
        client.log("last")
        with self.assertRaisesRegex(DeliveryError, "1 logs were not sent"):
            client.close()

    def test_full_queue(self):
        client = self.client(capacity=5)
        results = [client.log(f"m{i}") for i in range(20)]
        self.assertIn("", results)
        self.assertTrue(self.errors)
        self.assertEqual(client.log("x" * 500_000), "")
        self.server.down = False
        with self.assertRaisesRegex(DeliveryError, "Queue full"):
            client.close()
        self.assertEqual(len(self.server.logs), sum(map(bool, results)))

    def test_attributes(self):
        self.server.down = False
        client = self.client()
        loop = {}
        loop["self"] = loop
        now = datetime(2026, 1, 2, tzinfo=timezone.utc)
        client.log("plain", attributes={"at": now, "price": Decimal("1.50"), "id": UUID(int=1), "raw": b"ab", "tags": {"x"}})
        client.log("odd", attributes={"ratio": float("nan"), (1, 2): "key", "loop": loop, "bad": "\ud800", "n": 3})
        logger = logging.getLogger("delivery-test")
        logger.propagate = False
        logger.addHandler(CairnHandler(client))
        logger.error("handled", extra={"attributes": {"at": now}})
        client.close()
        found = {log["message"]: log["attributes"] for log in self.server.logs}
        self.assertEqual(found["plain"], {"at": "2026-01-02T00:00:00+00:00", "price": "1.50",
                                          "id": str(UUID(int=1)), "raw": "ab", "tags": ["x"]})
        self.assertEqual(found["odd"], {"ratio": "nan", "(1, 2)": "key", "loop": {"self": "<circular>"}, "bad": "?", "n": 3})
        self.assertEqual(found["handled"]["at"], "2026-01-02T00:00:00+00:00")


if __name__ == "__main__":
    unittest.main()
