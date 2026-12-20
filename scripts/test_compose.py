"""Exercise the shipped Compose configuration across a container replacement.

Uses only a random, private project name, temporary credentials and a new
project volume. The standalone verification image must already exist.
"""
import datetime as dt
from http.cookiejar import CookieJar
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
from urllib.error import URLError
from urllib.request import Request, build_opener, ProxyHandler, HTTPCookieProcessor

ROOT = Path(__file__).resolve().parents[1]


def main():
    project = "cairn-test-" + secrets.token_hex(10)
    password = secrets.token_hex(24)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("CAIRN_", "COMPOSE_"))}
    env.update(CAIRN_PORT="0", CAIRN_ADMIN_PASSWORD=password, CAIRN_PROJECT="compose verification")
    with tempfile.TemporaryDirectory(prefix="cairn-compose-") as tmp:
        dotfile = Path(tmp) / "empty.env"
        dotfile.touch()
        override = Path(tmp) / "test.yaml"
        # The test only exercises the published HTTP port. Reuse Docker's
        # built-in bridge instead of allocating another Compose subnet, which
        # keeps the check reliable on hosts with many unrelated projects.
        override.write_text("services:\n  cairn:\n    image: cairn:verification\n    network_mode: bridge\n")

        def compose(*args):
            return subprocess.check_output(["docker", "compose", "-p", project,
                "--env-file", dotfile, "-f", ROOT / "compose.yaml", "-f", override, *args],
                env=env, text=True, timeout=95).strip()

        def up():
            compose("up", "--detach", "--no-build", "--pull", "never")
            address = compose("port", "cairn", "4318")
            assert address.startswith("127.0.0.1:"), address
            base = "http://" + address
            opener = build_opener(ProxyHandler({}), HTTPCookieProcessor(CookieJar()))
            for _ in range(80):
                try:
                    with opener.open(base + "/readyz", timeout=2) as r:
                        assert json.load(r)["ok"]
                    break
                except (OSError, URLError):
                    time.sleep(.2)
            else:
                raise RuntimeError("Compose instance not ready")

            csrf = ""

            def api(path, body=None, token=""):
                headers = {"Content-Type": "application/json"}
                if token:
                    headers["Authorization"] = "Bearer " + token
                elif csrf:
                    headers["X-Cairn-CSRF"] = csrf
                req = Request(base + path, headers=headers, data=json.dumps(body).encode() if body is not None else None)
                with opener.open(req, timeout=10) as r:
                    return json.load(r)

            with opener.open(base + "/console/", timeout=5) as r:
                assert b"/console/shell.js" in r.read()
            login = api("/api/v1/login", {"username": "admin", "password": password})
            csrf = login["csrf"]
            assert login["project"] == "compose verification"
            return api

        compose("config", "--quiet")
        try:
            first = up()
            now = dt.datetime.now(dt.timezone.utc)
            w = first("/api/v1/sources", {"scenario": "http", "env": "test", "service": "checkout",
                                         "name": "Checkout"})["token"]
            r = first("/api/v1/keys", {"type": "ai_read", "name": "Inspector",
                                      "services": ["checkout"], "since_days": 1, "rate_limit": 60})["secret"]
            item = {"log_id": "compose-1", "service": "checkout", "message": "order created"}
            assert first("/ingest/ndjson", item, w)["accepted"] == 1
            # Preserve only this test project's volume during replacement.
            compose("down", "--timeout", "35")
            report = json.loads(compose("run", "--no-deps", "--rm", "cairn", "verify", "-allow-http"))
            assert report["events"] == 1 and report["local_objects"] > 0
            second = up()
            assert second("/ingest/ndjson", item, w)["duplicates"] == 1
            window = {"from": (now - dt.timedelta(minutes=1)).isoformat(),
                      "to": (now + dt.timedelta(minutes=5)).isoformat()}
            read = second("/v1/query", {"sql": "SELECT message FROM logs", "time_range": window}, r)
            assert read["rows"] == [["order created"]]
            assert second("/api/v1/sources")["items"][0]["per24h"] == 1
            print("PASS Compose non-root volume, login, offline verify, scoped keys and replay after container replacement")
        finally:
            compose("down", "--timeout", "35", "--volumes")


if __name__ == "__main__":
    main()
