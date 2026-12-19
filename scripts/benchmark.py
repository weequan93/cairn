"""Run a mixed local workload under Linux cgroup limits. No production endpoint."""
import argparse
import concurrent.futures
import datetime as dt
import hashlib
import http.cookiejar
import json
import math
import os
from collections import Counter
from contextlib import redirect_stdout
import secrets
import statistics
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, build_opener, HTTPCookieProcessor, ProxyHandler


def docker(*args, env=None):
    return subprocess.check_output(["docker", *args], env=env, text=True, timeout=90).strip()


def quantiles(samples):
    timings = sorted(v * 1000 for v in samples)
    return dict(n=len(timings), p50_ms=round(statistics.median(timings), 2),
                p95_ms=round(timings[math.ceil(.95 * len(timings)) - 1], 2),
                max_ms=round(timings[-1], 2))


def timestamp(t):
    return t.isoformat(timespec="milliseconds").replace("+00:00", "Z")


def dataset(start, size, now, days, errors=None):
    # At most one event hour per service per batch, with out-of-order batches,
    # request IDs, structured JSON attributes, stack traces and large payloads.
    event_hour = now - dt.timedelta(hours=start // size % (24 * days))
    values = []
    for i in range(start, start + size):
        token = hashlib.sha256(str(i).encode()).hexdigest()
        service = ["api", "billing", "queue"][i % 3]
        level, msg = "INFO", f"GET /items/{i % 701} 200 {i % 40}ms"
        if i % 97 == 0:
            if errors is not None:
                errors[service] += 1
            level, msg = "ERROR", "timeout waiting for database\n  at handler.py:54\n  at client.py:17"
        if i % 517 == 0:
            msg += "\n" + "large message: " + token * 180
        entry = dict(log_id=f"log-{i}", timestamp=timestamp(event_hour - dt.timedelta(milliseconds=i % 1000)),
                     service=service, level=level, trace_id=token[:32], message=msg,
                     attributes={"user_id": str(i % 3000), "method": "GET", "status": 200,
                                 "host": "node-" + str(i % 11), "span_id": token[32:48]})
        values.append(json.dumps(entry, separators=(",", ":")))
    return ("\n".join(values) + "\n").encode()


def native_recovery(base, reader, counts, total, limit, *, verbose=False):
    """Ask the model about the restarted catalog without giving it the counters."""
    from agent_eval import discover
    from incident_drills import Incident, grounded
    from local_ollama import test_endpoint

    model = os.getenv("CAIRN_TEST_LOCAL_MODEL", "qwen3:4b")
    question = ("Across the full available window, which service logged the most ERROR events? "
                "Report its service name and exact event count. If tied, report one of the leaders.")
    evidence = []
    # Keep the benchmark's stdout a single JSON document, even when the
    # caller requests the generated function arguments and MCP statuses.
    with test_endpoint(model) as endpoint, redirect_stdout(sys.stderr):
        started = time.monotonic()
        guess, calls, stats = discover(base, endpoint, model, verbose, True, limit, question=question,
                                       aggregate=True, evidence=evidence, reader=reader)
        elapsed = round(time.monotonic() - started, 2)
    expected = max(counts.values())
    winners = [service for service, count in counts.items() if count == expected]
    exact = guess[0] in winners and type(guess[1]) is int and guess[1] == expected
    drill = Incident("error-spike", question, [], (guess[0], expected))
    supported = grounded(drill, evidence)
    return dict(case="recovered-error-spike", mode="native", native_limit=limit, model=model,
                source="ndjson", events=total, generated_errors=dict(counts), service=guess[0],
                count=guess[1], correct=exact and supported, exact=exact, grounded=supported,
                tool_calls=calls, seconds=elapsed, **stats)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default="cairn:verification")
    parser.add_argument("--batches", type=int, default=120)
    parser.add_argument("--batch-size", type=int, default=1000)
    parser.add_argument("--days", type=int, default=3)
    parser.add_argument("--native", action="store_true", help="diagnose the recovered catalog with local Ollama")
    parser.add_argument("--verbose", action="store_true", help="show native calls and MCP statuses on stderr")
    parser.add_argument("--native-limit", type=int, choices=(400, 2048), default=2048)
    args = parser.parse_args()
    if not (1 <= args.batches <= 500 and 1 <= args.batch_size <= 3000 and 1 <= args.days <= 90):
        parser.error("invalid workload size")
    credentials = {"CAIRN_" + key: secrets.token_hex(24) for key in ("ADMIN_PASSWORD", "READ_TOKEN", "WRITE_TOKEN")}
    environment = {**os.environ, **credentials}
    flags = [arg for name in credentials for arg in ("--env", name)]
    cid = docker("create", "--cpus=1", "--memory=1g", "--memory-swap=1g",
                 "--publish", "127.0.0.1::4318", "--security-opt", "no-new-privileges",
                 "--cap-drop=ALL", *flags, args.image, "serve", "-allow-http", env=environment)
    try:
        def start():
            docker("start", cid)
            url = "http://" + docker("port", cid, "4318/tcp")
            assert url.startswith("http://127.0.0.1:")
            for _ in range(100):
                try:
                    with build_opener(ProxyHandler({})).open(url + "/readyz", timeout=1) as response:
                        if response.status == 200:
                            return url
                except (URLError, OSError):
                    time.sleep(.1)
            raise RuntimeError("startup timeout")

        base = start()
        write_latencies, read_latencies, volume = [], [], 0
        now = dt.datetime.now(dt.timezone.utc).replace(minute=30, second=0, microsecond=0) - dt.timedelta(hours=1)
        period = {"from": timestamp(now - dt.timedelta(days=args.days + 1)), "to": timestamp(now + dt.timedelta(minutes=1))}

        retries = Counter()

        def call(path, body, token, extra=None):
            headers = {"Authorization": "Bearer " + credentials["CAIRN_" + token + "_TOKEN"],
                       "Content-Type": "application/json", **(extra or {})}
            req = Request(base + path, data=body, headers=headers)
            started = time.monotonic()
            for attempt in range(5):
                try:
                    with build_opener(ProxyHandler({})).open(req, timeout=30) as r:
                        return json.load(r), time.monotonic() - started
                except HTTPError as e:
                    if e.code in (429, 503) and attempt < 4:
                        retries[e.code] += 1
                        time.sleep(float(e.headers.get("Retry-After", "1")))
                        continue
                    raise RuntimeError(e.read().decode()) from e

        def query(sql):
            return call("/v1/query", json.dumps({"sql": sql, "time_range": period}).encode(), "READ")

        def keyword():
            result, elapsed = query("SELECT log_id,level FROM logs WHERE service='api' AND message ILIKE '%timeout%' ORDER BY timestamp DESC")
            assert result["row_count"] > 0
            read_latencies.append(elapsed)

        def write(batch, data):
            result, elapsed = call("/ingest/ndjson", data, "WRITE", {
                "Content-Type": "application/x-ndjson", "Idempotency-Key": f"bench-{batch}"})
            assert not result["rejected"], result
            write_latencies.append(elapsed)
            return result

        limits = docker("exec", cid, "cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max").splitlines()
        cpu = [int(it) for it in limits[0].split()]
        assert cpu[0] == cpu[1] and int(limits[1]) == 1 << 30, limits
        started = time.monotonic()
        errors = Counter() if args.native else None
        first = dataset(0, args.batch_size, now, args.days, errors)
        volume += len(first)
        assert write(0, first)["accepted"] == args.batch_size
        assert query("SELECT count(*) FROM logs")[0]["rows"][0][0] == args.batch_size
        visible = time.monotonic() - started
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool, \
                concurrent.futures.ThreadPoolExecutor(max_workers=2) as readers:
            work = []
            for i in range(1, args.batches):
                body = dataset(i * args.batch_size, args.batch_size, now, args.days, errors)
                volume += len(body)
                work.append(pool.submit(write, i, body))
                if i % 8 == 0:
                    work.append(readers.submit(keyword))
                if len(work) >= 8:
                    for future in work:
                        value = future.result()
                        if value is not None:
                            assert value["accepted"] == args.batch_size, value
                    work.clear()
            for future in work:
                result = future.result()
                if result is not None:
                    assert result["accepted"] == args.batch_size, result
        elapsed = time.monotonic() - started
        keyword()
        total = args.batches * args.batch_size
        count, query_duration = query("SELECT count(*) FROM logs")
        assert count["rows"] == [[total]], count
        web = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))
        req = Request(base + "/api/v1/login", data=json.dumps({
            "username": "admin", "password": credentials["CAIRN_ADMIN_PASSWORD"]}).encode(),
            headers={"Content-Type": "application/json"})
        with web.open(req) as r:
            session = json.load(r)
        with web.open(base + "/api/v1/usage") as r:
            usage = json.load(r)
        search = Request(base + "/api/v1/logs/search", data=json.dumps({**period, "q": "timeout",
            "filters": [{"field": "service", "op": "=", "value": "api"}]}).encode(),
            headers={"X-Cairn-CSRF": session["csrf"], "Content-Type": "application/json"})
        with web.open(search) as r:
            console = json.load(r)
        assert console["total"] == (total + 290) // 291, console["total"]
        memory = int(docker("exec", cid, "cat", "/sys/fs/cgroup/memory.peak"))
        events = docker("exec", cid, "cat", "/sys/fs/cgroup/memory.events")
        assert "oom_kill 0" in events and "oom 0" in events, events
        docker("kill", cid)
        base = start()
        assert write(args.batches - 1, body if args.batches > 1 else first)["duplicates"] == args.batch_size
        after = query("SELECT count(*) FROM logs")[0]["rows"][0][0]
        assert after == total, after
        summary = {
            "cpu_max": limits[0], "memory_limit": int(limits[1]), "memory_peak_including_cache": memory,
            "oom": False, "retries": dict(retries), "events": total, "input_bytes": volume, "stored_bytes": usage["compressed_bytes"],
            "parquet_files": usage["files"], "event_days": args.days,
            "seconds": round(elapsed, 3), "events_per_second_including_generator": round(total/elapsed),
            "first_batch_through_query_ms": round(visible*1000, 2), "writes": quantiles(write_latencies[:-1]),
            "keyword_queries": quantiles(read_latencies), "count_ms": round(query_duration*1000, 2),
            "cross_day_search": {k: console[k] for k in ["took_ms", "scanned_bytes", "file_count", "total"]},
            "after_kill_retry": after
        }
        if args.native:
            answer = native_recovery(base, credentials["CAIRN_READ_TOKEN"], errors, total, args.native_limit,
                                     verbose=args.verbose)
            # Check the generator and recovered storage independently of the
            # model. Do this last so it cannot prime the MCP investigation.
            groups, _ = query("SELECT service, count(*) FROM logs WHERE level='ERROR' GROUP BY service")
            if dict(groups["rows"]) != dict(errors):
                raise RuntimeError("Recovered error totals do not match the ingested events")
            recovery_peak = int(docker("exec", cid, "cat", "/sys/fs/cgroup/memory.peak"))
            events = docker("exec", cid, "cat", "/sys/fs/cgroup/memory.events")
            assert "oom_kill 0" in events and "oom 0" in events, events
            summary.update(native=answer, recovery_memory_peak_including_cache=recovery_peak)
        print(json.dumps(summary, indent=2))
        return int(args.native and not summary["native"]["correct"])
    except BaseException:
        print(docker("logs", "--tail", "15", cid), file=sys.stderr)
        raise
    finally:
        docker("rm", "--force", cid)


if __name__ == "__main__":
    raise SystemExit(main())
