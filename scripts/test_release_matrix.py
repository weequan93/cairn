"""Verify checked-in release archives without requiring a container runtime."""
import hashlib
import posixpath
import re
import subprocess
import tarfile
from pathlib import Path

from package import FILES

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "dist"
PLATFORMS = ("darwin-arm64", "linux-arm64", "linux-amd64")
VERSION = "0.2.3"


def checksum(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def verify_archive(platform):
    archive = DIST / f"cairn-0.2.3-{platform}.tar.gz"
    sidecar = archive.with_name(archive.name + ".sha256")
    assert archive.is_file() and sidecar.is_file(), archive
    assert sidecar.read_text() == f"{checksum(archive)}  {archive.name}\n"
    root = archive.name.removesuffix(".tar.gz")
    with tarfile.open(archive, "r:gz") as stream:
        members = stream.getmembers()
        names = [member.name for member in members]
        assert names and all(name.startswith(root + "/") for name in names)
        assert len(names) == len(set(names))
        assert {f"{root}/cairn", f"{root}/README.md", f"{root}/build.txt"} <= set(names)
        for member in members:
            rel = member.name[len(root) + 1:]
            assert member.isfile()
            expected_mode = 0o755 if rel == "cairn" or rel.endswith(".sh") else 0o644
            assert member.mode == expected_mode, (member.name, oct(member.mode))
        binary = stream.extractfile(root + "/cairn").read()
        for rel in FILES:
            member = stream.extractfile(root + "/" + rel)
            assert member is not None, rel
            expected = (ROOT / rel).read_bytes()
            actual = member.read()
            assert actual == expected, f"stale packaged file {platform}/{rel}"
    temp = ROOT / ".tools" / f"release-{platform}-matrix"
    temp.parent.mkdir(exist_ok=True)
    temp.write_bytes(binary)
    try:
        go = ROOT / ".tools" / "go" / "bin" / "go"
        metadata = subprocess.check_output([str(go), "version", "-m", str(temp)], text=True)
    finally:
        temp.unlink(missing_ok=True)
    assert "build\t-buildmode=exe" in metadata
    assert f"build\tGOOS={platform.split('-')[0]}" in metadata
    assert f"build\tGOARCH={platform.split('-')[1]}" in metadata
    assert "build\tCGO_ENABLED=1" in metadata
    return archive.stat().st_size


def verify_sidecar_asset(name):
    asset = DIST / name
    sidecar = DIST / (name + ".sha256")
    assert asset.is_file() and sidecar.is_file(), asset
    expected = sidecar.read_text().strip().split()
    assert len(expected) == 2 and expected[1] == name and re.fullmatch(r"[0-9a-f]{64}", expected[0])
    assert expected[0] == checksum(asset)
    return asset.stat().st_size


def verify_source_archive():
    name = f"cairn-{VERSION}-source.tar.gz"
    archive = DIST / name
    size = verify_sidecar_asset(name)
    root = name.removesuffix("-source.tar.gz")
    with tarfile.open(archive, "r:gz") as stream:
        members = stream.getmembers()
        names = [member.name for member in members]
        assert names and len(names) == len(set(names))
        assert names[0] == root
        for member in members:
            assert member.name == root or member.name.startswith(root + "/")
            assert member.isdir() or member.isfile()
            rel = member.name[len(root):].lstrip("/")
            assert rel == "" or (rel != ".." and not rel.startswith("../") and posixpath.normpath(rel) == rel)
    return size, len(members)


def main():
    sizes = {platform: verify_archive(platform) for platform in PLATFORMS}
    source_size, source_entries = verify_source_archive()
    report_size = verify_sidecar_asset(f"cairn-{VERSION}-verification.md")
    print("PASS release matrix " + ", ".join(f"{p}={sizes[p]} bytes" for p in PLATFORMS)
          + f", source={source_size} bytes/{source_entries} entries, report={report_size} bytes")


if __name__ == "__main__":
    main()
