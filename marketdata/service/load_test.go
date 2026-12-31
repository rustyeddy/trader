package service

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildMonth builds a canonical h1 month for EURUSD with one bar per given day, at
// 00:00 UTC, each good unless the row is marked incomplete.
func buildMonth(t *testing.T, year int, month time.Month, days ...int) {
	t.Helper()
	var rows []marketdata.SourceRow
	for i, d := range days {
		rows = append(rows, row(i+1, utc(year, month, d, 0)))
	}
	p := h1Source(rows...)
	p.Year, p.Month = year, month
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)
}

// buildHours builds the canonical h1 months that hold n consecutive hourly bars
// from start, one month per UTC month the run touches, so the bars have no gap.
func buildHours(t *testing.T, start time.Time, n int) {
	t.Helper()
	var rows []marketdata.SourceRow
	flush := func() {
		if len(rows) == 0 {
			return
		}
		first := rows[0].Bar.Time
		p := h1Source(rows...)
		p.Year, p.Month = first.Year(), first.Month()
		_, err := Build(context.Background(), p, builtAt)
		require.NoError(t, err)
		rows = nil
	}
	for i := range n {
		at := start.Add(time.Duration(i) * time.Hour)
		if len(rows) > 0 && rows[0].Bar.Time.Month() != at.Month() {
			flush()
		}
		rows = append(rows, row(len(rows)+1, at))
	}
	flush()
}

func janToMarch(mutate ...func(*LoadRequest)) LoadRequest {
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 3, 1, 0)}
	for _, m := range mutate {
		m(&req)
	}
	return req
}

func states(r LoadResult) []MonthState {
	var out []MonthState
	for _, m := range r.Months {
		out = append(out, m.State)
	}
	return out
}

// rewriteMeta reads a built month, changes its metadata and writes it back, to
// make a file from another build.
func rewriteMeta(t *testing.T, year int, month time.Month, mutate func(*canonical.Meta)) {
	t.Helper()
	key := canonical.Key{Source: "oanda", Symbol: "EURUSD", Interval: canonical.H1, Year: year, Month: month}
	f, err := canonical.Read(context.Background(), key)
	require.NoError(t, err)
	mutate(&f.Meta)
	require.NoError(t, canonical.Write(context.Background(), f))
}

func TestLoad_ReturnsTheMonthsBarsInOrderCutToTheRange(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, 1, 31, 20), 9) // Jan 31 20:00 to Feb 1 04:00, across two months
	req := janToMarch(func(r *LoadRequest) { r.From, r.To = utc(2024, 1, 31, 22), utc(2024, 2, 1, 2) })

	got, err := Load(context.Background(), req)

	require.NoError(t, err)
	var opens []time.Time
	for _, b := range got.Series.Bars {
		opens = append(opens, b.Time)
	}
	assert.Equal(t, []time.Time{utc(2024, 1, 31, 22), utc(2024, 1, 31, 23), utc(2024, 2, 1, 0), utc(2024, 2, 1, 1)}, opens,
		"[From, To) by opening time: 02:00 is the end and not included, 20:00 and 21:00 are before the start")
	assert.Equal(t, []MonthState{Loaded, Loaded}, states(got), "only the months the range touches")
	assert.Equal(t, "oanda", got.Series.Source)
	assert.Equal(t, "EURUSD", got.Series.Instrument)
	assert.Equal(t, "h1", got.Series.Interval)
	require.NoError(t, got.Series.Validate(), "Load returns a valid series across months without validating it again")
	assert.Equal(t, "EURUSD", got.Series.Bars[0].Instrument, "named from the file's key")
	assert.Equal(t, utc(2024, 1, 31, 23), got.Series.Bars[0].AvailableAt, "the stored availability")
	assert.Equal(t, utc(2024, 1, 31, 22), got.FirstBar, "the observed coverage, cut to the range")
	assert.Equal(t, utc(2024, 2, 1, 1), got.LastBar)
}

func TestLoad_TheObservedBoundsAreSetWhenTheLoadFailsAndZeroWithNoBar(t *testing.T) {
	storetest.Root(t)
	buildMonth(t, 2024, time.January, 2, 3) // February is missing

	failed, err := Load(context.Background(), janToMarch())
	empty, eerr := Load(context.Background(), janToMarch(func(r *LoadRequest) { r.From = utc(2024, 2, 1, 0) }))

	require.ErrorIs(t, err, ErrIncomplete)
	assert.Empty(t, failed.Series.Bars)
	assert.Equal(t, utc(2024, 1, 2, 0), failed.FirstBar, "the bars read from the usable months")
	assert.Equal(t, utc(2024, 1, 3, 0), failed.LastBar)
	require.ErrorIs(t, eerr, ErrIncomplete)
	assert.True(t, empty.FirstBar.IsZero(), "no bar, no coverage")
	assert.True(t, empty.LastBar.IsZero())
}

func TestLoad_ReportsEveryMonthWithItsCounts(t *testing.T) {
	storetest.Root(t)
	buildMonth(t, 2024, time.January, 2, 3)

	got, err := Load(context.Background(), janToMarch(func(r *LoadRequest) { r.AllowMissing = true }))

	require.NoError(t, err)
	require.Len(t, got.Months, 2)
	assert.Equal(t, MonthStatus{Year: 2024, Month: time.January, State: Loaded, Path: "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv", Good: 2,
		Digest: got.Months[0].Digest}, got.Months[0])
	assert.Contains(t, got.Months[0].Digest, "sha256:")
	assert.Equal(t, MonthStatus{Year: 2024, Month: time.February, State: Missing, Path: "oanda/canonical/EURUSD/2024/02/EURUSD-2024-02-h1.csv"}, got.Months[1])
}

func TestLoad_AMissingMonthFailsUnlessAllowed(t *testing.T) {
	storetest.Root(t)
	buildMonth(t, 2024, time.January, 2)
	buildMonth(t, 2024, time.March, 4) // a Monday: March 2 is a Saturday, outside the regular session
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 4, 1, 0) })

	strict, err := Load(context.Background(), req)
	req.AllowMissing = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, err, ErrIncomplete)
	var inc *IncompleteError
	require.True(t, errors.As(err, &inc))
	assert.Equal(t, "EURUSD", inc.Instrument)
	require.Len(t, inc.Months, 1)
	assert.Equal(t, Missing, inc.Months[0].State)
	assert.Equal(t, time.February, inc.Months[0].Month)
	assert.Empty(t, strict.Series.Bars, "nothing is returned for a refused load")
	assert.Equal(t, []MonthState{Loaded, Missing, Loaded}, states(strict), "but every month's status is")
	require.NoError(t, aerr)
	assert.Len(t, allowed.Series.Bars, 2, "the series has a gap where the month is missing")
}

func TestLoad_ABadMonthFailsUnlessAllowedAndIsStillReportedBad(t *testing.T) {
	storetest.Root(t)
	bad := row(2, utc(2024, 1, 2, 1))
	bad.Complete = false
	p := h1Source(row(1, utc(2024, 1, 2, 0)), bad)
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0) })

	_, strictErr := Load(context.Background(), req)
	req.AllowBad = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, strictErr, ErrIncomplete)
	require.NoError(t, aerr)
	assert.Len(t, allowed.Series.Bars, 1, "the good bar of a known-bad month")
	assert.Equal(t, MonthStatus{Year: 2024, Month: time.January, State: Bad, Path: allowed.Months[0].Path, Good: 1, Bad: 1, Reason: "1 bad records",
		BadReasons: map[string]int{"incomplete": 1}, Digest: allowed.Months[0].Digest}, allowed.Months[0], "the bad records are counted by reason")
}

func TestLoad_AStaleMonthIsNeverUsed(t *testing.T) {
	for name, mutate := range map[string]func(*canonical.Meta){
		"builder":             func(m *canonical.Meta) { m.BuilderVersion = "builder-v0" },
		"validator":           func(m *canonical.Meta) { m.ValidatorVersion = "validator-v0" },
		"availability policy": func(m *canonical.Meta) { m.AvailabilityPolicy = "scheduled-close-v0" },
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			buildMonth(t, 2024, time.January, 2)
			rewriteMeta(t, 2024, time.January, mutate)
			req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0); r.AllowBad, r.AllowMissing = true, true })

			got, err := Load(context.Background(), req)

			require.ErrorIs(t, err, ErrIncomplete, "no allow flag admits a stale month")
			assert.Equal(t, Stale, got.Months[0].State)
			assert.NotEmpty(t, got.Months[0].Reason)
			assert.Empty(t, got.Series.Bars)
		})
	}
}

func TestLoad_AFileThatIsNotCanonicalV2IsStale(t *testing.T) {
	storetest.Root(t)
	path := "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv"
	require.NoError(t, store.Write(context.Background(), path, []byte("# schema=canonical-v1\nold,format\n")))

	got, err := Load(context.Background(), janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0) }))

	require.ErrorIs(t, err, ErrIncomplete)
	assert.Equal(t, Stale, got.Months[0].State)
	assert.Contains(t, got.Months[0].Reason, "canonical-v2")
}

func TestLoad_ARebuildMakesAStaleMonthLoadable(t *testing.T) {
	storetest.Root(t)
	buildMonth(t, 2024, time.January, 2)
	rewriteMeta(t, 2024, time.January, func(m *canonical.Meta) { m.BuilderVersion = "builder-v0" })
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0) })
	_, err := Load(context.Background(), req)
	require.ErrorIs(t, err, ErrIncomplete)

	buildMonth(t, 2024, time.January, 2) // Build replaces a file from another build
	got, err := Load(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, []MonthState{Loaded}, states(got))
}

func TestLoad_RefusesARequestItCannotRun(t *testing.T) {
	storetest.Root(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx    context.Context
		mutate func(*LoadRequest)
		want   error
	}{
		"no source":     {context.Background(), func(r *LoadRequest) { r.Source = "" }, ErrInvalidRequest},
		"no instrument": {context.Background(), func(r *LoadRequest) { r.Instrument = "" }, ErrInvalidRequest},
		"h4":            {context.Background(), func(r *LoadRequest) { r.Interval = "h4" }, ErrUnsupportedInterval},
		"empty range":   {context.Background(), func(r *LoadRequest) { r.To = r.From }, ErrInvalidRequest},
		"reversed":      {context.Background(), func(r *LoadRequest) { r.From, r.To = r.To, r.From }, ErrInvalidRequest},
		"traversal":     {context.Background(), func(r *LoadRequest) { r.Instrument = "../x" }, ErrInvalidRequest},
		"cancelled":     {cancelled, func(*LoadRequest) {}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(tc.ctx, janToMarch(tc.mutate))

			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestIncompleteError_NamesTheInstrumentAndMonths(t *testing.T) {
	err := &IncompleteError{Instrument: "EURUSD", Months: []MonthStatus{
		{Year: 2024, Month: time.February, State: Missing}, {Year: 2024, Month: time.March, State: Stale},
	}}

	assert.Contains(t, err.Error(), "EURUSD")
	assert.Contains(t, err.Error(), "2024-02 missing")
	assert.Contains(t, err.Error(), "2024-03 stale")
	assert.ErrorIs(t, err, ErrIncomplete)
}

// gapped builds bars on Tuesday January 9 2024 at the given hours (UTC), one
// build, so what lies between them is a gap. Not January 2: the year-end holiday
// window runs to then.
func gapped(t *testing.T, hours ...int) {
	t.Helper()
	var rows []marketdata.SourceRow
	for i, h := range hours {
		rows = append(rows, row(i+1, utc(2024, 1, 9, h)))
	}
	p := h1Source(rows...)
	p.Year, p.Month = 2024, time.January
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)
}

func TestLoad_AnInteriorGapTheCalendarDoesNotExplainFailsUnlessAllowed(t *testing.T) {
	storetest.Root(t)
	gapped(t, 0, 1, 5, 6) // 02:00 to 04:00 are missing
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0) })

	strict, err := Load(context.Background(), req)
	req.AllowMissing = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, err, ErrIncomplete)
	var inc *IncompleteError
	require.True(t, errors.As(err, &inc))
	assert.Empty(t, inc.Months, "every month loaded; the gap is what stopped it")
	assert.Equal(t, []Gap{{Kind: Unexplained, Start: utc(2024, 1, 9, 2), End: utc(2024, 1, 9, 5), Bars: 3}}, inc.Gaps)
	assert.Contains(t, err.Error(), "gap unexplained 2024-01-09T02:00Z 2024-01-09T05:00Z, 3 bars")
	assert.Empty(t, strict.Series.Bars, "nothing is returned for a refused load")
	assert.Equal(t, []MonthState{Loaded}, states(strict), "but the months are reported")
	assert.Equal(t, inc.Gaps, strict.Gaps)
	require.NoError(t, aerr)
	assert.Len(t, allowed.Series.Bars, 4)
	assert.Equal(t, inc.Gaps, allowed.Gaps, "an allowed gap is still reported")
}

func TestLoad_AGapAcrossAMissingMonthIsAnInteriorGap(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, 1, 31, 22), 2)
	buildHours(t, utc(2024, 3, 1, 0), 2)
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 3, 2, 0); r.AllowMissing = true })

	got, err := Load(context.Background(), req)

	require.NoError(t, err)
	// February 2024 has 29*24 hours, 4 weekends of 48 closed hours among them; the
	// weekends split it into five gaps and are not themselves gaps.
	require.Len(t, got.Gaps, 5)
	bars := 0
	for _, g := range got.Gaps {
		assert.Equal(t, Unexplained, g.Kind)
		bars += g.Bars
	}
	assert.Equal(t, utc(2024, 2, 1, 0), got.Gaps[0].Start)
	assert.Equal(t, utc(2024, 3, 1, 0), got.Gaps[4].End)
	assert.Equal(t, 29*24-4*48, bars)
}

func TestLoad_TheWeeklyCloseIsNotAGapAndTheEndsOfTheRangeAreNotJudged(t *testing.T) {
	storetest.Root(t)
	// Friday Jan 5 2024 21:00 UTC is 16:00 in New York, the last hour before the
	// close; the market reopens Sunday 17:00 New York, 22:00 UTC.
	var rows []marketdata.SourceRow
	for i, at := range []time.Time{utc(2024, 1, 5, 20), utc(2024, 1, 5, 21), utc(2024, 1, 7, 22), utc(2024, 1, 7, 23)} {
		rows = append(rows, row(i+1, at))
	}
	jan := h1Source(rows...)
	jan.Year, jan.Month = 2024, time.January
	_, err := Build(context.Background(), jan, builtAt)
	require.NoError(t, err)
	req := janToMarch(func(r *LoadRequest) { r.From, r.To = utc(2024, 1, 1, 0), utc(2024, 1, 31, 0) })

	got, err := Load(context.Background(), req)

	require.NoError(t, err, "the bars before the first and after the last are not judged, and the weekend is not a gap")
	assert.Len(t, got.Series.Bars, 4)
	assert.Empty(t, got.Gaps, "a weekend is not reported")
}

func TestLoad_AYearEndHolidayIsReportedAsAKnownClosure(t *testing.T) {
	storetest.Root(t)
	// Christmas 2024: the market closed after Tuesday December 24 16:00 New York
	// (21:00 UTC) and reopened Wednesday 17:00 (22:00 UTC).
	var rows []marketdata.SourceRow
	for i, at := range []time.Time{utc(2024, 12, 24, 20), utc(2024, 12, 24, 21), utc(2024, 12, 25, 22), utc(2024, 12, 25, 23)} {
		rows = append(rows, row(i+1, at))
	}
	dec := h1Source(rows...)
	dec.Year, dec.Month = 2024, time.December
	_, err := Build(context.Background(), dec, builtAt)
	require.NoError(t, err)
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0)}

	got, err := Load(context.Background(), req)

	require.NoError(t, err, "a holiday closure is never an error")
	assert.Len(t, got.Series.Bars, 4)
	assert.Equal(t, []Gap{{Kind: KnownClosure, Start: utc(2024, 12, 24, 22), End: utc(2024, 12, 25, 22), Bars: 24}}, got.Gaps)
}

// holeMonth builds EURUSD h1 January 2007 with bars at the given times only. The
// reviewed list of known provider holes has EURUSD h1 from 2007-01-08 23:00 to
// 2007-01-09 21:00 (OANDA has no candles for it).
func holeMonth(t *testing.T, opens ...time.Time) {
	t.Helper()
	var rows []marketdata.SourceRow
	for i, at := range opens {
		rows = append(rows, row(i+1, at))
	}
	p := h1Source(rows...)
	p.Year, p.Month = 2007, time.January
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)
}

func TestLoad_ARunOnTheKnownProviderHolesListIsReportedAndIsNotAnError(t *testing.T) {
	storetest.Root(t)
	holeMonth(t, utc(2007, 1, 8, 22), utc(2007, 1, 9, 21))
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0)}

	got, err := Load(context.Background(), req)

	require.NoError(t, err, "a known provider hole never fails a strict load")
	assert.Len(t, got.Series.Bars, 2)
	assert.Equal(t, []Gap{{Kind: KnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22}}, got.Gaps)
}

func TestLoad_AGapThatOutgrowsTheListedRunStillFailsForTheRest(t *testing.T) {
	storetest.Root(t)
	holeMonth(t, utc(2007, 1, 8, 22), utc(2007, 1, 9, 22)) // 21:00 is missing too, and is not listed
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0)}

	strict, err := Load(context.Background(), req)
	req.AllowMissing = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, err, ErrIncomplete)
	var inc *IncompleteError
	require.True(t, errors.As(err, &inc))
	assert.Equal(t, []Gap{{Kind: Unexplained, Start: utc(2007, 1, 9, 21), End: utc(2007, 1, 9, 22), Bars: 1}}, inc.Gaps, "only the unlisted hour fails")
	assert.Equal(t, KnownHole, strict.Gaps[0].Kind, "the listed part is still reported")
	require.NoError(t, aerr)
	assert.Len(t, allowed.Gaps, 2)
}

func TestLoad_AnotherInstrumentDoesNotInheritAListedRun(t *testing.T) {
	storetest.Root(t)
	var rows []marketdata.SourceRow
	for i, at := range []time.Time{utc(2007, 1, 8, 22), utc(2007, 1, 9, 21)} {
		rows = append(rows, row(i+1, at))
	}
	p := h1Source(rows...)
	p.Instrument, p.Year, p.Month = "GBPUSD", 2007, time.January
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)

	_, lerr := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "GBPUSD", Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0)})

	assert.ErrorIs(t, lerr, ErrIncomplete, "the list names EURUSD, not GBPUSD")
}

func TestLoad_SkipStaleServesTheOtherMonthsAndStillReportsTheStaleOne(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, 1, 31, 22), 4) // Jan 31 22:00 to Feb 1 01:00: one bar pair in each month
	rewriteMeta(t, 2024, time.February, func(m *canonical.Meta) { m.BuilderVersion = "builder-v0" })
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 3, 1, 0); r.AllowMissing = true })

	strict, err := Load(context.Background(), req)
	req.SkipStale = true
	skipped, serr := Load(context.Background(), req)

	require.ErrorIs(t, err, ErrIncomplete, "a stale month fails the load unless it is skipped")
	assert.Equal(t, []MonthState{Loaded, Stale}, states(strict))
	require.NoError(t, serr)
	assert.Equal(t, []MonthState{Loaded, Stale}, states(skipped), "still reported as stale")
	assert.Len(t, skipped.Series.Bars, 2, "only the January bars: a stale month's bars are never used")
	assert.Equal(t, utc(2024, 1, 31, 23), skipped.Series.Bars[1].Time)
}

func spyLoad(from, to time.Time) LoadRequest {
	return LoadRequest{Source: "stooq", Instrument: "SPY", Interval: "d1", From: from, To: to}
}

func TestLoad_ATradeSeriesComesWithItsDataAndNoGapForClosures(t *testing.T) {
	storetest.Root(t)
	// 28 March, Good Friday the 29th, a weekend, then 1 April.
	built, err := BuildSeries(context.Background(), days("one", day(time.March, 28), day(time.April, 1)), builtAt)
	require.NoError(t, err)

	got, err := Load(context.Background(), spyLoad(day(time.March, 1), day(time.May, 1)))

	require.NoError(t, err)
	require.Len(t, got.Series.Bars, 2)
	assert.Empty(t, got.Gaps)
	assert.Equal(t, &DataInfo{AvailabilityPolicy: "us-equity-close-v2", Calendar: "us-equity-calendar-v3", PriceBasis: "trade",
		Currency: "USD", VolumeUnit: "shares", Adjustment: "total-return", AdjustmentEvidence: "observed",
		SnapshotFingerprint: canonical.Fingerprint([]byte("one")), SnapshotAsOf: "2026-09-10", Version: built.Version}, got.Data)
	require.NoError(t, got.Series.Validate())
}

func TestLoad_AMissingSessionIsAnUnexplainedGap(t *testing.T) {
	storetest.Root(t)
	_, err := BuildSeries(context.Background(), days("one", day(time.March, 4), day(time.March, 6)), builtAt)
	require.NoError(t, err)
	req := spyLoad(day(time.March, 1), day(time.April, 1))

	got, err := Load(context.Background(), req)

	assert.ErrorIs(t, err, ErrIncomplete)
	assert.NotNil(t, got.Data)
	require.Len(t, got.Gaps, 1)
	assert.Equal(t, Gap{Kind: Unexplained, Start: utc(2024, 3, 5, 14).Add(30 * time.Minute),
		End: utc(2024, 3, 6, 14).Add(30 * time.Minute), Bars: 1}, got.Gaps[0])
	req.AllowMissing = true
	got, err = Load(context.Background(), req)
	require.NoError(t, err)
	assert.Len(t, got.Series.Bars, 2)
}

func TestLoad_MonthsOfDifferentSeriesNeverLoadWhateverIsAllowed(t *testing.T) {
	april := canonical.Key{Source: "stooq", Symbol: "SPY", Interval: canonical.D1, Year: 2024, Month: time.April}
	for name, mutate := range map[string]func(*canonical.Meta){
		"snapshot":         func(m *canonical.Meta) { m.Trade.SnapshotFingerprint = canonical.Fingerprint([]byte("two")) },
		"currency":         func(m *canonical.Meta) { m.Trade.Currency = "EUR" },
		"adjustment":       func(m *canonical.Meta) { m.Trade.Adjustment = canonical.AdjustmentSplit },
		"data description": func(m *canonical.Meta) { m.Trade.SnapshotAsOf = "2026-09-11" },
		"stale as well": func(m *canonical.Meta) {
			m.BuilderVersion, m.Trade.SnapshotFingerprint = "old", canonical.Fingerprint([]byte("two"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			ctx := context.Background()
			_, err := BuildSeries(ctx, days("one", day(time.March, 28), day(time.April, 1)), builtAt)
			require.NoError(t, err)
			f := spyFile(t, april.Month)
			mutate(&f.Meta)
			tamper(t, f)
			req := spyLoad(day(time.March, 1), day(time.May, 1))
			req.AllowBad, req.AllowMissing, req.SkipStale = true, true, true

			got, err := Load(ctx, req)

			assert.ErrorIs(t, err, ErrMixedSeries)
			assert.Empty(t, got.Series.Bars)
		})
	}
}

func TestLoad_ATradeFileFromAnotherBuildIsStale(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 4)), builtAt)
	require.NoError(t, err)
	req := spyLoad(day(time.March, 1), day(time.April, 1))
	for want, mutate := range map[string]func(*canonical.Meta){
		`builder "builder-v1"`:     func(m *canonical.Meta) { m.BuilderVersion = BuilderVersion },
		`validator "validator-v1"`: func(m *canonical.Meta) { m.ValidatorVersion = ValidatorVersion },
	} {
		f := spyFile(t, time.March)
		original := f.Meta
		mutate(&f.Meta)
		tamper(t, f)

		got, err := Load(ctx, req)

		assert.ErrorIs(t, err, ErrIncomplete)
		assert.Equal(t, Stale, got.Months[0].State)
		assert.Contains(t, got.Months[0].Reason, want)
		f.Meta = original
		tamper(t, f)
	}
	rewrite(t, spyKey(time.March), []byte("junk"))
	got, err := Load(ctx, req)
	assert.ErrorIs(t, err, ErrIncomplete)
	assert.Contains(t, got.Months[0].Reason, "not readable as canonical-trade-v1")
}

// TestLoad_APublicationDuringALoadIsNotSeen publishes a new version of the series
// after a load has read March and before it reads April. The load resolved the
// series once, so it reads April from the version it started with: one snapshot,
// not ErrMixedSeries. The next load reads the new version.
func TestLoad_APublicationDuringALoadIsNotSeen(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	first, err := BuildSeries(ctx, days("one", day(time.March, 28), day(time.April, 1)), builtAt)
	require.NoError(t, err)
	var second SeriesBuild
	reads := 0
	readMonth = func(ctx context.Context, s canonical.Series, k canonical.Key) (canonical.File, error) {
		f, err := s.Read(ctx, k)
		reads++
		if reads == 1 { // March is read; April is not yet
			next := days("two", day(time.March, 28), day(time.April, 1))
			next.Partitions[1].Rows[0].Bar.Trade.Close = px("500.25")
			var perr error
			second, perr = BuildSeries(ctx, next, builtAt.Add(time.Hour))
			require.NoError(t, perr)
		}
		return f, err
	}
	t.Cleanup(func() {
		readMonth = func(ctx context.Context, s canonical.Series, k canonical.Key) (canonical.File, error) {
			return s.Read(ctx, k)
		}
	})

	got, err := Load(ctx, spyLoad(day(time.March, 1), day(time.May, 1)))

	require.NoError(t, err)
	require.NotEqual(t, first.Version, second.Version, "a new version was switched in during the load")
	assert.Equal(t, first.Fingerprint, got.Data.SnapshotFingerprint)
	require.Len(t, got.Series.Bars, 2)
	assert.NotEqual(t, px("500.25"), got.Series.Bars[1].Trade.Close, "April is the old version's")
	assert.Equal(t, filepath.Join("stooq", "versions", "SPY", "d1", first.Version, "2024", "04", "SPY-2024-04-d1.csv"), got.Months[1].Path)

	after, err := Load(ctx, spyLoad(day(time.March, 1), day(time.May, 1)))
	require.NoError(t, err)
	assert.Equal(t, second.Fingerprint, after.Data.SnapshotFingerprint)
	assert.Equal(t, px("500.25"), after.Series.Bars[1].Trade.Close)
}

// TestSeriesFirstExpectedSession_FollowsTheSeriesAvailabilityPolicy: the same
// session is expected from 16:00 New York for Stooq (us-equity-close-v2) and only
// from 04:15 the next day for Alpaca (us-equity-overnight-v1). FirstExpectedSession
// keeps its signature and Stooq's meaning.
func TestSeriesFirstExpectedSession_FollowsTheSeriesAvailabilityPolicy(t *testing.T) {
	from, to := day(time.November, 27), day(time.November, 28)
	open := utc(2024, 11, 27, 14).Add(30 * time.Minute)
	for _, tc := range []struct {
		source string
		now    time.Time
		want   bool
	}{
		{"stooq", utc(2024, 11, 27, 21), true},
		{"alpaca", utc(2024, 11, 27, 21), false},
		{"alpaca", utc(2024, 11, 28, 9).Add(14 * time.Minute), false},
		{"alpaca", utc(2024, 11, 28, 9).Add(15 * time.Minute), true},
	} {
		got, ok, err := SeriesFirstExpectedSession(tc.source, "SPY", "d1", from, to, tc.now)
		require.NoError(t, err)
		assert.Equal(t, tc.want, ok, "%s at %s", tc.source, tc.now)
		if ok {
			assert.Equal(t, open, got)
		}
	}
	_, _, err := SeriesFirstExpectedSession("alpaca", "DIA", "d1", from, to, utc(2024, 12, 1, 0))
	assert.ErrorIs(t, err, ErrUnsupportedSeries)

	for now, want := range map[time.Time]bool{utc(2024, 11, 27, 20).Add(59 * time.Minute): false, utc(2024, 11, 27, 21): true} {
		got, ok, err := FirstExpectedSession(from, to, now)
		require.NoError(t, err)
		assert.Equal(t, want, ok, "close-v2 at %s", now)
		if ok {
			assert.Equal(t, open, got)
		}
	}
}

func TestLoad_TradeQuestionsAskTheProfilesCalendar(t *testing.T) {
	setProfileCalendar(t, seriesID{"stooq", "SPY", "d1"}, "cme-equity-index-v1")
	from, to := day(time.March, 1), day(time.March, 12)

	_, _, err := SeriesFirstExpectedSession("stooq", "SPY", "d1", from, to, to)
	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar, "SeriesFirstExpectedSession")

	_, err = UnexplainedBetween("stooq", "SPY", "d1", true, from, to)
	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar, "UnexplainedBetween")

	_, err = KnownHolesIn("stooq", "SPY", "d1", true, from, to)
	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar, "KnownHolesIn")

	_, err = MissingTail(MissingTailRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		Data: &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}, From: from, To: to, AsOf: to})
	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar, "MissingTail")
}

func TestUnexplainedBetween_TradeDataNeedsAProfile(t *testing.T) {
	_, err := UnexplainedBetween("stooq", "DIA", "d1", true, day(time.March, 1), day(time.March, 12))

	assert.ErrorIs(t, err, ErrUnsupportedSeries)
}

// "" means quote data to canonical.KnownHolesIn, so a trade profile without a
// calendar must not reach it.
func TestKnownHolesIn_ATradeProfileWithNoCalendarIsUnknown(t *testing.T) {
	setProfileCalendar(t, seriesID{"stooq", "SPY", "d1"}, "")

	_, err := KnownHolesIn("stooq", "SPY", "d1", true, day(time.March, 1), day(time.March, 12))

	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar)
}

// An unprofiled series has no calendar to count a listed hole with: the hole is
// an error, not left out.
func TestSeriesGaps_AListedHoleOfUnprofiledTradeDataIsAnError(t *testing.T) {
	req := LoadRequest{Source: "oanda", Instrument: "USDJPY", Interval: "h1",
		From: utc(2022, 8, 28, 0), To: utc(2022, 8, 30, 0)}
	bar := utc(2022, 8, 29, 12)

	_, err := seriesGaps(req, LoadResult{FirstBar: bar, LastBar: bar}, true)

	assert.ErrorIs(t, err, ErrUnsupportedSeries)
}

func TestStaleReason_ATradeFileMustRecordTheProfilesCalendarAndVolumeUnit(t *testing.T) {
	meta := func(calendar, unit string) canonical.Meta {
		return canonical.Meta{AvailabilityPolicy: canonical.PolicyUSEquityCloseV2, BuilderVersion: TradeBuilderVersion,
			ValidatorVersion: TradeValidatorVersion, Trade: &canonical.TradeMeta{Calendar: calendar, VolumeUnit: unit}}
	}
	k := spyKey(time.March)

	assert.Empty(t, staleReason(k, meta(canonical.CalendarUSEquityV3, canonical.VolumeShares)))
	assert.Equal(t, `calendar "x", in force "us-equity-calendar-v3"`, staleReason(k, meta("x", canonical.VolumeShares)))
	assert.Equal(t, `volume unit "contracts", in force "shares"`, staleReason(k, meta(canonical.CalendarUSEquityV3, "contracts")))
}

// The US clocks change on 2024-03-10 and 2024-11-03, so the weekly close is 47
// hours long over one and 49 over the other: a UTC-day or fixed-hour rule fails.
func TestLoad_TheRegularSessionFollowsNewYorkTimeAcrossBothClockChanges(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		start                 time.Time
		lastFriday, reopening time.Time
		excluded              int
	}{
		{"spring forward", utc(2024, time.March, 8, 12), utc(2024, time.March, 8, 21), utc(2024, time.March, 10, 21), 47},
		{"fall back", utc(2024, time.November, 1, 12), utc(2024, time.November, 1, 20), utc(2024, time.November, 3, 22), 49},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			buildHours(t, tc.start, 72)
			req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: tc.start, To: tc.start.Add(72 * time.Hour)}

			regular, err := Load(context.Background(), req)
			require.NoError(t, err)
			req.AsRecorded = true
			recorded, err := Load(context.Background(), req)
			require.NoError(t, err)

			assert.Len(t, recorded.Series.Bars, 72, "every observation is still there")
			assert.Empty(t, recorded.Excluded)
			assert.Len(t, regular.Excluded, tc.excluded)
			require.Len(t, regular.Series.Bars, 72-tc.excluded)
			assert.Empty(t, regular.Gaps, "the excluded span is the weekly close, not a gap")
			var times []time.Time
			for _, b := range regular.Series.Bars {
				times = append(times, b.Time)
			}
			i := slices.Index(times, tc.lastFriday)
			require.GreaterOrEqual(t, i, 0, "Friday 16:00 New York stays")
			assert.Equal(t, tc.reopening, times[i+1], "the next bar is Sunday 17:00 New York, which stays")
			require.Equal(t, 72, regular.Months[0].Good, "the file's counts are the file's")
		})
	}
}

func TestLoad_TheRegularSessionOfD1BarsDropsFridayAndSaturdayOpenings(t *testing.T) {
	for _, tc := range []struct {
		name string
		opens,
		regular []time.Time
	}{
		{"spring forward",
			[]time.Time{utc(2024, time.March, 7, 22), utc(2024, time.March, 8, 22), utc(2024, time.March, 9, 22), utc(2024, time.March, 10, 21), utc(2024, time.March, 11, 21)},
			[]time.Time{utc(2024, time.March, 7, 22), utc(2024, time.March, 10, 21), utc(2024, time.March, 11, 21)}},
		{"fall back",
			[]time.Time{utc(2024, time.October, 31, 21), utc(2024, time.November, 1, 21), utc(2024, time.November, 2, 21), utc(2024, time.November, 3, 22), utc(2024, time.November, 4, 22)},
			[]time.Time{utc(2024, time.October, 31, 21), utc(2024, time.November, 3, 22), utc(2024, time.November, 4, 22)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			months := map[time.Month][]marketdata.SourceRow{}
			for _, at := range tc.opens {
				months[at.Month()] = append(months[at.Month()], row(len(months[at.Month()])+1, at))
			}
			for m, rows := range months {
				p := h1Source(rows...)
				p.Interval, p.Year, p.Month = "d1", 2024, m
				_, err := Build(context.Background(), p, builtAt)
				require.NoError(t, err)
			}
			req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "d1", From: tc.opens[0], To: tc.opens[len(tc.opens)-1].Add(time.Hour)}

			regular, err := Load(context.Background(), req)
			require.NoError(t, err)
			req.AsRecorded = true
			recorded, err := Load(context.Background(), req)
			require.NoError(t, err)

			opened := func(bars []marketdata.Bar) (out []time.Time) {
				for _, b := range bars {
					out = append(out, b.Time)
				}
				return out
			}
			assert.Equal(t, tc.regular, opened(regular.Series.Bars))
			assert.Len(t, regular.Excluded, 2)
			assert.Equal(t, tc.opens, opened(recorded.Series.Bars))
		})
	}
}

func TestLoad_ARangeOfOnlyExcludedBarsIsEmptyAndCounted(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, time.January, 6, 0), 5) // a Saturday

	got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1",
		From: utc(2024, time.January, 6, 0), To: utc(2024, time.January, 7, 0)})

	require.NoError(t, err)
	assert.Empty(t, got.Series.Bars)
	assert.Len(t, got.Excluded, 5)
	assert.True(t, got.FirstBar.IsZero() && got.LastBar.IsZero(), "no observed coverage of the selection")
}

func TestLoad_AFailedLoadStillCountsWhatWasExcluded(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, time.January, 6, 0), 5) // a Saturday

	got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1",
		From: utc(2024, time.January, 6, 0), To: utc(2024, time.March, 1, 0)})

	require.ErrorIs(t, err, ErrIncomplete) // February is missing
	assert.Len(t, got.Excluded, 5)
}

func TestRegularSession_AnIntervalWithNoCalendarIsAnError(t *testing.T) {
	_, _, err := regularSession("h4", []marketdata.Bar{{Time: utc(2024, 1, 2, 0)}})
	assert.ErrorIs(t, err, canonical.ErrUnsupportedInterval)
}

func TestLoad_AMissingReopeningBarIsFoundBehindAnExcludedObservation(t *testing.T) {
	storetest.Root(t)
	saturday, reopening := utc(2024, time.January, 6, 12), utc(2024, time.January, 7, 22)
	after := reopening.Add(time.Hour)
	_, err := Build(context.Background(), h1Source(row(1, saturday), row(2, after)), builtAt)
	require.NoError(t, err)
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: saturday, To: utc(2024, time.January, 8, 0)}
	missing := []Gap{{Kind: Unexplained, Start: reopening, End: after, Bars: 1}}

	strict, serr := Load(context.Background(), req)
	req.AllowMissing = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, serr, ErrIncomplete)
	assert.Equal(t, missing, strict.Gaps)
	assert.Empty(t, strict.Series.Bars)
	require.NoError(t, aerr)
	assert.Equal(t, missing, allowed.Gaps)
	require.Len(t, allowed.Series.Bars, 1, "the Saturday observation never reaches the consumer")
	assert.Equal(t, after, allowed.Series.Bars[0].Time)
	assert.Equal(t, after, allowed.FirstBar)
}

func TestLoad_InputsIdentifyTheMonthsThatWereRead(t *testing.T) {
	storetest.Root(t)
	buildMonth(t, 2024, time.January, 2)
	buildMonth(t, 2024, time.March, 4)
	req := janToMarch(func(r *LoadRequest) { r.To, r.AllowMissing = utc(2024, 4, 1, 0), true })

	first, err := Load(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, first.Inputs, 2, "the missing February is not an input")
	assert.Equal(t, time.January, first.Inputs[0].Month)
	assert.Equal(t, time.March, first.Inputs[1].Month)
	in := first.Inputs[0]
	assert.Equal(t, 2024, in.Year)
	assert.Equal(t, "sha256:", in.RawFingerprint[:7])
	assert.Equal(t, BuilderVersion, in.BuilderVersion)
	assert.Equal(t, ValidatorVersion, in.ValidatorVersion)
	assert.Equal(t, canonical.PolicyScheduledCloseV1, in.AvailabilityPolicy)
}

func TestLoad_ATradeSeriesIsIdentifiedByItsDataNotByInputs(t *testing.T) {
	storetest.Root(t)
	_, err := BuildSeries(context.Background(), days("one", day(time.March, 28), day(time.April, 1)), builtAt)
	require.NoError(t, err)

	got, err := Load(context.Background(), spyLoad(day(time.March, 1), day(time.May, 1)))

	require.NoError(t, err)
	require.NotEmpty(t, got.Series.Bars)
	require.NotNil(t, got.Data)
	assert.Empty(t, got.Inputs)
}

// Holiday hours are not part of the weekly close: the regular session keeps what
// was recorded on them.
func TestLoad_TheRegularSessionKeepsAWeekdayHolidayBar(t *testing.T) {
	storetest.Root(t)
	christmas := utc(2024, time.December, 25, 12) // a Wednesday, inside the year-end closure
	p := h1Source(row(1, christmas))
	p.Year, p.Month = 2024, time.December
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)

	got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1",
		From: utc(2024, time.December, 25, 0), To: utc(2024, time.December, 26, 0)})

	require.NoError(t, err)
	require.Len(t, got.Series.Bars, 1)
	assert.Equal(t, christmas, got.Series.Bars[0].Time)
	assert.Empty(t, got.Excluded)
}

// A stale month keeps the evidence that it has bad records, which its state alone
// does not say: the selection is invalid, not merely unknown (#840).
func TestLoad_AStaleMonthWithBadRecordsQualifiesAsInvalid(t *testing.T) {
	storetest.Root(t)
	bad := row(2, utc(2024, 1, 2, 1))
	bad.Complete = false
	_, err := Build(context.Background(), h1Source(row(1, utc(2024, 1, 2, 0)), bad), builtAt)
	require.NoError(t, err)
	rewriteMeta(t, 2024, time.January, func(m *canonical.Meta) { m.BuilderVersion = "builder-v0" })
	from, to := utc(2024, 1, 2, 0), utc(2024, 1, 2, 2)

	got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: from, To: to,
		AllowBad: true, AllowMissing: true, SkipStale: true})

	require.NoError(t, err)
	require.Equal(t, Stale, got.Months[0].State)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1},
		Qualify(QualifyRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: from, To: to, AsOf: to}, got))
}

func hole2007(from, to time.Time) LoadRequest {
	return LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: from, To: to}
}

func TestLoad_SeriesGapsListAKnownHoleBetweenBarsWithItsInstrument(t *testing.T) {
	storetest.Root(t)
	holeMonth(t, utc(2007, 1, 8, 22), utc(2007, 1, 9, 21))

	got, err := Load(context.Background(), hole2007(utc(2007, 1, 1, 0), utc(2007, 2, 1, 0)))

	require.NoError(t, err)
	assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: KnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22}}, got.Series.Gaps)
	assert.Empty(t, got.Gaps[0].Instrument, "LoadResult.Gaps is as it was")
	assert.NoError(t, got.Series.Validate())
}

func TestLoad_SeriesGapsIncludeKnownHolesBeforeTheFirstAndAfterTheLastBar(t *testing.T) {
	// The ends of a range are not judged, but a known hole there is still a known
	// missing observation.
	t.Run("before the first bar", func(t *testing.T) {
		storetest.Root(t)
		holeMonth(t, utc(2007, 1, 9, 21), utc(2007, 1, 9, 22))

		got, err := Load(context.Background(), hole2007(utc(2007, 1, 8, 12), utc(2007, 1, 10, 0)))

		require.NoError(t, err)
		assert.Empty(t, got.Gaps, "the load itself judges only between bars")
		assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: KnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22}}, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
	t.Run("after the last bar", func(t *testing.T) {
		storetest.Root(t)
		holeMonth(t, utc(2007, 1, 8, 21), utc(2007, 1, 8, 22))

		got, err := Load(context.Background(), hole2007(utc(2007, 1, 8, 0), utc(2007, 1, 9, 12)))

		require.NoError(t, err)
		require.Len(t, got.Series.Gaps, 1)
		g := got.Series.Gaps[0]
		assert.Equal(t, KnownHole, g.Kind)
		assert.Equal(t, utc(2007, 1, 8, 23), g.Start)
		assert.Equal(t, utc(2007, 1, 9, 12), g.End, "cut to the end of the range")
		assert.True(t, g.Start.After(got.LastBar))
		assert.NoError(t, got.Series.Validate())
	})
	t.Run("a hole beyond the range is not listed", func(t *testing.T) {
		storetest.Root(t)
		holeMonth(t, utc(2007, 1, 8, 21), utc(2007, 1, 8, 22))

		got, err := Load(context.Background(), hole2007(utc(2007, 1, 8, 0), utc(2007, 1, 8, 23)))

		require.NoError(t, err)
		assert.Empty(t, got.Series.Gaps)
	})
}

func TestLoad_SeriesGapsHoldAnAllowedUnexplainedGapAndNothingForAStrictLoad(t *testing.T) {
	storetest.Root(t)
	gapped(t, 0, 1, 5, 6) // 02:00 to 04:00 are missing
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 2, 1, 0) })

	strict, err := Load(context.Background(), req)
	req.AllowMissing = true
	allowed, aerr := Load(context.Background(), req)

	require.ErrorIs(t, err, ErrIncomplete)
	assert.Empty(t, strict.Series.Gaps, "a refused load returns no series")
	require.NoError(t, aerr)
	assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: Unexplained, Start: utc(2024, 1, 9, 2), End: utc(2024, 1, 9, 5), Bars: 3}}, allowed.Series.Gaps)
	assert.NoError(t, allowed.Series.Validate())
}

func TestLoad_SeriesGapsHaveNoWeekendAndNoClosure(t *testing.T) {
	t.Run("a weekend", func(t *testing.T) {
		storetest.Root(t)
		var rows []marketdata.SourceRow
		for i, at := range []time.Time{utc(2024, 1, 5, 20), utc(2024, 1, 5, 21), utc(2024, 1, 7, 22), utc(2024, 1, 7, 23)} {
			rows = append(rows, row(i+1, at))
		}
		jan := h1Source(rows...)
		jan.Year, jan.Month = 2024, time.January
		_, err := Build(context.Background(), jan, builtAt)
		require.NoError(t, err)

		got, err := Load(context.Background(), janToMarch(func(r *LoadRequest) { r.To = utc(2024, 1, 31, 0) }))

		require.NoError(t, err)
		assert.Empty(t, got.Series.Gaps)
	})
	t.Run("a December closure is reported by the load and is not missing", func(t *testing.T) {
		storetest.Root(t)
		var rows []marketdata.SourceRow
		for i, at := range []time.Time{utc(2024, 12, 24, 20), utc(2024, 12, 24, 21), utc(2024, 12, 25, 22), utc(2024, 12, 25, 23)} {
			rows = append(rows, row(i+1, at))
		}
		dec := h1Source(rows...)
		dec.Year, dec.Month = 2024, time.December
		_, err := Build(context.Background(), dec, builtAt)
		require.NoError(t, err)

		got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0)})

		require.NoError(t, err)
		require.Len(t, got.Gaps, 1)
		assert.Equal(t, KnownClosure, got.Gaps[0].Kind)
		assert.Empty(t, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
}

// A gap's End is when the bar after its last missing one would open. It is the opening
// time of the next stored bar only when nothing else lies between them: here the
// weekend does, so End is the start of the weekly close and the bar that follows
// opens a weekend later (ADR-090 section 11).
func TestLoad_AGapNextToTheWeekendEndsWhereTheWeekendBeginsNotAtTheNextBar(t *testing.T) {
	storetest.Root(t)
	var rows []marketdata.SourceRow
	// Friday Jan 5 2024: the last open hour is 21:00 UTC; 20:00 and 21:00 are missing.
	for i, at := range []time.Time{utc(2024, 1, 5, 19), utc(2024, 1, 7, 22), utc(2024, 1, 7, 23)} {
		rows = append(rows, row(i+1, at))
	}
	jan := h1Source(rows...)
	jan.Year, jan.Month = 2024, time.January
	_, err := Build(context.Background(), jan, builtAt)
	require.NoError(t, err)
	req := janToMarch(func(r *LoadRequest) { r.To = utc(2024, 1, 31, 0); r.AllowMissing = true })

	got, err := Load(context.Background(), req)

	require.NoError(t, err)
	want := []Gap{{Instrument: "EURUSD", Kind: Unexplained, Start: utc(2024, 1, 5, 20), End: utc(2024, 1, 5, 22), Bars: 2}}
	assert.Equal(t, want, got.Series.Gaps)
	assert.Equal(t, utc(2024, 1, 7, 22), got.Series.Bars[1].Time, "the closing bar is a weekend later")
	assert.NoError(t, got.Series.Validate())
}

// A change of class splits a gap: the first part ends where the second begins, which
// is not a stored bar. Only the part that is missing is in Series.Gaps.
func TestLoad_AClosureFollowedByAnUnexplainedGapEndsAtTheNextClassNotAtABar(t *testing.T) {
	storetest.Root(t)
	var rows []marketdata.SourceRow
	// The December 2024 closure window ends Thursday the 26th 17:59 New York,
	// 22:59 UTC; 23:00 to 02:00 are then missing without explanation.
	for i, at := range []time.Time{utc(2024, 12, 24, 20), utc(2024, 12, 27, 3), utc(2024, 12, 27, 4)} {
		rows = append(rows, row(i+1, at))
	}
	dec := h1Source(rows...)
	dec.Year, dec.Month = 2024, time.December
	_, err := Build(context.Background(), dec, builtAt)
	require.NoError(t, err)
	req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0), AllowMissing: true}

	got, err := Load(context.Background(), req)

	require.NoError(t, err)
	require.Len(t, got.Gaps, 2, "a closure and the rest")
	assert.Equal(t, KnownClosure, got.Gaps[0].Kind)
	assert.Equal(t, got.Gaps[1].Start, got.Gaps[0].End, "the closure ends where the unexplained part begins")
	assert.NotContains(t, []time.Time{utc(2024, 12, 27, 3), utc(2024, 12, 24, 20)}, got.Gaps[0].End, "which is no bar")
	assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: Unexplained, Start: got.Gaps[1].Start, End: utc(2024, 12, 27, 3), Bars: got.Gaps[1].Bars}}, got.Series.Gaps)
	assert.NoError(t, got.Series.Validate())
}

// An unexplained gap the load classified, bounded by a bar the regular session
// excluded, lies before the first selected bar or after the last. It is still a
// missing observation of the series, so an allowed run keeps it: the earlier version
// of this test asserted that it was dropped, which was wrong.
func TestLoad_AnUnexplainedGapBoundedByAnExcludedBarIsListedAtTheEdgeOfTheSelection(t *testing.T) {
	t.Run("before the first selected bar", func(t *testing.T) {
		storetest.Root(t)
		saturday, reopening := utc(2024, time.January, 6, 12), utc(2024, time.January, 7, 22)
		after := reopening.Add(time.Hour)
		_, err := Build(context.Background(), h1Source(row(1, saturday), row(2, after)), builtAt)
		require.NoError(t, err)
		req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: saturday, To: utc(2024, time.January, 8, 0), AllowMissing: true}

		got, err := Load(context.Background(), req)

		require.NoError(t, err)
		assert.Len(t, got.Gaps, 1, "the load sees it between the excluded bar and the first one")
		assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: Unexplained, Start: reopening, End: after, Bars: 1}}, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
	t.Run("after the last selected bar", func(t *testing.T) {
		storetest.Root(t)
		friday, saturday := utc(2024, time.January, 5, 19), utc(2024, time.January, 6, 12)
		_, err := Build(context.Background(), h1Source(row(1, friday), row(2, saturday)), builtAt)
		require.NoError(t, err)
		req := LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, time.January, 5, 0), To: utc(2024, time.January, 7, 0), AllowMissing: true}

		got, err := Load(context.Background(), req)

		require.NoError(t, err)
		assert.Equal(t, friday, got.LastBar, "the Saturday bar is excluded")
		// 20:00 and 21:00 are missing; the weekly close follows.
		assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: Unexplained, Start: utc(2024, time.January, 5, 20), End: utc(2024, time.January, 5, 22), Bars: 2}}, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
	t.Run("strict loads still fail", func(t *testing.T) {
		storetest.Root(t)
		saturday := utc(2024, time.January, 6, 12)
		_, err := Build(context.Background(), h1Source(row(1, saturday), row(2, utc(2024, time.January, 7, 23))), builtAt)
		require.NoError(t, err)

		_, err = Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: saturday, To: utc(2024, time.January, 8, 0)})

		assert.ErrorIs(t, err, ErrIncomplete)
	})
}

// A known hole of two sessions that an excluded Saturday bar bounds on the left is one
// gap, not the interior copy and the head copy of it.
func TestLoad_AKnownHoleBoundedByAnExcludedBarIsListedOnce(t *testing.T) {
	storetest.Root(t)
	// EURNZD d1 is on the list from 2008-10-12 21:00 to 2008-10-14 21:00 (two
	// sessions). Saturday the 11th is excluded; Tuesday the 14th is the first bar.
	saturday, tuesday := utc(2008, time.October, 11, 21), utc(2008, time.October, 14, 21)
	p := h1Source(row(1, saturday), row(2, tuesday), row(3, tuesday.Add(24*time.Hour)))
	p.Instrument, p.Interval, p.Year, p.Month = "EURNZD", "d1", 2008, time.October
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)

	got, err := Load(context.Background(), LoadRequest{Source: "oanda", Instrument: "EURNZD", Interval: "d1", From: saturday, To: utc(2008, time.October, 17, 0)})

	require.NoError(t, err)
	assert.Equal(t, tuesday, got.FirstBar)
	assert.Equal(t, []Gap{{Instrument: "EURNZD", Kind: KnownHole, Start: utc(2008, time.October, 12, 21), End: tuesday, Bars: 2}}, got.Series.Gaps)
	assert.NoError(t, got.Series.Validate())
}

func TestLoad_ARangeWithNoBarHasNoSeriesGaps(t *testing.T) {
	storetest.Root(t)
	holeMonth(t, utc(2007, 1, 8, 22), utc(2007, 1, 9, 21))

	got, err := Load(context.Background(), hole2007(utc(2007, 1, 8, 23), utc(2007, 1, 9, 21)))

	require.NoError(t, err)
	assert.Empty(t, got.Series.Bars)
	assert.Empty(t, got.Series.Gaps, "all of it is missing, which is not a gap between bars")
}

// A gap at an end of the requested range is cut at the request: Start or End is then
// From or To, not a bar's opening time, and Bars counts the missing bars that open
// inside [Start, End) (marketdata.Gap).
func TestLoad_ASeriesGapAtAnEndOfTheRangeIsCutAtTheRequestAndCountsTheBarsThatOpenInIt(t *testing.T) {
	t.Run("head, From between two opens", func(t *testing.T) {
		storetest.Root(t)
		holeMonth(t, utc(2007, 1, 9, 21), utc(2007, 1, 9, 22))

		got, err := Load(context.Background(), hole2007(utc(2007, 1, 9, 12).Add(30*time.Minute), utc(2007, 1, 10, 0)))

		require.NoError(t, err)
		// 13:00 to 20:00 open inside the range: eight bars.
		assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: KnownHole, Start: utc(2007, 1, 9, 12).Add(30 * time.Minute), End: utc(2007, 1, 9, 21), Bars: 8}}, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
	t.Run("tail, To between two opens", func(t *testing.T) {
		storetest.Root(t)
		holeMonth(t, utc(2007, 1, 8, 21), utc(2007, 1, 8, 22))

		got, err := Load(context.Background(), hole2007(utc(2007, 1, 8, 0), utc(2007, 1, 9, 12).Add(30*time.Minute)))

		require.NoError(t, err)
		// 23:00 on the 8th to 12:00 on the 9th open inside the range: fourteen bars.
		assert.Equal(t, []Gap{{Instrument: "EURUSD", Kind: KnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 12).Add(30 * time.Minute), Bars: 14}}, got.Series.Gaps)
		assert.NoError(t, got.Series.Validate())
	})
}

// UnexplainedBetween judges two observed bars of different loads as Load judges two
// bars of one, and returns only what nothing explains.
func TestUnexplainedBetween(t *testing.T) {
	at := func(y int, m time.Month, d, h int) time.Time { return utc(y, m, d, h) }
	open := func(y int, m time.Month, d int) time.Time { return utc(y, m, d, 14).Add(30 * time.Minute) }
	gap := func(s, e time.Time, n int) Gap { return Gap{Kind: Unexplained, Start: s, End: e, Bars: n} }
	for _, tc := range []struct {
		name, source, instrument, interval string
		trade                              bool
		prev, next                         time.Time
		want                               []Gap
	}{
		{name: "h1 missing bars", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 5),
			want: []Gap{gap(at(2024, 1, 9, 2), at(2024, 1, 9, 5), 3)}},
		{name: "h1 adjacent bars", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 2)},
		{name: "d1 missing bar", instrument: "EURUSD", interval: "d1", prev: at(2024, 1, 8, 22), next: at(2024, 1, 10, 22),
			want: []Gap{gap(at(2024, 1, 9, 22), at(2024, 1, 10, 22), 1)}},
		{name: "a weekend", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 5, 21), next: at(2024, 1, 7, 22)},
		{name: "from an excluded bar in the weekly close", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 6, 12), next: at(2024, 1, 7, 23),
			want: []Gap{gap(at(2024, 1, 7, 22), at(2024, 1, 7, 23), 1)}},
		{name: "a year-end closure", instrument: "EURUSD", interval: "h1", prev: at(2024, 12, 24, 20), next: at(2024, 12, 24, 23)},
		{name: "a known hole", instrument: "EURUSD", interval: "h1", prev: at(2007, 1, 8, 22), next: at(2007, 1, 9, 21)},
		{name: "a known hole with unexplained bars on both sides", instrument: "EURUSD", interval: "h1", prev: at(2007, 1, 8, 20), next: at(2007, 1, 9, 23),
			want: []Gap{gap(at(2007, 1, 8, 21), at(2007, 1, 8, 23), 2), gap(at(2007, 1, 9, 21), at(2007, 1, 9, 23), 2)}},
		{name: "next is prev", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 1)},
		{name: "next before prev", instrument: "EURUSD", interval: "h1", prev: at(2024, 1, 9, 5), next: at(2024, 1, 9, 1)},
		{name: "trade: a missing session after a holiday", source: "stooq", instrument: "SPY", interval: "d1", trade: true,
			prev: open(2011, 2, 18), next: open(2011, 2, 23), want: []Gap{gap(open(2011, 2, 22), open(2011, 2, 23), 1)}},
		{name: "trade: a weekend and a holiday", source: "stooq", instrument: "SPY", interval: "d1", trade: true,
			prev: open(2011, 2, 18), next: open(2011, 2, 22)},
		{name: "trade: a known hole, then an unexplained session", source: "stooq", instrument: "SPY", interval: "d1", trade: true,
			prev: open(2011, 2, 16), next: open(2011, 2, 22), want: []Gap{gap(open(2011, 2, 18), open(2011, 2, 22), 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.source == "" {
				tc.source = "oanda"
			}

			got, err := UnexplainedBetween(tc.source, tc.instrument, tc.interval, tc.trade, tc.prev, tc.next)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("an interval the series does not have", func(t *testing.T) {
		for _, tc := range []struct {
			interval   string
			trade      bool
			prev, next time.Time
		}{
			{interval: "m5", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 5)},
			{interval: "", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 5)},
			{interval: "m5", trade: true, prev: open(2011, 2, 18), next: open(2011, 2, 23)},
			{interval: "h1", trade: true, prev: open(2011, 2, 18), next: open(2011, 2, 23)},
			{interval: "m5", prev: at(2024, 1, 9, 1), next: at(2024, 1, 9, 1)},
		} {
			got, err := UnexplainedBetween("stooq", "SPY", tc.interval, tc.trade, tc.prev, tc.next)

			assert.ErrorIs(t, err, ErrUnsupportedInterval, "%q trade=%v", tc.interval, tc.trade)
			assert.Empty(t, got)
		}
	})
	// The calendar is not consulted: after the last session it covers there is none,
	// and these times need not be sessions at all.
	t.Run("nothing to judge at the end of the calendar or outside it", func(t *testing.T) {
		for name, tc := range map[string]struct{ prev, next time.Time }{
			"equal, the last covered session": {prev: open(2028, 12, 29), next: open(2028, 12, 29)},
			"equal, before the calendar":      {prev: at(1998, 12, 26, 22), next: at(1998, 12, 26, 22)},
			"reversed, no session opens":      {prev: at(2030, 1, 1, 0), next: at(1998, 1, 1, 0)},
		} {
			got, err := UnexplainedBetween("stooq", "SPY", "d1", true, tc.prev, tc.next)

			assert.NoError(t, err, name)
			assert.Empty(t, got, name)
		}
	})
	t.Run("a trade bar that is no session open", func(t *testing.T) {
		_, err := UnexplainedBetween("stooq", "SPY", "d1", true, at(2011, 2, 18, 0), open(2011, 2, 23))

		assert.Error(t, err)
	})
	t.Run("a trade bar outside the calendar", func(t *testing.T) {
		_, err := UnexplainedBetween("stooq", "SPY", "d1", true, at(1998, 12, 26, 22), open(2011, 2, 23))

		assert.ErrorIs(t, err, ErrOutsideCalendar)
	})
}

func TestLoadResult_ObservedEnds(t *testing.T) {
	at := func(h int) time.Time { return utc(2024, 1, 6, h) }
	for name, tc := range map[string]struct {
		r           LoadResult
		first, last time.Time
	}{
		"no bar":                   {},
		"selected bars only":       {r: LoadResult{FirstBar: at(2), LastBar: at(3)}, first: at(2), last: at(3)},
		"excluded bars only":       {r: LoadResult{Excluded: []time.Time{at(4), at(5)}}, first: at(4), last: at(5)},
		"excluded beyond both":     {r: LoadResult{FirstBar: at(2), LastBar: at(3), Excluded: []time.Time{at(1), at(4)}}, first: at(1), last: at(4)},
		"excluded before":          {r: LoadResult{FirstBar: at(2), LastBar: at(3), Excluded: []time.Time{at(1)}}, first: at(1), last: at(3)},
		"excluded after":           {r: LoadResult{FirstBar: at(2), LastBar: at(3), Excluded: []time.Time{at(4)}}, first: at(2), last: at(4)},
		"excluded between them":    {r: LoadResult{FirstBar: at(2), LastBar: at(5), Excluded: []time.Time{at(3), at(4)}}, first: at(2), last: at(5)},
		"one selected, one beyond": {r: LoadResult{FirstBar: at(2), LastBar: at(2), Excluded: []time.Time{at(3)}}, first: at(2), last: at(3)},
	} {
		t.Run(name, func(t *testing.T) {
			first, last := tc.r.ObservedEnds()

			assert.Equal(t, tc.first, first)
			assert.Equal(t, tc.last, last)
		})
	}
}
