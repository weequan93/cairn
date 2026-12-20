"""Static Helm render checks for the Cairn Kubernetes collector chart."""
import os
from pathlib import Path
import shutil
import subprocess

ROOT = Path(__file__).resolve().parents[1]
HELM = os.environ.get("HELM") or shutil.which("helm") or str(ROOT / ".tools/bin/helm")
CHART = ROOT / "deploy/cairn-agent"


def render(*sets):
    command = [HELM, "template", "test", str(CHART), "--namespace", "logs"]
    for key, value in sets:
        command.extend(("--set", f"{key}={value}"))
    return subprocess.run(command, cwd=ROOT, text=True, capture_output=True)


def main():
    base = (("endpoint", "https://cairn.example.test"), ("service", "cluster"),
            ("existingSecret", "cairn-write"), ("bufferType", "disk"))
    for arch in ("arm64", "amd64"):
        valid = render(*base, (r"nodeSelector.kubernetes\.io/arch", arch))
        assert valid.returncode == 0, valid.stderr
        output = valid.stdout
        for required in (
        "kind: DaemonSet", f"kubernetes.io/arch: {arch}", "readOnlyRootFilesystem: true",
        'add: ["DAC_READ_SEARCH"]', "defaultMode: 0400", "secretName: \"cairn-write\"",
        "type: disk", "max_size: 536870912", "acknowledgements:", "enabled: false",
        "allowPrivilegeEscalation: false", "drop: [\"ALL\"]", "type: RuntimeDefault",
        "resources:", "verbs: [\"get\", \"list\", \"watch\"]",
        ):
            assert required in output, (arch, required)
        for forbidden in ("privileged: true", "hostNetwork: true", "hostPID: true", "hostIPC: true"):
            assert forbidden not in output, (arch, forbidden)
        assert 'resources: ["pods", "nodes", "namespaces"]' in output
        assert 'resources: ["secrets"]' not in output
    default = render(*base)
    assert default.returncode == 0, default.stderr
    assert "nodeSelector:\n        kubernetes.io/os: linux" in default.stdout
    assert "kubernetes.io/arch: arm64" not in default.stdout
    assert "kubernetes.io/arch: amd64" not in default.stdout
    for sets, message in (
        ((("endpoint", "https://cairn.example.test/ingest"), ("service", "cluster"), ("existingSecret", "s")), "path"),
        ((("endpoint", "http://cairn.example.test"), ("service", "cluster"), ("existingSecret", "s")), "HTTPS"),
        ((("endpoint", "https://cairn.example.test"), ("service", "cluster")), "existingSecret"),
        ((("endpoint", "https://cairn.example.test"), ("service", "cluster"), ("existingSecret", "s"), ("bufferType", "queue")), "bufferType"),
    ):
        rejected = render(*sets)
        assert rejected.returncode != 0, sets
        assert message in rejected.stderr, (sets, rejected.stderr)
    print("PASS Helm render security, architecture and validation checks")


if __name__ == "__main__":
    main()
