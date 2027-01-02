#!/usr/bin/env python3
"""Measure ES and MES next-bar opening moves for the entry buffer (#939).

Usage:
  python3 -I futures_entry_buffer.py export STAGE URL
  python3 -I futures_entry_buffer.py report STAGE

STAGE is a directory outside the data root and outside the repository: it holds
paid data and is never committed. URL is a `trader serve` without --manage-data,
the only source read. `report` reads STAGE only, checks it against PINS and
prints aggregates; it prints no bar, price or time of an observation.

The rule. It was first committed before any result was computed (6cd2dec); the
active sample, START and the gap pin were changed after review of #945.

- An observation is a pair of consecutive observed bars of one contract: the
  decision bar's close (the sizing price) and the next bar's open (the fill).
  move = open - close. No pair joins two contracts.
- A long is adverse by move, a short by -move. A fill exactly at the bound is
  accepted, so a buffer b exceeds for a long when move > b, a short when -move > b.
- R is the Monday of the third Friday's week. The fill bar's trade date is before
  R: ADR-105 opens nothing from R. The "active" sample (primary) also needs BOTH
  bars' trade dates on or after the previous quarter's R (ADR-104's active
  contract). The "dated" sample (alternate) has no such start: it adds each
  contract's weeks before it is active.
- A pair that spans a gap the server reports as unexplained, or a missing trade
  date, is left out and counted.
- START is the 18:00 New York opening of the June contracts' R. Calibration: the
  fill bar available before START. Validation: the decision bar opening at or
  after START. Any other pair is in neither.
- The candidate for a target rate is the smallest multiple of the tick whose
  exceedance rate is at most the target for longs and for shorts separately.
- Arithmetic is exact (Decimal, Fraction, integers).
- Inputs are pinned: version, bar count, bar digest and the digest of the
  coverage gaps, which decide the pairs left out.
"""
import datetime as dt
import hashlib
import json
import pathlib
import sys
import urllib.request
from collections import Counter
from decimal import Decimal
from fractions import Fraction
from zoneinfo import ZoneInfo

NY = ZoneInfo("America/New_York")
TICK = Decimal("0.25")
START = dt.datetime(2024, 6, 16, 22, tzinfo=dt.timezone.utc)
TARGETS = (("5%", Fraction(5, 100)), ("1%", Fraction(1, 100)), ("max", Fraction(0)))
MONTHS = ("H", "M", "U", "Z")
ROOTS = ("ES", "MES")
INTERVALS = ("h1", "d1")
MULTIPLIER = {"ES": 50, "MES": 5}
# R of each 2024 contract, and of the one before ESH2024 (ADR-104).
ROLL = {"H": dt.date(2024, 3, 11), "M": dt.date(2024, 6, 17),
        "U": dt.date(2024, 9, 16), "Z": dt.date(2024, 12, 16)}
PREVIOUS_ROLL = {"H": dt.date(2023, 12, 11), "M": ROLL["H"], "U": ROLL["M"], "Z": ROLL["U"]}
# Trade dates a series lacks although the server's d1 coverage lists no gap
# (docs/futures-inventory.org).
MISSING_DATES = {("ESZ2024", "d1"): (dt.date(2024, 9, 3),)}
PINS = {  # (contract, interval): (version, bar count, bars SHA-256, coverage gaps SHA-256)
    ("ESH2024", "h1"): ("20270102T014944.219895775Z-4adc098d77ff", 1687,
        "f37868d37604ecdffdd6a70ad5e180fed69a4a60c6c864bfe1c2e624a11e2498",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESH2024", "d1"): ("20270102T030354.269805211Z-4adc098d77ff", 72,
        "075b1309dbef3f3957964c47a7855b807240c0dc23741496b52e47c116accb68",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESM2024", "h1"): ("20270102T014944.262163938Z-3a5eb2ec5156", 1825,
        "e5cb6dfe57987c05d84503f7f37a8bf9e212c4d175c16d72eb228adf5ba62b9f",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESM2024", "d1"): ("20270102T030354.293598026Z-3a5eb2ec5156", 78,
        "9fbbc8cf17cc8eaefe5409b4d9dfffbca623bb926ef777157ba5c8b01ba0c72f",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESU2024", "h1"): ("20270102T030347.879272241Z-59a0f8b99274", 1818,
        "71a3c63dd7b33e21da39fa8785cfc28ef5598d2dbe6ec50918ba56c657b5c578",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESU2024", "d1"): ("20270102T030354.323475844Z-59a0f8b99274", 77,
        "662beb6163b21086badf6dce7400b5e810c28a960c029443ee892e1328df6481",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("ESZ2024", "h1"): ("20270102T030354.090948784Z-a375f91b357e", 1821,
        "034618647f60abde87975b6a82fdc7cfc4c92bd655c1399b24129fa6141cfefc",
        "179c0e56331150df23f0e6e7e20fbec103697e3089d080514d4e8522bfd08cf4"),
    ("ESZ2024", "d1"): ("20270102T030354.352894356Z-a375f91b357e", 77,
        "d067e895ed44bfa70be966e4ebb59d2dd130c5f80574d5f5fb9469d5dcb41456",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESH2024", "h1"): ("20270102T014944.309121656Z-1d010f2980e5", 1687,
        "76db53e438351ee8f9bd1ed33b96019880c68fd6a97c21734228b9405ef570b5",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESH2024", "d1"): ("20270102T030354.381011941Z-1d010f2980e5", 72,
        "8e0f55fb30cc6a1eac54c182358c858f9f928b08db2863293b53b2e17bd08661",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESM2024", "h1"): ("20270102T014944.351698455Z-ba66e5538efa", 1825,
        "23c676ea2734e4af602cec1e81f7aabe765d33b11c9ec142d63150ba3fbb0948",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESM2024", "d1"): ("20270102T030354.410594941Z-ba66e5538efa", 78,
        "961de54244133dcc4ad19f5bcb0177973608199d29ef5074b936ceb33c77300b",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESU2024", "h1"): ("20270102T030354.149375414Z-5b05fd97db07", 1818,
        "de04bedadb59919d3334d505fe95915be82bff3a9b34a6110a098bbbf99d8e7a",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESU2024", "d1"): ("20270102T030354.439926428Z-5b05fd97db07", 77,
        "c9ba995aa74063a0ad05fa93231fed4b954b2af7ad7e5c95e90cb13512eb155d",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESZ2024", "h1"): ("20270102T030354.211547903Z-798148527d96", 1822,
        "93a1a9d00e1ebd969cc0bb03ab7396d76a181cdf10107e01f24a8899553533cd",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
    ("MESZ2024", "d1"): ("20270102T030354.465058936Z-798148527d96", 78,
        "4f34151cdfff985537e7eb8cf25af92dd05aa287fe4482ba550439fd36f80389",
        "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"),
}


def contracts(root):
    return [f"{root}{m}2024" for m in MONTHS]


def series():
    return [(c, i) for r in ROOTS for c in contracts(r) for i in INTERVALS]


def when(text):
    return dt.datetime.fromisoformat(text.replace("Z", "+00:00"))


def trade_date(bar, interval):
    """An h1 bar's trade date turns at 18:00 New York; a d1 bar's is the New York
    date it becomes available."""
    if interval == "h1":
        return (when(bar["time"]).astimezone(NY) + dt.timedelta(hours=6)).date()
    return when(bar["available_at"]).astimezone(NY).date()


def segment(decision, fill, interval):
    """Name the break between the decision bar's close and the fill bar's open."""
    end, start = when(decision["available_at"]), when(fill["time"])
    end_ny, start_ny = end.astimezone(NY), start.astimezone(NY)
    if interval == "h1" and start == end:
        return "contiguous"
    day = end_ny.date()
    while day <= start_ny.date():
        if day.weekday() == 5:
            return "weekend"
        day += dt.timedelta(days=1)
    if start - end == dt.timedelta(hours=1) and end_ny.hour == 17:
        return "daily-break"
    return "holiday-or-early-close"


def observations(contract, interval, bars, gaps):
    """Return the contract's observations and the number left out for missing data."""
    month = contract[-5]
    holes = [(when(g["start"]), when(g["end"])) for g in gaps if g["kind"] == "unexplained"]
    missing = MISSING_DATES.get((contract, interval), ())
    out, excluded = [], 0
    for decision, fill in zip(bars, bars[1:]):
        date = trade_date(fill, interval)
        if date >= ROLL[month]:
            continue
        end, start = when(decision["available_at"]), when(fill["time"])
        if start < end:
            raise ValueError(f"{contract} {interval}: bars overlap or are out of order")
        if (any(a < start and b > end for a, b in holes)
                or any(trade_date(decision, interval) < m < date for m in missing)):
            excluded += 1
            continue
        if when(fill["available_at"]) < START:
            sample = "calibration"
        elif when(decision["time"]) >= START:
            sample = "validation"
        else:
            sample = "straddle"
        out.append({
            "contract": contract,
            "sample": sample,
            "active": min(trade_date(decision, interval), date) >= PREVIOUS_ROLL[month],
            "segment": segment(decision, fill, interval),
            "move": Decimal(fill["trade"]["open"]) - Decimal(decision["trade"]["close"]),
        })
    return out, excluded


def rejected(moves, buffer):
    """Count the long and short entries a buffer rejects."""
    return sum(m > buffer for m in moves), sum(-m > buffer for m in moves)


def candidate(moves, target):
    """The smallest tick multiple whose rejection rate is at most target for both
    sides. None for no observations."""
    if not moves:
        return None
    allowed = target.numerator * len(moves) // target.denominator
    need = Decimal(0)
    for side in (1, -1):
        adverse = sorted((max(side * m, Decimal(0)) for m in moves), reverse=True)
        if allowed < len(adverse):
            need = max(need, adverse[allowed])
    return (need / TICK).to_integral_value(rounding="ROUND_CEILING") * TICK


def quantile(values, percent):
    """Nearest rank: the smallest value with at least percent% at or below it."""
    if not values:
        return None
    rank = max(1, -(-percent * len(values) // 100))
    return sorted(values)[rank - 1]


def digest(value):
    text = json.dumps(value, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(text.encode()).hexdigest()


def check(contract, interval, page, pin):
    where = f"{contract} {interval}"
    if (page["source"], page["instrument"], page["interval"]) != ("databento", contract, interval):
        raise ValueError(f"{where}: the export is of another series")
    if "next_cursor" in page:
        raise ValueError(f"{where}: the export is not the whole range")
    got = (page["data"]["version"], len(page["bars"]), digest(page["bars"]),
           digest(page["coverage"]["gaps"]))
    if got != pin:
        raise ValueError(f"{where}: the exported version, bars or gaps differ from the pin: {got}")


def export(stage, url):
    for contract, interval in series():
        query = (f"source=databento&instrument={contract}&interval={interval}"
                 "&from=2023-11-01T00:00:00Z&to=2025-01-01T00:00:00Z&limit=10000")
        with urllib.request.urlopen(f"{url}/v1/marketdata/bars?{query}", timeout=60) as r:
            (stage / f"{contract}-{interval}.json").write_bytes(r.read())


def load(stage):
    pages = {}
    for contract, interval in series():
        page = json.loads((stage / f"{contract}-{interval}.json").read_text())
        check(contract, interval, page, PINS.get((contract, interval)))
        pages[contract, interval] = page
    return pages


def rate(count, n):
    """An exceedance count as "count (p.pp%)", the percentage truncated."""
    hundredths = count * 10000 // n
    return f"{count} ({hundredths // 100}.{hundredths % 100:02d}%)"


def points(value):
    """A price distance to two decimals, without a negative zero; "-" for none."""
    if value is None:
        return "-"
    return f"{value + 0:.2f}"


def table(header, rows):
    out = ["| " + " | ".join(header) + " |", "|" + "+".join("---" for _ in header) + "|"]
    out += ["| " + " | ".join(str(v) for v in row) + " |" for row in rows]
    print("\n".join(out), end="\n\n")


def report(stage):
    pages = load(stage)
    print("** Series read\n")
    table(("Contract", "Interval", "Version", "Bars", "Bars SHA-256 (first 12)",
           "First trade date", "Last trade date", "Unexplained gaps"),
          [(c, i, p["data"]["version"], len(p["bars"]), digest(p["bars"])[:12],
            trade_date(p["bars"][0], i), trade_date(p["bars"][-1], i),
            sum(g["bars"] for g in p["coverage"]["gaps"] if g["kind"] == "unexplained"))
           for (c, i), p in pages.items()])

    data, excluded = {}, Counter()
    for (contract, interval), page in pages.items():
        root = contract[:-5]
        obs, left = observations(contract, interval, page["bars"], page["coverage"]["gaps"])
        data.setdefault((root, interval), []).extend(obs)
        excluded[root, interval] += left

    def moves(key, sample=None, active=True, seg=None, month=None):
        return [o["move"] for o in data[key]
                if (sample is None or o["sample"] == sample)
                and (not active or o["active"])
                and (seg is None or o["segment"] == seg)
                and (month is None or o["contract"][-5] in month)]

    print("** Samples\n")
    table(("Root", "Interval", "Active: calibration", "Active: validation",
           "Dated: calibration", "Dated: validation", "Left out: missing data"),
          [(r, i, len(moves((r, i), "calibration")), len(moves((r, i), "validation")),
            len(moves((r, i), "calibration", False)), len(moves((r, i), "validation", False)),
            excluded[r, i]) for r, i in data])

    print("** Distributions (active, whole year, points; two sides per pair)\n")
    rows = []
    for key in data:
        for seg in (None, "contiguous", "daily-break", "weekend", "holiday-or-early-close"):
            m = moves(key, seg=seg)
            if len(m) < 5:  # too few to summarise without showing single observations
                if m:
                    rows.append((*key, seg, len(m)) + ("-",) * 8)
                continue
            both = [max(s * v, Decimal(0)) for v in m for s in (1, -1)]
            positive = [v for v in both if v > 0]
            rows.append((*key, seg or "every", len(m),
                         *(points(quantile(both, p)) for p in (50, 95, 99)), points(max(both)),
                         len(positive), *(points(quantile(positive, p)) for p in (50, 95, 99))))
    table(("Root", "Interval", "Segment", "Pairs", "Side p50", "Side p95", "Side p99", "Max",
           "Adverse n", "Adverse p50", "Adverse p95", "Adverse p99"), rows)

    for active, label in ((True, "active"), (False, "dated")):
        print(f"** Candidates calibrated before START ({label} sample)\n")
        rows = []
        for key in data:
            cal, val = moves(key, "calibration", active), moves(key, "validation", active)
            for name, target in TARGETS:
                b = candidate(cal, target)
                cl, cs = rejected(cal, b)
                vl, vs = rejected(val, b)
                rows.append((*key, name, b, len(cal), rate(cl, len(cal)), rate(cs, len(cal)),
                             len(val), rate(vl, len(val)), rate(vs, len(val))))
        table(("Root", "Interval", "Target", "Buffer", "Cal n", "Cal long exc.",
               "Cal short exc.", "Val n", "Val long exc.", "Val short exc."), rows)

    print("** Walk-forward folds (active; 1% and max targets)\n")
    rows = []
    for key in data:
        for train, test in (("H", "M"), ("HM", "U"), ("HMU", "Z")):
            cal, val = moves(key, month=train), moves(key, month=test)
            for name, target in TARGETS[1:]:
                b = candidate(cal, target)
                vl, vs = rejected(val, b)
                rows.append((*key, train, test, name, b, len(cal), len(val),
                             rate(vl, len(val)), rate(vs, len(val))))
    table(("Root", "Interval", "Train", "Test", "Target", "Buffer", "Train n", "Test n",
           "Test long exc.", "Test short exc."), rows)

    print("** Exceedances by segment (active, whole year; both sides pooled, out of 2 x pairs)\n")
    rows = []
    for key in data:
        for name, target in TARGETS:
            b = candidate(moves(key, "calibration"), target)
            cells = []
            for seg in ("contiguous", "daily-break", "weekend", "holiday-or-early-close"):
                m = moves(key, seg=seg)
                cells.append(f"{sum(rejected(m, b))}/{2 * len(m)}" if len(m) >= 5 else "-")
            rows.append((*key, name, b, *cells))
    table(("Root", "Interval", "Target", "Buffer", "Contiguous", "Daily break", "Weekend",
           "Holiday/early"), rows)

    print("** Sizing at 1% risk of 100,000 USD, risk limit only (no caps)\n"
          "\nEach cell: whole contracts without -> with the buffer; in brackets the ratio\n"
          "stop / (stop + buffer) of the unrounded sizes, not of the risk used.\n")
    rows = []
    for root, interval in data:
        for name, target in TARGETS:
            b = candidate(moves((root, interval), "calibration"), target)
            cells = []
            for stop in (10, 25, 50, 100):
                plain, buffered = (int(Fraction(1000) // Fraction(d * MULTIPLIER[root]))
                                   for d in (stop, stop + b))
                share = int(Fraction(stop) / Fraction(stop + b) * 1000)
                cells.append(f"{plain} -> {buffered} ({share // 10}.{share % 10}%)")
            rows.append((root, interval, name, b, *cells))
    table(("Root", "Interval", "Target", "Buffer", "Stop 10", "Stop 25", "Stop 50",
           "Stop 100"), rows)


def main(argv):
    if len(argv) == 3 and argv[0] == "export":
        export(pathlib.Path(argv[1]), argv[2].rstrip("/"))
    elif len(argv) == 2 and argv[0] == "report":
        report(pathlib.Path(argv[1]))
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
