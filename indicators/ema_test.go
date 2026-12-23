package indicators

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewEMA_RejectsInvalidPeriod(t *testing.T) {
	for _, period := range []int{0, -1, -20} {
		_, err := NewEMA(period)
		require.ErrorIs(t, err, ErrInvalidPeriod, "period %d", period)
	}
}

func TestNewEMA_AcceptsPositivePeriod(t *testing.T) {
	ema, err := NewEMA(20)
	require.NoError(t, err)
	assert.Equal(t, 20, ema.Period())
}

// TestEMA_NotReadyBeforeSeedComplete proves Update accumulates state
// during seeding without becoming Ready early, and that Value reports
// 0 (never a partially-averaged value) until then.
func TestEMA_NotReadyBeforeSeedComplete(t *testing.T) {
	ema, err := NewEMA(3)
	require.NoError(t, err)

	assert.False(t, ema.Ready())
	assert.Zero(t, ema.Value())

	require.NoError(t, ema.Update(104))
	assert.False(t, ema.Ready())
	assert.Zero(t, ema.Value())

	require.NoError(t, ema.Update(103))
	assert.False(t, ema.Ready())
	assert.Zero(t, ema.Value())
}

// TestEMA_SMASeeding proves the exact SMA-seeding convention
// (docs/research/ema-01-experiment-definition.org): the Period-th
// Update produces the arithmetic mean of every sample supplied so far,
// and Ready becomes true on that exact call, not before and not after.
func TestEMA_SMASeeding(t *testing.T) {
	ema, err := NewEMA(3)
	require.NoError(t, err)

	require.NoError(t, ema.Update(104))
	require.NoError(t, ema.Update(103))
	require.NoError(t, ema.Update(102)) // the 3rd sample: seeding completes here

	require.True(t, ema.Ready())
	assert.InDelta(t, 103.0, ema.Value(), 1e-12)
}

// TestEMA_UpdateRejectsNonFiniteSample proves Update rejects NaN/+-Inf
// outright, both while still seeding and once already Ready, and
// leaves e's state completely unchanged rather than permanently
// poisoning seedSum/value (PR #259 review).
func TestEMA_UpdateRejectsNonFiniteSample(t *testing.T) {
	nonFinite := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}

	t.Run("while seeding", func(t *testing.T) {
		for _, sample := range nonFinite {
			ema, err := NewEMA(3)
			require.NoError(t, err)
			require.NoError(t, ema.Update(104))

			err = ema.Update(sample)
			require.ErrorIs(t, err, ErrNonFiniteSample)
			assert.False(t, ema.Ready())
			assert.Zero(t, ema.Value())

			// State is otherwise unaffected: seeding can still
			// complete normally on the following finite samples.
			require.NoError(t, ema.Update(103))
			require.NoError(t, ema.Update(102))
			require.True(t, ema.Ready())
			assert.InDelta(t, 103.0, ema.Value(), 1e-12)
		}
	})

	t.Run("once ready", func(t *testing.T) {
		for _, sample := range nonFinite {
			ema, err := NewEMA(3)
			require.NoError(t, err)
			require.NoError(t, ema.Update(104))
			require.NoError(t, ema.Update(103))
			require.NoError(t, ema.Update(102))
			require.True(t, ema.Ready())

			err = ema.Update(sample)
			require.ErrorIs(t, err, ErrNonFiniteSample)
			assert.InDelta(t, 103.0, ema.Value(), 1e-12, "a rejected sample must not change the prior value")

			// State is otherwise unaffected: a further finite sample
			// still applies the ordinary recurrence against the
			// unpoisoned prior value.
			require.NoError(t, ema.Update(101))
			assert.InDelta(t, 102.0, ema.Value(), 1e-12)
		}
	})
}

// TestEMA_MatchesHandVerifiedFixture replays
// docs/research/ema-01-experiment-definition.org's own worked toy
// fixture (fast EMA(3), slow EMA(5)) and asserts every value the
// document's table records — the values in that document were
// themselves verified by an independent script, not by hand alone
// (the document says so explicitly), so this test is the two
// implementations agreeing, not one checking itself.
func TestEMA_MatchesHandVerifiedFixture(t *testing.T) {
	closes := []float64{104, 103, 102, 101, 100, 101, 104, 108, 112, 110, 105, 100, 95, 90}

	// index i holds the expected value after closes[i] is applied;
	// notReady (-1, never a genuine EMA value in this fixture) marks
	// "not ready yet," matched by asserting !Ready() instead of
	// comparing Value().
	const notReady = -1
	wantFast := []float64{notReady, notReady, 103.0, 102.0, 101.0, 101.0, 102.5, 105.25, 108.625, 109.3125, 107.15625, 103.578125, 99.2890625, 94.64453125}
	wantSlow := []float64{notReady, notReady, notReady, notReady, 102.0, 101.66666666666669, 102.44444444444446, 104.29629629629632, 106.86419753086422, 107.90946502057616, 106.93964334705079, 104.62642889803386, 101.41761926535591, 97.61174617690395}

	fast, err := NewEMA(3)
	require.NoError(t, err)
	slow, err := NewEMA(5)
	require.NoError(t, err)

	for i, c := range closes {
		require.NoError(t, fast.Update(c))
		require.NoError(t, slow.Update(c))

		if wantFast[i] == notReady {
			assert.Falsef(t, fast.Ready(), "bar %d: fast EMA should not be ready yet", i+1)
		} else {
			require.Truef(t, fast.Ready(), "bar %d: fast EMA should be ready", i+1)
			assert.InDeltaf(t, wantFast[i], fast.Value(), 1e-9, "bar %d: fast EMA value", i+1)
		}

		if wantSlow[i] == notReady {
			assert.Falsef(t, slow.Ready(), "bar %d: slow EMA should not be ready yet", i+1)
		} else {
			require.Truef(t, slow.Ready(), "bar %d: slow EMA should be ready", i+1)
			assert.InDeltaf(t, wantSlow[i], slow.Value(), 1e-9, "bar %d: slow EMA value", i+1)
		}
	}
}

// TestEMA_DeterministicAcrossRepeatedRuns proves issue #248's own
// acceptance criterion: replaying the identical input sequence through
// a freshly constructed EMA produces bit-identical output every time.
func TestEMA_DeterministicAcrossRepeatedRuns(t *testing.T) {
	closes := []float64{104, 103, 102, 101, 100, 101, 104, 108, 112, 110, 105, 100, 95, 90}

	run := func() []float64 {
		ema, err := NewEMA(5)
		require.NoError(t, err)
		var values []float64
		for _, c := range closes {
			require.NoError(t, ema.Update(c))
			values = append(values, ema.Value())
		}
		return values
	}

	first := run()
	for i := range 5 {
		assert.Equal(t, first, run(), "run %d diverged from the first run", i+2)
	}
}

// A gap is marked for 3*Period Updates from its closing sample, and a finite window
// proves it: changing only the bars from before the gap changes the value for that
// long (#843).
func TestEMA_AGapIsMarkedForThreePeriods(t *testing.T) {
	checkReach(t, kindNamed(t, "EMA"), 1, 2, 3, 5, 14)
}

// The weight left of the history before a gap, at the first unmarked Update. The
// bars before the gap of one run are those of the other plus a constant, so the value
// difference is that constant times the weight, exactly, because an EMA is linear. The
// gap is put at every position from the second sample, in the seed included: a gap
// in the seed finds pre-gap samples in the first value, which then decay for
// fewer than 3*Period Updates.
func TestEMA_TheHistoryBeforeAGapIsAFractionOfOnePercentAtTheHorizon(t *testing.T) {
	const shift = 0.05
	worstWeight := 0.0
	for _, period := range []int{1, 2, 3, 5, 14, 30, 100} {
		reach := 3 * period
		for at := 1; at <= 2*period+3; at++ {
			bars := walkBars(uint64(period), at+reach+2, 0)
			a, b := mustBuild(NewEMA(period)), mustBuild(NewEMA(period))
			for i, bar := range bars {
				x := closeOf(bar)
				require.NoError(t, a.Update(x))
				if i < at {
					x += shift
				}
				require.NoError(t, b.Update(x))
				if i-at == reach {
					worstWeight = max(worstWeight, math.Abs(a.Value()-b.Value())/shift)
				}
			}
		}
	}
	assert.Less(t, worstWeight, 0.0035, "documented: about a third of one percent at most")
	t.Logf("EMA: worst weight of the history before a gap at 3*Period: %.4f%%", worstWeight*100)
}
