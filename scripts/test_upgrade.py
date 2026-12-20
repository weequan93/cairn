"""Upgrade a synthetic 0.2.0, 0.2.1 or 0.2.2 project, including a rollback rehearsal on its backup."""
from contextlib import closing
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
from urllib.request import ProxyHandler, Request, build_opener

from agent_eval import rpc
from test_quickstart import ROOT, launch


def main(previous, current):
    with TemporaryDirectory(prefix="cairn-upgrade-") as tmp:
        cwd = Path(tmp).resolve()
        env = {"HOME": str(cwd), "PATH": os.environ["PATH"], "NO_PROXY": "*"}
        http = build_opener(ProxyHandler({}))

        def offline(binary, *args):
            return subprocess.check_output([binary, *args], text=True, cwd=cwd, env=env, timeout=45)

        def version(folder):
            with closing(sqlite3.connect(f"file:{cwd / folder / 'catalog.sqlite'}?mode=ro", uri=True)) as db:
                return db.execute("PRAGMA user_version").fetchone()[0]

        def schema_contract(folder):
            required = {
                "tenants": {"id", "status"},
                "tenant_quotas": {"tenant_id", "events_monthly", "bytes_monthly", "queries_monthly"},
                "tenant_memberships": {"tenant_id", "subject", "role"},
                "usage_events": {"id", "tenant_id", "metric", "quantity"},
                "billing_price_versions": {"tenant_id", "month", "metric", "unit_price"},
                "alert_rules": {"id", "tenant_id", "metric", "threshold", "webhook_secret"},
                "alert_events": {"id", "tenant_id", "rule_id", "state"},
                "alert_deliveries": {"event_id", "tenant_id", "attempts", "status"},
                "writer_leases": {"id", "epoch", "owner", "heartbeat_at"},
            }
            with closing(sqlite3.connect(f"file:{cwd / folder / 'catalog.sqlite'}?mode=ro", uri=True)) as db:
                for table, columns in required.items():
                    names = {row[1] for row in db.execute(f"PRAGMA table_info({table})")}
                    assert columns <= names, (table, sorted(columns - names))
                tenant_count = db.execute("SELECT count(*) FROM tenants").fetchone()[0]
                assert tenant_count >= 1
                assert db.execute("SELECT count(*) FROM tenant_quotas WHERE tenant_id='tenant_default'").fetchone()[0] == 1

        def post(base, path, key, obj, content="application/json"):
            headers = {"Authorization": "Bearer " + key, "Content-Type": content}
            req = Request(base + path, data=json.dumps(obj).encode(), headers=headers)
            with http.open(req, timeout=10) as res:
                return json.load(res)

        def write_event(base, i):
            return post(base, "/ingest/ndjson", writer, entries[i], "application/x-ndjson")

        def check_mcp(base, refs):
            def read(name, **arguments):
                result = rpc(base, "tools/call", {"name": name, "arguments": arguments}, reader=reader)
                assert not result.get("isError"), name
                return json.loads(result["content"][0]["text"])["untrusted_log_data"]

            detail = read("get_trace_detail", trace_id="trace")
            assert detail["scope_limited"] and detail["row_count"] == 2 and not detail.get("trace_omitted")
            assert detail["payload_log_ids"] == ["id-0", "id-1"]
            for i, values in enumerate(detail["rows"]):
                row = dict(zip(detail["columns"], values))
                assert [row["log_id"], row["record_ref"], row["user_id"]] == refs[i]
                payload = read("fetch_full_payload", log_id=row["log_id"], record_ref=row["record_ref"], field="message")
                assert payload["message"] == entries[i]["message"]

        release = offline(previous, "version").strip()
        if release not in ("0.2.0", "0.2.1", "0.2.2"):
            raise ValueError("Expected Cairn 0.2.0, 0.2.1 or 0.2.2 as the previous binary")
        old_schema = 5 if release == "0.2.0" else 6
        now = datetime.now(timezone.utc).replace(minute=0, second=0, microsecond=0)
        window = {"from": now.isoformat(), "to": (now + timedelta(hours=1)).isoformat()}
        entries = [dict(log_id=f"id-{i}", service="billing", timestamp=now.isoformat(),
                        trace_id="trace", message=str(i) * 10000, attributes={"user_id": "u1"})
                   for i in range(2)]
        with launch(previous, cwd, env) as (base, api, password):
            writer = api("/api/v1/sources", dict(scenario="http", name="Migration", env="test",
                                                 service="billing"))["token"]
            reader = api("/api/v1/keys", dict(type="ai_read", name="Reader", services=["billing"],
                                             since_days=7, rate_limit=60))["secret"]
            assert write_event(base, 0)["accepted"] == 1
        assert version("data") == old_schema
        offline(previous, "backup", "-out", "before")
        assert version("before") == old_schema
        with launch(current, cwd, env) as (base, api, same):
            assert same == password
            assert api("/api/v1/sources")["items"][0]["timezone"] == "UTC"
            assert write_event(base, 0)["duplicates"] == 1
            assert write_event(base, 1)["accepted"] == 1
            query = {"time_range": window,
                     "sql": "SELECT log_id, record_ref, user_id FROM logs ORDER BY log_id"}
            refs = post(base, "/v1/query", reader, query)["rows"]
            assert [x[0] for x in refs] == ["id-0", "id-1"]
            assert len(set(x[1] for x in refs)) == 2 and all(x[2] == "u1" for x in refs)
            check_mcp(base, refs)
        assert version("data") == 18
        schema_contract("data")
        offline(current, "compact")
        check = json.loads(offline(current, "verify"))
        assert check["events"] == 2 and check["partitions"] == 1
        with launch(current, cwd, env) as (base, api, same):
            assert same == password
            assert post(base, "/v1/query", reader, query)["rows"] == refs
            check_mcp(base, refs)
            for i, (log_id, ref, _) in enumerate(refs):
                data = api(f"/api/v1/logs/{log_id}/payload?record_ref={ref}")
                assert data["message"] == entries[i]["message"]
            assert all(write_event(base, i)["duplicates"] == 1 for i in range(2))
        assert version("before") == old_schema
        assert json.loads(offline(previous, "verify", "-data", "before"))["events"] == 1
        with launch(previous, cwd, env, "-data", "before") as (base, api, regenerated):
            assert regenerated != password and write_event(base, 0)["duplicates"] == 1
        print(f"PASS v{old_schema} to v18, credentials, old and new Parquet queries, scoped MCP trace, payloads, stable references, "
              f"deduplication after compaction and {release} rollback on a separate backup")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("Usage: python3 scripts/test_upgrade.py /path/to/trusted/cairn-0.2.x")
    main(Path(sys.argv[1]).resolve(), ROOT / "cairn")
