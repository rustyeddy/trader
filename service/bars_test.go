package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func barsReq(from, to time.Time) BarsRequest {
	return BarsRequest{Instrument: "EURUSD", Interval: "h1", From: from, To: to}
}

func opens(bars []marketdata.Bar) []time.Time {
	var out []time.Time
	for _, b := range bars {
		out = append(out, b.Time)
	}
	return out
}

// pages follows the cursor from request to request and returns every page.
func pages(t *testing.T, req BarsRequest) []BarsPage {
	t.Helper()
	var all []BarsPage
	for {
		p, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err)
		all = append(all, p)
		if p.NextAfter.IsZero() {
			return all
		}
		require.Less(t, len(all), 1000, "pagination must end")
		req.After = p.NextAfter
	}
}

func TestReadBars_ReturnsTheRangeInOrderWithHalfOpenBounds(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 10)

	got, err := ReadBars(context.Background(), nil, barsReq(utc(2024, 1, 9, 2), utc(2024, 1, 9, 6)))

	require.NoError(t, err)
	assert.Equal(t, []time.Time{utc(2024, 1, 9, 2), utc(2024, 1, 9, 3), utc(2024, 1, 9, 4), utc(2024, 1, 9, 5)}, opens(got.Bars),
		"From is inclusive, To is exclusive, by opening time")
	assert.Equal(t, utc(2024, 1, 9, 3), got.Bars[0].AvailableAt, "the stored availability, one hour after it opens")
	assert.Equal(t, "oanda", got.Source)
	assert.Equal(t, "EURUSD", got.Instrument)
	assert.True(t, got.NextAfter.IsZero())
	assert.True(t, got.Coverage.Complete)
	assert.Equal(t, 1, got.Coverage.Summary.Loaded)
	assert.Empty(t, got.Coverage.Months)
	assert.Empty(t, got.Coverage.Gaps)
}

func TestReadBars_PagesNeitherRepeatNorOmitABarAcrossAMonthBoundary(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 31, 10), 30) // Jan 31 10:00 to Feb 1 15:00
	req := barsReq(utc(2024, 1, 1, 0), utc(2024, 3, 1, 0))
	req.Limit = 7
	whole, err := ReadBars(context.Background(), nil, BarsRequest{Instrument: "EURUSD", Interval: "h1", From: req.From, To: req.To, Limit: MaxBarsLimit})
	require.NoError(t, err)

	got := pages(t, req)

	var joined []marketdata.Bar
	for i, p := range got {
		if i < len(got)-1 {
			assert.Len(t, p.Bars, 7, "every page but the last is full")
		}
		joined = append(joined, p.Bars...)
	}
	assert.Equal(t, whole.Bars, joined, "the pages together are exactly the whole range, in order")
	assert.Len(t, got, 5, "30 bars in pages of 7")
	assert.True(t, got[len(got)-1].NextAfter.IsZero())
	for i := 1; i < len(joined); i++ {
		assert.True(t, joined[i].Time.After(joined[i-1].Time), "strictly ascending")
	}
}

func TestReadBars_TheSameRequestGivesTheSameBars(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 20)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 10, 0))
	req.Limit = 8

	first, err := ReadBars(context.Background(), nil, req)
	require.NoError(t, err)
	second, err := ReadBars(context.Background(), nil, req)
	require.NoError(t, err)

	assert.Equal(t, first, second)
}

func TestReadBars_AMissingMonthIsServedAsPartialAndDescribedInTheCoverage(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 31, 22), true), rec(utc(2024, 1, 31, 23), true))
	putRaw(t, "EURUSD", 2024, time.March, rec(utc(2024, 3, 1, 0), true), rec(utc(2024, 3, 1, 1), true)) // February has nothing
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 4, 1, 0)}, nil))
	req := barsReq(utc(2024, 1, 1, 0), utc(2024, 4, 1, 0))
	req.Limit = MaxBarsLimit

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err, "partial is the default")
	assert.Len(t, got.Bars, 4)
	assert.False(t, got.Coverage.Complete)
	assert.Equal(t, 1, got.Coverage.Summary.Missing)
	require.Len(t, got.Coverage.Months, 1)
	assert.Equal(t, MonthMissing, got.Coverage.Months[0].State)
	assert.Equal(t, time.February, got.Coverage.Months[0].Month)
	require.NotEmpty(t, got.Coverage.Gaps, "the rows between the two months are listed")
	var unexplained int
	for _, g := range got.Coverage.Gaps {
		if g.Kind == GapUnexplained {
			unexplained++
		}
	}
	assert.Positive(t, unexplained)
}

func TestReadBars_StrictTurnsAnIncompleteRangeIntoAnErrorWithTheSamePage(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 3)
	req := barsReq(utc(2024, 1, 1, 0), utc(2024, 3, 1, 0)) // February is missing
	partial, perr := ReadBars(context.Background(), nil, req)
	req.Strict = true

	strict, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, perr)
	require.ErrorIs(t, err, ErrBarsIncomplete)
	assert.Equal(t, partial, strict, "what was read and how it is described do not change")
	assert.False(t, strict.Coverage.Complete)
}

func TestReadBars_ABadMonthContributesItsGoodBarsAndIsReported(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 1), true), rec(utc(2024, 1, 9, 2), false))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	req := barsReq(utc(2024, 1, 1, 0), utc(2024, 2, 1, 0))

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Len(t, got.Bars, 2, "the good bars of a known-bad month")
	assert.False(t, got.Coverage.Complete)
	require.Len(t, got.Coverage.Months, 1)
	assert.Equal(t, MonthBad, got.Coverage.Months[0].State)
	assert.Equal(t, 1, got.Coverage.Months[0].Bad)
}

func TestReadBars_AStaleMonthIsNeverServedAndIsReported(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 3)
	require.NoError(t, store.Write(context.Background(), "oanda/canonical/EURUSD/2024/02/EURUSD-2024-02-h1.csv", []byte("# schema=canonical-v1\nold\n")))
	req := barsReq(utc(2024, 1, 1, 0), utc(2024, 3, 1, 0))

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Len(t, got.Bars, 3, "only January: a stale file is never used")
	assert.Equal(t, 1, got.Coverage.Summary.Stale)
	var stale []MonthStatus
	for _, m := range got.Coverage.Months {
		if m.State == MonthStale {
			stale = append(stale, m)
		}
	}
	require.Len(t, stale, 1)
	assert.Contains(t, stale[0].Reason, "not readable as canonical-v2")
}

func TestReadBars_ARangeWithNoFileAtAllIsNoData(t *testing.T) {
	storetest.Root(t)

	got, err := ReadBars(context.Background(), nil, barsReq(utc(2024, 1, 1, 0), utc(2024, 3, 1, 0)))

	require.ErrorIs(t, err, ErrNoData)
	assert.Empty(t, got.Bars)
	assert.Equal(t, 2, got.Coverage.Summary.Missing, "the page still says what is missing")
}

func TestReadBars_ACoverageGapIsListedOnExactlyOnePage(t *testing.T) {
	storetest.Root(t)
	// 20 hourly bars with one hour missing at 10:00 on a Tuesday: a gap the calendar
	// does not explain. Pages of 5 put the gap's neighbours on different pages.
	putRaw(t, "EURUSD", 2024, time.January, func() []oanda.Record {
		var out []oanda.Record
		for h := range 21 {
			if h == 10 {
				continue
			}
			out = append(out, rec(utc(2024, 1, 9, h), true))
		}
		return out
	}()...)
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 21))
	req.Limit = 5

	got := pages(t, req)

	var listed int
	for _, p := range got {
		for _, g := range p.Coverage.Gaps {
			listed++
			assert.Equal(t, GapUnexplained, g.Kind)
			assert.Equal(t, utc(2024, 1, 9, 10), g.Start)
		}
	}
	assert.Equal(t, 1, listed, "listed once across all pages, not zero and not twice")
	assert.False(t, got[0].Coverage.Complete, "the first page knows the range is not complete")
	assert.False(t, got[2].Coverage.Complete, "so does a page that still has the gap ahead of it or just behind its start")
	assert.True(t, got[len(got)-1].Coverage.Complete, "a page's coverage describes the range from its own start on: nothing is missing after it")
}

func TestReadBars_ClosuresAndKnownHolesAreListedAndStillComplete(t *testing.T) {
	storetest.Root(t)
	// EURUSD h1 2007-01-08 23:00 to 2007-01-09 21:00 is on the list of known provider holes.
	putRaw(t, "EURUSD", 2007, time.January, rec(utc(2007, 1, 8, 22), true), rec(utc(2007, 1, 9, 21), true))
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0)}, nil))

	got, err := ReadBars(context.Background(), nil, barsReq(utc(2007, 1, 1, 0), utc(2007, 1, 9, 22)))

	require.NoError(t, err)
	assert.True(t, got.Coverage.Complete, "a known provider hole is explained")
	require.Len(t, got.Coverage.Gaps, 1)
	assert.Equal(t, GapKnownHole, got.Coverage.Gaps[0].Kind, "but it is still listed")
	assert.Equal(t, 1, got.Coverage.Summary.GapsKnownHole)
}

func TestReadBars_AsOfLeavesOutBarsNotYetAvailable(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 10)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 10, 0))
	req.AsOf = utc(2024, 1, 9, 4) // the 03:00 bar closes at 04:00, the 04:00 bar at 05:00

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []time.Time{utc(2024, 1, 9, 0), utc(2024, 1, 9, 1), utc(2024, 1, 9, 2), utc(2024, 1, 9, 3)}, opens(got.Bars),
		"a bar is usable from its AvailableAt: no look-ahead")
	for _, b := range got.Bars {
		assert.False(t, b.AvailableAt.After(req.AsOf))
	}
	assert.True(t, got.NextAfter.IsZero())
	assert.Equal(t, utc(2024, 1, 9, 4), got.AsOf)
}

func TestReadBars_RefusesARequestItCannotRun(t *testing.T) {
	storetest.Root(t)
	good := barsReq(utc(2024, 1, 1, 0), utc(2024, 2, 1, 0))
	tests := map[string]func(*BarsRequest){
		"another source":          func(r *BarsRequest) { r.Source = "dukascopy" },
		"a negative limit":        func(r *BarsRequest) { r.Limit = -1 },
		"a limit over the max":    func(r *BarsRequest) { r.Limit = MaxBarsLimit + 1 },
		"an empty range":          func(r *BarsRequest) { r.To = r.From },
		"a reversed range":        func(r *BarsRequest) { r.From, r.To = r.To, r.From },
		"a position before":       func(r *BarsRequest) { r.After = r.From.Add(-time.Hour) },
		"a position at the end":   func(r *BarsRequest) { r.After = r.To },
		"an unsupported interval": func(r *BarsRequest) { r.Interval = "h4" },
		"a path in the name":      func(r *BarsRequest) { r.Instrument = "../x" },
		"no instrument":           func(r *BarsRequest) { r.Instrument = "" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			req := good
			mutate(&req)

			_, err := ReadBars(context.Background(), nil, req)

			assert.ErrorIs(t, err, ErrInvalidBarsRequest)
		})
	}
}

func TestReadBars_ACancelledContextReturnsItsError(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 3)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := ReadBars(cancelled, nil, barsReq(utc(2024, 1, 1, 0), utc(2024, 2, 1, 0)))

	assert.ErrorIs(t, err, context.Canceled)
}

// Coverage.From is where the window a page's coverage describes starts: the
// request's From on the first page and later on every continuation, so a saved page
// can show whether it is the whole range or the tail of a longer read (#830).
func TestReadBars_CoverageFromIsTheRequestFromOnlyOnTheFirstPage(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 20)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 20))
	req.Limit = 6

	got := pages(t, req)

	require.Greater(t, len(got), 2)
	assert.Equal(t, req.From, got[0].Coverage.From)
	assert.Equal(t, got[0].From, got[0].Coverage.From, "a first page starts where its range does")
	for i, p := range got[1:] {
		assert.Equal(t, p.Bars[0].Time, p.Coverage.From, "a continuation's coverage starts at its first bar")
		assert.True(t, p.Coverage.From.After(p.From), "page %d is not mistakable for a whole range", i+2)
		assert.Equal(t, time.UTC, p.Coverage.From.Location())
	}
	single, err := ReadBars(context.Background(), nil, BarsRequest{Instrument: "EURUSD", Interval: "h1", From: req.From, To: req.To, Limit: MaxBarsLimit})
	require.NoError(t, err)
	assert.Equal(t, single.From, single.Coverage.From, "a one-page range is whole")
}

func TestReadBars_CoverageFromOfAnEmptyContinuationIsJustAfterThePosition(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 4)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 10))
	req.After = utc(2024, 1, 9, 3) // the last bar: nothing follows it

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Empty(t, got.Bars)
	assert.Equal(t, req.After.Add(time.Nanosecond), got.Coverage.From)
	assert.True(t, got.Coverage.From.After(got.From))
}

// The first page's coverage starts at the request's From even when the series has no
// bar until later, so a range that opens with a gap is still seen to be whole.
func TestReadBars_CoverageFromOfAFirstPageIsTheRequestFromEvenIfItsFirstBarOpensLater(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 5), 4)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 10))

	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	require.NotEmpty(t, got.Bars)
	assert.True(t, got.Bars[0].Time.After(req.From))
	assert.Equal(t, req.From, got.Coverage.From)
}

// weekendData writes and builds hourly EURUSD quotes for every hour from Friday
// 2024-01-05 12:00 to Monday 2024-01-08 12:00 UTC, the weekly close included
// (Friday 22:00 to Sunday 22:00 UTC, 48 bars of it).
func weekendData(t *testing.T) (from, to time.Time) {
	t.Helper()
	from, to = utc(2024, 1, 5, 12), utc(2024, 1, 8, 12)
	var recs []oanda.Record
	for at := from; at.Before(to); at = at.Add(time.Hour) {
		recs = append(recs, quote(at, "1.10000", 2))
	}
	putRaw(t, "EURUSD", 2024, time.January, recs...)
	buildCanonical(t, janToMar("EURUSD"))
	return from, to
}

func TestReadBars_PagesOfTheRegularSessionNeitherSkipNorRepeatAcrossTheExcludedSpan(t *testing.T) {
	storetest.Root(t)
	from, to := weekendData(t)
	req := barsReq(from, to)
	whole, err := ReadBars(context.Background(), nil, req)
	require.NoError(t, err)
	require.Len(t, whole.Bars, 24)
	assert.Equal(t, SessionRegular, whole.Session)
	assert.Equal(t, 48, whole.Coverage.Summary.ExcludedBars)
	assert.True(t, whole.Coverage.Complete)

	for _, limit := range []int{1, 7, 10, 11} { // 10 ends a page on Friday's last bar
		req.Limit = limit
		var got []time.Time
		for i, p := range pages(t, req) {
			got = append(got, opens(p.Bars)...)
			assert.Equal(t, SessionRegular, p.Session)
			// The weekly close opens at Friday 22:00: a page whose window starts
			// before it has all of it ahead, one after the reopening none.
			want := 0
			if p.Coverage.From.Before(utc(2024, 1, 5, 22)) {
				want = 48
			}
			assert.Equal(t, want, p.Coverage.Summary.ExcludedBars, "limit %d page %d from %s", limit, i, p.Coverage.From)
		}
		assert.Equal(t, opens(whole.Bars), got, "limit %d", limit)
	}
}

func TestReadBars_AsRecordedServesEveryObservation(t *testing.T) {
	storetest.Root(t)
	from, to := weekendData(t)
	req := barsReq(from, to)
	req.AsRecorded, req.Limit = true, 10

	var got []time.Time
	for _, p := range pages(t, req) {
		got = append(got, opens(p.Bars)...)
		assert.Equal(t, SessionAsRecorded, p.Session)
		assert.Zero(t, p.Coverage.Summary.ExcludedBars)
	}

	require.Len(t, got, 72)
	assert.Equal(t, from, got[0])
	assert.Equal(t, to.Add(-time.Hour), got[71])
}

func TestReadBars_AContinuationCountsTheExclusionsStillAhead(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	// Two weekly closes: three Saturday bars in the first, two in the second.
	for _, at := range []time.Time{utc(2024, 1, 5, 20), utc(2024, 1, 6, 1), utc(2024, 1, 6, 2), utc(2024, 1, 6, 3),
		utc(2024, 1, 7, 22), utc(2024, 1, 7, 23), utc(2024, 1, 13, 1), utc(2024, 1, 13, 2), utc(2024, 1, 14, 22)} {
		recs = append(recs, quote(at, "1.10000", 2))
	}
	putRaw(t, "EURUSD", 2024, time.January, recs...)
	buildCanonical(t, janToMar("EURUSD"))
	req := barsReq(utc(2024, 1, 5, 20), utc(2024, 1, 15, 0))
	req.Limit = 1

	var counts []int
	for _, p := range pages(t, req) {
		counts = append(counts, p.Coverage.Summary.ExcludedBars)
	}

	// Pages: Friday 20:00, Sunday 22:00, Sunday 23:00, the next Sunday 22:00.
	assert.Equal(t, []int{5, 2, 2, 0}, counts)
}

func TestReadBars_CoverageIdentifiesTheMonthsFromThePageOn(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, quote(utc(2024, 1, 31, 23), "1.10000", 2))
	putRaw(t, "EURUSD", 2024, time.February, quote(utc(2024, 2, 1, 0), "1.10000", 2), quote(utc(2024, 2, 1, 1), "1.10000", 2))
	buildCanonical(t, janToMar("EURUSD"))
	req := barsReq(utc(2024, 1, 31, 23), utc(2024, 2, 1, 2))
	req.Limit = 1

	var months [][]time.Month
	for _, p := range pages(t, req) {
		var got []time.Month
		for _, in := range p.Coverage.Inputs {
			assert.NotEmpty(t, in.RawFingerprint)
			got = append(got, in.Month)
		}
		months = append(months, got)
	}

	assert.Equal(t, [][]time.Month{{time.January, time.February}, {time.February}, {time.February}}, months)
}

// A Saturday observation bounds the missing bars before it, but nothing selected
// follows them: they are in the missing tail, and not a gap as well.
func TestReadBars_BarsMissingBeforeAnExcludedObservationAreReportedOnce(t *testing.T) {
	fri19, fri20 := utc(2024, 1, 5, 19), utc(2024, 1, 5, 20)
	sat, nextSat := utc(2024, 1, 6, 1), utc(2024, 1, 13, 1)
	for name, tc := range map[string]struct {
		recorded []time.Time
		limit    int
		tail     int // bars missing after the last selected one
	}{
		"Friday 21:00 is missing":         {[]time.Time{fri19, fri20, sat}, 0, 1},
		"in pages":                        {[]time.Time{fri19, fri20, sat}, 1, 1},
		"only excluded bars are recorded": {[]time.Time{sat, nextSat}, 0, 120},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			var recs []oanda.Record
			for _, at := range tc.recorded {
				recs = append(recs, quote(at, "1.10000", 2))
			}
			putRaw(t, "EURUSD", 2024, time.January, recs...)
			buildCanonical(t, janToMar("EURUSD"))
			req := barsReq(tc.recorded[0], tc.recorded[len(tc.recorded)-1].Add(time.Hour))
			req.Limit = tc.limit

			all := pages(t, req)
			for _, p := range all {
				assert.Empty(t, p.Coverage.Gaps)
				assert.Zero(t, p.Coverage.Summary.GapsUnexplained)
				assert.Equal(t, tc.tail, p.Coverage.Summary.TailMissingBars)
				assert.False(t, p.Coverage.Complete)
			}
			require.NotNil(t, all[len(all)-1].Coverage.MissingTail)
			assert.Equal(t, tc.tail, all[len(all)-1].Coverage.MissingTail.Bars)

			// As recorded, the Saturday bar is served, so the same bars are a gap.
			req.AsRecorded = true
			all = pages(t, req)
			assert.Equal(t, 1, all[0].Coverage.Summary.GapsUnexplained)
			assert.Zero(t, all[0].Coverage.Summary.TailMissingBars)
			assert.Nil(t, all[len(all)-1].Coverage.MissingTail)
		})
	}
}

// A mixed range is refused with its coverage state, the audit's.
func TestReadBars_AMixedSeriesIsRefusedAsInvalid(t *testing.T) {
	mixSPY(t)

	page, err := ReadBars(context.Background(), nil, BarsRequest{Source: SourceStooq, Instrument: "SPY", Interval: "d1",
		From: utc(2024, 3, 28, 0), To: utc(2024, 4, 2, 0)})

	require.ErrorIs(t, err, ErrBarsMixed)
	assert.Empty(t, page.Bars)
	assert.False(t, page.Coverage.Complete)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid}, counts(page.Coverage.Qualification))
}

// Where the calendar cannot judge the tail the range is not complete, and the
// state still has what could be judged; it was an internal error.
func TestReadBars_ATailTheCalendarDoesNotCoverIsNotComplete(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, stooqRow("20240328", "10"))
	req := BarsRequest{Source: SourceStooq, Instrument: "SPY", Interval: "d1", From: utc(1998, 12, 1, 0), To: utc(2024, 3, 28, 0)} // before the only bar

	page, err := ReadBars(context.Background(), nil, req)
	req.Strict = true
	_, serr := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.False(t, page.Coverage.Complete)
	q := page.Coverage.Qualification
	assert.Equal(t, marketdata.CoverageIncomplete, q.State)
	assert.Equal(t, 1, q.UnknownMonths, "December 1998")
	assert.Positive(t, q.UnexplainedBars)
	assert.ErrorIs(t, serr, ErrBarsIncomplete)
}

// qualificationOf reads the page and returns its coverage state. A range with no
// file at all is still a page with a state.
func qualificationOf(t *testing.T, req BarsRequest) marketdata.Qualification {
	t.Helper()
	p, err := ReadBars(context.Background(), nil, req)
	if !errors.Is(err, ErrNoData) {
		require.NoError(t, err)
	}
	return counts(p.Coverage.Qualification)
}

// hoursBut writes January 2024 raw hours from the 9th to the 22nd, without those
// left out, and builds them.
func hoursBut(t *testing.T, leftOut ...time.Time) {
	t.Helper()
	var recs []oanda.Record
	for at := utc(2024, 1, 9, 0); at.Before(utc(2024, 1, 23, 0)); at = at.Add(time.Hour) {
		if !slices.Contains(leftOut, at) {
			recs = append(recs, rec(at, true))
		}
	}
	putRaw(t, "EURUSD", 2024, time.January, recs...)
	buildCanonical(t, janToMar("EURUSD"))
}

// rewriteRaw replaces a raw EURUSD h1 month of 2024 without building it, so it
// disagrees with the canonical file, and sweeps, as the nightly run would.
func rewriteRaw(t *testing.T, month time.Month, records ...oanda.Record) {
	t.Helper()
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: month}
	require.NoError(t, oanda.WritePartition(context.Background(), key, records, false))
	sweep(t)
}

// Later data the load reads does not change a replay's state (#848): a gap after
// as_of, a month that disagrees with its raw, a bad one, a missing one and a stale
// one.
func TestReadBars_AsOfStateIsTheSameForEveryToAfterIt(t *testing.T) {
	storetest.Root(t)
	// February is bad, March disagrees with its raw, April has no file and May's
	// cannot be read.
	putRaw(t, "EURUSD", 2024, time.February, rec(utc(2024, 2, 6, 0), true), rec(utc(2024, 2, 6, 1), false))
	putRaw(t, "EURUSD", 2024, time.March, rec(utc(2024, 3, 5, 0), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 2, 1, 0), To: utc(2024, 4, 1, 0)}, nil))
	rewriteRaw(t, time.March, rec(utc(2024, 3, 5, 0), true), rec(utc(2024, 3, 5, 1), true))
	require.NoError(t, store.Write(context.Background(), "oanda/canonical/EURUSD/2024/05/EURUSD-2024-05-h1.csv", []byte("# schema=canonical-v1\nold\n")))
	hoursBut(t, utc(2024, 1, 9, 10), utc(2024, 1, 18, 10))

	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 6, 1, 0))
	now, err := ReadBars(context.Background(), nil, req)
	require.NoError(t, err)
	// April's missing month is not counted as unknown: its bars are unexplained.
	assert.Equal(t, marketdata.CoverageInvalid, now.Coverage.Qualification.State, "without as_of the later months count")
	assert.Equal(t, 3, now.Coverage.Qualification.InvalidMonths)

	asOf := utc(2024, 1, 10, 0)
	req.AsOf = asOf
	want := marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 1}
	var bars []marketdata.Bar
	for _, to := range []time.Time{asOf.Add(time.Nanosecond), asOf.Add(time.Hour), utc(2024, 1, 18, 10), utc(2024, 1, 31, 0),
		utc(2024, 2, 1, 0), utc(2024, 2, 15, 0), utc(2024, 4, 1, 0), utc(2024, 5, 1, 0), utc(2024, 6, 1, 0)} {
		req.To = to
		p, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err)
		assert.Equal(t, want, counts(p.Coverage.Qualification), "to %s", to)
		if bars == nil {
			bars = p.Bars
		}
		assert.Equal(t, bars, p.Bars, "to %s", to)
	}
}

// The month containing as_of still counts whole: a bad record, or a disagreement
// with the raw, later in it than as_of.
func TestReadBars_AsOfStateStillJudgesTheMonthContainingIt(t *testing.T) {
	for name, tt := range map[string]struct {
		complete bool // of the later record
		rewrite  bool // the raw, after the build
	}{"a later bad record": {false, false}, "a later disagreement with the raw": {true, true}} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			recs := []oanda.Record{rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 25, 0), tt.complete)}
			putRaw(t, "EURUSD", 2024, time.January, recs...)
			buildCanonical(t, janToMar("EURUSD"))
			if tt.rewrite {
				rewriteRaw(t, time.January, recs[0])
			}
			req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 1))
			req.AsOf = utc(2024, 1, 9, 1)

			got := qualificationOf(t, req)

			assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}, got)
		})
	}
}

// A bar missing between recorded ones counts from the instant it would be
// available, for h1, d1 and a trade-price series.
func TestReadBars_AsOfStateCountsAMissingBarFromWhenItIsAvailable(t *testing.T) {
	for name, tt := range map[string]struct {
		build func(t *testing.T)
		req   BarsRequest
		due   time.Time
	}{
		"h1": {func(t *testing.T) { hoursBut(t, utc(2024, 1, 9, 10)) },
			barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 10, 0)), utc(2024, 1, 9, 11)},
		"d1": {func(t *testing.T) {
			key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawD1, Year: 2024, Month: time.January}
			require.NoError(t, oanda.WritePartition(context.Background(), key,
				[]oanda.Record{rec(utc(2024, 1, 8, 22), true), rec(utc(2024, 1, 10, 22), true)}, true))
			req := janToMar("EURUSD")
			req.Interval = "d1"
			buildCanonical(t, req)
		}, BarsRequest{Instrument: "EURUSD", Interval: "d1", From: utc(2024, 1, 8, 22), To: utc(2024, 1, 11, 0)}, utc(2024, 1, 10, 22)},
		"trade": {func(t *testing.T) { buildSPY(t, stooqRow("20240325", "10"), stooqRow("20240327", "10")) },
			BarsRequest{Source: SourceStooq, Instrument: "SPY", Interval: "d1", From: utc(2024, 3, 25, 0), To: utc(2024, 3, 28, 0)},
			utc(2024, 3, 26, 20)},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			tt.build(t)
			req := tt.req

			req.AsOf = tt.due.Add(-time.Nanosecond)
			before := qualificationOf(t, req)
			req.AsOf = tt.due
			at := qualificationOf(t, req)

			assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageComplete}, before)
			assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 1}, at)
		})
	}
}

// Of a gap that spans as_of only the bars due by then count.
func TestReadBars_AsOfStateCountsTheDuePartOfAGapSpanningIt(t *testing.T) {
	storetest.Root(t)
	hoursBut(t, utc(2024, 1, 9, 10), utc(2024, 1, 9, 11), utc(2024, 1, 9, 12), utc(2024, 1, 9, 13))
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 10, 0))
	req.AsOf = utc(2024, 1, 9, 12)

	got := qualificationOf(t, req)

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 2}, got)
}

// Every page follows the rule, and complete, strict reads and the listed gaps
// still count what is later than as_of.
func TestReadBars_AsOfStateOnContinuationPagesLeavesTheOtherCoverageAlone(t *testing.T) {
	storetest.Root(t)
	hoursBut(t, utc(2024, 1, 9, 10), utc(2024, 1, 18, 10))
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 23, 0))
	req.AsOf, req.Limit = utc(2024, 1, 10, 0), 5

	got := pages(t, req)

	require.Len(t, got, 5, "the 23 bars available, in pages of 5")
	for i, p := range got {
		want := marketdata.Qualification{State: marketdata.CoverageComplete}
		if i < 3 { // the windows that start before the 10:00 gap ends
			want = marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 1}
		}
		assert.Equal(t, want, counts(p.Coverage.Qualification), "page %d", i+1)
		assert.False(t, p.Coverage.Complete, "page %d: the later gap", i+1)
		assert.Positive(t, p.Coverage.Summary.GapsUnexplained, "page %d", i+1)
	}
	req.After, req.Strict = got[3].NextAfter, true
	_, err := ReadBars(context.Background(), nil, req)
	assert.ErrorIs(t, err, ErrBarsIncomplete, "a strict replay is still refused for a later gap")
}

// Without an as_of earlier than now every gap counts, those of bars dated after
// now included.
func TestReadBars_StateWithoutAPastAsOfCountsEveryGap(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2099, time.January, rec(utc(2099, 1, 6, 0), true), rec(utc(2099, 1, 6, 2), true))
	req := janToMar("EURUSD")
	req.From, req.To = utc(2099, 1, 1, 0), utc(2099, 2, 1, 0)
	buildCanonical(t, req)
	read := barsReq(utc(2099, 1, 6, 0), utc(2099, 1, 6, 3))
	want := marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 1}

	for name, asOf := range map[string]time.Time{"no as_of": {}, "an as_of later than now": utc(2098, 1, 1, 0)} {
		read.AsOf = asOf
		assert.Equal(t, want, qualificationOf(t, read), name)
	}
}

// A range with no file up to as_of has the same state for every `to`, whether or
// not a later month, which it then holds, makes it ErrNoData.
func TestReadBars_AsOfStateOfARangeWithNothingDueYetHeld(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 2, 6, 0), 3)
	req := barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 31, 0))
	req.AsOf = utc(2024, 1, 10, 0)
	want := marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}

	for _, to := range []time.Time{utc(2024, 1, 31, 0), utc(2024, 3, 1, 0)} {
		req.To = to
		assert.Equal(t, want, qualificationOf(t, req), "to %s", to)
	}
}

// The accepted exception to one as_of giving one state for every `to` (#863): the
// load refuses months that are not one series before the state is judged, even
// when only a month starting after as_of differs.
func TestReadBars_AsOfStateOfASeriesMixedOnlyLaterDependsOnTo(t *testing.T) {
	mixSPY(t)
	req := BarsRequest{Source: SourceStooq, Instrument: "SPY", Interval: "d1",
		From: utc(2024, 3, 28, 0), To: utc(2024, 4, 1, 0), AsOf: utc(2024, 3, 28, 20)}

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageComplete}, qualificationOf(t, req))

	req.To = req.To.Add(time.Nanosecond)
	page, err := ReadBars(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrBarsMixed)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid}, counts(page.Coverage.Qualification))
}
