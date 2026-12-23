package indicators

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// point is the price unit of px, and tol is far below it.
const (
	point = 0.00001
	tol   = 1e-12
)

func newWilderATR(t *testing.T, period int) *WilderATR {
	t.Helper()
	a, err := NewWilderATR(period)
	require.NoError(t, err)
	return a
}

func feedWilderATR(t *testing.T, a *WilderATR, bars ...bar) {
	t.Helper()
	for _, b := range bars {
		require.NoError(t, a.Update(px(b.h), px(b.l), px(b.c)))
	}
}

func TestNewWilderATR_RejectsAnInvalidPeriod(t *testing.T) {
	for _, p := range []int{0, -1} {
		a, err := NewWilderATR(p)
		assert.ErrorIs(t, err, ErrInvalidPeriod, "period %d", p)
		assert.Nil(t, a)
	}
	assert.Equal(t, 14, newWilderATR(t, 14).Period())
}

func TestWilderATR_FirstValueIsOnBarPeriodPlusOne(t *testing.T) {
	for _, period := range []int{1, 3, 14} {
		a := newWilderATR(t, period)
		for i := range period {
			feedWilderATR(t, a, bar{1100, 1000, 1050})
			assert.False(t, a.Ready(), "period %d: bar %d", period, i+1)
			assert.Zero(t, a.Value(), "period %d: zero before readiness", period)
		}
		feedWilderATR(t, a, bar{1100, 1000, 1050})
		assert.True(t, a.Ready(), "period %d: bar %d", period, period+1)
		assert.InDelta(t, 100*point, a.Value(), tol, "period %d", period)
	}
}

// The first bar has no previous close, so its own range must not enter the seed.
func TestWilderATR_FirstBarsRangeIsNotUsed(t *testing.T) {
	a := newWilderATR(t, 2)
	feedWilderATR(t, a, bar{9000, 1000, 1000}, bar{1100, 1000, 1000}, bar{1300, 1000, 1000})
	assert.InDelta(t, 200*point, a.Value(), tol, "(100+300)/2")
}

// With period 1 there is nothing to smooth: the value is the latest true range.
func TestWilderATR_PeriodOneIsTheLatestTrueRange(t *testing.T) {
	a := newWilderATR(t, 1)
	feedWilderATR(t, a, bar{1000, 1000, 1000})
	for _, tc := range []struct {
		name string
		b    bar
		want float64
	}{
		{"own range is largest", bar{1100, 800, 1000}, 300},
		{"gap up above the bar", bar{1500, 1400, 1450}, 500},
		{"gap down below the bar", bar{700, 600, 600}, 850},
		{"no movement", bar{600, 600, 600}, 0},
	} {
		feedWilderATR(t, a, tc.b)
		assert.InDelta(t, tc.want*point, a.Value(), tol, tc.name)
	}
}

func TestWilderATR_FlatSeriesIsAReadyZero(t *testing.T) {
	a := newWilderATR(t, 3)
	for range 8 {
		feedWilderATR(t, a, bar{1000, 1000, 1000})
	}
	assert.True(t, a.Ready())
	assert.Zero(t, a.Value())
}

// Calculated by hand, in points, for period 3. The simple average is the mean of
// the last three true ranges: the same at the seed, different after it.
//
//	bar  TR                       Wilder                      simple
//	2    100 = 1100-1000
//	3     90 = 1090-1000
//	4    300 = 1350-1050 (gap up)  (100+90+300)/3 = 490/3      490/3
//	5    220 = 1320-1100 (gap down) (2*490/3+220)/3 = 1640/9   610/3
//	6      0 (flat)                (2*1640/9+0)/3 = 3280/27    520/3
func TestWilderATR_MatchesAHandCalculation(t *testing.T) {
	bars := []bar{
		{1000, 1000, 1000},
		{1100, 1000, 1000},
		{1090, 1000, 1050},
		{1350, 1300, 1320},
		{1120, 1100, 1110},
		{1110, 1110, 1110},
	}
	want := map[int]struct{ wilder, simple float64 }{
		4: {490.0 / 3, 490.0 / 3},
		5: {1640.0 / 9, 610.0 / 3},
		6: {3280.0 / 27, 520.0 / 3},
	}
	w := newWilderATR(t, 3)
	s, err := NewATR(3)
	require.NoError(t, err)
	for i, b := range bars {
		feedWilderATR(t, w, b)
		feed(t, s, b)
		v, ok := want[i+1]
		require.Equal(t, ok, w.Ready(), "bar %d", i+1)
		if ok {
			assert.InDelta(t, v.wilder*point, w.Value(), tol, "bar %d", i+1)
			assert.InDelta(t, v.simple*point, s.Value(), tol, "bar %d: simple", i+1)
		}
	}
}

// One 900-point bar among 100-point ones, period 2: Wilder's excess over 100 halves
// on every later bar, while the simple average holds it for two bars and drops it.
func TestWilderATR_ShockDecaysGradually(t *testing.T) {
	w := newWilderATR(t, 2)
	s, err := NewATR(2)
	require.NoError(t, err)
	calm := bar{1100, 1000, 1000}
	feedWilderATR(t, w, calm, calm, calm)
	feed(t, s, calm, calm, calm)
	for i, step := range []struct {
		b              bar
		wilder, simple float64
	}{
		{bar{1900, 1000, 1000}, 500, 500},
		{calm, 300, 500},
		{calm, 200, 100},
		{calm, 150, 100},
		{calm, 125, 100},
	} {
		feedWilderATR(t, w, step.b)
		feed(t, s, step.b)
		assert.InDelta(t, step.wilder*point, w.Value(), tol, "step %d", i)
		assert.InDelta(t, step.simple*point, s.Value(), tol, "step %d: simple", i)
	}
}

// The same bars from the same start give bit-identical values at every bar, whatever
// comes later; starting later gives a different value, as the doc comment says.
func TestWilderATR_DependsOnlyOnTheBarsSinceItsStart(t *testing.T) {
	bars := []bar{{1000, 800, 900}, {1500, 900, 1000}, {1300, 1000, 1200}, {1200, 900, 1000}, {900, 700, 800}}
	whole := newWilderATR(t, 2)
	for i, b := range bars {
		feedWilderATR(t, whole, b)
		prefix := newWilderATR(t, 2)
		feedWilderATR(t, prefix, bars[:i+1]...)
		assert.Equal(t, prefix.Value(), whole.Value(), "bar %d", i+1)
	}
	late := newWilderATR(t, 2)
	feedWilderATR(t, late, bars[2:]...)
	require.True(t, late.Ready())
	assert.NotEqual(t, late.Value(), whole.Value())
}

// A gap is marked for 5*Period Updates from its closing sample, and a finite window
// proves it: changing only the bars from before the gap changes the value for that
// long (#843).
func TestWilderATR_AGapIsMarkedForFivePeriods(t *testing.T) {
	checkReach(t, kindNamed(t, "WilderATR"), 1, 2, 3, 5, 14)
}

// The weight left of the true ranges before a gap, at the first unmarked Update. Every
// close is the same, so a bar's true range is its own range, and the bars before the
// gap of one run are wider than those of the other by a constant: the value difference
// is that constant times the weight, exactly, because the smoothing is linear. The gap
// is put at every position from the second sample, in the seed included.
func TestWilderATR_TheHistoryBeforeAGapIsAFractionOfOnePercentAtTheHorizon(t *testing.T) {
	const extra = 1000 // points
	worstWeight := 0.0
	for _, period := range []int{1, 2, 3, 5, 14, 30, 100} {
		reach := 5 * period
		for at := 1; at <= 2*period+3; at++ {
			a, b := newWilderATR(t, period), newWilderATR(t, period)
			for i := range at + reach + 2 {
				half := int64(200 + 7*(i%5))
				wide := half
				if i < at {
					wide += extra
				}
				require.NoError(t, a.Update(px(150000+half), px(150000-half), px(150000)))
				require.NoError(t, b.Update(px(150000+wide), px(150000-wide), px(150000)))
				if i-at == reach {
					worstWeight = max(worstWeight, math.Abs(a.Value()-b.Value())/(2*extra*point))
				}
			}
		}
	}
	assert.Less(t, worstWeight, 0.007, "documented: about half of one percent, at most 0.7%")
	t.Logf("WilderATR: worst weight of the true ranges before a gap at 5*Period: %.4f%%", worstWeight*100)
}
