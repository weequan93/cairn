"""Compare byte counts on identical Loki push requests, on loopback only.

Requires ./cairn and the grafana/loki:3.7.0 Docker image. The services start
empty, retain the entire sample and stop before file sizes are measured.
"""
import argparse
from collections import Counter
from contextlib import contextmanager
import datetime as dt
import hashlib
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import ProxyHandler, Request, build_opener

from benchmark import dataset, docker, timestamp
from smoke import READ, WRITE, ROOT, server

LOKI = "grafana/loki:3.7.0"
CONFIG = """auth_enabled: false
analytics:
  reporting_enabled: false
server:
  http_listen_port: 3100
  log_level: warn
common:
  instance_addr: 127.0.0.1
  path_prefix: /tmp/loki
  storage:
    filesystem:
      chunks_directory: /tmp/loki/chunks
      rules_directory: /tmp/loki/rules
  replication_factor: 1
  ring:
    kvstore:
      store: inmemory
schema_config:
  configs:
    - from: 2020-10-24
      store: tsdb
      object_store: filesystem
      schema: v13
      index:
        prefix: index_
        period: 24h
limits_config:
  ingestion_rate_mb: 64
  ingestion_burst_size_mb: 64
  per_stream_rate_limit: 64MB
  per_stream_rate_limit_burst: 64MB
ingester:
  wal:
    flush_on_shutdown: true
"""
http = build_opener(ProxyHandler({}))


@contextmanager
def loki():
    with tempfile.TemporaryDirectory(prefix="cairn-loki-") as tmp:
        config = Path(tmp) / "local.yaml"
        config.write_text(CONFIG)
        config.chmod(0o644)
        cid = docker("create", "--cpus=1", "--memory=1g", "--memory-swap=1g",
                     "--publish", "127.0.0.1::3100", "--security-opt", "no-new-privileges",
                     "--cap-drop=ALL", LOKI, "-config.file=/tmp/local.yaml")
        try:
            docker("cp", str(config), cid + ":/tmp/local.yaml")
            docker("start", cid)
            origin = "http://" + docker("port", cid, "3100/tcp")
            assert origin.startswith("http://127.0.0.1:")
            for i in range(240):
                try:
                    with http.open(origin + "/ready", timeout=1) as response:
                        if response.status == 200:
                            break
                except (URLError, OSError):
                    if i % 10 == 0 and docker("inspect", "--format={{.State.Running}}", cid) != "true":
                        raise RuntimeError("Loki did not start")
                    time.sleep(.25)
            else:
                raise RuntimeError("Loki did not become ready")
            yield cid, origin
        except BaseException:
            print(docker("logs", "--tail", "10", cid), file=__import__("sys").stderr)
            raise
        finally:
            docker("rm", "--force", cid)


def loki_files(cid):
    # Read tar headers, never extract files onto the host.
    sizes = Counter()
    with subprocess.Popen(["docker", "cp", cid + ":/tmp/loki", "-"], stdout=subprocess.PIPE) as p:
        with tarfile.open(fileobj=p.stdout, mode="r|*") as tf:
            for member in tf:
                if member.isfile():
                    key = Path(member.name).parts[1]
                    if key == "chunks" and "/index/" in member.name:
                        key = "shipped_index"
                    sizes[key] += member.size
        p.stdout.read()
        if p.wait(timeout=30):
            raise RuntimeError("Could not read Loki storage")
    if not sizes["chunks"]:
        raise AssertionError(f"No flushed chunks in {sizes}")
    return dict(sizes)


def local_access_log(count):
    # Produce genuine access records without reading any existing machine logs.
    lines = []

    class Endpoint(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            self.send_response(404 if self.path.startswith("/missing/") else 200)
            self.send_header("Content-Length", "0")
            self.end_headers()

        def log_message(self, fmt, *args):
            lines.append(f'{self.client_address[0]} - - [{self.log_date_time_string()}] {fmt % args}')

    with HTTPServer(("127.0.0.1", 0), Endpoint) as web:
        main = threading.Thread(target=web.serve_forever, daemon=True)
        main.start()
        client = HTTPConnection(*web.server_address, timeout=5)
        try:
            for i in range(count):
                category = "missing" if i % 97 == 0 else "products"
                order = hashlib.sha256(str(i).encode()).hexdigest()[:12]
                client.request("GET", f"/{category}/{i % 702}?order={order}")
                client.getresponse().read()
        finally:
            client.close()
            web.shutdown()
            main.join()
    assert len(lines) == count
    return lines


def upload(url, body, token=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    req = Request(url + "/loki/api/v1/push", data=body, headers=headers)
    for attempt in range(4):
        try:
            with http.open(req, timeout=30) as resp:
                assert resp.status in (200, 204)
                return
        except HTTPError as e:
            if e.code in (429, 503) and attempt < 3:
                time.sleep(float(e.headers.get("Retry-After", "1")))
                continue
            raise RuntimeError(e.read().decode()) from e


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--batches", type=int, default=100)
    cli.add_argument("--corpus", choices=["mixed", "http"], default="mixed")
    opts = cli.parse_args()
    if not 1 <= opts.batches <= 500:
        cli.error("choose 1 to 500 batches")
    size = 1500
    total = size * opts.batches
    http_lines = local_access_log(total) if opts.corpus == "http" else []
    latest = dt.datetime.now(dt.timezone.utc).replace(microsecond=0) - dt.timedelta(seconds=60)
    first_ns = int(latest.timestamp()) * 10**9 - total * 1000
    volume = wire = 0
    fingerprint = hashlib.sha256()
    with tempfile.TemporaryDirectory(prefix="cairn-size-") as directory, loki() as (cid, base):
        with server(directory) as (_, app):
            for i in range(opts.batches):
                idx = i * size
                if http_lines:
                    lines = http_lines[idx:idx + size]
                else:
                    lines = dataset(idx, size, latest, 1).decode().splitlines()
                volume += sum(len(line.encode()) for line in lines)
                streams = {}
                for j, line in enumerate(lines):
                    name = "http" if http_lines else json.loads(line)["service"]
                    streams.setdefault(name, []).append([str(first_ns + (idx+j)*1000), line])
                batch = {"streams": [{"stream": {"service_name": name}, "values": values}
                                     for name, values in streams.items()]}
                body = json.dumps(batch, separators=(",", ":")).encode()
                fingerprint.update(body)
                wire += len(body)
                upload(base, body)
                upload(app, body, WRITE)
            query = {"sql": "SELECT count(*) FROM logs", "time_range": {
                "from": timestamp(latest - dt.timedelta(minutes=5)), "to": timestamp(latest + dt.timedelta(minutes=1))}}
            req = Request(app + "/v1/query", data=json.dumps(query).encode(),
                          headers={"Authorization": "Bearer " + READ, "Content-Type": "application/json"})
            with http.open(req, timeout=30) as r:
                assert json.load(r)["rows"] == [[total]]
        query = urlencode({"query": 'sum(count_over_time({service_name=~".+"}[10m]))'})
        with http.open(base + "/loki/api/v1/query?" + query, timeout=30) as r:
            value = json.load(r)["data"]["result"]
            assert int(value[0]["value"][1]) == total, value
        with http.open(Request(base + "/flush", data=b""), timeout=30) as r:
            assert r.status in (200, 204)
        docker("stop", "-t", "45", cid)
        assert docker("inspect", "--format={{.State.ExitCode}}", cid) == "0"
        sizes = loki_files(cid)
        env = {k: v for k, v in os.environ.items() if not k.startswith("CAIRN_")}
        for cmd in ["compact", "verify"]:
            output = subprocess.check_output([ROOT / "cairn", cmd, "-data", directory], env=env, text=True)
        verified = json.loads(output)
        assert verified["events"] == total, verified
        files = [p for p in Path(directory).rglob("*") if p.is_file()]
        cairn = dict(data=verified["bytes"], catalog=(Path(directory) / "catalog.sqlite").stat().st_size,
                     total=sum(p.stat().st_size for p in files), partitions=verified["partitions"])
        print(json.dumps(dict(
            corpus=opts.corpus, events_per_server=total, retained_events_per_server=total,
            log_line_bytes=volume, push_bytes=wire, push_sha256=fingerprint.hexdigest(),
            cairn=cairn, loki_image=LOKI, loki=sizes, loki_total=sum(sizes.values()),
            data_ratio_cairn_over_loki=round(cairn["data"] / sizes["chunks"], 3),
            local_ratio_cairn_over_loki=round(cairn["total"] / sum(sizes.values()), 3),
        ), indent=2))


if __name__ == "__main__":
    main()
