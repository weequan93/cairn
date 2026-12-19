"""Test cloud-shaped inputs locally. No cloud account or external host is used."""
import json
import os
import subprocess
import tempfile
from smoke import ROOT, WRITE, server, tool

with tempfile.TemporaryDirectory(prefix="cairn-cloud-") as directory, server(directory) as (_, base):
    env = {k: v for k, v in os.environ.items() if not k.startswith("CAIRN_")}
    env.update(CAIRN_WRITE_TOKEN=WRITE, CAIRN_URL=base, CAIRN_SERVICE="cloud")
    subprocess.run(["node", "tests/cloud.mjs"], cwd=ROOT, env=env, timeout=20, check=True)
    query = tool(base, "get_trace_detail", trace_id="cloud-check")
    events = [dict(zip(query["columns"], row)) for row in query["rows"]]
    assert len(events) == 3 and {e["service"] for e in events} == {"cloud"}, events
    assert {"edge 1", "TypeError example"} <= {e["message"] for e in events}
    assert {json.loads(e["attributes"])["provider"] for e in events} == {"aws", "cloudflare"}
    assert "secret.example" not in str(events) and "exclude-this" not in str(events)
    span = tool(base, "get_log_schema")["time_range"]
    counts = tool(base, "query_logs", time_range=span, sql="SELECT count(*) FROM logs WHERE message='tick'")
    assert counts["rows"] == [[1]], counts
    print("PASS subscription decoding, tail logs, exceptions, request exclusion, retry deduplication")
