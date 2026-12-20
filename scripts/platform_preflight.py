"""Run a non-destructive host and release preflight for platform acceptance."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import tempfile


def host_platform():
    system = {"Darwin": "darwin", "Linux": "linux"}.get(platform.system(), platform.system().lower())
    machine = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "AMD64": "amd64"}.get(platform.machine(), platform.machine().lower())
    return f"{system}-{machine}"


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def command(*args):
    executable = shutil.which(args[0])
    if not executable:
        return None
    try:
        return subprocess.check_output((executable, *args[1:]), text=True,
                                       stderr=subprocess.STDOUT).strip()
    except (OSError, subprocess.CalledProcessError):
        return None


def inspect_archive(path):
    sidecar = path.with_name(path.name + ".sha256")
    if not path.is_file() or not sidecar.is_file():
        raise ValueError("archive and matching .sha256 file are required")
    expected = sidecar.read_text().split()[0]
    actual = sha256(path)
    if expected != actual:
        raise ValueError(f"checksum mismatch: expected {expected}, got {actual}")
    with tarfile.open(path, "r:gz") as archive:
        members = archive.getmembers()
        if not members:
            raise ValueError("archive is empty")
        root = path.name.removesuffix(".tar.gz")
        names = [member.name for member in members]
        if any(not name.startswith(root + "/") for name in names):
            raise ValueError("archive contains an unexpected path")
        if len(names) != len(set(names)):
            raise ValueError("archive contains duplicate paths")
        binary = f"{root}/cairn"
        if binary not in names or not archive.getmember(binary).isfile():
            raise ValueError("archive has no regular cairn executable")
        member = archive.getmember(binary)
        if member.mode & 0o111 == 0:
            raise ValueError("cairn executable is not executable")
        executable = archive.extractfile(member).read()
    with tempfile.NamedTemporaryFile(prefix="cairn-preflight-", suffix=".bin") as probe:
        probe.write(executable)
        probe.flush()
        binary_type = command("file", probe.name)
    return {"path": str(path), "sha256": actual, "entries": len(members),
            "archive": root, "binary": binary, "binary_type": binary_type}


def preflight(archive, data_dir, required_platform=None):
    current = host_platform()
    if required_platform and current != required_platform:
        raise ValueError(f"host platform {current} does not match required platform {required_platform}")
    result = {
        "host": {"system": platform.system(), "release": platform.release(),
                 "machine": platform.machine(), "platform": current, "python": platform.python_version()},
        "tools": {name: bool(shutil.which(name)) for name in ("sha256sum", "file", "df")},
        "archive": inspect_archive(archive),
        "data_dir": str(data_dir),
    }
    result["tools"]["glibc"] = command("getconf", "GNU_LIBC_VERSION")
    result["disk"] = command("df", "-Pk", str(data_dir))
    result["binary_probe"] = result["archive"]["binary_type"]
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--data-dir", type=Path, default=Path("data"))
    parser.add_argument("--require-platform", choices=("darwin-arm64", "linux-arm64", "linux-amd64"),
                        help="fail unless the current host matches this release platform")
    args = parser.parse_args()
    print(json.dumps(preflight(args.archive, args.data_dir, args.require_platform), ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
