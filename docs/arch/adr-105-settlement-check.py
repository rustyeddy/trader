#!/usr/bin/env python3
"""Reproduce the settlement observations in ADR-105 from a staged directory.

Usage: python3 -I adr-105-settlement-check.py STAGE

STAGE is a directory outside the data root (ADR-105 says how to fill it), and the
script reads nothing else. For ESH2024, ESM2024, ESU2024 and ESZ2024 it holds

  <contract>-statistics.csv  a copy of the raw d1-statistics evidence file
  <contract>-d1.json         a saved GET /v1/marketdata/bars response

The evidence digest, the exported version and the exported bars are pinned below.

Rules:
- settlement rows: stat_type 3, grouped by the date of ts_ref (the trade date).
  Every row of a date must carry one price, or the script stops.
- d1 bar: trade date = New York date of available_at. A bar with
  available_at - time > 24 hours is left out.
- a match is a trade date with both. difference = abs(trade close - settlement),
  in exact decimals. The median of an even count is the mean of the middle two.
- expiry = the third Friday of the contract month. "without expiry" drops that date.
- first final received: the smallest ts_recv among a date's rows with
  stat_flags & 1, minus 00:00 UTC of ts_ref. It is this capture's record, not the
  time of first publication.
"""
import csv, datetime as dt, hashlib, json, pathlib, sys
from collections import defaultdict
from decimal import Decimal
from zoneinfo import ZoneInfo

PINS = {  # contract: (evidence sha256, d1 version, exported bars sha256)
    "ESH2024": ("49922aa5a6c2c18275db8c40b0226a382cdf546932fd065bab8e8349b01767fb",
                "20270102T030354.269805211Z-4adc098d77ff",
                "075b1309dbef3f3957964c47a7855b807240c0dc23741496b52e47c116accb68"),
    "ESM2024": ("fdca796d3a115e55b6614ca14743bd8f570de69f1e7d005cd8d970b51b99f041",
                "20270102T030354.293598026Z-3a5eb2ec5156",
                "9fbbc8cf17cc8eaefe5409b4d9dfffbca623bb926ef777157ba5c8b01ba0c72f"),
    "ESU2024": ("14907624a14b9e4a54acd8effcc892dba217edaa5379e3af72c2092679a8dd86",
                "20270102T030354.323475844Z-59a0f8b99274",
                "662beb6163b21086badf6dce7400b5e810c28a960c029443ee892e1328df6481"),
    "ESZ2024": ("7e6e9816304235fa5c86dfdbb6b9df73d31c24c500ad16d87a40d28be4c9b365",
                "20270102T030354.352894356Z-a375f91b357e",
                "d067e895ed44bfa70be966e4ebb59d2dd130c5f80574d5f5fb9469d5dcb41456"),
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


def bars_sha(bars):
    text = json.dumps(bars, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(text.encode()).hexdigest()


def main(stage):
    ny = ZoneInfo("America/New_York")
    stage = pathlib.Path(stage)
    everything, without = [], []
    for c, (evidence_sha, version, exported_sha) in PINS.items():
        evidence = stage / f"{c}-statistics.csv"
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

        page = json.loads((stage / f"{c}-d1.json").read_text())
        if (page["source"], page["instrument"], page["interval"]) != ("databento", c, "d1"):
            sys.exit(f"{c}: the export is of another series")
        if "next_cursor" in page:
            sys.exit(f"{c}: the export is not the whole range")
        if page["data"]["version"] != version or bars_sha(page["bars"]) != exported_sha:
            sys.exit(f"{c}: the exported version or bars differ")
        matched, long_bars = [], 0
        for bar in page["bars"]:
            if when(bar["available_at"]) - when(bar["time"]) > dt.timedelta(hours=24):
                long_bars += 1
                continue
            date = when(bar["available_at"]).astimezone(ny).date().isoformat()
            if date in price:
                matched.append((abs(Decimal(bar["trade"]["close"]) - price[date]), c, date))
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
