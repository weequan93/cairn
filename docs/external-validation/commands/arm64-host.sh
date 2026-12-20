#!/usr/bin/env bash
set -Eeuo pipefail
: "${ARM64_ARCHIVE:?source validation.env.example and set ARM64_ARCHIVE}"
: "${ARM64_DATA_DIR:?set ARM64_DATA_DIR}"
: "${VALIDATION_EVIDENCE_DIR:?set VALIDATION_EVIDENCE_DIR}"
mkdir -p "$VALIDATION_EVIDENCE_DIR/results" "$ARM64_DATA_DIR"
{
  date -u +%FT%TZ
  uname -a
  uname -m
  ldd --version 2>&1 | head -n 1
  df -h "$ARM64_DATA_DIR"
} >"$VALIDATION_EVIDENCE_DIR/environment-summary.txt"
python3 scripts/platform_preflight.py "$ARM64_ARCHIVE" --data-dir "$ARM64_DATA_DIR" --require-platform linux-arm64 >"$VALIDATION_EVIDENCE_DIR/results/preflight.json"
sha256sum -c "${ARM64_ARCHIVE}.sha256" 2>/dev/null || true
rm -rf "$ARM64_DATA_DIR/package"
mkdir -p "$ARM64_DATA_DIR/package"
tar -xzf "$ARM64_ARCHIVE" -C "$ARM64_DATA_DIR/package" --strip-components=1
cd "$ARM64_DATA_DIR/package"
./cairn version >"$VALIDATION_EVIDENCE_DIR/results/version.txt"
./cairn verify -data "$ARM64_DATA_DIR/data" >"$VALIDATION_EVIDENCE_DIR/results/verify-before.txt" || true
echo "Next: start the package, send a known NDJSON trace, query it, restart, run backup/verify, restore to a clean directory, then repeat with the trusted old binary for upgrade evidence."
