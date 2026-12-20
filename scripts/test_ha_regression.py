"""Run the repeatable local writer failover and recovery regression."""
import os
from pathlib import Path
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[1]


def main():
    rounds = os.environ.get("HA_COUNT", "5")
    if not rounds.isdigit() or int(rounds) < 1:
        raise SystemExit("HA_COUNT must be a positive integer")
    pattern = ("Test(SQL|Shared|Writer|File|.*Lease|Replay|Mirror|BackupRestore|CrashBoundary)$")
    command = [str(ROOT / ".tools/go/bin/go"), "test", "-race", "-count=" + rounds,
               "-run", pattern, "."]
    started = time.monotonic()
    result = subprocess.run(command, cwd=ROOT, env=dict(os.environ, GOCACHE=os.environ.get("GOCACHE", str(ROOT / ".tools/cache"))),
                            text=True)
    elapsed = time.monotonic() - started
    if result.returncode:
        raise SystemExit(result.returncode)
    print(f"PASS HA regression rounds={rounds} elapsed_seconds={elapsed:.3f}")


if __name__ == "__main__":
    main()
