package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
)

var (
	refreshEURUSD = SeriesKey{Source: SourceOANDA, Instrument: "EURUSD", Interval: "h1"}
	// refreshNow is just after the 11:00 bar of Wednesday 2024-01-03 closed.
	refreshNow = utc(2024, 1, 3, 12).Add(5 * time.Minute)
)

func oandaOnly(f CandleFetcher) refreshers {
	return refreshers{
		oanda:  func() (CandleFetcher, error) { return f, nil },
		alpaca: func() (AlpacaFetcher, error) { return nil, errors.New("no Alpaca credential") },
	}
}

func enroll(t *testing.T, k SeriesKey, from string) {
	t.Helper()
	_, _, err := Enroll(context.Background(), Enrollment{SeriesKey: k, From: from}, refreshNow)
	require.NoError(t, err)
}

func TestEnroll_RefusesASeriesNoSourceSupplies(t *testing.T) {
	storetest.Root(t)
	for _, k := range []SeriesKey{
		{Source: SourceOANDA, Instrument: "EURUSD", Interval: "m1"},
		{Source: SourceOANDA, Instrument: "eurusd", Interval: "h1"},
		{Source: SourceStooq, Instrument: "IBM", Interval: "d1"},
		{Source: SourceComposite, Instrument: "IBM", Interval: "d1"},
		{Source: "nosuch", Instrument: "EURUSD", Interval: "h1"},
	} {
		_, _, err := Enroll(context.Background(), Enrollment{SeriesKey: k, From: "2020-01-01"}, refreshNow)
		assert.ErrorIs(t, err, ErrUnsupportedSeries, k.String())
	}
	for _, k := range []SeriesKey{
		refreshEURUSD,
		{Source: SourceOANDA, Instrument: "USDJPY", Interval: "d1"},
		{Source: SourceStooq, Instrument: "SPY", Interval: "d1"},
		{Source: SourceAlpaca, Instrument: "SPY", Interval: "d1"},
		{Source: SourceComposite, Instrument: "SPY", Interval: "d1"},
	} {
		_, _, err := Enroll(context.Background(), Enrollment{SeriesKey: k, From: "2020-01-01"}, refreshNow)
		assert.NoError(t, err, k.String())
	}
}

func TestRefresh_BackfillsANewSeriesFromItsStartAndRecordsTheAttempt(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)} // through 2024-01-03 11:00

	var plan RefreshPlan
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, func(p RefreshPlan) { plan = p }, nil)
	require.NoError(t, err)

	require.Len(t, plan.Items, 1)
	it := plan.Items[0]
	assert.Equal(t, ActionDownload, it.Action)
	assert.Equal(t, utc(2024, 1, 2, 0), it.From, "a series with no canonical bar is fetched from its start")
	assert.Equal(t, refreshNow, it.To)
	assert.True(t, it.LastBar.IsZero())

	require.Len(t, report.Results, 1)
	rec := report.Results[0].Record
	assert.Equal(t, RefreshOK, rec.Result)
	assert.Equal(t, utc(2024, 1, 3, 11), rec.LastBar)
	assert.Equal(t, mdservice.Current, rec.State)
	assert.Equal(t, "run-1", rec.Run, "the attempt names the run that made it")

	enrolled, err := ReadEnrolled()
	require.NoError(t, err)
	require.NotNil(t, enrolled.Series[0].LastRefresh)
	assert.Equal(t, rec, *enrolled.Series[0].LastRefresh, "the attempt is recorded in the store")
	release, err := mdservice.LockRefresh("next", refreshNow)
	require.NoError(t, err, "the lock is released")
	require.NoError(t, release())
}

func TestRefresh_FetchesFromTheWatermarkAndLeavesACurrentSeriesAlone(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 30)} // through 2024-01-03 05:00
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed, "a provider that stops short is not a successful refresh")
	rec := report.Results[0].Record
	assert.Equal(t, RefreshIncomplete, rec.Result)
	assert.Equal(t, "bars through 2024-01-03T05:00:00Z; expected 2024-01-03T11:00:00Z", rec.Error)
	assert.Equal(t, mdservice.Behind, rec.State)
	assert.Equal(t, utc(2024, 1, 3, 11), rec.Cutoff, "the attempt records the bar it aimed for")

	plan, err := PlanRefresh(context.Background(), refreshNow)
	require.NoError(t, err)
	require.Len(t, plan.Items, 1)
	assert.Equal(t, ActionDownload, plan.Items[0].Action)
	assert.Equal(t, mdservice.Behind, plan.Items[0].State)
	assert.Equal(t, utc(2024, 1, 3, 5), plan.Items[0].From, "the next refresh starts at the watermark")

	f.series = dlHourly(utc(2024, 1, 2, 0), 36)
	f.reqs = nil
	report, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, utc(2024, 1, 3, 11), report.Results[0].Record.LastBar)
	require.NotEmpty(t, f.reqs)
	assert.False(t, f.reqs[0].From.Before(utc(2024, 1, 3, 5)), "nothing before the watermark is fetched again")

	f.reqs = nil
	report, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionNone, report.Results[0].Action)
	assert.Equal(t, RefreshOK, report.Results[0].Record.Result)
	assert.Empty(t, f.reqs, "a current series is not fetched")
}

func TestRefresh_AFailureKeepsTheLastSnapshotAndTheOthersGoOn(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 30)}
	_, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed, "incomplete: through 05:00 of 11:00")

	enroll(t, SeriesKey{Source: SourceStooq, Instrument: "SPY", Interval: "d1"}, "2011-01-01")
	f.err = errors.New("provider down")
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	require.Len(t, report.Results, 2)

	got := map[string]RefreshRecord{}
	for _, r := range report.Results {
		got[r.String()] = r.Record
	}
	oa := got[refreshEURUSD.String()]
	assert.Equal(t, RefreshFailed, oa.Result)
	assert.Contains(t, oa.Error, "provider down")
	assert.Equal(t, utc(2024, 1, 3, 5), oa.LastBar, "the last usable series stays published")
	assert.Equal(t, mdservice.Behind, oa.State)
	assert.Equal(t, RefreshSkipped, got["stooq SPY d1"].Result, "stooq is historical and is not refreshed")
}

func TestRefresh_AMissingCredentialFailsOnlyItsSeries(t *testing.T) {
	storetest.Root(t)
	enroll(t, SeriesKey{Source: SourceComposite, Instrument: "SPY", Interval: "d1"}, "2011-03-01")
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(nil), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	require.Len(t, report.Results, 1)
	assert.Equal(t, RefreshFailed, report.Results[0].Record.Result)
	assert.Contains(t, report.Results[0].Record.Error, "no Alpaca credential")
}

func TestRefresh_AWithdrawnSeriesIsNotPlanned(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	_, err := Withdraw(context.Background(), refreshEURUSD, refreshNow)
	require.NoError(t, err)
	plan, err := PlanRefresh(context.Background(), refreshNow)
	require.NoError(t, err)
	assert.Empty(t, plan.Items)
	assert.NotNil(t, plan.Items)
}

func TestRefresh_OneAtATime(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}

	release, err := mdservice.LockRefresh("pid 42 on elsewhere", refreshNow.Add(-time.Hour))
	require.NoError(t, err)
	_, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrRefreshRunning)
	assert.Contains(t, err.Error(), "pid 42 on elsewhere since 2024-01-03T11:05:00Z")
	assert.Empty(t, f.reqs)

	require.NoError(t, release())
	_, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.NoError(t, err, "free once the holder releases it")
}

func TestRefresh_ABadLaterMonthPublishesNothing(t *testing.T) {
	root := storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-30")
	jan31 := utc(2024, 1, 31, 12).Add(5 * time.Minute)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 30, 0), 36)} // through 2024-01-31 11:00
	_, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", jan31, nil, nil)
	require.NoError(t, err)
	janFile := filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv")
	before, err := os.ReadFile(janFile)
	require.NoError(t, err)

	// The provider now has the rest of January and a February with one bad candle.
	f.series = dlHourly(utc(2024, 1, 30, 0), 60) // through 2024-02-01 11:00
	bad := f.series[50]                          // 2024-02-01 02:00
	bad.BidHigh, bad.BidLow = bad.BidLow, bad.BidHigh
	f.series[50] = bad
	feb1 := utc(2024, 2, 1, 12).Add(5 * time.Minute)
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", feb1, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	rec := report.Results[0].Record
	assert.Equal(t, RefreshFailed, rec.Result)
	assert.Contains(t, rec.Error, "bad records; nothing published")
	assert.Equal(t, utc(2024, 1, 31, 11), rec.LastBar, "January is not extended either")

	after, err := os.ReadFile(janFile)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the published series is unchanged")
	_, err = os.Stat(filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "02"))
	assert.ErrorIs(t, err, os.ErrNotExist, "February is not published")
}

func TestRefresh_APublishFailureRestoresTheSeries(t *testing.T) {
	root := storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-30")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 30, 0), 36)} // through 2024-01-31 11:00
	_, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", utc(2024, 1, 31, 12).Add(5*time.Minute), nil, nil)
	require.NoError(t, err)
	janFile := filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv")
	before, err := os.ReadFile(janFile)
	require.NoError(t, err)

	// The rest of January and February are clean, but February's canonical file
	// cannot be written: its directory is read-only.
	f.series = dlHourly(utc(2024, 1, 30, 0), 60) // through 2024-02-01 11:00
	feb := filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "02")
	require.NoError(t, os.MkdirAll(feb, 0o755))
	require.NoError(t, os.Chmod(feb, 0o555))
	t.Cleanup(func() { _ = os.Chmod(feb, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only directory")
	}
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", utc(2024, 2, 1, 12).Add(5*time.Minute), nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	rec := report.Results[0].Record
	assert.Equal(t, RefreshFailed, rec.Result)
	assert.Contains(t, rec.Error, "publish oanda/canonical/EURUSD/2024/02/EURUSD-2024-02-h1.csv")

	after, err := os.ReadFile(janFile)
	require.NoError(t, err)
	assert.Equal(t, before, after, "January, published before February failed, is restored")
	assert.Equal(t, utc(2024, 1, 31, 11), rec.LastBar)
}

func TestRefresh_AnEmptyFirstResponseIsIncomplete(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(&dlFetcher{}), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	rec := report.Results[0].Record
	assert.Equal(t, RefreshIncomplete, rec.Result, "no published coverage after a due backfill is not ok")
	assert.Equal(t, "no bars published: the provider served none from 2024-01-02T00:00:00Z", rec.Error)
	assert.True(t, rec.LastBar.IsZero())
}

// without drops the bar opening at t.
func without(series []oanda.Record, t time.Time) []oanda.Record {
	var out []oanda.Record
	for _, r := range series {
		if !r.Time.Equal(t) {
			out = append(out, r)
		}
	}
	return out
}

func TestRefresh_AnInteriorGapThatReachesTheCutoffPublishesNothing(t *testing.T) {
	root := storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: without(dlHourly(utc(2024, 1, 2, 0), 36), utc(2024, 1, 3, 10))} // through 11:00, no 10:00

	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	rec := report.Results[0].Record
	assert.Equal(t, RefreshFailed, rec.Result, "reaching the cutoff over a hole is not ok")
	assert.Contains(t, rec.Error, "unexplained gap; nothing published: EURUSD h1: 1 bars missing from 2024-01-03T10:00:00Z")
	assert.True(t, rec.LastBar.IsZero(), "nothing was published, so the watermark does not move past the hole")
	_, err = os.Stat(filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	// Once the provider serves the bar, the next run publishes the whole span.
	f.series = dlHourly(utc(2024, 1, 2, 0), 36)
	report, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, RefreshOK, report.Results[0].Record.Result)
	assert.Equal(t, utc(2024, 1, 3, 11), report.Results[0].Record.LastBar)
}

func TestRefresh_AGapInTheNewSpanOfAnEstablishedSeriesLeavesItUnchanged(t *testing.T) {
	root := storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 30)} // through 2024-01-03 05:00
	_, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", utc(2024, 1, 3, 6).Add(5*time.Minute), nil, nil)
	require.NoError(t, err)
	jan := filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv")
	before, err := os.ReadFile(jan)
	require.NoError(t, err)

	f.series = without(dlHourly(utc(2024, 1, 2, 0), 36), utc(2024, 1, 3, 8))
	report, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	assert.Contains(t, report.Results[0].Record.Error, "1 bars missing from 2024-01-03T08:00:00Z")
	assert.Equal(t, utc(2024, 1, 3, 5), report.Results[0].Record.LastBar, "the watermark stays before the hole")
	after, err := os.ReadFile(jan)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestNewRefreshRun_IsUniquePerRun(t *testing.T) {
	a, b := NewRefreshRun(refreshNow), NewRefreshRun(refreshNow)
	assert.True(t, strings.HasPrefix(a, "refresh-20240103T120500Z-"), a)
	assert.NotEqual(t, a, b)
}
