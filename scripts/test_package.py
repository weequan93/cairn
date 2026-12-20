"""Validate and start a trusted, locally built distribution in a temporary directory."""

import argparse
import json
import os
import platform as host_platform_module
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
import time
from urllib.request import ProxyHandler, build_opener

from agent_eval import native_view, rpc
from incident_drills import grounded, make_incident
from package import FILES, ROOT, checksum, modules, notices, readme, run
from smoke import post
import test_quickstart


def unpack(archive, directory):
    name = archive.name.removesuffix(".tar.gz")
    sha = archive.with_name(archive.name + ".sha256")
    assert sha.read_text() == f"{checksum(archive)}  {archive.name}\n"
    paths = set()
    with tarfile.open(archive, "r:gz") as src:
        for entry in src:
            assert entry.isfile() and entry.name.startswith(name + "/")
            rel = entry.name[len(name) + 1:]
            dest = directory / rel
            assert dest.resolve().is_relative_to(directory) and rel not in paths
            assert entry.mode == (0o755 if rel == "cairn" or rel.endswith(".sh") else 0o644)
            paths.add(rel)
            dest.parent.mkdir(parents=True, exist_ok=True)
            with dest.open("xb") as out:
                shutil.copyfileobj(src.extractfile(entry), out)
            dest.chmod(entry.mode)
    binary = directory / "cairn"
    platform, deps, metadata = modules(binary)
    assert name.endswith("-" + platform)
    version = name.removeprefix("cairn-").removesuffix("-" + platform)
    assert (directory / "build.txt").read_text() == metadata
    assert (directory / "README.md").read_text() == readme(version, platform)
    extras = {rel: ROOT / rel for rel in FILES}
    extras.update({"licenses/" + rel: source for rel, source in notices(deps)})
    assert paths == set(extras) | {"cairn", "build.txt", "README.md"}
    for rel, source in extras.items():
        assert checksum(directory / rel) == checksum(source), rel
    print(f"PASS checksum, permissions, contents and notices for {name} ({len(paths)} files)", flush=True)
    return binary, platform


def linux_incident(base, write, read):
    """Exercise the Linux binary's four tools from the host, including under emulation."""
    drill = make_incident("cleanup")
    body = b"\n".join(json.dumps(event).encode() for event in drill.records)
    ack = post(base, "/ingest/ndjson", body, write, **{"Content-Type": "application/x-ndjson"})
    assert ack["accepted"] == len(drill.records) and not ack["rejected"]
    listing = rpc(base, "tools/list", {}, reader=read)
    assert {item["name"] for item in listing["tools"] if item["annotations"]["readOnlyHint"]} == {
        "get_log_schema", "query_logs", "get_trace_detail", "fetch_full_payload"}
    evidence = []

    def call(name, **arguments):
        result = rpc(base, "tools/call", {"name": name, "arguments": arguments}, reader=read)
        assert not result.get("isError"), name
        data = json.loads(native_view(result["content"][0]["text"]))["untrusted_log_data"]
        evidence.append((name, arguments, data))
        return data

    span = call("get_log_schema")["time_range"]
    found = call("query_logs", time_range=span, sql=(
        f"SELECT service, trace_id, log_id, record_ref FROM logs WHERE level='ERROR' AND trace_id='{drill.trace}'"))
    assert found["row_count"] == 1
    event = dict(zip(found["columns"], found["rows"][0]))
    assert event["service"] == drill.expected[0]
    trace = call("get_trace_detail", trace_id=event["trace_id"])
    size = sum(row["trace_id"] == drill.trace for row in drill.records)
    assert trace["row_count"] == 50 and trace["trace_omitted"] == size - 50
    assert trace["payload_log_ids"] == [event["log_id"]]
    assert not grounded(drill, evidence)
    original = call("fetch_full_payload", log_id=event["log_id"], field="attributes.error")
    assert all(original[k] == event[k] for k in ("service", "log_id", "record_ref"))
    assert original["value"] == drill.expected[1] and grounded(drill, evidence)
    print("PASS packaged Linux MCP discovery, schema, query, buried failure and original exception")


def linux(binary, platform, image):
    tmp = binary.parent
    write, read = secrets.token_hex(24), secrets.token_hex(24)
    env = dict(os.environ, CAIRN_ADMIN_PASSWORD=secrets.token_hex(32), CAIRN_WRITE_TOKEN=write,
               CAIRN_READ_TOKEN=read)
    assert platform.startswith("linux-")
    cid = subprocess.check_output([
        "docker", "create", "--pull=never", "--platform", platform.replace("-", "/"),
        "-e", "CAIRN_ADMIN_PASSWORD", "-e", "CAIRN_WRITE_TOKEN", "-e", "CAIRN_READ_TOKEN",
        "-p", "127.0.0.1::4318", "--entrypoint", "/tmp/cairn-package", image,
        "serve", "-allow-http", "-listen", "0.0.0.0", "-data", "/tmp/cairn-data",
    ], env=env, text=True, timeout=40).strip()
    recovery_cid = None
    try:
        run("docker", "cp", binary, cid + ":/tmp/cairn-package")
        run("docker", "start", cid)
        address = run("docker", "port", cid, "4318")
        assert address.startswith("127.0.0.1:")
        base = "http://" + address
        opener = build_opener(ProxyHandler({}))
        for _ in range(100):
            try:
                with opener.open(base + "/readyz", timeout=2) as response:
                    assert json.load(response)["ok"]
                break
            except OSError:
                time.sleep(.2)
        else:
            raise RuntimeError("packaged Linux server unavailable")
        test_quickstart.check_console_assets(base)
        empty = "/tmp/empty-check"
        run("docker", "exec", cid, "mkdir", empty)
        test_quickstart.check_maintenance(["docker", "exec", cid, "/tmp/cairn-package"], empty, ROOT, env)
        assert run("docker", "exec", cid, "ls", "-A", empty) == ""
        print("PASS packaged Linux CLI help and maintenance guards")
        for duplicate in (False, True):
            test_quickstart.examples(base, tmp, {"PATH": env["PATH"], "HOME": str(tmp), "NO_PROXY": "*"},
                                     write, read, duplicate=duplicate, guide=tmp / "README.md")
        linux_incident(base, write, read)
        run("docker", "stop", "-t", "30", cid)
        assert run("docker", "inspect", "--format", "{{.State.ExitCode}}", cid) == "0"
        maintenance_cid = subprocess.check_output([
            "docker", "create", "--pull=never", "--platform", platform.replace("-", "/"), "--user", "0:0",
            "--entrypoint", "sleep", image, "3600",
        ], text=True, timeout=40).strip()
        run("docker", "cp", binary, maintenance_cid + ":/tmp/cairn-package")
        maintenance_data = tmp / "maintenance-data"
        maintenance_backup = tmp / "maintenance-backup"
        run("docker", "cp", cid + ":/tmp/cairn-data", str(maintenance_data))
        run("docker", "cp", str(maintenance_data), maintenance_cid + ":/tmp/cairn-data")
        run("docker", "start", maintenance_cid)
        backup = subprocess.run(["docker", "exec", maintenance_cid, "/tmp/cairn-package", "backup", "-allow-http",
                                 "-data", "/tmp/cairn-data", "-out", "/tmp/cairn-backup"],
                                text=True, capture_output=True)
        if backup.returncode:
            raise RuntimeError(f"packaged backup failed: {backup.stdout}{backup.stderr}")
        verified = json.loads(run("docker", "exec", maintenance_cid, "/tmp/cairn-package", "verify", "-allow-http", "-data", "/tmp/cairn-backup"))
        run("docker", "cp", maintenance_cid + ":/tmp/cairn-backup", str(maintenance_backup))
        for path in (maintenance_data, maintenance_backup):
            path.chmod(0o777)
            for entry in path.rglob("*"):
                entry.chmod(0o777 if entry.is_dir() else 0o666)
        assert verified["events"] >= len(make_incident("cleanup").records), verified
        recovery_cid = subprocess.check_output([
            "docker", "create", "--pull=never", "--platform", platform.replace("-", "/"), "--user", "0:0",
            "-e", "CAIRN_ADMIN_PASSWORD", "-e", "CAIRN_WRITE_TOKEN", "-e", "CAIRN_READ_TOKEN",
            "-p", "127.0.0.1::4318", "--entrypoint", "/tmp/cairn-package", image,
            "serve", "-allow-http", "-listen", "0.0.0.0", "-data", "/tmp/cairn-data",
        ], env=env, text=True, timeout=40).strip()
        run("docker", "cp", binary, recovery_cid + ":/tmp/cairn-package")
        run("docker", "cp", str(maintenance_backup), recovery_cid + ":/tmp/cairn-data")
        run("docker", "start", recovery_cid)
        try:
            recovered_address = run("docker", "port", recovery_cid, "4318")
        except subprocess.CalledProcessError as error:
            logs = subprocess.run(["docker", "logs", recovery_cid], text=True, capture_output=True)
            raise RuntimeError(f"recovered container exited: {logs.stdout}{logs.stderr}") from error
        assert recovered_address.startswith("127.0.0.1:"), recovered_address
        recovered = "http://" + recovered_address
        for _ in range(100):
            try:
                with opener.open(recovered + "/readyz", timeout=2) as response:
                    assert json.load(response)["ok"]
                break
            except OSError:
                time.sleep(.2)
        else:
            logs = subprocess.run(["docker", "logs", recovery_cid], text=True, capture_output=True)
            raise RuntimeError(f"recovered packaged Linux server unavailable: {logs.stdout}{logs.stderr}")
        schema = json.loads(rpc(recovered, "tools/call", {"name": "get_log_schema", "arguments": {}}, reader=read)["content"][0]["text"])["untrusted_log_data"]
        result = json.loads(rpc(recovered, "tools/call", {"name": "query_logs", "arguments": {
            "time_range": schema["time_range"], "sql": "SELECT count(*) AS events FROM logs"
        }}, reader=read)["content"][0]["text"])["untrusted_log_data"]
        assert result["rows"] and result["rows"][0][0] == verified["events"], (result, verified)
        print("PASS packaged Linux console, write, retry, read, backup, verify, recovery and graceful shutdown")
    finally:
        run("docker", "rm", "-f", cid)
        if "maintenance_cid" in locals():
            run("docker", "rm", "-f", maintenance_cid)
        if recovery_cid:
            run("docker", "rm", "-f", recovery_cid)


def current_release_platform():
    system = {"Darwin": "darwin", "Linux": "linux"}.get(host_platform_module.system(), host_platform_module.system().lower())
    machine = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "AMD64": "amd64"}.get(
        host_platform_module.machine(), host_platform_module.machine().lower())
    return f"{system}-{machine}"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--docker-image", help="provide a local runtime for a Linux archive")
    args = parser.parse_args()
    with TemporaryDirectory(prefix="cairn-dist-") as temp:
        binary, platform = unpack(args.archive, Path(temp).resolve())
        subprocess.run([sys.executable, "-B", "scripts/test_agent_eval.py"],
                       cwd=binary.parent, check=True, timeout=30)
        subprocess.run([sys.executable, "-B", "scripts/test_investigate.py"],
                       cwd=binary.parent, check=True, timeout=30)
        checks = [sys.executable, "-B", "scripts/test_incident_drills.py"]
        if not args.docker_image and platform == current_release_platform():
            checks.append("--live")
        subprocess.run(checks, cwd=binary.parent, check=True, timeout=120)
        if args.docker_image:
            linux(binary, platform, args.docker_image)
        elif platform != current_release_platform():
            print(f"SKIP runtime smoke for {platform} on host {current_release_platform()}", flush=True)
        else:
            for suite in ("scopes", "rankings", "vendor", "reused", "upstream", "encoding", "collectors"):
                subprocess.run([sys.executable, "-B", "scripts/test_native_integrations.py", "--suite", suite],
                               cwd=binary.parent, check=True, timeout=120)
            for options in ([], ["--collectors"]):
                subprocess.run([sys.executable, "-B", "scripts/test_diagnostic_fields.py", *options],
                               cwd=binary.parent, check=True, timeout=120)
            subprocess.run([sys.executable, "-B", "scripts/test_incident_chains.py"],
                           cwd=binary.parent, check=True, timeout=120)
            test_quickstart.main(binary)
