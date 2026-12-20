#!/usr/bin/env python3
"""Download the external-validation templates from a private GitHub repository.

The GitHub CLI supplies authentication. Files are fetched through the Contents
API, checked against the repository blob SHA, and written below --output.
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import json
import shutil
import subprocess
from pathlib import Path


FILES = (
    "docs/16-external-validation-checklist.md",
    "docs/external-validation/commands/alert-webhook.md",
    "docs/external-validation/commands/arm64-host.sh",
    "docs/external-validation/commands/browser-deployment.md",
    "docs/external-validation/commands/cost-baseline.md",
    "docs/external-validation/commands/kubernetes-live.sh",
    "docs/external-validation/commands/object-storage.md",
    "docs/external-validation/commands/oidc-sso.md",
    "docs/external-validation/commands/shared-lease.md",
    "docs/external-validation/env/validation.env.example",
    "docs/external-validation/evidence/evidence-index.json.example",
)


def blob_sha(payload: bytes) -> str:
    header = f"blob {len(payload)}\0".encode()
    return hashlib.sha1(header + payload).hexdigest()


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", default="weequan93/cairn")
    parser.add_argument("--ref", default="main")
    parser.add_argument("--output", type=Path, default=Path("external-validation-download"))
    args = parser.parse_args()
    gh = shutil.which("gh")
    if not gh:
        parser.error("GitHub CLI (gh) is required and must be authenticated")
    args.output.mkdir(parents=True, exist_ok=True)
    for relative in FILES:
        raw = subprocess.check_output(
            [gh, "api", f"repos/{args.repo}/contents/{relative}?ref={args.ref}"],
            text=True,
        )
        item = json.loads(raw)
        payload = base64.b64decode(item["content"])
        actual = blob_sha(payload)
        if actual != item["sha"]:
            raise SystemExit(f"blob SHA mismatch for {relative}: {actual} != {item['sha']}")
        target = args.output / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(payload)
        if relative.endswith(".sh"):
            target.chmod(0o755)
        print(f"PASS {relative} bytes={len(payload)} blob={actual}")
    print(f"Downloaded {len(FILES)} external-validation files to {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
