"""Validate the shipped Vector configurations against temporary, local-only receivers."""
import argparse
from collections import Counter
import datetime as dt
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parents[1]
TEMPLATES = ROOT / "deploy/vector"
VECTOR = "timberio/vector:0.63.0-debian"
STACK = "ERROR failed to charge\n  at PaymentService\nCaused by: connection timeout"


def run(*args, env=None):
    return subprocess.check_output(args, text=True, env=env, stderr=subprocess.STDOUT, timeout=90).strip()


def wait_until(condition, failure, timeout=15):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = condition()
        if result:
            return result
        time.sleep(.2)
    raise AssertionError(failure)


def validate(common, config, env, mode):
    chart = run(os.getenv("HELM", "helm"), "template", "test", ROOT / "deploy/cairn-agent",
                "--set", "service=payments", "--set", "endpoint=https://example.test",
                "--set", "existingSecret=cairn-write", "--set", "bufferType=" + mode)
    agent = chart.split("  vector.yaml: |\n")[1].split("\n---")[0]
    (config / "kubernetes.yaml").write_text("\n".join(s[4:] for s in agent.splitlines()).replace("__CAIRN_NODE__", "test"))
    assert "type: " + mode in agent and "type: " + mode in (config / "http.yaml").read_text()
    # Test the actual Compose entry point without opening the Docker socket.
    command = ["docker", "run", "--rm", "--network=none", *common]
    run(*command, "-v", f"{TEMPLATES}:/etc/vector:ro", "-e", "CAIRN_URL",
        "-e", "CAIRN_VECTOR_BUFFER", "--entrypoint", "/bin/sh",
        VECTOR, "/etc/vector/start.sh", "--validate", env=env)
    for files in [["file.yaml", "http.yaml"], ["kubernetes.yaml"]]:
        run(*command, VECTOR, "validate", "--no-environment",
            *["/etc/cairn-vector/" + f for f in files], env=env)


def query(url, key):
    now = dt.datetime.now(dt.timezone.utc)
    body = json.dumps({
        "sql": "SELECT service,message,log_id FROM logs ORDER BY timestamp",
        "time_range": {"from": (now - dt.timedelta(minutes=5)).isoformat(),
                       "to": (now + dt.timedelta(seconds=5)).isoformat()}
    })
    req = Request(url + "/v1/query", data=body.encode(), headers={
        "Authorization": "Bearer " + key, "Content-Type": "application/json"})
    with urlopen(req, timeout=5) as response:
        return json.load(response)["rows"]


def verify(image, mode, work, repeats):
    write, read, password = (secrets.token_urlsafe(24) for _ in range(3))
    env = dict(os.environ, CAIRN_WRITE_TOKEN=write, CAIRN_READ_TOKEN=read,
               CAIRN_ADMIN_PASSWORD=password, CAIRN_LOG_PATH="/sample/*.log",
               CAIRN_SERVICE="payments", CAIRN_URL="http://127.0.0.1:4318",
               CAIRN_VECTOR_BUFFER=mode)
    env.pop("CAIRN_WRITE_TOKEN_FILE", None)
    config = work / "collector"
    logs = work / "files"
    logs.mkdir()
    log = logs / "payments.log"
    disk = mode == "disk"
    marker = "WARN buffered-during-outage"
    expected = [marker] if disk else [STACK, "INFO request complete"]
    log.write_text("\n".join(expected) + "\n")
    run("bash", TEMPLATES / "install.sh", "--render", config, env=env)
    (config / "secrets").mkdir()
    (config / "secrets/cairn_token").write_text(write)
    # Checkpoints and the optional disk buffer survive a kill and restart.
    # Only inputs and configuration are shared with the host.
    common = ["-v", "/var/lib/cairn-vector", "-e", "CAIRN_SERVICE", "-v",
              f"{config}:/etc/cairn-vector:ro", "-v", f"{config}/secrets:/run/secrets:ro",
              "-v", f"{logs}:/sample:ro"]
    cid = agent_id = None
    try:
        validate(common, config, env, mode)
        cid = run("docker", "run", "-d", "--rm", "--publish", "127.0.0.1::4318",
                  "-e", "CAIRN_WRITE_TOKEN", "-e", "CAIRN_READ_TOKEN",
                  "-e", "CAIRN_ADMIN_PASSWORD", image, "-allow-http", env=env)
        url = "http://" + run("docker", "port", cid, "4318/tcp")
        http_config = config / "http.yaml"
        connected = http_config.read_text()
        if disk:
            # No receiver exists on this port in the two-container namespace.
            http_config.write_text(connected.replace("127.0.0.1:4318", "127.0.0.1:4320"))
        agent_id = run("docker", "run", "-d", "--network=container:" + cid, *common,
                       "-e", "VECTOR_LOG=info,vector::internal_events::http_client=debug",
                       VECTOR, "--internal-log-rate-limit", "0", "--config",
                       "/etc/cairn-vector/file.yaml", "--config", "/etc/cairn-vector/http.yaml", env=env)

        def append(line):
            with log.open("a") as stream:
                stream.write(line + "\n")
                stream.flush()
                os.fsync(stream.fileno())
            expected.append(line)

        def received():
            rows = query(url, read)
            if len(rows) < len(expected):
                return None
            assert Counter(r[1] for r in rows) == Counter(expected), rows
            assert all(r[0] == "payments" and len(r[2]) == 64 for r in rows), rows
            assert len({r[2] for r in rows}) == len(expected), rows
            return {r[2] for r in rows}

        def sent():
            return run("docker", "logs", agent_id).count("Sending HTTP request.")

        if disk:
            def queued():
                result = subprocess.run(
                    ["docker", "exec", agent_id, "sh", "-c",
                     'test -d "$1" && grep -aFrl -- "$2" "$1"', "queue-check",
                     "/var/lib/cairn-vector/buffer", marker], text=True, capture_output=True, timeout=8)
                if result.returncode not in (0, 1):
                    raise RuntimeError(result.stderr)
                return result.returncode == 0

            wait_until(queued, "no event found in the persistent disk queue")
            time.sleep(2)
            run("docker", "kill", agent_id)
            log.rename(log.with_suffix(".closed"))
            http_config.write_text(connected)
            assert query(url, read) == [], "receiver should have been unreachable"
            run("docker", "start", agent_id)
            wait_until(received, "disk queue did not drain after restart without the input file")
            time.sleep(2)
            assert received()
            print("PASS optional disk queue survived an unreachable receiver, collector kill and source removal")
            return

        time.sleep(.75)
        append("WARN retry stopped")
        wait_until(received, "startup batch or first append missing")
        for i in range(repeats):
            # Equal text at different offsets must remain distinct. Wait for
            # each line separately so a later write cannot hide stalled tails.
            append("INFO steady tail" if i < 2 else "INFO steady " + str(i))
            before = wait_until(received, f"steady-state append {i} stalled")
        print(f"PASS file, Compose and Helm config, multiline grouping, gzip and {repeats} isolated appends", flush=True)
        time.sleep(1)
        initial = sent()
        assert initial > 0, "no HTTP attempts observed"
        run("docker", "pause", cid)
        try:
            append(marker)
            wait_until(lambda: sent() > initial, "no HTTP attempt during receiver outage")
            time.sleep(1)
            run("docker", "kill", agent_id)
        finally:
            run("docker", "unpause", cid)
        # A request already in the TCP buffer may still be handled. Its
        # missing acknowledgement must cause a retry with the same ID.
        attempts = sent()
        run("docker", "start", agent_id)
        wait_until(lambda: sent() > attempts, "collector did not replay its unconfirmed file offset")
        wait_until(received, "missing event after file checkpoint restart")
        time.sleep(2)
        after = received()
        assert after and before < after, "acknowledged log IDs changed on restart"
        print("PASS file checkpoint replay and stable IDs after a missing acknowledgement and collector kill")
    except BaseException as error:
        if agent_id:
            print(run("docker", "logs", "--tail", "12", agent_id).replace(write, "[redacted]"))
        if isinstance(error, subprocess.CalledProcessError):
            raise RuntimeError(error.output.replace(write, "[redacted]")) from error
        raise
    finally:
        if agent_id:
            run("docker", "rm", "--volumes", "--force", agent_id)
        if cid:
            run("docker", "stop", "--time", "10", cid)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default="cairn:verification")
    parser.add_argument("--repeats", type=int, default=4, choices=range(2, 46), metavar="2..45")
    args = parser.parse_args()
    (ROOT / ".tools").mkdir(exist_ok=True)
    for mode in ("memory", "disk"):
        with tempfile.TemporaryDirectory(prefix="cairn-vector-", dir=ROOT / ".tools") as work:
            verify(args.image, mode, Path(work), args.repeats)


if __name__ == "__main__":
    main()
