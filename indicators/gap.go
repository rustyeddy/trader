package indicators

import "math"

// GapSpan says whether an indicator's current value is marked as lying within the
// reach of a known gap, and how long ago the latest gap closed. It is read with the
// Gaps method of an indicator that was told of gaps with NoteGap (#843).
//
// Telling an indicator of a gap. NoteGap() says that observations are missing between
// the last Update and the next; the next accepted sample is the gap's closing sample.
// It records only that: Update, Ready and Value give the same results whether or not a
// gap was noted, the indicator is never reset and no sample is made up. A note before
// the first sample is ignored, since there is no earlier sample for a gap to follow.
// Notes before one Update are one gap. A sample that Update rejects does not close it:
// the next accepted one does. Gaps does not show the gap until the Update that closes
// it, since the current value was computed before it. How many observations are
// missing is not kept here: the run's gap list (marketdata.Series.Gaps) has the counts.
// In a backtest the replay tells the built-in EMAX of gaps, which calls NoteGap; any
// other caller notes its own.
//
// What a mark means. Every gap on one indicator has the same reach, a number of
// Updates counted from the closing sample (the closing sample is the first), given
// with each type. A finite window is marked exactly while the gap's closing transition
// is inside the window the value is computed from: that is window membership, not a
// promise about the arithmetic, since a running sum can keep rounding error from a
// sample that has left the window. A recursive type can retain influence of the
// history before a gap for good, so its reach is a reporting horizon, not an accuracy
// guarantee: once a gap has closed, an unset mark says that the reach has elapsed, not
// that the value is accurate. The weight left of the smoothed averages at the horizon is stated with
// each type, and RSI and ADX are ratios of such averages, whose value can keep the old
// level for as long as the market after the gap is too quiet to move it.
type GapSpan struct {
	// Spans is true while the current value is within the reach of a gap.
	Spans bool
	// Since is the number of accepted Updates since the closing sample of the latest gap,
	// whether it is still marked or not: 0 for the Update that closed it, and -1
	// when no gap has closed. It stops counting at the largest int. A caller that
	// wants a threshold of its own reads it here.
	Since int
}

// gapTrack is the gap state every indicator holds, and all of it: scalars, with
// no allocation. The recursive indicators hold it by value, so a copy of one is
// independent of the original; a finite window's copy still shares its samples. The
// type that holds it says its reach, calls note for NoteGap and advance after each
// accepted sample, and reads span for Gaps. A type made of others (WilderATR, ADX) holds one
// and notes a gap once. It does not change what an indicator computes.
type gapTrack struct {
	reach   int  // Updates, from the closing sample, a gap is marked for
	started bool // a sample was accepted
	pending bool // a gap was noted since the last accepted sample
	closed  bool // a gap has closed
	since   int  // Updates since the latest closing sample, once closed
}

// satMul is a*b for positive a and b, limited to the largest int. The horizons of
// the recursive types are multiples of a period, and a period can be any int.
func satMul(a, b int) int {
	if a > math.MaxInt/b {
		return math.MaxInt
	}
	return a * b
}

// note records that observations are missing before the next sample.
func (g *gapTrack) note() {
	if g.started {
		g.pending = true
	}
}

// advance is called after a sample is accepted, never for one that is rejected, so a
// gap noted before a rejected sample waits for the next accepted one.
func (g *gapTrack) advance() {
	g.started = true
	switch {
	case g.pending:
		g.pending, g.closed, g.since = false, true, 0
	case g.closed && g.since < math.MaxInt:
		g.since++
	}
}

// span is the current value's marks. A gap noted since the last sample is not in it.
func (g *gapTrack) span() GapSpan {
	if !g.closed {
		return GapSpan{Since: -1}
	}
	return GapSpan{Spans: g.since < g.reach, Since: g.since}
}
