package indicators

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newADX(t *testing.T, period int) *ADX {
	t.Helper()
	a, err := NewADX(period)
	require.NoError(t, err)
	return a
}

func feedADX(t *testing.T, a *ADX, bars ...bar) {
	t.Helper()
	for _, b := range bars {
		require.NoError(t, a.Update(px(b.h), px(b.l), px(b.c)))
	}
}

func TestNewADX_RejectsAnInvalidPeriod(t *testing.T) {
	for _, p := range []int{0, -1} {
		_, err := NewADX(p)
		assert.ErrorIs(t, err, ErrInvalidPeriod, "period %d", p)
	}
	assert.Equal(t, 14, newADX(t, 14).Period())
}

// The first ADX is on bar 2*Period: Period transitions seed the smoothed range
// and moves (the last of them giving the first DX), and Period DX values seed ADX.
func TestADX_FirstValueIsOnBarTwicePeriod(t *testing.T) {
	for _, period := range []int{1, 3, 14} {
		a := newADX(t, period)
		for i := 1; i < 2*period; i++ {
			feedADX(t, a, bar{int64(1000 + 10*i), int64(900 + 10*i), int64(950 + 10*i)})
		}
		assert.False(t, a.Ready(), "period %d: bar %d", period, 2*period-1)
		assert.Zero(t, a.Value(), "period %d: zero before readiness", period)

		feedADX(t, a, bar{int64(1000 + 20*period), int64(900 + 20*period), int64(950 + 20*period)})
		assert.True(t, a.Ready(), "period %d: bar %d", period, 2*period)
		assert.Equal(t, 100.0, a.Value(), "period %d: a steady rise has only +DM", period)
	}
}

func TestADX_FlatSeriesIsZero(t *testing.T) {
	a := newADX(t, 3)
	for range 8 {
		feedADX(t, a, bar{1000, 1000, 1000})
	}
	require.True(t, a.Ready())
	assert.Zero(t, a.Value(), "zero true range gives DX zero, not NaN")
}

// An outside bar whose up and down moves are equal gives zero to both. Crediting a
// tie to either side, or to both, would make the other side's smoothed movement
// positive after a one-sided first move, and DX below 100.
func TestADX_DirectionalMovementTiesGiveZeroToBoth(t *testing.T) {
	// Each start leads to {1050, 950} with a one-sided move of 50; then two outside
	// bars move 30 up and 30 down each.
	for name, start := range map[string]bar{
		"after an up move":  {1000, 900, 950},
		"after a down move": {1100, 1000, 1050},
	} {
		t.Run(name, func(t *testing.T) {
			a := newADX(t, 2)
			feedADX(t, a, start, bar{1050, 950, 1000}, bar{1080, 920, 1000}, bar{1110, 890, 1000})
			require.True(t, a.Ready())
			assert.Equal(t, 100.0, a.Value(), "only the first move counts, so both DX values are 100")
		})
	}
}

// The reference values were calculated independently of this implementation, by
// a throwaway Python script using exact rational arithmetic (fractions.Fraction):
// TR = max(h-l, |h-prevC|, |l-prevC|); +DM = up if up > down and up > 0, -DM
// likewise, else 0; Wilder averages seeded with the mean of the first 3 samples;
// DX and ADX as in the ADX doc comment. The fractions are exact, and the floats
// compared are their correctly rounded values.
//
// The transitions' TR, +DM and -DM, in points, are
//
//	TR  110  80 110 110 120  80 140 190 240
//	+DM  50   0   0  10 100   0  70   0  80
//	-DM   0   0  80   0   0   0   0  70   0
//
// and the first DX is 100*|50-80|/(50+80) = 300/13. The same script with a
// rolling 3-sample mean in place of each Wilder average gives a different ADX at
// every bar, 38.881... at bar 6 and 45.454... at bar 10, so the fixture tells
// Wilder smoothing from a rolling average.
func TestADX_MatchesAnIndependentReference(t *testing.T) {
	bars := []bar{
		{1000, 900, 950},
		{1050, 940, 1040},
		{1030, 960, 970},
		{990, 880, 900},
		{1000, 890, 990},
		{1100, 980, 1080}, // bar 6: ADX is ready
		{1080, 1000, 1010},
		{1150, 1020, 1140},
		{1120, 950, 960},
		{1200, 1000, 1190},
	}
	want := map[int]float64{ // bar number to ADX
		6:  419300.0 / 13949,                      // 30.0595...: the seed, mean of the first 3 DX
		7:  1630300.0 / 41847,                     // 38.9585...
		8:  7557819500.0 / 145502019,              // 51.9430...
		9:  62277524340500.0 / 1754317843083,      // 35.4995...
		10: 14671249294716940.0 / 384195607635177, // 38.1869...
	}
	rolling := map[int]float64{6: 259300.0 / 6669, 10: 500.0 / 11}

	a := newADX(t, 3)
	for i, b := range bars {
		feedADX(t, a, b)
		n := i + 1
		if n < 6 {
			assert.False(t, a.Ready(), "bar %d", n)
			continue
		}
		require.True(t, a.Ready(), "bar %d", n)
		assert.InDelta(t, want[n], a.Value(), 1e-9, "bar %d", n)
		if r, ok := rolling[n]; ok {
			assert.Greater(t, math.Abs(r-a.Value()), 1.0, "bar %d: a rolling average would differ", n)
		}
	}
}

// A gap is marked for 7*Period Updates from its closing sample, a reporting horizon: the
// marks are those of the tracker, and Update, Ready and Value are as without a note.
func TestADX_AGapIsMarkedForSevenPeriods(t *testing.T) {
	checkReach(t, kindNamed(t, "ADX"), 1, 2, 3, 5, 14)
}

// A quiet market after a gap can keep the old value for good: ADX is built from
// ratios of smoothed moves, and bars that repeat the same prices after a history of
// rises only leave the smoothed up move above zero against a down move of zero, so the
// index stays 100, where a flat history gives 0. This pins the limitation the
// documentation states: the mark is unset after 7*Period Updates and the values
// still differ by the full range.
func TestADX_AQuietMarketAfterAGapKeepsTheOldValueAfterTheMarkIsUnset(t *testing.T) {
	const period = 14
	rising, flat := mustBuild(NewADX(period)), mustBuild(NewADX(period))
	const top = 1_000_000 // points: the last bar of both histories
	for i := range 6 * period {
		c := int64(top - 1000*(6*period-1-i))
		require.NoError(t, rising.Update(px(c+50), px(c-50), px(c)))
		require.NoError(t, flat.Update(px(top+50), px(top-50), px(top)))
	}
	rising.NoteGap()
	flat.NoteGap()
	for i := range 7*period + 20 {
		require.NoError(t, rising.Update(px(top+50), px(top-50), px(top)))
		require.NoError(t, flat.Update(px(top+50), px(top-50), px(top)))
		if i < 7*period {
			assert.True(t, rising.Gaps().Spans && flat.Gaps().Spans, "update %d", i)
		}
	}
	assert.False(t, rising.Gaps().Spans)
	assert.False(t, flat.Gaps().Spans)
	assert.InDelta(t, 100, rising.Value(), 1e-6)
	assert.Equal(t, 0.0, flat.Value())
}
