"""Download and verify all v0.2.3 release archives from a base URL."""
import argparse
import hashlib
import io
import posixpath
import re
import tarfile
from pathlib import Path
from urllib.parse import urljoin
from urllib.request import Request, urlopen

PLATFORMS = ("darwin-arm64", "linux-arm64", "linux-amd64")
VERSION = "0.2.3"
FORBIDDEN_PARTS = (".git", ".aws", ".env", "admin.password", "secret", "token")
FORBIDDEN_SUFFIXES = (".pem", ".key", ".p12", ".pfx")


def fetch(url):
    request = Request(url, headers={"User-Agent": "cairn-release-verifier/1"})
    with urlopen(request, timeout=30) as response:
        return response.read()


def verify_archive(name, archive, sidecar):
    expected = sidecar.decode("utf-8").strip().split()
    if len(expected) != 2 or expected[1] != name or not re.fullmatch(r"[0-9a-f]{64}", expected[0]):
        raise ValueError(f"invalid checksum sidecar for {name}")
    actual = hashlib.sha256(archive).hexdigest()
    if actual != expected[0]:
        raise ValueError(f"checksum mismatch for {name}: {actual} != {expected[0]}")
    root = name.removesuffix(".tar.gz")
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
    return actual, len(members)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True, help="directory or release URL ending in /")
    args = parser.parse_args()
    base = args.base_url if args.base_url.endswith("/") else args.base_url + "/"
    for platform in PLATFORMS:
        name = f"cairn-{VERSION}-{platform}.tar.gz"
        archive = fetch(urljoin(base, name))
        sidecar = fetch(urljoin(base, name + ".sha256"))
        digest, entries = verify_archive(name, archive, sidecar)
        print(f"PASS {name} sha256={digest} entries={entries}")


if __name__ == "__main__":
    main()
