"""Run the local compatibility gates that do not require a remote platform."""
import os
from pathlib import Path
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]


def run(*command, env=None):
    return subprocess.run(command, cwd=ROOT, env=env, check=True, text=True,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT).stdout


def optional(label, command, env=None):
    executable = shutil.which(command[0])
    if not executable:
        print(f"SKIP {label}: missing {command[0]}")
        return
    run(*command, env=env)
    print(f"PASS {label}")


def main():
    run(sys.executable, "scripts/test_release_matrix.py")
    print("PASS release archives")
    helm = os.environ.get("HELM") or shutil.which("helm") or str(ROOT / ".tools/bin/helm")
    optional("Helm chart", (helm, "lint", "deploy/cairn-agent"))
    if shutil.which(helm) or Path(helm).is_file():
        run(sys.executable, "scripts/test_helm_chart.py", env=dict(os.environ, HELM=helm))
        print("PASS Helm render checks")
    compose_env = dict(os.environ, CAIRN_ADMIN_PASSWORD="matrix-password", CAIRN_PORT="4318")
    optional("Compose config", ("docker", "compose", "-f", "compose.yaml", "config", "--quiet"), compose_env)
    minio = ROOT / ".tools/bin/minio"
    go = ROOT / ".tools/go/bin/go"
    if minio.is_file() and go.is_file():
        minio_env = dict(os.environ, CAIRN_TEST_MINIO_BINARY=str(minio),
                         GOCACHE=os.environ.get("GOCACHE", str(ROOT / ".tools/cache")))
        run(str(go), "test", "-count=1", "-timeout=75s", "-run", "^TestMinIO$", ".",
            env=minio_env)
        print("PASS MinIO object storage")
    else:
        print("SKIP MinIO object storage: bundled MinIO or Go toolchain missing")
    for script in ("deploy/cloud/aws.mjs", "deploy/cloud/cloudflare.mjs", "deploy/cloud/forward.mjs"):
        optional(f"Node syntax {script}", ("node", "--check", script))
    print("PASS platform matrix")


if __name__ == "__main__":
    main()
