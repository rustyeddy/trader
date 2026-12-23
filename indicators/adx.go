package indicators

import "github.com/rustyeddy/trader/num"

// ADX is a streaming Wilder Average Directional Index over a fixed period: a
// unitless measure of trend strength in [0, 100], whatever the trend's direction.
//
// Each bar after the first is one transition from the previous bar. A transition
// has a true range (TrueRange) and two directional movements: the up move is how
// far the high rose above the previous high, the down move how far the low fell
// below the previous low. The larger of the two is the transition's +DM or -DM and
// the other is zero; when they are equal, both are zero. The moves are compared
// exactly, as num.Price, and only the resulting distances become float64
// (ADR-045).
//
// The true range, +DM and -DM are each Wilder-smoothed: seeded with the mean of
// the first Period transitions, then value = ((Period-1)*value + sample)/Period.
// From the transition that completes that seed on, each transition gives
//
//	+DI = 100 * smoothed +DM / smoothed TR
//	-DI = 100 * smoothed -DM / smoothed TR
//	DX  = 100 * |+DI - -DI| / (+DI + -DI)
//
// with DX zero when the smoothed true range or +DI + -DI is zero. ADX is DX
// Wilder-smoothed the same way, seeded with the mean of the first Period DX
// values.
//
// The first bar only establishes the previous high, low and close, so Ready
// becomes true on the (2*Period)-th Update: bar 28 for ADX(14).
//
// The zero value is not usable; construct an ADX with NewADX.
type ADX struct {
	tr, plus, minus wilder // smoothed true range and directional movements
	adx             wilder // smoothed DX

	started                      bool
	prevHigh, prevLow, prevClose num.Price

	gaps gapTrack // reach 7*Period: see NoteGap; the smoothings above keep none
}

// NewADX returns an ADX of the given period. period must be positive; NewADX
// returns ErrInvalidPeriod otherwise.
func NewADX(period int) (*ADX, error) {
	if period <= 0 {
		return nil, ErrInvalidPeriod
	}
	w := wilder{period: period}
	return &ADX{tr: w, plus: w, minus: w, adx: w, gaps: gapTrack{reach: satMul(period, 7)}}, nil
}

// Period returns the period this ADX was constructed with.
func (a *ADX) Period() int {
	return a.adx.period
}

// Update advances a by one bar. Every computation on prices is exact or a
// conversion to float64, so Update does not fail today; the error keeps the shape
// of ATR.Update.
func (a *ADX) Update(high, low, close num.Price) error {
	if !a.started {
		a.started = true
		a.prevHigh, a.prevLow, a.prevClose = high, low, close
		a.gaps.advance()
		return nil
	}
	up, down := above(high, a.prevHigh), above(a.prevLow, low)
	var plusDM, minusDM num.Price
	switch up.Cmp(down) {
	case 1:
		plusDM = up
	case -1:
		minusDM = down
	}
	a.tr.add(TrueRange(high, low, a.prevClose).Float64())
	a.plus.add(plusDM.Float64())
	a.minus.add(minusDM.Float64())
	a.prevHigh, a.prevLow, a.prevClose = high, low, close

	if a.tr.ready() {
		a.adx.add(directionalIndex(a.tr.value, a.plus.value, a.minus.value))
	}
	a.gaps.advance()
	return nil
}

// directionalIndex is DX from the smoothed true range and directional movements,
// zero where its ratios are undefined.
func directionalIndex(tr, plus, minus float64) float64 {
	if tr == 0 {
		return 0
	}
	plusDI, minusDI := 100*plus/tr, 100*minus/tr
	sum := plusDI + minusDI
	if sum == 0 {
		return 0
	}
	diff := plusDI - minusDI
	if diff < 0 {
		diff = -diff
	}
	return 100 * diff / sum
}

// Ready reports whether a has seen 2*Period bars, enough for its first ADX.
func (a *ADX) Ready() bool {
	return a.adx.ready()
}

// Value returns the current ADX, in [0, 100]. It is meaningful only once Ready
// reports true; before then it returns 0, which a flat series also gives once
// ready, so callers must consult Ready.
func (a *ADX) Value() float64 {
	if !a.Ready() {
		return 0
	}
	return a.adx.value
}

// NoteGap tells an ADX that observations are missing between the last Update and
// the next. The semantics, and what a mark means, are in GapSpan. Reach: a horizon
// of 7*Period Updates, for reporting only.
func (a *ADX) NoteGap() {
	a.gaps.note()
}

// Gaps reports whether the current value is within the reach of a gap, and how long
// ago the latest closed. The mark is a reporting horizon, not an accuracy
// guarantee. The smoothed true range and directional moves, and then the smoothed
// index made from them, can retain influence of the history before the gap, by
// weights that fall with the horizon but never reach zero (under about 0.1% for the
// first smoothing and under about 0.7% for the second at 7*Period). ADX is built
// from ratios, so a quiet market after the gap can keep the old value: after a
// history of rises only, bars that then repeat the same prices leave ADX at 100
// however long they last, where a flat history gives 0. When the mark is unset the
// horizon has elapsed.
func (a *ADX) Gaps() GapSpan {
	return a.gaps.span()
}
