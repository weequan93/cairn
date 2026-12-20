"""Run repeated local soaks and emit one aggregated cost-baseline record."""
import argparse
import json
from pathlib import Path
import subprocess
import sys

from cost_baseline import aggregate

ROOT = Path(__file__).resolve().parents[1]


def run_soaks(runs, seconds, batch_size):
    samples = []
    for _ in range(runs):
        command = [sys.executable, str(ROOT / "scripts/local_soak.py"),
                   "--seconds", str(seconds), "--batch-size", str(batch_size)]
        result = subprocess.run(command, cwd=ROOT, check=False, text=True,
                                capture_output=True,
                                env={**__import__("os").environ, "PYTHONPATH": str(ROOT / "scripts")})
        if result.returncode != 0:
            detail = "\n".join(part for part in (result.stdout.strip(), result.stderr.strip()) if part)
            raise RuntimeError(f"local soak failed with exit status {result.returncode}:\n{detail}")
        samples.append(json.loads(result.stdout))
    return samples


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runs", type=int, default=3)
    parser.add_argument("--seconds", type=float, default=30)
    parser.add_argument("--batch-size", type=int, default=500)
    parser.add_argument("--prices", type=Path, help="JSON price file passed to cost_baseline")
    parser.add_argument("--output", type=Path, help="write aggregate JSON to this file")
    args = parser.parse_args()
    if args.runs < 1 or args.seconds <= 0 or args.batch_size < 1:
        parser.error("runs, seconds and batch-size must be positive")
    samples = run_soaks(args.runs, args.seconds, args.batch_size)
    prices = json.loads(args.prices.read_text()) if args.prices else None
    result = aggregate(samples, prices)
    result["runs"] = args.runs
    result["sample_seconds"] = args.seconds
    result["batch_size"] = args.batch_size
    encoded = json.dumps(result, indent=2, sort_keys=True) + "\n"
    if args.output:
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(encoded)
    else:
        print(encoded, end="")


if __name__ == "__main__":
    main()
