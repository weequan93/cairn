"""Static Helm render checks for the Cairn Kubernetes collector chart."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
HELM = os.environ.get("HELM") or shutil.which("helm") or str(ROOT / ".tools/bin/helm")
CHART = ROOT / "deploy/cairn-agent"


def render(*sets):
    command = [HELM, "template", "test", str(CHART), "--namespace", "logs"]
    for key, value in sets:
        command.extend(("--set", f"{key}={value}"))
    return subprocess.run(command, cwd=ROOT, text=True, capture_output=True)


def main():
    valid = render(("endpoint", "https://cairn.example.test"), ("service", "cluster"),
                   ("existingSecret", "cairn-write"), (r"nodeSelector.kubernetes\.io/arch", "arm64"),
                   ("bufferType", "disk"))
    assert valid.returncode == 0, valid.stderr
    output = valid.stdout
    for required in (
        "kind: DaemonSet", "kubernetes.io/arch: arm64", "readOnlyRootFilesystem: true",
        'add: ["DAC_READ_SEARCH"]', "defaultMode: 0400", "secretName: \"cairn-write\"",
        "type: disk", "max_size: 536870912", "acknowledgements:", "enabled: false",
    ):
        assert required in output, required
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
