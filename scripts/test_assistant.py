"""Run the optional suggestion paths against a self-hosted local model."""
import http.cookiejar
import json
import os
import secrets
import tempfile
from urllib.error import HTTPError
from urllib.request import build_opener, HTTPCookieProcessor, ProxyHandler, Request

from local_ollama import test_endpoint
from smoke import WRITE, post, server

password = secrets.token_urlsafe(30)
model = os.environ.get("CAIRN_TEST_LOCAL_MODEL", "qwen2.5:0.5b")
with (test_endpoint(model) as endpoint, tempfile.TemporaryDirectory(prefix="cairn-model-") as directory,
      server(directory, options={"CAIRN_LOCAL_MODEL": model, "CAIRN_LOCAL_ENDPOINT": endpoint,
                                 "CAIRN_ADMIN_PASSWORD": password}) as (_, base)):
    web = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))
    headers = {"Content-Type": "application/json"}

    def api(path, value=None):
        req = Request(base + "/api/v1/" + path,
                      data=json.dumps(value).encode() if value else None, headers=headers)
        try:
            with web.open(req, timeout=28) as resp:
                return json.load(resp)
        except HTTPError as e:
            raise AssertionError((path, e.code, e.read().decode())) from e

    session = api("login", {"username": "admin", "password": password})
    assert session["local_model"]
    headers["X-Cairn-CSRF"] = session["csrf"]
    post(base, "/ingest/ndjson", b'{"service":"payments","level":"ERROR","message":"timeout"}',
         WRITE, **{"Content-Type": "application/x-ndjson"})
    suggestion = api("assist/filters", {"text": 'Show ERROR logs for payments containing "timeout" in the last 24h'})
    print(suggestion)
    assert suggestion["service"] == "payments" and suggestion["range"] == "24h"
    assert suggestion["level"] == "ERROR" and suggestion["q"] == "timeout"
    lines = ["INFO orders worked today", "ERROR orders failed yesterday"]
    parser = api("assist/parser", {"lines": lines})
    preview = api("parsers/preview", {"lines": lines, "rule": {"kind": "regex", "spec": parser["pattern"]}})
    assert preview["passed"] == 2, preview
    assert not api("parsers")["items"]
    print("PASS local filter and regex suggestions with preview and no automatic publication")
