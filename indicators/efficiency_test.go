package indicators

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// effTol is the tolerance on ratios of price-like series: each change of a log near
// 5 is off by about 1e-15, and the changes tested are at least about 1e-6.
const effTol = 1e-8

func newEff(t *testing.T, build func(int) (*Efficiency, error), period int, closes ...float64) *Efficiency {
	t.Helper()
	e, err := build(period)
	require.NoError(t, err)
	feedEff(t, e, closes...)
	return e
}

func feedEff(t *testing.T, e *Efficiency, closes ...float64) {
	t.Helper()
	for _, c := range closes {
		require.NoError(t, e.Update(c))
	}
}

// requireRatios checks Signed, and Value as its magnitude.
func requireRatios(t *testing.T, e *Efficiency, signed, tol float64) {
	t.Helper()
	s, ok := e.Signed()
	require.True(t, ok)
	require.InDelta(t, signed, s, tol)
	v, ok := e.Value()
	require.True(t, ok)
	require.InDelta(t, math.Abs(signed), v, tol)
}

func requireNoRatio(t *testing.T, e *Efficiency) {
	t.Helper()
	s, ok := e.Signed()
	require.False(t, ok)
	require.Zero(t, s)
	v, ok := e.Value()
	require.False(t, ok)
	require.Zero(t, v)
}

func TestNewEfficiency_RejectsAnInvalidPeriod(t *testing.T) {
	for name, build := range map[string]func(int) (*Efficiency, error){"log": NewLogEfficiency, "price": NewPriceEfficiency} {
		for _, p := range []int{0, -1, 1_000_001, math.MaxInt - 1, math.MaxInt} {
			e, err := build(p)
			assert.ErrorIs(t, err, ErrInvalidPeriod, "%s period %d", name, p)
			assert.Nil(t, e)
		}
		assert.Equal(t, 20, newEff(t, build, 20).Period())
		assert.Equal(t, 1_000_000, newEff(t, build, 1_000_000).Period())
	}
}

// Hand-checked: closes are powers of two, so log changes are whole multiples of ln 2.
func TestEfficiency_HandChecked(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		closes                     []float64
		logNet, logPath, logSigned float64 // net and path in units of ln 2
		rawNet, rawPath, rawSigned float64
	}{
		{"monotone up", []float64{1, 2, 4, 8}, 3, 3, 1, 7, 7, 1},
		{"monotone down", []float64{8, 4, 2, 1}, -3, 3, -1, -7, 7, -1},
		{"up with a pause", []float64{1, 2, 2, 4}, 2, 2, 1, 3, 3, 1},
		{"reversal", []float64{1, 2, 4, 2}, 1, 3, 1.0 / 3, 1, 5, 1.0 / 5},
		{"round trip", []float64{2, 4, 8, 2}, 0, 4, 0, 0, 12, 0},
		{"evicts the oldest close", []float64{1024, 1, 2, 4, 2}, 1, 3, 1.0 / 3, 1, 5, 1.0 / 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newEff(t, NewLogEfficiency, 3, tc.closes...)
			assert.InDelta(t, tc.logNet*math.Ln2, l.Net(), 1e-14)
			assert.InDelta(t, tc.logPath*math.Ln2, l.Path(), 1e-14)
			requireRatios(t, l, tc.logSigned, 1e-14)

			p := newEff(t, NewPriceEfficiency, 3, tc.closes...)
			assert.Equal(t, tc.rawNet, p.Net())
			assert.Equal(t, tc.rawPath, p.Path())
			requireRatios(t, p, tc.rawSigned, 0)
		})
	}
}

func TestEfficiency_FirstReadyOnClosePeriodPlusOne(t *testing.T) {
	for _, period := range []int{1, 3, 14} {
		e := newEff(t, NewLogEfficiency, period)
		for i := range period {
			feedEff(t, e, float64(i+1))
			assert.False(t, e.Ready(), "period %d: close %d", period, i+1)
			assert.Zero(t, e.Net())
			assert.Zero(t, e.Path())
			requireNoRatio(t, e)
		}
		feedEff(t, e, float64(period+1))
		assert.True(t, e.Ready(), "period %d", period)
		requireRatios(t, e, 1, 1e-14)
	}
}

func TestEfficiency_PeriodOneIsTheDirectionOfTheLastChange(t *testing.T) {
	e := newEff(t, NewLogEfficiency, 1, 1.1, 1.2)
	requireRatios(t, e, 1, 0)
	feedEff(t, e, 1.15)
	requireRatios(t, e, -1, 0)
	feedEff(t, e, 1.15)
	assert.True(t, e.Ready())
	requireNoRatio(t, e)
}

// A flat window has no ratio; a path that came back has a valid zero. The first move
// after the flat window is measured cleanly.
func TestEfficiency_FlatWindowIsUndefinedAndRecovers(t *testing.T) {
	for name, build := range map[string]func(int) (*Efficiency, error){"log": NewLogEfficiency, "price": NewPriceEfficiency} {
		t.Run(name, func(t *testing.T) {
			e := newEff(t, build, 2, 1.3, 1.1, 1.1, 1.1)
			assert.True(t, e.Ready())
			assert.Zero(t, e.Net())
			assert.Zero(t, e.Path())
			requireNoRatio(t, e)

			feedEff(t, e, 1.2)
			requireRatios(t, e, 1, 0)
			feedEff(t, e, 1.1)
			requireRatios(t, e, 0, 0)
		})
	}
}

func TestEfficiency_RejectedClosesLeaveItUnchanged(t *testing.T) {
	nonFinite := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
	check := func(t *testing.T, build func(int) (*Efficiency, error), bad []float64, want error) {
		// Rejected before the window fills, and at each position once it has.
		e, clean := newEff(t, build, 2), newEff(t, build, 2)
		for _, c := range []float64{1, 2, 4, 2, 3, 5} {
			for _, b := range bad {
				require.ErrorIs(t, e.Update(b), want, "%v", b)
				require.Equal(t, clean, e, "after %v", b)
			}
			feedEff(t, e, c)
			feedEff(t, clean, c)
		}
		require.Equal(t, clean, e)
	}
	t.Run("log non-finite", func(t *testing.T) { check(t, NewLogEfficiency, nonFinite, ErrNonFiniteSample) })
	t.Run("price non-finite", func(t *testing.T) { check(t, NewPriceEfficiency, nonFinite, ErrNonFiniteSample) })
	t.Run("log not positive", func(t *testing.T) {
		check(t, NewLogEfficiency, []float64{0, math.Copysign(0, -1), -1.1}, ErrNonPositiveSample)
	})
}

func TestEfficiency_RawClosesMayBeZeroOrNegative(t *testing.T) {
	requireRatios(t, newEff(t, NewPriceEfficiency, 2, 1, 0, -1), -1, 0)
}

func TestEfficiency_AnOverflowingPathHasNoRatio(t *testing.T) {
	requireNoRatio(t, newEff(t, NewPriceEfficiency, 2, math.MaxFloat64, -math.MaxFloat64, math.MaxFloat64))
	requireRatios(t, newEff(t, NewLogEfficiency, 2, math.SmallestNonzeroFloat64, 1, math.MaxFloat64), 1, 1e-14)
}

// math.Log on amd64 gives every subnormal the same value, which would flatten these.
func TestEfficiency_LogOfSubnormalCloses(t *testing.T) {
	const x = math.SmallestNonzeroFloat64
	requireRatios(t, newEff(t, NewLogEfficiency, 2, x, 4*x, 2*x), 1.0/3, 1e-12)

	// Across the boundary with the normal numbers: down 1, up 3, in units of ln 2.
	const normal = 0x1p-1022
	e := newEff(t, NewLogEfficiency, 2, normal, normal/2, normal*4)
	assert.InDelta(t, 2*math.Ln2, e.Net(), 1e-12)
	assert.InDelta(t, 4*math.Ln2, e.Path(), 1e-12)
}

// walk is n price-like closes with 3 decimals near 150, moving 1 to 200 points, with a
// flat stretch of 100 closes in the middle.
func walk(n int) []float64 {
	r := rand.New(rand.NewPCG(837, 1))
	points, out := 150000, make([]float64, n)
	for i := range out {
		if i < n/2 || i >= n/2+100 {
			step := 1 + r.IntN(200)
			if r.IntN(2) == 0 {
				step = -step
			}
			points += step
		}
		out[i] = float64(points) / 1000
	}
	return out
}

// Rescaling leaves the log ratios alone; quoting the other way round reverses Signed
// and leaves Value. Raw ratios do not survive the second.
func TestEfficiency_ScalingAndInversion(t *testing.T) {
	const period = 10
	base := newEff(t, NewLogEfficiency, period)
	scaled := newEff(t, NewLogEfficiency, period)
	inverse := newEff(t, NewLogEfficiency, period)
	defined := 0
	for _, c := range walk(2000) {
		feedEff(t, base, c)
		feedEff(t, scaled, c*0.0037)
		feedEff(t, inverse, 1/c)
		s, ok := base.Signed()
		if !ok {
			requireNoRatio(t, scaled)
			requireNoRatio(t, inverse)
			continue
		}
		defined++
		requireRatios(t, scaled, s, effTol)
		requireRatios(t, inverse, -s, effTol)
	}
	assert.Greater(t, defined, 1800)

	raw := newEff(t, NewPriceEfficiency, 3, 1, 2, 4, 2)
	rawInverse := newEff(t, NewPriceEfficiency, 3, 1, 0.5, 0.25, 0.5)
	requireRatios(t, raw, 1.0/5, 0)
	requireRatios(t, rawInverse, -1.0/2, 0)
}

// The reference recalculates every window from the whole series; its log changes are
// the log of a quotient, not a difference of logs. The flat stretch is longer than
// every period, so each run goes flat and recovers.
func TestEfficiency_LongSeriesMatchesAReference(t *testing.T) {
	closes := walk(5000)
	for name, tc := range map[string]struct {
		build  func(int) (*Efficiency, error)
		change func(from, to float64) float64
	}{
		"log":   {NewLogEfficiency, func(from, to float64) float64 { return math.Log(to / from) }},
		"price": {NewPriceEfficiency, func(from, to float64) float64 { return to - from }},
	} {
		for _, period := range []int{1, 5, 20, 60} {
			e := newEff(t, tc.build, period)
			flat, afterFlat := 0, 0
			for i, c := range closes {
				feedEff(t, e, c)
				require.Equal(t, i >= period, e.Ready())
				if i < period {
					continue
				}
				net, path := tc.change(closes[i-period], c), 0.0
				for j := i - period + 1; j <= i; j++ {
					path += math.Abs(tc.change(closes[j-1], closes[j]))
				}
				require.InDelta(t, net, e.Net(), 1e-12, "%s %d: close %d", name, period, i)
				require.InDelta(t, path, e.Path(), 1e-12, "%s %d: close %d", name, period, i)
				if path == 0 {
					requireNoRatio(t, e)
					flat++
					continue
				}
				if flat > 0 {
					afterFlat++
				}
				requireRatios(t, e, net/path, effTol)
				s, _ := e.Signed()
				require.LessOrEqual(t, math.Abs(s), 1.0)
			}
			assert.Equal(t, 101-period, flat, "%s %d: flat windows", name, period)
			assert.Greater(t, afterFlat, 2000)

			// Only the last period+1 closes count, bit for bit.
			short := newEff(t, tc.build, period, closes[len(closes)-period-1:]...)
			assert.Equal(t, short.Net(), e.Net())
			assert.Equal(t, short.Path(), e.Path())
		}
	}
}

// A gap is marked for Period Updates from its closing sample: exactly while its
// closing transition is inside the window. Changing only the bars from before the gap
// changes the value for that long and no longer (window membership, #843).
func TestEfficiency_AGapIsMarkedForPeriodUpdates(t *testing.T) {
	for _, name := range []string{"Efficiency (log)", "Efficiency (price)"} {
		checkReach(t, kindNamed(t, name), 1, 2, 3, 5, 14)
	}
}
