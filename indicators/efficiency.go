package indicators

import "math"

// maxEfficiencyPeriod bounds the window's memory, and keeps Period+1 from
// overflowing.
const maxEfficiencyPeriod = 1_000_000

// Efficiency is a streaming directional efficiency over the last Period changes in
// close: how straight the path was, not where the price goes next. With x the
// transformed close,
//
//	net    = x[t] - x[t-Period]
//	path   = the sum of |x[i] - x[i-1]| over the last Period changes
//	Signed = net / path, in [-1, 1]
//	Value  = |net| / path, in [0, 1]
//
// Value is 1 when every change went the same way and 0 when the window ended where
// it began.
//
// The constructor chooses x, and the two are different measures:
//
//   - NewLogEfficiency uses the natural log of the close. Net and Path are log
//     returns, without a unit. Rescaling the price changes nothing, and quoting it
//     the other way round (1/price) only reverses the sign of Net and Signed.
//   - NewPriceEfficiency uses the close itself. Net and Path are in price units.
//     Rescaling multiplies both and leaves the ratios, but quoting the price the
//     other way round gives different ratios.
//
// For closes 1, 2, 4, 2 the log Value is 1/3 and the price Value is 1/5. They are
// close when the moves are small compared with the price.
//
// Period changes need Period+1 closes, so Ready becomes true on the (Period+1)-th
// Update. A window whose closes are all the same has a path of zero and no ratio:
// Signed and Value then report false, which is not the valid zero of a path that
// moved and came back.
//
// Net and Path are float64 (ADR-045), calculated from the closes in the window at
// each call, which takes time proportional to Period. Nothing accumulates, so a
// value depends only on the last Period+1 closes, bit for bit. Each change carries
// the rounding of its two x values: for log prices near 150, about 1e-15, or 1e-10
// of a change of 0.001. A close that moves by less than x can represent counts as
// unchanged. The ratios are held to their bounds, but a one-way path may come out a
// rounding error below 1.
//
// The zero value is not usable; construct an Efficiency with NewLogEfficiency or
// NewPriceEfficiency.
type Efficiency struct {
	log    bool
	x      []float64 // the last Period+1 transformed closes, as a ring
	next   int       // the slot the next one goes in: the oldest, once full
	filled bool

	gaps gapTrack // reach Period: see NoteGap
}

// NewLogEfficiency returns an Efficiency of the given period on the natural log of
// the close. period must be positive and at most 1,000,000; NewLogEfficiency returns
// ErrInvalidPeriod otherwise.
func NewLogEfficiency(period int) (*Efficiency, error) {
	return newEfficiency(period, true)
}

// NewPriceEfficiency returns an Efficiency of the given period on the close itself.
// period must be positive and at most 1,000,000; NewPriceEfficiency returns
// ErrInvalidPeriod otherwise.
func NewPriceEfficiency(period int) (*Efficiency, error) {
	return newEfficiency(period, false)
}

func newEfficiency(period int, log bool) (*Efficiency, error) {
	if period <= 0 || period > maxEfficiencyPeriod {
		return nil, ErrInvalidPeriod
	}
	return &Efficiency{log: log, x: make([]float64, period+1), gaps: gapTrack{reach: period}}, nil
}

// Period returns the period this Efficiency was constructed with.
func (e *Efficiency) Period() int {
	return len(e.x) - 1
}

// Update advances e by one completed close. It returns ErrNonFiniteSample for a NaN
// or infinite close and, on log prices, ErrNonPositiveSample for one that is not
// positive. e is then unchanged, and the next accepted close is measured from the
// last accepted one.
func (e *Efficiency) Update(close float64) error {
	if math.IsNaN(close) || math.IsInf(close, 0) {
		return ErrNonFiniteSample
	}
	if e.log {
		if close <= 0 {
			return ErrNonPositiveSample
		}
		close = logOf(close)
	}
	e.x[e.next] = close
	e.next++
	if e.next == len(e.x) {
		e.next, e.filled = 0, true
	}
	e.gaps.advance()
	return nil
}

// logOf is the natural log of a positive x. math.Log gives every subnormal the same
// value on some platforms, so one is scaled into the normal range first.
func logOf(x float64) float64 {
	const minNormal = 0x1p-1022
	if x < minNormal {
		return math.Log(x*0x1p52) - 52*math.Ln2
	}
	return math.Log(x)
}

// Ready reports whether e has accepted Period+1 closes. A ready Efficiency still has
// no ratio while its window is flat; see Value.
func (e *Efficiency) Ready() bool {
	return e.filled
}

// Net returns the signed change over the window, positive when the close rose. It is
// meaningful only once Ready reports true; before then it returns 0.
func (e *Efficiency) Net() float64 {
	if !e.filled {
		return 0
	}
	return e.at(e.Period()) - e.at(0)
}

// Path returns the sum of the absolute changes in the window. It is meaningful only
// once Ready reports true; before then it returns 0, which a flat window also gives.
func (e *Efficiency) Path() float64 {
	if !e.filled {
		return 0
	}
	var path float64
	for i := 1; i < len(e.x); i++ {
		path += math.Abs(e.at(i) - e.at(i-1))
	}
	return path
}

// Signed returns Net/Path, in [-1, 1], and whether it is defined. It is 0 and false
// before Ready reports true, when the path is zero, and when raw closes are so large
// that the path overflows a float64.
func (e *Efficiency) Signed() (ratio float64, ok bool) {
	path := e.Path()
	if path == 0 || math.IsInf(path, 0) {
		return 0, false
	}
	return max(-1, min(1, e.Net()/path)), true
}

// Value returns |Net|/Path, in [0, 1], and whether it is defined, on the same terms
// as Signed.
func (e *Efficiency) Value() (ratio float64, ok bool) {
	signed, ok := e.Signed()
	return math.Abs(signed), ok
}

// at is the i-th oldest transformed close of a full window.
func (e *Efficiency) at(i int) float64 {
	return e.x[(e.next+i)%len(e.x)]
}

// NoteGap tells an Efficiency that missing observations lie between the last Update
// and the next, so the next accepted sample closes a gap. It changes no value,
// never resets the indicator and invents no sample: Update, Ready and Value give
// the same results whether or not a gap was noted.
//
// A gap stays marked for Period Updates from its closing sample: the change from
// the sample before the gap to the closing one is one of the Period changes the
// path and the net change are made of, for as long as it is in the window.
//
// A call before the first sample, and a missing that is not positive, note nothing.
// Several calls before one Update are one gap, and their counts add. A sample that
// Update rejects does not close the gap: it waits for the next accepted one. The
// gap does not mark the current value, which was computed before it, but the value
// from the next Update on. Nothing calls NoteGap in a backtest yet (#843).
func (e *Efficiency) NoteGap(missing int) {
	e.gaps.note(missing)
}

// Gaps says whether the current value is marked by the gaps noted with NoteGap; see
// GapSpan. A gap stays marked for Period Updates from its closing sample: the
// change from the sample before the gap to the closing one is one of the Period
// changes the path and the net change are made of, for as long as it is in the
// window.
func (e *Efficiency) Gaps() GapSpan {
	return e.gaps.span()
}
