"""Summarize a local benchmark as a reproducible cost-baseline record."""
import argparse
import json
import math
from pathlib import Path

WORKLOAD_FIELDS = ("write_bytes", "query_bytes", "archive_bytes", "network_bytes", "backup_bytes", "replica_bytes")
BYTES_PER_GB = 1_000_000_000


def normalize_prices(prices):
    """Validate a user-supplied map of USD (or stated currency) per decimal GB."""
    if prices is None:
        return None
    if not isinstance(prices, dict):
        raise ValueError("prices must be an object")
    if "prices_per_gb" in prices:
        rates = prices["prices_per_gb"]
        currency = prices.get("currency", "USD")
        unit = prices.get("unit", "GB")
    else:
        rates = prices
        currency = "USD"
        unit = "GB"
    if not isinstance(rates, dict) or not rates:
        raise ValueError("prices_per_gb must be a non-empty object")
    unknown = set(rates) - set(WORKLOAD_FIELDS)
    if unknown:
        raise ValueError("unknown price fields: " + ", ".join(sorted(unknown)))
    if not isinstance(currency, str) or not currency.strip() or not isinstance(unit, str) or not unit.strip():
        raise ValueError("currency and unit must be non-empty strings")
    normalized = {}
    for key, value in rates.items():
        try:
            value = float(value)
        except (TypeError, ValueError) as exc:
            raise ValueError(f"price for {key} must be a finite nonnegative number") from exc
        if not math.isfinite(value) or value < 0:
            raise ValueError(f"price for {key} must be a finite nonnegative number")
        normalized[key] = value
    return {"currency": currency.strip(), "unit": unit.strip(), "prices_per_gb": normalized}


def add_cost_estimate(result, prices):
    prices = normalize_prices(prices)
    if prices is None:
        return result
    workload = result.get("workload_bytes", {})
    by_category = {
        key: round(workload.get(key, 0) / BYTES_PER_GB * rate, 9)
        for key, rate in prices["prices_per_gb"].items()
    }
    result["estimated_cost"] = {
        "currency": prices["currency"],
        "unit": prices["unit"],
        "prices_per_gb": prices["prices_per_gb"],
        "by_category": by_category,
        "total": round(sum(by_category.values()), 9),
    }
    return result


def summarize(sample, prices=None):
    required = ("events", "input_bytes", "stored_bytes", "seconds")
    missing = [key for key in required if key not in sample]
    if missing:
        raise ValueError("missing benchmark fields: " + ", ".join(missing))
    events = int(sample["events"])
    seconds = float(sample["seconds"])
    if events < 1 or seconds <= 0:
        raise ValueError("events must be positive and seconds must be non-zero")
    result = {
        "events": events,
        "input_bytes": int(sample["input_bytes"]),
        "stored_bytes": int(sample["stored_bytes"]),
        "seconds": seconds,
        "events_per_second": round(events / seconds, 3),
        "input_bytes_per_event": round(int(sample["input_bytes"]) / events, 3),
        "stored_bytes_per_event": round(int(sample["stored_bytes"]) / events, 3),
        "source": "local benchmark",
    }
    workload = sample.get("workload_bytes", {})
    if workload:
        if not isinstance(workload, dict):
            raise ValueError("workload_bytes must be an object")
        unknown = set(workload) - set(WORKLOAD_FIELDS)
        if unknown:
            raise ValueError("unknown workload fields: " + ", ".join(sorted(unknown)))
        result["workload_bytes"] = {key: int(workload.get(key, 0)) for key in WORKLOAD_FIELDS}
        if any(value < 0 for value in result["workload_bytes"].values()):
            raise ValueError("workload bytes must be nonnegative")
    return add_cost_estimate(result, prices)


def aggregate(samples, prices=None):
    if not samples:
        raise ValueError("provide at least one benchmark sample")
    records = [summarize(item) for item in samples]
    events = sum(item["events"] for item in records)
    seconds = sum(item["seconds"] for item in records)
    sample = {
        "events": events,
        "input_bytes": sum(item["input_bytes"] for item in records),
        "stored_bytes": sum(item["stored_bytes"] for item in records),
        "seconds": seconds,
    }
    workload = {key: sum(item.get("workload_bytes", {}).get(key, 0) for item in records) for key in WORKLOAD_FIELDS}
    if any(workload.values()):
        sample["workload_bytes"] = workload
    result = summarize(sample, prices)
    result.update({"runs": len(records), "source": "aggregated local benchmarks"})
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("sample", type=Path)
    parser.add_argument("--aggregate", action="store_true", help="read a JSON array of benchmark samples")
    parser.add_argument("--prices", type=Path, help="JSON file with prices_per_gb and optional currency/unit")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    raw = json.loads(args.sample.read_text())
    prices = None
    if args.prices:
        prices = json.loads(args.prices.read_text())
    result = aggregate(raw, prices) if args.aggregate else summarize(raw, prices)
    encoded = json.dumps(result, indent=2, sort_keys=True) + "\n"
    if args.output:
        args.output.write_text(encoded)
    else:
        print(encoded, end="")


if __name__ == "__main__":
    main()
