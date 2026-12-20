"""Build a local binary distribution with a fixed list of non-sensitive extras."""

import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
from tempfile import TemporaryDirectory

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "dist"
# Do not archive whole directories here. They can contain real deployments, logs,
# shell history, client configuration files, build output or private tokens.
FILES = """
go.mod
go.sum
docs/09-operations.md
docs/10-collectors.md
docs/11-evaluation.md
docs/12-api.md
docs/13-requirements-review.md
docs/14-scale-and-platform-roadmap.md
docs/15-external-validation-runbook.md
docs/connect-http.md
docs/connect-server.md
docs/connect-docker.md
docs/connect-k8s.md
docs/connect-otel.md
docs/connect-loki.md
docs/connect-bulk.md
docs/connect-syslog.md
docs/connect-file.md
docs/connect-cloudwatch.md
docs/connect-worker.md
docs/connect-browser.md
docs/measurements/arm64-900k.json
docs/measurements/arm64-mixed-protocols.json
docs/measurements/elasticsearch-http.json
docs/measurements/elasticsearch-mixed.json
docs/measurements/loki-http-baseline.json
docs/measurements/loki-http.json
docs/measurements/loki-mixed-baseline.json
docs/measurements/loki-mixed.json
docs/measurements/mcp-incident.json
docs/measurements/0.2.1-arm64-900k.json
docs/measurements/0.2.1-arm64-mixed-protocols.json
docs/measurements/0.2.1-arm64-archive.json
docs/measurements/0.2.1-elasticsearch-http.json
docs/measurements/0.2.1-elasticsearch-mixed.json
docs/measurements/0.2.1-loki-http.json
docs/measurements/0.2.1-loki-mixed.json
docs/measurements/0.2.1-mcp-initial.json
docs/measurements/0.2.1-mcp-incident.json
docs/measurements/0.2.1-mcp-guided.json
docs/measurements/0.2.1-mcp-discovery-initial.json
docs/measurements/0.2.1-mcp-discovery.json
docs/measurements/0.2.1-mcp-native.json
docs/measurements/0.2.1-mcp-native-extended.json
docs/measurements/0.2.1-mcp-native-retry.json
docs/measurements/0.2.2-mcp-native-2048.json
docs/measurements/0.2.2-mcp-native-400.json
docs/measurements/0.2.2-mcp-discovery-retest.json
docs/measurements/0.2.2-mcp-guided-retest.json
docs/measurements/0.2.3-mcp-incidents-initial.json
docs/measurements/0.2.3-mcp-incidents-revision.json
docs/measurements/0.2.3-mcp-incidents-expanded.json
docs/measurements/0.2.3-mcp-incidents-default.json
docs/measurements/0.2.3-mcp-incidents-compact.json
docs/measurements/0.2.3-mcp-incidents-repeat.json
docs/measurements/0.2.3-mcp-incidents-order.json
docs/measurements/0.2.3-mcp-incidents-sparse.json
docs/measurements/0.2.3-mcp-incidents-window.json
docs/measurements/0.2.3-mcp-incidents-scope.json
docs/measurements/0.2.3-mcp-incidents-attributes.json
docs/measurements/0.2.3-mcp-native-2048.json
docs/measurements/0.2.3-mcp-native-400.json
docs/measurements/0.2.3-mcp-incidents-2048.json
docs/measurements/0.2.3-mcp-incidents-400.json
docs/measurements/0.2.3-mcp-large-2048.json
docs/measurements/0.2.3-mcp-large-400.json
docs/measurements/0.2.3-native-load.json
docs/measurements/0.2.3-native-integrations.json
docs/measurements/0.2.3-native-chains.json
docs/measurements/0.2.3-native-commands.json
docs/measurements/cost-baseline/2026-12-20-3x5s.json
docs/measurements/cost-baseline/2026-12-20-3x30s.json
scripts/agent_eval.py
scripts/investigate.py
scripts/test_investigate.py
scripts/test_diagnostic_fields.py
scripts/incident_drills.py
scripts/test_incident_drills.py
scripts/test_native_integrations.py
scripts/test_incident_chains.py
scripts/test_sdk_incidents.py
scripts/local_ollama.py
scripts/smoke.py
scripts/test_agent_eval.py
scripts/test_assistant.py
scripts/cost_baseline.py
scripts/platform_preflight.py
scripts/test_kubernetes_live.py
scripts/test_kubernetes_live_unit.py
deploy/config.example.json
deploy/vector/cairn-vector.service
deploy/vector/http.yaml
deploy/vector/install.sh
deploy/vector/file.yaml
deploy/vector/compose.yaml
deploy/vector/docker.yaml
deploy/vector/start.sh
deploy/cloud/forward.mjs
deploy/cloud/aws.mjs
deploy/cloud/cloudflare.mjs
deploy/grafana/cairn-logs-datasource/plugin.json
deploy/grafana/cairn-logs-datasource/module.js
deploy/grafana/cairn-logs-datasource/logo.svg
deploy/cairn-agent/Chart.yaml
deploy/cairn-agent/templates/daemonset.yaml
deploy/cairn-agent/templates/rbac.yaml
deploy/cairn-agent/templates/configmap.yaml
deploy/cairn-agent/templates/_helpers.tpl
deploy/cairn-agent/values.yaml
sdk/go/slog.go
sdk/go/client.go
sdk/go/client_test.go
sdk/python/pyproject.toml
sdk/python/cairn_logs/__init__.py
sdk/java/pom.xml
sdk/java/src/test/java/dev/cairn/Example.java
sdk/java/src/test/java/dev/cairn/PriceImport.java
sdk/java/src/main/java/dev/cairn/Cairn.java
sdk/java/src/main/java/dev/cairn/CairnAppender.java
sdk/browser/index.js
sdk/browser/package.json
sdk/browser/index.d.ts
sdk/node/index.js
sdk/node/package.json
sdk/node/index.d.ts
tests/sdk/example.cjs
tests/sdk/example.py
tests/sdk/example.go
tests/minio/main.go
""".split()


def run(*args):
    return subprocess.check_output(args, text=True, cwd=ROOT).strip()


def build(binary, image):
    if not image:
        run("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
            "-ldflags=-s -w", "-o", binary, ".")
        return run(binary, "version")
    # Pin both operations to this image ID, even if a different build retags it.
    image_id, platform = run("docker", "image", "inspect", "-f", "{{.Id}} {{.Os}}/{{.Architecture}}", image).split()
    container = run("docker", "create", "--pull=never", "--network=none", "--platform", platform, image_id, "version")
    try:
        version = run("docker", "start", "--attach", container)
        run("docker", "cp", container + ":/usr/local/bin/cairn", binary)
        return version
    finally:
        run("docker", "rm", "-f", container)


def modules(binary):
    metadata = run("go", "version", "-m", binary).splitlines()
    platform = {}
    deps = {}
    sums = set((ROOT / "go.sum").read_text().splitlines())
    for line in metadata[1:]:
        fields = line.split()
        if fields[0] == "build":
            key, _, value = fields[1].partition("=")
            platform[key] = value
        if fields[0] == "dep":
            if " ".join(fields[1:]) not in sums:
                raise ValueError(f"unverified module {fields[1]}")
            deps[fields[1]] = fields[2]
    if not deps or platform["CGO_ENABLED"] != "1" or platform.get("-trimpath") != "true":
        raise ValueError("expected the trimmed CGO application binary")
    return (platform["GOOS"] + "-" + platform["GOARCH"], deps,
            "\n".join(["cairn: " + metadata[0].rsplit(" ", 1)[1]] + metadata[1:]) + "\n")


def notices(deps):
    go = json.loads(run("go", "env", "-json", "GOMODCACHE", "GOROOT"))
    yield "go/LICENSE", Path(go["GOROOT"]) / "LICENSE"
    for font in ("inter", "jetbrains-mono"):
        yield font + "/LICENSE", ROOT / f"site/assets/fonts/{font}-LICENSE.txt"
    for name, version in sorted(deps.items()):
        prefix = f"{name}@{version}"
        escaped = re.sub("[A-Z]", lambda m: "!" + m[0].lower(), prefix)
        directory = Path(go["GOMODCACHE"]) / escaped
        if not directory.exists():
            directory = Path(json.loads(run("go", "mod", "download", "-json", prefix))["Dir"])
        files = sorted(p for p in directory.iterdir() if p.is_file() and
                       p.name.upper().startswith(("LICENSE", "NOTICE", "COPYING")))
        if not files:
            raise ValueError(f"missing notices for {prefix}")
        for file in files:
            yield prefix + "/" + file.name, file


def readme(version, platform):
    text = (ROOT / "README.md").read_text()
    examples = text[text.index("## Send and read logs"):text.index("## Verify")]
    return f"""# Cairn · 寻迹 {version} ({platform})

## First run

In a terminal, enter the extracted directory and run `./cairn` as a regular user.
Open [the console](http://127.0.0.1:4318/console/) and sign in as `admin` with
the generated password in `data/admin.password`. The default server listens
only on this machine. Only one process may write to a data directory.

Choose **添加第一个数据源**, select **HTTP / curl**, name the service `payments`
and save the one-time write token. Send a test event, then open **日志**.
Create a separate, scoped read key in **密钥**. See **使用帮助** for offline help.

Press Ctrl+C to stop. Restart in the same directory to use the existing data.
For upgrades, back up the data first and keep the data directory outside any
folder that will be replaced. Use `./cairn -data /path/to/private/data` to
select it explicitly. Linux builds use glibc and libstdc++ from Debian 13.
See `licenses/` for third-party notices and `build.txt` for linked versions.

## 首次运行

在解压目录执行 `./cairn`，打开 [本机控制台](http://127.0.0.1:4318/console/)，
使用 `admin` 与 `data/admin.password` 中的随机密码登录。
在概览中点击 **添加第一个数据源**，选择 **HTTP / curl**，填写服务名并保存一次性令牌。
点击 **发送测试日志**，随后进入 **日志** 检查结果。需要 AI 访问时，在 **密钥** 单独创建只读密钥。

按 Ctrl+C 停止。升级前请先备份，并保留原数据目录。操作步骤见
[运行与恢复](docs/09-operations.md)、[日志接入](docs/10-collectors.md)、
[API 与 MCP](docs/12-api.md)、[验收记录](docs/11-evaluation.md)与[需求复核](docs/13-requirements-review.md)。
源码构建与测试命令需使用源码仓库。请勿将密码或令牌加入版本控制。

{examples}"""


def checksum(path):
    digest = hashlib.sha256()
    with path.open("rb") as file:
        for block in iter(lambda: file.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def package(image):
    DIST.mkdir(exist_ok=True)
    with TemporaryDirectory(prefix="stage-", dir=DIST) as tmp:
        work = Path(tmp)
        binary = work / "cairn"
        version = build(binary, image)
        if not re.fullmatch(r"\d+\.\d+\.\d+", version):
            raise ValueError("unknown version")
        platform, deps, metadata = modules(binary)
        name = f"cairn-{version}-{platform}"
        archive = work / (name + ".tar.gz")
        with archive.open("wb") as out, gzip.GzipFile(filename="", mode="wb", fileobj=out, mtime=0) as gz, \
                tarfile.open(fileobj=gz, mode="w|") as dest:
            def include(rel, src, mode=0o644):
                header = tarfile.TarInfo(f"{name}/{rel}")
                header.mode = mode
                if isinstance(src, str):
                    data = src.encode()
                    header.size = len(data)
                    dest.addfile(header, io.BytesIO(data))
                else:
                    if src.is_symlink() or not src.is_file():
                        raise ValueError(f"expected regular file at {src}")
                    header.size = src.stat().st_size
                    with src.open("rb") as file:
                        dest.addfile(header, file)
            include("README.md", readme(version, platform))
            include("build.txt", metadata)
            include("cairn", binary, 0o755)
            for rel in FILES:
                source = ROOT / rel
                if source.resolve() != source:
                    raise ValueError(f"unexpected linked source at {rel}")
                include(rel, source, 0o755 if rel.endswith(".sh") else 0o644)
            for rel, file in notices(deps):
                include("licenses/" + rel, file)
        sha = work / (archive.name + ".sha256")
        sha.write_text(f"{checksum(archive)}  {archive.name}\n")
        os.replace(archive, DIST / archive.name)
        os.replace(sha, DIST / sha.name)
        print(f"Packaged dist/{archive.name} ({len(deps)} linked modules)")
        print(sha.name, (DIST / sha.name).read_text().split()[0])


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--docker-image", help="extract and package an already built Linux image")
    package(parser.parse_args().docker_image)
