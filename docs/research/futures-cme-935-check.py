#!/usr/bin/env python3
"""Check the eight 2024 ES/MES contracts against their held definition records.

Research evidence for issue #935 (docs/research/futures-cme-rules-935.org). It is
not part of Trader. It reads only the directory given as its argument, which holds
copies of, for each contract, <contract>-definition.csv and <contract>-h1.csv
(the expiry month's hourly raw file), and prints one table row per contract. It
stops at the first difference.

Run with: python3 -I docs/research/futures-cme-935-check.py <staged directory>
"""

import csv
import datetime as dt
import hashlib
import re
import sys
from decimal import Decimal
from pathlib import Path
from zoneinfo import ZoneInfo

NY = ZoneInfo("America/New_York")
UTC = dt.timezone.utc
MONTHS = {"H": 3, "M": 6, "U": 9, "Z": 12}
UNITS = {"ES": Decimal(50), "MES": Decimal(5)}

# First 12 hex digits of the SHA-256 of each definition file and of each hourly
# file, header line included.
PINNED = {
    "ESH2024": ("7ef53659d3c7", "5f150d0466ec"),
    "ESM2024": ("91aefbcde831", "2c1568f756d5"),
    "ESU2024": ("7a973568453b", "e3c12d856663"),
    "ESZ2024": ("81d2c15ee75b", "10ccf3f31963"),
    "MESH2024": ("0cf26c4d5beb", "26e297279cea"),
    "MESM2024": ("e92d8d1c7d20", "2b3bee594832"),
    "MESU2024": ("d1acad8b20bd", "df538393885f"),
    "MESZ2024": ("745890b828f7", "b5bfd99309f1"),
}


def read(path, pin):
    """Return the rows of a raw file whose digest and payload digest match."""
    data = path.read_bytes()
    digest = hashlib.sha256(data).hexdigest()[:12]
    if digest != pin:
        sys.exit(f"{path.name}: sha256 {digest}, want {pin}")
    head, body = data.split(b"\n", 1)
    recorded = re.search(rb"response_sha256=([0-9a-f]{64})", head)
    if recorded and hashlib.sha256(body).hexdigest() != recorded[1].decode():
        sys.exit(f"{path.name}: the payload does not match response_sha256")
    return list(csv.DictReader(body.decode().splitlines()))


def third_friday(year, month):
    first = dt.date(year, month, 1)
    return first + dt.timedelta(days=(4 - first.weekday()) % 7 + 14)


def instant(text):
    return dt.datetime.fromisoformat(text[:19]).replace(tzinfo=UTC)


def main(stage):
    print("| Contract | Last trade (UTC) | New York | R | R session opens (UTC) | Last h1 open (UTC) |")
    for contract, (definition_pin, hourly_pin) in PINNED.items():
        root, code, year = contract[:-5], contract[-5], int(contract[-4:])
        friday = third_friday(year, MONTHS[code])
        want = dt.datetime.combine(friday, dt.time(9, 30), NY).astimezone(UTC)
        rows = read(stage / f"{contract}-definition.csv", definition_pin)
        if not rows:
            sys.exit(f"{contract}: no definition record")
        for row in rows:
            got = (
                row["asset"],
                row["currency"],
                Decimal(row["min_price_increment"]),
                Decimal(row["unit_of_measure_qty"]),
                instant(row["expiration"]),
            )
            if got != (root, "USD", Decimal("0.25"), UNITS[root], want):
                sys.exit(f"{contract}: definition {got}, want expiry {want}")
        monday = friday - dt.timedelta(days=4)
        opens = dt.datetime.combine(monday - dt.timedelta(days=1), dt.time(18), NY)
        last_bar = instant(read(stage / f"{contract}-h1.csv", hourly_pin)[-1]["ts_event"])
        if last_bar != (want - dt.timedelta(minutes=1)).replace(minute=0):
            sys.exit(f"{contract}: last hourly bar {last_bar}, last trade {want}")
        print(
            f"| {contract} | {want:%Y-%m-%d %H:%M} | {want.astimezone(NY):%H:%M %Z} "
            f"| {monday} | {opens.astimezone(UTC):%Y-%m-%d %H:%M} | {last_bar:%Y-%m-%d %H:%M} |"
        )


if __name__ == "__main__":
    main(Path(sys.argv[1]))
