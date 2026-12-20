package marketdata

import (
	"math"
	"sort"
	"time"
)

// A spread shift is a lasting change in how wide a quote's bid-ask spread is, such
// as the one OANDA made on 2026-12-06 (EURUSD from about 1.65 to 0.05 pips,
// #834). It is a fact about the data to tell a reader of it, never a reason to
// refuse, drop or change a bar (ADR-090): SpreadShifts only reports.
//
// The rule is deliberately plain. The spread of a bar is its close ask minus its
// close bid, as a fraction of its close mid, so a change of price level is not one.
// The bars with both sides, in order, are cut into blocks of consecutive bars (a day of bars for an intraday series, a week of sessions for a
// daily one) and each block is summarized by the median of its spreads, which
// ignores the few very wide bars (the rollover and the Sunday open) that a day
// holds, and which repeats from one day to the next because every block holds
// the same hours. A block is compared with the baseline, the median of the block
// medians before it, and it is a shift when SpreadShiftRun blocks in a row are at
// least SpreadShiftFactor times wider than the baseline, or at most that fraction
// of it. The baseline then restarts from the shifted blocks, so one lasting shift
// is reported once, and the next change is judged against the new normal.
const (
	// SpreadShiftFactor is how many times wider or narrower than the baseline a
	// block median must be: a block counts only at 3x or more, or at a third or less.
	// The ordinary range of weekly spread medians of the majors in 2007-2025 is far
	// inside it; the 2026 shift was a factor of 10 to 30. Counted on real
	// OANDA h1 history from 2007, a factor of 3 for five days raises no false alarm
	// on EURUSD, GBPUSD, AUDUSD, USDCAD, GBPNZD; at 2 for three days the crises of
	// 2008 and 2020 do (see the Users Guide, spread shifts).
	SpreadShiftFactor = 3.0
	// SpreadShiftRun is how many consecutive blocks must agree: a single odd day
	// (a flash crash, a holiday) is not a shift.
	SpreadShiftRun = 5
	// spreadBaselineMin and spreadBaselineMax are the fewest and the most blocks
	// the baseline is the median of. With fewer, nothing is said: the history is
	// too short to judge.
	spreadBaselineMin = 5
	spreadBaselineMax = 10
	// spreadFloor is the least baseline a widening is judged against, as a fraction
	// of the price: about a tenth of a pip on a major. A spread that has fallen to
	// nothing (OANDA's close spread is often exactly zero in the new regime) can
	// then be seen to widen again; a narrowing is judged against the real baseline,
	// so a change between two spreads this small is never a shift.
	spreadFloor = 1e-5
)

// SpreadShift is one lasting change in an instrument's spread.
type SpreadShift struct {
	// Time is when the bar the shift is first seen at opens, UTC.
	Time time.Time
	// Before is the median spread of the baseline blocks and After the median of
	// the blocks that shifted, as a fraction of the price (the close ask minus bid over the mid).
	Before, After float64
	// Ratio is After / Before: below 1 for a narrower spread, above 1 for a wider.
	// A Before under spreadFloor counts as spreadFloor, so it is never infinite.
	Ratio float64
}

// SpreadShifts reports each lasting spread shift in bars, which are in time
// order, in the order they occurred (see the rule above). A bar without both a
// bid and an ask (a trade-price bar) is not part of it. None is reported when
// there is too little history to judge, or when the baseline spread is zero.
// It is pure: the bars are not changed.
func SpreadShifts(bars []Bar) []SpreadShift {
	var times []time.Time
	var spreads []float64
	for _, b := range bars {
		if b.Bid.IsZero() || b.Ask.IsZero() {
			continue
		}
		d, err := b.Ask.Close.Sub(b.Bid.Close)
		mid := b.Mid.Close.Float64()
		if err != nil || mid <= 0 {
			continue
		}
		times = append(times, b.Time)
		spreads = append(spreads, d.Float64()/mid)
	}
	n := spreadBlockSize(times)
	if n == 0 || len(spreads) < n*(spreadBaselineMin+SpreadShiftRun) {
		return nil
	}
	var meds []float64
	for i := 0; i+n <= len(spreads); i += n {
		meds = append(meds, median(spreads[i:i+n]))
	}

	var shifts []SpreadShift
	base := []float64{} // the block medians the baseline is the median of
	for i := 0; i < len(meds); i++ {
		if len(base) < spreadBaselineMin || i+SpreadShiftRun > len(meds) {
			base = append(base, meds[i])
			continue
		}
		recent := base
		if len(recent) > spreadBaselineMax {
			recent = recent[len(recent)-spreadBaselineMax:]
		}
		before := median(recent)
		floored := max(before, spreadFloor)
		run := meds[i : i+SpreadShiftRun]
		up, down := true, true
		for _, m := range run {
			up = up && m >= floored*SpreadShiftFactor
			down = down && before >= spreadFloor && m*SpreadShiftFactor <= before
		}
		if !up && !down {
			base = append(base, meds[i])
			continue
		}
		after := median(run)
		shifts = append(shifts, SpreadShift{
			Time: spreadShiftTime(times, spreads, n, i, floored, after), Before: before, After: after, Ratio: after / floored})
		base = append([]float64(nil), run...)
		i += SpreadShiftRun - 1
	}
	return shifts
}

// spreadShiftTime refines the start of the block a shift is first seen at to the
// bar the change began at: the first bar from the start of the block before it
// from which the next few bars' median is past the geometric mean of the two
// levels, in the direction of the shift.
func spreadShiftTime(times []time.Time, spreads []float64, n, block int, before, after float64) time.Time {
	start := block * n
	mid := geoMean(before, after)
	w := max(3, n/4)
	from := max(0, start-n)
	for j := from; j+w <= start+n; j++ {
		m := median(spreads[j : j+w])
		onSide := func(x float64) bool { return (after > before && x >= mid) || (after < before && x <= mid) }
		if onSide(spreads[j]) && onSide(m) {
			return times[j]
		}
	}
	return times[start]
}

// spreadBlockSize is the bars in a block: a day of bars for an intraday series
// (the typical spacing of the bars divided into 24 hours), 5 for a daily one. It
// is 0 when the spacing cannot be told.
func spreadBlockSize(times []time.Time) int {
	if len(times) < 2 {
		return 0
	}
	d := make([]float64, 0, len(times)-1)
	for i := 1; i < len(times); i++ {
		d = append(d, float64(times[i].Sub(times[i-1])))
	}
	step := time.Duration(median(d))
	if step <= 0 {
		return 0
	}
	if step >= 12*time.Hour {
		return 5
	}
	return int(24 * time.Hour / step)
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func geoMean(a, b float64) float64 { return math.Sqrt(a * b) }
