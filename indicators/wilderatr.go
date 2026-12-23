package indicators

import "github.com/rustyeddy/trader/num"

// WilderATR is a streaming average true range over a fixed period with Wilder's
// recursive smoothing. ATR is the simple average of the last Period true ranges;
// the two agree on their first value and generally differ after it.
//
// The first Update only establishes the previous close, so each later bar gives one
// true range (TrueRange). The value is seeded with the mean of the first Period true
// ranges, and each bar after that gives
//
//	value = ((Period-1)*value + TR) / Period
//
// Ready becomes true on the (Period+1)-th Update: bar 15 for WilderATR(14).
//
// A true range's weight decays but never reaches zero, so the value depends on every
// bar since the first Update, not only the last Period+1: two WilderATRs started on
// different bars generally differ, by less as they share more bars. To reproduce a
// value, replay from the same first bar.
//
// Each true range is computed exactly as a num.Price; the seed's sum and the
// smoothing are float64 (ADR-045), in price units, so a value carries ordinary
// floating-point rounding. Replaying the same bars gives bit-identical values.
//
// The zero value is not usable; construct a WilderATR with NewWilderATR.
type WilderATR struct {
	avg     wilder // smoothed true range
	started bool
	prev    num.Price // the previous bar's close

	gaps gapTrack // reach 5*Period: see NoteGap
}

// NewWilderATR returns a WilderATR of the given period. period must be positive;
// NewWilderATR returns ErrInvalidPeriod otherwise.
func NewWilderATR(period int) (*WilderATR, error) {
	if period <= 0 {
		return nil, ErrInvalidPeriod
	}
	return &WilderATR{avg: wilder{period: period}, gaps: gapTrack{reach: satMul(period, 5)}}, nil
}

// Period returns the period this WilderATR was constructed with.
func (a *WilderATR) Period() int {
	return a.avg.period
}

// Update advances a by one bar. It does not fail today; the error keeps the shape
// of ATR.Update.
func (a *WilderATR) Update(high, low, close num.Price) error {
	if a.started {
		a.avg.add(TrueRange(high, low, a.prev).Float64())
	}
	a.started, a.prev = true, close
	a.gaps.advance()
	return nil
}

// Ready reports whether a has seen Period+1 bars, enough for Period true ranges.
func (a *WilderATR) Ready() bool {
	return a.avg.ready()
}

// Value returns the smoothed true range, in price units. It is meaningful only once
// Ready reports true; before then it returns 0, which a flat series also gives once
// ready, so callers must consult Ready.
func (a *WilderATR) Value() float64 {
	if !a.Ready() {
		return 0
	}
	return a.avg.value
}

// NoteGap tells a WilderATR that missing observations lie between the last Update
// and the next, so the next accepted sample closes a gap. It changes no value,
// never resets the indicator and invents no sample: Update, Ready and Value give
// the same results whether or not a gap was noted.
//
// A gap stays marked for 5*Period Updates from its closing sample. Wilder smoothing
// never forgets a true range entirely: the weight of the ones from before the gap
// is (1-1/Period)^n after n Updates from the closing sample, and 5*Period is where
// it is about two thirds of one percent or less, in the seed too (measured). A gap
// in the seed is marked on the first ready value. The mark means "still noticeably
// affected", and its absence means "mostly clean", never "unaffected". Gaps.Since
// gives the exact distance for a threshold of your own.
//
// A call before the first sample, and a missing that is not positive, note nothing.
// Several calls before one Update are one gap, and their counts add. A sample that
// Update rejects does not close the gap: it waits for the next accepted one. The
// gap does not mark the current value, which was computed before it, but the value
// from the next Update on. Nothing calls NoteGap in a backtest yet (#843).
func (a *WilderATR) NoteGap(missing int) {
	a.gaps.note(missing)
}

// Gaps says whether the current value is marked by the gaps noted with NoteGap; see
// GapSpan. A gap stays marked for 5*Period Updates from its closing sample. Wilder
// smoothing never forgets a true range entirely: the weight of the ones from before
// the gap is (1-1/Period)^n after n Updates from the closing sample, and 5*Period
// is where it is about two thirds of one percent or less, in the seed too
// (measured). A gap in the seed is marked on the first ready value. The mark means
// "still noticeably affected", and its absence means "mostly clean", never
// "unaffected". Gaps.Since gives the exact distance for a threshold of your own.
func (a *WilderATR) Gaps() GapSpan {
	return a.gaps.span()
}
