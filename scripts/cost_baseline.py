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


def aggregate(samples):
    if not samples:
        raise ValueError("provide at least one benchmark sample")
    records = [summarize(item) for item in samples]
    events = sum(item["events"] for item in records)
    seconds = sum(item["seconds"] for item in records)
    result = summarize({
        "events": events,
        "input_bytes": sum(item["input_bytes"] for item in records),
        "stored_bytes": sum(item["stored_bytes"] for item in records),
        "seconds": seconds,
    })
    result.update({"runs": len(records), "source": "aggregated local benchmarks"})
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("sample", type=Path)
    parser.add_argument("--aggregate", action="store_true", help="read a JSON array of benchmark samples")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    raw = json.loads(args.sample.read_text())
    result = aggregate(raw) if args.aggregate else summarize(raw)
    encoded = json.dumps(result, indent=2, sort_keys=True) + "\n"
    if args.output:
        args.output.write_text(encoded)
    else:
        print(encoded, end="")


if __name__ == "__main__":
    main()
