"""Summarize a local benchmark as a reproducible cost-baseline record."""
import argparse
import json
from pathlib import Path


def summarize(sample):
    required = ("events", "input_bytes", "stored_bytes", "seconds")
    missing = [key for key in required if key not in sample]
    if missing:
        raise ValueError("missing benchmark fields: " + ", ".join(missing))
    events = int(sample["events"])
    seconds = float(sample["seconds"])
    if events < 1 or seconds <= 0:
        raise ValueError("events must be positive and seconds must be non-zero")
    return {
        "events": events,
        "input_bytes": int(sample["input_bytes"]),
        "stored_bytes": int(sample["stored_bytes"]),
        "seconds": seconds,
        "events_per_second": round(events / seconds, 3),
        "input_bytes_per_event": round(int(sample["input_bytes"]) / events, 3),
        "stored_bytes_per_event": round(int(sample["stored_bytes"]) / events, 3),
        "source": "local benchmark",
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("sample", type=Path)
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    result = summarize(json.loads(args.sample.read_text()))
    encoded = json.dumps(result, indent=2, sort_keys=True) + "\n"
    if args.output:
        args.output.write_text(encoded)
    else:
        print(encoded, end="")


if __name__ == "__main__":
    main()
