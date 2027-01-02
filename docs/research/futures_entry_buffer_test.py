"""Tests of futures_entry_buffer.py, on made-up bars only.

Run: python3 -I docs/research/futures_entry_buffer_test.py
"""
import contextlib
import datetime as dt
import importlib.util
import io
import json
import pathlib
import sys
import tempfile
import unittest
from decimal import Decimal as D
from fractions import Fraction
from unittest import mock

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location(
    "feb", pathlib.Path(__file__).with_name("futures_entry_buffer.py"))
feb = importlib.util.module_from_spec(spec)
spec.loader.exec_module(feb)


def bar(time, available, open_="100.00", close="100.00"):
    return {"time": time, "available_at": available, "trade": {"open": open_, "close": close}}


def hourly(day, hour, open_="100.00", close="100.00"):
    start = dt.datetime.fromisoformat(f"{day}T{hour:02d}:00:00+00:00")
    return bar(start.isoformat(), (start + dt.timedelta(hours=1)).isoformat(), open_, close)


class TradeDate(unittest.TestCase):
    def test_hourly_turns_at_18_new_york(self):
        self.assertEqual(feb.trade_date(hourly("2024-07-01", 21), "h1"), dt.date(2024, 7, 1))
        self.assertEqual(feb.trade_date(hourly("2024-07-01", 22), "h1"), dt.date(2024, 7, 2))

    def test_daily_is_the_date_it_is_available(self):
        b = bar("2024-07-01T22:00:00Z", "2024-07-02T21:00:00Z")
        self.assertEqual(feb.trade_date(b, "d1"), dt.date(2024, 7, 2))


class Segment(unittest.TestCase):
    def test_kinds(self):
        cases = [
            ("h1", "2024-07-01T15:00:00Z", "2024-07-01T15:00:00Z", "contiguous"),
            ("h1", "2024-07-01T21:00:00Z", "2024-07-01T22:00:00Z", "daily-break"),
            ("d1", "2024-07-01T21:00:00Z", "2024-07-01T22:00:00Z", "daily-break"),
            ("h1", "2024-07-05T21:00:00Z", "2024-07-07T22:00:00Z", "weekend"),
            ("h1", "2024-07-03T17:00:00Z", "2024-07-03T22:00:00Z", "holiday-or-early-close"),
        ]
        for interval, end, start, want in cases:
            with self.subTest(end=end, start=start):
                got = feb.segment({"available_at": end}, {"time": start}, interval)
                self.assertEqual(got, want)


class Observations(unittest.TestCase):
    def test_move_is_exact_next_open_less_close(self):
        bars = [hourly("2024-07-01", 13, close="100.25"), hourly("2024-07-01", 14, "99.50")]
        obs, left = feb.observations("ESU2024", "h1", bars, [])
        self.assertEqual((obs[0]["move"], obs[0]["sample"], obs[0]["active"], left),
                         (D("-0.75"), "validation", True, 0))

    def test_nothing_fills_from_the_roll_date(self):
        bars = [hourly("2024-09-13", 20), hourly("2024-09-15", 22)]
        self.assertEqual(feb.observations("ESU2024", "h1", bars, []), ([], 0))

    def test_active_needs_both_bars_from_the_previous_roll(self):
        for name, bars, want in [
                ("both before", [hourly("2024-06-10", 13), hourly("2024-06-10", 14)], False),
                ("decision before", [hourly("2024-06-14", 20), hourly("2024-06-16", 22)], False),
                ("both from", [hourly("2024-06-16", 22), hourly("2024-06-16", 23)], True)]:
            with self.subTest(name):
                obs, _ = feb.observations("ESU2024", "h1", bars, [])
                self.assertEqual(obs[0]["active"], want)

    def test_start_boundary(self):
        for name, bars, want in [
                ("before", [hourly("2024-06-14", 19), hourly("2024-06-14", 20)], "calibration"),
                ("decision opens at start",
                 [hourly("2024-06-16", 22), hourly("2024-06-16", 23)], "validation"),
                ("fill available at start",
                 [hourly("2024-06-16", 20), hourly("2024-06-16", 21)], "straddle"),
                ("spans start", [hourly("2024-06-14", 20), hourly("2024-06-16", 22)], "straddle")]:
            with self.subTest(name):
                obs, _ = feb.observations("ESU2024", "h1", bars, [])
                self.assertEqual(obs[0]["sample"], want)

    def test_unexplained_gap_is_left_out(self):
        bars = [hourly("2024-07-01", 13), hourly("2024-07-01", 15), hourly("2024-07-01", 16)]
        gap = {"kind": "unexplained", "start": "2024-07-01T14:00:00Z", "end": "2024-07-01T15:00:00Z"}
        obs, left = feb.observations("ESU2024", "h1", bars, [gap])
        self.assertEqual((len(obs), left), (1, 1))

    def test_missing_daily_trade_date_is_left_out(self):
        bars = [bar("2024-09-01T22:00:00Z", "2024-09-02T21:00:00Z"),
                bar("2024-09-03T22:00:00Z", "2024-09-04T21:00:00Z")]
        self.assertEqual(feb.observations("ESZ2024", "d1", bars, []), ([], 1))

    def test_disorder_is_refused(self):
        with self.assertRaises(ValueError):
            feb.observations("ESU2024", "h1", [hourly("2024-07-01", 14), hourly("2024-07-01", 13)], [])


class Rule(unittest.TestCase):
    def test_a_fill_at_the_bound_is_accepted(self):
        self.assertEqual(feb.rejected([D("1.00"), D("-1.00"), D("1.25")], D("1.00")), (1, 0))

    def test_candidate_takes_the_worse_side(self):
        moves = [D("0.25")] * 98 + [D("-2.00"), D("-3.00")]
        self.assertEqual(feb.candidate(moves, Fraction(1, 100)), D("2.00"))
        self.assertEqual(feb.candidate(moves, Fraction(0)), D("3.00"))
        self.assertEqual(feb.candidate(moves, Fraction(5, 100)), D("0.25"))

    def test_small_sample_allows_no_exceedance(self):
        self.assertEqual(feb.candidate([D("0.25"), D("5.00")], Fraction(1, 100)), D("5.00"))

    def test_candidate_rounds_up_to_the_tick_and_needs_data(self):
        self.assertEqual(feb.candidate([D("0.30")], Fraction(0)), D("0.50"))
        self.assertEqual(feb.candidate([D("-0.25")], Fraction(1)), D("0"))
        self.assertIsNone(feb.candidate([], Fraction(0)))

    def test_quantile(self):
        values = [D(i) for i in range(1, 101)]
        self.assertEqual(feb.quantile(values, 99), D(99))
        self.assertEqual(feb.quantile([D(1), D(2)], 50), D(1))
        self.assertIsNone(feb.quantile([], 50))

    def test_points_has_no_negative_zero(self):
        self.assertEqual(feb.points(D("-0.00")), "0.00")
        self.assertEqual(feb.points(D("1.25000")), "1.25")
        self.assertEqual(feb.points(None), "-")

    def test_rate_rounds_down(self):
        self.assertEqual(feb.rate(2, 3), "2 (66.66%)")


def page(contract="ESH2024", bars=None):
    bars = bars if bars is not None else [hourly("2024-01-02", 14)]
    return {"source": "databento", "instrument": contract, "interval": "h1",
            "data": {"version": "v"}, "bars": bars, "coverage": {"gaps": []}}


class Check(unittest.TestCase):
    def test_pin(self):
        p = page()
        gap = {"kind": "unexplained", "start": "2024-01-02T10:00:00Z",
               "end": "2024-01-02T11:00:00Z", "bars": 1}
        p = {**p, "coverage": {"gaps": [gap]}}
        pin = ("v", 1, feb.digest(p["bars"]), feb.digest([gap]))
        feb.check("ESH2024", "h1", p, pin)
        for name, bad, want in [
                ("series", page("ESM2024"), pin),
                ("truncated", {**p, "next_cursor": "x"}, pin),
                ("gap removed", {**p, "coverage": {"gaps": []}}, pin),
                ("gap kind", {**p, "coverage": {"gaps": [{**gap, "kind": "known_hole"}]}}, pin),
                ("gap end", {**p, "coverage": {"gaps": [{**gap, "end": gap["start"]}]}}, pin),
                ("changed", {**p, "bars": [hourly("2024-01-02", 14, "101.00")]}, pin),
                ("unpinned", p, None)]:
            with self.subTest(name), self.assertRaises(ValueError):
                feb.check("ESH2024", "h1", bad, want)


class ExportAndReport(unittest.TestCase):
    def test_export_asks_for_every_series(self):
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(feb.urllib.request, "urlopen",
                                  side_effect=lambda *a, **k: io.BytesIO(b"{}")) as get:
            feb.main(["export", tmp, "http://127.0.0.1:1/"])
            self.assertEqual(get.call_count, 16)
            self.assertEqual(len(list(pathlib.Path(tmp).iterdir())), 16)

    def test_report_prints_aggregates_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            pins = {}
            for contract, interval in feb.series():
                month = contract[-5]
                first = feb.PREVIOUS_ROLL[month] + dt.timedelta(days=1)
                bars = [hourly(first.isoformat(), h, "4321.25", "4321.25") for h in range(10, 20)]
                p = {**page(contract, bars), "interval": interval}
                if interval == "d1":
                    days = [first + dt.timedelta(days=d) for d in range(0, 3)]
                    p["bars"] = [bar(f"{d}T00:00:00+00:00", f"{d}T21:00:00+00:00") for d in days]
                (pathlib.Path(tmp) / f"{contract}-{interval}.json").write_text(json.dumps(p))
                pins[contract, interval] = ("v", len(p["bars"]), feb.digest(p["bars"]), feb.digest([]))
            out = io.StringIO()
            with mock.patch.object(feb, "PINS", pins), contextlib.redirect_stdout(out):
                feb.main(["report", tmp])
            self.assertIn("Walk-forward", out.getvalue())
            self.assertNotIn("4321", out.getvalue())

    def test_usage(self):
        with self.assertRaises(SystemExit):
            feb.main([])


if __name__ == "__main__":
    unittest.main()
