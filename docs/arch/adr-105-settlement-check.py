#!/usr/bin/env python3
"""Reproduce the settlement observations in ADR-105. Reads only; writes nothing.

Usage: python3 -I adr-105-settlement-check.py DATABENTO_DIR   (e.g. /srv/data/databento)

Inputs, for ESH2024, ESM2024, ESU2024 and ESZ2024: the raw d1-statistics evidence
file (SHA-256 pinned below) and the d1 version pinned below, each of whose files
must match its manifest.

Rules:
- settlement rows: stat_type 3, grouped by the date of ts_ref (the trade date).
  Every row of a date must carry one price, or the script stops.
- d1 bar: trade date = New York date of available_at. A bar with
  available_at - time > 24 hours is left out.
- a match is a trade date with both. difference = abs(trade_c - settlement),
  in exact decimals. The median of an even count is the mean of the middle two.
- expiry = the third Friday of the contract month. "without expiry" drops that date.
- first final received: the smallest ts_recv among a date's rows with
  stat_flags & 1, minus 00:00 UTC of ts_ref. It is this capture's record, not the
  time of first publication.
"""
import csv, datetime as dt, glob, hashlib, json, pathlib, sys
from collections import defaultdict
from decimal import Decimal
from zoneinfo import ZoneInfo

PINS = {  # contract: (evidence sha256, d1 version)
    "ESH2024": ("49922aa5a6c2c18275db8c40b0226a382cdf546932fd065bab8e8349b01767fb",
                "20270102T030354.269805211Z-4adc098d77ff"),
    "ESM2024": ("fdca796d3a115e55b6614ca14743bd8f570de69f1e7d005cd8d970b51b99f041",
                "20270102T030354.293598026Z-3a5eb2ec5156"),
    "ESU2024": ("14907624a14b9e4a54acd8effcc892dba217edaa5379e3af72c2092679a8dd86",
                "20270102T030354.323475844Z-59a0f8b99274"),
    "ESZ2024": ("7e6e9816304235fa5c86dfdbb6b9df73d31c24c500ad16d87a40d28be4c9b365",
                "20270102T030354.352894356Z-a375f91b357e"),
}
EXPIRY = {"ESH2024": "2024-03-15", "ESM2024": "2024-06-21",
          "ESU2024": "2024-09-20", "ESZ2024": "2024-12-20"}


def sha(path):
    return hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest()


def rows(path):
    with open(path, newline="") as f:
        return list(csv.DictReader(line for line in f if not line.startswith("#")))


def when(s):  # to the second; nanoseconds do not affect any figure here
    return dt.datetime.fromisoformat(s[:19] + "+00:00")


def median(v):
    v = sorted(v)
    return (v[(len(v) - 1) // 2] + v[len(v) // 2]) / 2


def report(label, sample):
    diffs = [d for d, _, _ in sample]
    big, contract, date = max(sample)
    print(f"{label}: n={len(diffs)} median={median(diffs):.3f} equal={diffs.count(0)} "
          f"max={big:.2f} ({contract} {date})")


def main(root):
    ny = ZoneInfo("America/New_York")
    everything, without = [], []
    for c, (evidence_sha, version) in PINS.items():
        [evidence] = glob.glob(f"{root}/raw/{c}/*/*/*-d1-statistics.csv")
        if sha(evidence) != evidence_sha:
            sys.exit(f"{c}: evidence digest differs")
        stats = defaultdict(list)
        for r in rows(evidence):
            if r["stat_type"] == "3":
                stats[r["ts_ref"][:10]].append(r)
        price = {}
        for date, rs in stats.items():
            values = {Decimal(r["price"]) for r in rs}
            if len(values) != 1:
                sys.exit(f"{c} {date}: more than one settlement price")
            price[date] = values.pop()

        folder = pathlib.Path(root, "versions", c, "d1", version)
        manifest = json.loads((folder / "manifest.json").read_text())
        matched, long_bars = [], 0
        for name, digest in sorted(manifest["files"].items()):
            if "sha256:" + sha(folder / name) != digest:
                sys.exit(f"{c} {name}: digest differs from the manifest")
            for bar in rows(folder / name):
                if when(bar["available_at"]) - when(bar["time"]) > dt.timedelta(hours=24):
                    long_bars += 1
                    continue
                date = when(bar["available_at"]).astimezone(ny).date().isoformat()
                if date in price:
                    matched.append((abs(Decimal(bar["trade_c"]) - price[date]), c, date))
        kept = [m for m in matched if m[2] != EXPIRY[c]]
        everything += matched
        without += kept

        final, no_final = {}, []
        for date, rs in sorted(stats.items()):
            times = [when(r["ts_recv"]) for r in rs if int(r["stat_flags"]) & 1]
            if times:
                final[date] = (min(times) - when(date + "T00:00:00")).total_seconds() / 3600
            else:
                no_final.append(date)
        off_tick = [d for d, p in sorted(price.items()) if p % Decimal("0.25")]
        print(f"{c}: settlement dates={len(price)} bars over 24h left out={long_bars}")
        report("  without expiry", kept)
        report("  with expiry", matched)
        print(f"  first final received, hours: {min(final.values()):.1f} to {max(final.values()):.1f}")
        print(f"  no final flag: {' '.join(no_final)}")
        print(f"  price off the 0.25 tick: {' '.join(off_tick)}")
    report("all, without expiry", without)
    report("all, with expiry", everything)


if __name__ == "__main__":
    main(sys.argv[1])
