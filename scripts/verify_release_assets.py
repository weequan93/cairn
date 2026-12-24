"""Download and verify all v0.2.3 release archives from a base URL."""
import argparse
import hashlib
import io
import json
import posixpath
import re
import shutil
import subprocess
import tarfile
import tempfile
from pathlib import Path
from urllib.parse import urljoin
from urllib.request import Request, urlopen

PLATFORMS = ("darwin-arm64", "linux-arm64", "linux-amd64")
VERSION = "0.2.3"
SOURCE_ASSETS = (f"cairn-{VERSION}-source.tar.gz", f"cairn-{VERSION}-verification.md")
FORBIDDEN_PARTS = (".git", ".aws", ".env", "admin.password", "admin.totp", "secret", "token")
FORBIDDEN_SUFFIXES = (".pem", ".key", ".p12", ".pfx")


def fetch(url, accept=None):
    headers = {"User-Agent": "cairn-release-verifier/1"}
    if accept:
        headers["Accept"] = accept
    request = Request(url, headers=headers)
    with urlopen(request, timeout=30) as response:
        return response.read()


def github_assets(repo):
    gh = shutil.which("gh")
    if not gh:
        raise ValueError("--github-repo requires the GitHub CLI (gh)")
    expected = [*(f"cairn-{VERSION}-{platform}.tar.gz" for platform in PLATFORMS), *SOURCE_ASSETS]
    with tempfile.TemporaryDirectory(prefix="cairn-release-") as directory:
        command = [gh, "release", "download", f"v{VERSION}", "--repo", repo, "--dir", directory]
        for name in expected:
            command.extend(("--pattern", name + "*"))
        try:
            subprocess.run(command, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        except subprocess.CalledProcessError as error:
            raise ValueError(f"GitHub release download failed: {error.stderr.strip()}") from error
        assets = {}
        for name in expected:
            for suffix in ("", ".sha256"):
                path = Path(directory) / (name + suffix)
                if not path.is_file():
                    raise ValueError(f"GitHub release is missing asset: {path.name}")
                assets[path.name] = path.read_bytes()
        return assets


def verify_archive(name, archive, sidecar):
    expected = sidecar.decode("utf-8").strip().split()
    if len(expected) != 2 or expected[1] != name or not re.fullmatch(r"[0-9a-f]{64}", expected[0]):
        raise ValueError(f"invalid checksum sidecar for {name}")
    actual = hashlib.sha256(archive).hexdigest()
    if actual != expected[0]:
        raise ValueError(f"checksum mismatch for {name}: {actual} != {expected[0]}")
    root = name.removesuffix(".tar.gz")
    platform = name.removesuffix(".tar.gz").rsplit("-", 2)[-2:]
    expected_binary = {"darwin-arm64": ("Mach-O 64-bit executable", "arm64"),
                       "linux-arm64": ("ELF 64-bit LSB", "ARM aarch64"),
                       "linux-amd64": ("ELF 64-bit LSB", "x86-64")}["-".join(platform)]
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as stream:
        members = stream.getmembers()
        names = [member.name for member in members]
        if not names or len(names) != len(set(names)):
            raise ValueError(f"duplicate or empty archive entries in {name}")
        if any(not item.startswith(root + "/") for item in names):
            raise ValueError(f"archive entry escapes root in {name}")
        required = {f"{root}/cairn", f"{root}/README.md", f"{root}/build.txt"}
        if not required <= set(names):
            raise ValueError(f"required files missing from {name}")
        for member in members:
            rel = member.name[len(root) + 1:]
            if (rel.startswith("/") or rel == ".." or rel.startswith("../")
                    or posixpath.normpath(rel) != rel or rel in ("", ".")):
                raise ValueError(f"archive entry escapes root in {name}: {member.name}")
            lowered = rel.lower()
            if any(part in lowered.split("/") for part in FORBIDDEN_PARTS) or lowered.endswith(FORBIDDEN_SUFFIXES):
                raise ValueError(f"sensitive archive entry in {name}: {member.name}")
            if not member.isfile():
                raise ValueError(f"non-file archive entry in {name}: {member.name}")
            mode = member.mode & 0o777
            expected_mode = 0o755 if rel == "cairn" or rel.endswith(".sh") else 0o644
            if mode != expected_mode:
                raise ValueError(f"unexpected mode in {name}: {rel} {oct(mode)}")
        executable = stream.extractfile(f"{root}/cairn").read()
    with tempfile.NamedTemporaryFile(prefix="cairn-release-", suffix=".bin") as probe:
        probe.write(executable)
        probe.flush()
        file_output = subprocess.check_output((shutil.which("file") or "file", probe.name), text=True,
                                              stderr=subprocess.STDOUT).strip()
    if not all(marker in file_output for marker in expected_binary):
        raise ValueError(f"executable architecture mismatch for {name}: {file_output}")
    return actual, len(members)


def verify_sidecar(name, payload, sidecar):
    expected = sidecar.decode("utf-8").strip().split()
    if len(expected) != 2 or expected[1] != name or not re.fullmatch(r"[0-9a-f]{64}", expected[0]):
        raise ValueError(f"invalid checksum sidecar for {name}")
    actual = hashlib.sha256(payload).hexdigest()
    if actual != expected[0]:
        raise ValueError(f"checksum mismatch for {name}: {actual} != {expected[0]}")
    return actual


def verify_source_archive(name, archive, sidecar):
    digest = verify_sidecar(name, archive, sidecar)
    root = name.removesuffix("-source.tar.gz")
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as stream:
        members = stream.getmembers()
        names = [member.name for member in members]
        if not names or len(names) != len(set(names)):
            raise ValueError(f"duplicate or empty archive entries in {name}")
        for member in members:
            if member.name == root:
                if not member.isdir():
                    raise ValueError(f"invalid source archive root in {name}: {member.name}")
                continue
            if not member.name.startswith(root + "/"):
                raise ValueError(f"archive entry escapes root in {name}: {member.name}")
            rel = member.name[len(root) + 1:]
            if (not rel or rel == "." or rel.startswith("/") or rel == ".." or rel.startswith("../")
                    or posixpath.normpath(rel) != rel):
                raise ValueError(f"invalid source archive entry in {name}: {member.name}")
            if not (member.isfile() or member.isdir()):
                raise ValueError(f"invalid source archive entry in {name}: {member.name}")
    return digest, len(members)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--base-url", help="directory or release URL ending in /")
    source.add_argument("--github-repo", help="GitHub owner/repository, using the release asset API")
    args = parser.parse_args()
    base = None if args.github_repo else (args.base_url if args.base_url.endswith("/") else args.base_url + "/")
    try:
        api_assets = github_assets(args.github_repo) if args.github_repo else None
    except ValueError as error:
        parser.error(str(error))
    for platform in PLATFORMS:
        name = f"cairn-{VERSION}-{platform}.tar.gz"
        if api_assets:
            archive, sidecar = api_assets[name], api_assets[name + ".sha256"]
        else:
            archive = fetch(urljoin(base, name))
            sidecar = fetch(urljoin(base, name + ".sha256"))
        digest, entries = verify_archive(name, archive, sidecar)
        print(f"PASS {name} sha256={digest} entries={entries}")
    for name in SOURCE_ASSETS:
        if api_assets:
            payload, sidecar = api_assets[name], api_assets[name + ".sha256"]
        else:
            payload = fetch(urljoin(base, name))
            sidecar = fetch(urljoin(base, name + ".sha256"))
        if name.endswith(".tar.gz"):
            digest, entries = verify_source_archive(name, payload, sidecar)
            print(f"PASS {name} sha256={digest} entries={entries}")
        else:
            digest = verify_sidecar(name, payload, sidecar)
            print(f"PASS {name} sha256={digest} bytes={len(payload)}")


if __name__ == "__main__":
    main()
