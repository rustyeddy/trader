package marketdata

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gappedSeries is goodSeries (bars at 00:00, 01:00 and 03:00 of 2024-01-02) with the
// missing 02:00 as a known hole.
func gappedSeries(t *testing.T) Series {
	s := goodSeries(t)
	s.Gaps = []Gap{{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 2), End: utc(2024, 1, 2, 3), Bars: 1}}
	return s
}

func TestGap_String(t *testing.T) {
	g := Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 2), End: utc(2024, 1, 2, 5), Bars: 3}
	assert.Equal(t, "known_hole 2024-01-02T02:00Z 2024-01-02T05:00Z, 3 bars", g.String())
}

func TestSeries_Validate_Gaps(t *testing.T) {
	hole := func(s *Series) *Gap { return &s.Gaps[0] }
	for name, tc := range map[string]struct {
		mutate func(*Series)
		want   string // empty: valid
	}{
		"a known hole between bars": {func(*Series) {}, ""},
		"no gaps":                   {func(s *Series) { s.Gaps = nil }, ""},
		"before the first bar and after the last": {func(s *Series) {
			s.Gaps = []Gap{
				{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 1, 22), End: utc(2024, 1, 2, 0), Bars: 2},
				{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 2, 4), End: utc(2024, 1, 2, 6), Bars: 2},
			}
		}, ""},
		"adjacent gaps": {func(s *Series) {
			s.Gaps = []Gap{
				{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 4), End: utc(2024, 1, 2, 5), Bars: 1},
				{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 2, 5), End: utc(2024, 1, 2, 6), Bars: 1},
			}
		}, ""},
		"another instrument": {func(s *Series) { hole(s).Instrument = "GBPUSD" }, `is of "GBPUSD"`},
		"no instrument":      {func(s *Series) { hole(s).Instrument = "" }, "is of \"\""},
		"a closure":          {func(s *Series) { hole(s).Kind = GapKnownClosure }, "is a closure"},
		"an unknown kind":    {func(s *Series) { hole(s).Kind = "weekend" }, `unknown kind "weekend"`},
		"no kind":            {func(s *Series) { hole(s).Kind = "" }, "unknown kind"},
		"no start":           {func(s *Series) { hole(s).Start = time.Time{} }, "does not end after it starts"},
		"ends where it starts": {func(s *Series) {
			hole(s).End = hole(s).Start
		}, "does not end after it starts"},
		"ends before it starts": {func(s *Series) { hole(s).End = hole(s).Start.Add(-time.Hour) }, "does not end after it starts"},
		"no missing bars":       {func(s *Series) { hole(s).Bars = 0 }, "counts 0 missing bars"},
		"negative bars":         {func(s *Series) { hole(s).Bars = -1 }, "counts -1 missing bars"},
		"out of order": {func(s *Series) {
			s.Gaps = append(s.Gaps, Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 1), End: utc(2024, 1, 2, 2), Bars: 1})
		}, "is not after the gap before it"},
		"overlapping": {func(s *Series) {
			s.Gaps = append(s.Gaps, Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 2).Add(30 * time.Minute), End: utc(2024, 1, 2, 4), Bars: 2})
		}, "is not after the gap before it"},
		"a bar inside the gap": {func(s *Series) { hole(s).End = utc(2024, 1, 2, 4) }, "opens inside the gap"},
		"a bar at the start of the gap": {func(s *Series) {
			hole(s).Start, hole(s).End = utc(2024, 1, 2, 1), utc(2024, 1, 2, 2)
		}, "opens inside the gap"},
	} {
		t.Run(name, func(t *testing.T) {
			s := gappedSeries(t)
			tc.mutate(&s)

			err := s.Validate()

			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidSeries)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestSeries_GapsIn(t *testing.T) {
	a := Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 2), End: utc(2024, 1, 2, 4), Bars: 2}
	b := Gap{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 2, 8), End: utc(2024, 1, 2, 9), Bars: 1}
	s := Series{Gaps: []Gap{a, b}}
	for name, tc := range map[string]struct {
		from, to time.Time
		want     []Gap
	}{
		"both":                       {utc(2024, 1, 2, 0), utc(2024, 1, 3, 0), []Gap{a, b}},
		"open-ended":                 {utc(2024, 1, 2, 5), time.Time{}, []Gap{b}},
		"one":                        {utc(2024, 1, 2, 5), utc(2024, 1, 2, 9), []Gap{b}},
		"a gap crossing the start":   {utc(2024, 1, 2, 3), utc(2024, 1, 2, 5), []Gap{a}},
		"a gap crossing the end":     {utc(2024, 1, 2, 0), utc(2024, 1, 2, 3), []Gap{a}},
		"a range ending at a start":  {utc(2024, 1, 2, 0), utc(2024, 1, 2, 2), nil},
		"a range starting at an end": {utc(2024, 1, 2, 4), utc(2024, 1, 2, 8), nil},
		"none":                       {utc(2024, 1, 2, 4), utc(2024, 1, 2, 7), nil},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, s.GapsIn(tc.from, tc.to))
		})
	}
	t.Run("a series without gaps", func(t *testing.T) {
		assert.Empty(t, Series{}.GapsIn(utc(2024, 1, 1, 0), utc(2024, 2, 1, 0)))
	})
	t.Run("the result is a copy", func(t *testing.T) {
		got := s.GapsIn(utc(2024, 1, 2, 0), utc(2024, 1, 3, 0))
		got[0].Bars = 99
		assert.Equal(t, 2, s.Gaps[0].Bars)
	})
}

func TestSeries_GapsIn_AnEmptyOrReversedRangeMatchesNothing(t *testing.T) {
	s := Series{Gaps: []Gap{{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 2), End: utc(2024, 1, 2, 3), Bars: 1}}}
	half := utc(2024, 1, 2, 2).Add(30 * time.Minute)

	assert.Empty(t, s.GapsIn(half, half), "an empty range inside a gap")
	assert.Empty(t, s.GapsIn(utc(2024, 1, 2, 2).Add(45*time.Minute), half), "a reversed range inside a gap")
	assert.Len(t, s.GapsIn(half, time.Time{}), 1, "a zero to is open-ended, not empty")
}

func TestSeries_GapsIn_ComparesTimeWindowsNotMissingOpens(t *testing.T) {
	// Cut at From: Start is not a bar's opening time, and no bar of it opens in the
	// 12:30 to 13:00 selection below, yet the windows overlap.
	g := Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2024, 1, 2, 12).Add(30 * time.Minute), End: utc(2024, 1, 2, 21), Bars: 8}
	s := Series{Gaps: []Gap{g}}

	assert.Equal(t, []Gap{g}, s.GapsIn(utc(2024, 1, 2, 12).Add(30*time.Minute), utc(2024, 1, 2, 13)))
}
