"""Measure identical Elasticsearch Bulk payloads with local, disposable servers.

Requires ./cairn and the pinned Elasticsearch image. Run from the repo root.
Two one-shard indexes compare dynamic mappings and a compact explicit mapping.
Each retains a complete copy of the same documents. No existing index is used.
"""
import argparse
import base64
from contextlib import contextmanager
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request

from benchmark import dataset, docker, timestamp
from compare_storage import http, local_access_log
from smoke import ROOT, WRITE, READ, server

IMAGE = "docker.elastic.co/elasticsearch/elasticsearch:9.6.0"
INDEXES = ("cairn-default", "cairn-compact")
FIELDS = {
    "timestamp": {"type": "date"}, "message": {"type": "text"},
    "attributes": {"properties": {
        **{k: {"type": "keyword"} for k in ("user_id", "method", "host", "span_id")},
        "status": {"type": "integer"},
    }},
    **{k: {"type": "keyword"} for k in ("log_id", "trace_id", "level", "service")},
}


def request(base, auth, path, method="GET", obj=None, raw=None):
    body = raw if raw is not None else json.dumps(obj).encode() if obj is not None else None
    req = Request(base + path, method=method, data=body, headers={
        "Authorization": auth,
        "Content-Type": "application/x-ndjson" if raw is not None else "application/json",
    })
    with http.open(req, timeout=90) as resp:
        return json.load(resp)


@contextmanager
def elastic():
    password = secrets.token_hex(32)
    creds = "Basic " + base64.b64encode(("elastic:" + password).encode()).decode()
    env = {**os.environ, "ELASTIC_PASSWORD": password}
    cid = docker("create", "--memory=2g", "--memory-swap=2g", "--cpus=1", "--cap-drop=ALL",
                 "--publish", "127.0.0.1::9200", "--security-opt", "no-new-privileges",
                 "-e", "discovery.type=single-node", "-e", "ELASTIC_PASSWORD",
                 "-e", "ingest.geoip.downloader.enabled=false", "-e", "xpack.ml.enabled=false",
                 "-e", "xpack.security.enabled=true", "-e", "xpack.security.autoconfiguration.enabled=false",
                 "-e", "ES_JAVA_OPTS=-Xms768m -Xmx768m", IMAGE, env=env)
    try:
        docker("start", cid)
        base = "http://" + docker("port", cid, "9200/tcp")
        assert base.startswith("http://127.0.0.1:")

        def api(*args, **kwargs):
            return request(base, creds, *args, **kwargs)

        for i in range(200):
            try:
                info = api("/")
                if not api("/_cluster/health?wait_for_status=yellow&timeout=10s")["timed_out"]:
                    break
            except (URLError, OSError):
                if i % 10 == 0 and docker("inspect", "--format={{.State.Running}}", cid) != "true":
                    raise RuntimeError("Elasticsearch exited during startup")
            time.sleep(.5)
        else:
            raise RuntimeError("Elasticsearch did not become ready")
        assert info["version"]["number"] == IMAGE.split(":")[-1]
        for name in INDEXES:
            settings = dict(number_of_shards=1, number_of_replicas=0, refresh_interval="-1")
            config = {"settings": settings}
            if name == INDEXES[-1]:
                settings["codec"] = "best_compression"
                config["mappings"] = {"properties": FIELDS, "dynamic": "strict"}
            assert api("/" + name, "PUT", config)["acknowledged"]
        yield api
    except BaseException:
        print(docker("logs", "--tail", "8", cid), file=__import__("sys").stderr)
        raise
    finally:
        docker("rm", "--force", "--volumes", cid)


def index_bytes(api, name, total):
    prefix = "/" + name
    assert not api(prefix + "/_refresh", "POST")["_shards"]["failed"]
    assert api(prefix + "/_count")["count"] == total
    assert api(prefix + "/_settings", "PUT", {"index.blocks.write": True})["acknowledged"]
    for operation in ("/_forcemerge?max_num_segments=1", "/_flush"):
        assert not api(prefix + operation, "POST")["_shards"]["failed"]
    # Like Cairn's offline compact/verify cycle, release readers of all
    # previous segments and reopen the index before measuring the store.
    assert api(prefix + "/_close", "POST")["acknowledged"]
    assert api(prefix + "/_open?wait_for_active_shards=all", "POST")["acknowledged"]
    assert api(prefix + "/_count")["count"] == total
    primary = api(prefix + "/_stats/store,docs,segments,translog")["_all"]["primaries"]
    segments = api(prefix + "/_segments")["indices"][name]["shards"]["0"][0]["segments"]
    segment_size = sum(seg["size_in_bytes"] for seg in segments.values())
    size = primary["store"]["size_in_bytes"]
    assert primary["docs"]["count"] == total and len(segments) == 1
    assert 0 <= size - segment_size < 65536, (size, segment_size)
    return dict(data=size, segments=len(segments), segment_bytes=segment_size,
                translog=primary["translog"]["size_in_bytes"], docs=total)


def batch(index, size, latest, lines):
    start = index * size
    if lines:
        entries = [json.dumps(dict(log_id=f"log-{i}", service="http", message=lines[i],
                                  timestamp=timestamp(latest - dt.timedelta(milliseconds=i))),
                              separators=(",", ":")).encode() for i in range(start, start+size)]
    else:
        entries = dataset(start, size, latest, 1).splitlines()
    return b"".join(b'{"index":{}}\n' + e + b'\n' for e in entries), sum(map(len, entries))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--corpus", choices=("mixed", "http"), default="mixed")
    parser.add_argument("--batches", type=int, default=100)
    opts = parser.parse_args()
    if not 1 <= opts.batches <= 500:
        parser.error("choose 1 to 500 batches")
    size, total = 1500, 1500 * opts.batches
    lines = local_access_log(total) if opts.corpus == "http" else []
    latest = dt.datetime.now(dt.timezone.utc).replace(microsecond=0) - dt.timedelta(seconds=60)
    fingerprint = hashlib.sha256()
    wire = volume = 0
    with tempfile.TemporaryDirectory(prefix="cairn-elastic-") as directory, elastic() as api:
        with server(directory) as (_, base):
            for i in range(opts.batches):
                body, n = batch(i, size, latest, lines)
                fingerprint.update(body)
                volume += n
                wire += len(body)
                for name in INDEXES:
                    result = api("/" + name + "/_bulk", "POST", raw=body)
                    assert not result["errors"] and len(result["items"]) == size, result["items"][0]
                for attempt in range(4):
                    try:
                        result = request(base, "Bearer " + WRITE, "/events/_bulk", "POST", raw=body)
                        assert not result["errors"] and len(result["items"]) == size, result["items"][0]
                        break
                    except HTTPError as error:
                        if error.code not in (429, 503) or attempt == 3:
                            raise
                        time.sleep(1)
            query = {"sql": "SELECT count(*) FROM logs", "time_range": {
                "from": timestamp(latest - dt.timedelta(days=2)), "to": timestamp(latest + dt.timedelta(minutes=1))}}
            assert request(base, "Bearer " + READ, "/v1/query", "POST", query)["rows"] == [[total]]
        sizes = {name: index_bytes(api, name, total) for name in INDEXES}
        env = {k: v for k, v in os.environ.items() if not k.startswith("CAIRN_")}
        for cmd in ("compact", "verify"):
            output = subprocess.check_output([ROOT / "cairn", cmd, "-data", directory], env=env, text=True)
        verified = json.loads(output)
        assert verified["events"] == total
        files = [p for p in Path(directory).rglob("*") if p.is_file()]
        cairn = dict(data=verified["bytes"], catalog=(Path(directory)/"catalog.sqlite").stat().st_size,
                     total=sum(p.stat().st_size for p in files), partitions=verified["partitions"])
        for item in sizes.values():
            item["cairn_data_ratio"] = round(cairn["data"] / item["data"], 4)
            item["cairn_total_to_store_ratio"] = round(cairn["total"] / item["data"], 4)
        print(json.dumps(dict(corpus=opts.corpus, events_per_index=total, document_bytes=volume,
                              bulk_bytes=wire, bulk_sha256=fingerprint.hexdigest(),
                              cairn=cairn, elasticsearch_image=IMAGE, elasticsearch=sizes), indent=2))


if __name__ == "__main__":
    main()
