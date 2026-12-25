package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
)

// manifestNow is a Wednesday noon: the latest h1 bar expected opens at 11:00.
var manifestNow = utc(2024, 1, 10, 12)

func manifestAt(t *testing.T, now time.Time) Manifest {
	t.Helper()
	m, err := BuildManifest(context.Background(), nil, now)
	require.NoError(t, err)
	return m
}

// datasetOf finds one dataset in a manifest.
func datasetOf(t *testing.T, m Manifest, source, instrument, interval string) ManifestDataset {
	t.Helper()
	for _, d := range m.Datasets {
		if d.Source == source && d.Instrument == instrument && d.Interval == interval {
			return d
		}
	}
	t.Fatalf("no dataset %s %s %q in the manifest", source, instrument, interval)
	return ManifestDataset{}
}

func ptr(t time.Time) *time.Time { return &t }

func TestBuildManifest_ListsEveryDatasetInAStableOrderWithItsVersionAndTime(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3) // to 11:00: current at noon
	buildHours(t, "GBPUSD", utc(2024, 1, 10, 5), 3) // to 07:00: behind
	putRaw(t, "AUDUSD", 2024, 1, rec(utc(2024, 1, 10, 5), true))
	require.NoError(t, store.Write(context.Background(), "dukascopy/raw/EURUSD/2024/01/02/00h_ticks.bi5", []byte("x")))
	buildSPY(t, stooqRow("20240108", "10"), stooqRow("20240109", "20"))

	m := manifestAt(t, manifestNow.In(time.FixedZone("EST", -5*3600)))

	assert.Equal(t, ManifestVersion, m.Version)
	assert.Equal(t, manifestNow, m.AsOf)
	assert.Equal(t, time.UTC, m.AsOf.Location())
	var ids [][3]string
	for _, d := range m.Datasets {
		ids = append(ids, [3]string{d.Source, d.Instrument, d.Interval})
	}
	assert.Equal(t, [][3]string{
		{"dukascopy", "EURUSD", ""},
		{"oanda", "AUDUSD", "h1"},
		{"oanda", "EURUSD", "h1"},
		{"oanda", "GBPUSD", "h1"},
		{"stooq", "SPY", "d1"},
	}, ids, "every source, enrolled or not, by source, interval and instrument")
	assert.Equal(t, m, manifestAt(t, manifestNow), "the same state gives the same manifest")
}

func TestBuildManifest_ACurrentAndABehindSeriesWithTheirCoverageAndValidation(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	buildHours(t, "GBPUSD", utc(2024, 1, 10, 5), 3)

	m := manifestAt(t, manifestNow)

	eur := datasetOf(t, m, "oanda", "EURUSD", "h1")
	assert.Equal(t, SeriesCurrent, eur.State)
	assert.Nil(t, eur.Data, "quote data records no trade properties")
	assert.Empty(t, eur.Feed)
	assert.Equal(t, Freshness{State: FreshCurrent, LastBar: ptr(utc(2024, 1, 10, 11)), LatestExpected: ptr(utc(2024, 1, 10, 11))}, eur.Freshness)
	assert.Equal(t, &ManifestCoverage{FirstBar: ptr(utc(2024, 1, 10, 9)), LastBar: ptr(utc(2024, 1, 10, 11)), Bars: 3, Gaps: []AuditGap{}}, eur.Coverage)
	assert.Equal(t, &ManifestValidation{OK: true, Months: 1, MonthsLoaded: 1, RawChecked: 1, RawVerified: 1}, eur.Validation)

	gbp := datasetOf(t, m, "oanda", "GBPUSD", "h1")
	assert.Equal(t, SeriesBehind, gbp.State)
	assert.Equal(t, Freshness{State: FreshBehind, LastBar: ptr(utc(2024, 1, 10, 7)), LatestExpected: ptr(utc(2024, 1, 10, 11))}, gbp.Freshness)
	assert.True(t, gbp.Validation.OK, "behind is freshness, not a validation failure")
}

func TestBuildManifest_AWeekendIsNotBehind(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 12, 19), 3) // to Friday 21:00, the last bar before the close

	saturday := manifestAt(t, utc(2024, 1, 13, 12))
	sunday := manifestAt(t, utc(2024, 1, 14, 23))

	assert.Equal(t, FreshCurrent, datasetOf(t, saturday, "oanda", "EURUSD", "h1").Freshness.State)
	assert.Equal(t, FreshBehind, datasetOf(t, sunday, "oanda", "EURUSD", "h1").Freshness.State, "the reopening bar has closed")
}

func TestBuildManifest_AStooqSeriesNamesItsDataAndAHolidayIsNotBehind(t *testing.T) {
	storetest.Root(t)
	// Thursday 28 March 2024; Good Friday the 29th is an exchange holiday.
	fingerprint := buildSPY(t, stooqRow("20240327", "10"), stooqRow("20240328", "20"))

	holiday := manifestAt(t, utc(2024, 3, 29, 22))
	monday := manifestAt(t, utc(2024, 4, 2, 12))

	spy := datasetOf(t, holiday, "stooq", "SPY", "d1")
	assert.Equal(t, FreshCurrent, spy.Freshness.State, "Good Friday expects no session")
	assert.Equal(t, SeriesCurrent, spy.State)
	require.NotNil(t, spy.Data)
	assert.Equal(t, fingerprint, spy.Data.SnapshotFingerprint)
	assert.NotEmpty(t, spy.Data.Version)
	assert.Equal(t, "trade", spy.Data.PriceBasis)
	assert.Equal(t, "us-equity-calendar-v3", spy.Data.Calendar)
	assert.Equal(t, 2, spy.Coverage.Bars)
	assert.True(t, spy.Validation.OK)
	assert.Contains(t, spy.Validation.RawSkipped, "one snapshot")
	assert.Zero(t, spy.Validation.RawChecked)

	assert.Equal(t, FreshBehind, datasetOf(t, monday, "stooq", "SPY", "d1").Freshness.State, "Monday 1 April's session is due")
}

func TestBuildManifest_BadRecordsFailValidationAndFreshnessIsStillJudged(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 10, 10), true), rec(utc(2024, 1, 10, 11), false))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))

	d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

	assert.Equal(t, SeriesNeedsAttention, d.State)
	assert.Equal(t, "2024-01 bad: 1 bad records", d.Reason)
	assert.Equal(t, Freshness{State: FreshBehind, LastBar: ptr(utc(2024, 1, 10, 10)), LatestExpected: ptr(utc(2024, 1, 10, 11))}, d.Freshness)
	v := d.Validation
	require.NotNil(t, v)
	assert.False(t, v.OK, "loaded is never a cover for bad data")
	assert.Equal(t, 1, v.BadRecords)
	assert.Equal(t, map[string]int{"incomplete": 1}, v.BadReasons)
	assert.Equal(t, 1, v.MonthsBad)
	require.Len(t, v.ProblemMonths, 1)
	assert.Equal(t, "bad", v.ProblemMonths[0].State)
	assert.Equal(t, 1, d.Coverage.Bars, "the good bars still count")
}

func TestBuildManifest_AMonthWithNoRawCannotBeCertified(t *testing.T) {
	root := storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	rawPath, err := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}.Path()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, rawPath)))
	sweep(t)

	v := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1").Validation

	assert.False(t, v.OK)
	assert.Equal(t, 1, v.RawUnverifiable)
	require.Len(t, v.RawProblems, 1)
	assert.Equal(t, AuditUnverifiable, v.RawProblems[0].State)
}

func TestBuildManifest_AnUnexplainedGapFailsValidationAndIsCovered(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 10, 6), true), rec(utc(2024, 1, 10, 11), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))

	d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

	assert.Equal(t, 1, d.Coverage.GapsUnexplained)
	require.Len(t, d.Coverage.Gaps, 1)
	assert.Equal(t, "unexplained", d.Coverage.Gaps[0].Kind)
	assert.Equal(t, 2, d.Coverage.Bars)
	assert.False(t, d.Validation.OK, "judged as a strict audit would")
	assert.Equal(t, FreshCurrent, d.Freshness.State)
}

func TestBuildManifest_RawOnlyAndUnreadableDatasetsAreListedWithoutCoverage(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "AUDUSD", 2024, 1, rec(utc(2024, 1, 10, 5), true))
	require.NoError(t, store.Write(context.Background(), "oanda/canonical/USDJPY/2024/01/USDJPY-2024-01-h1.csv", []byte("x")))

	m := manifestAt(t, manifestNow)

	aud := datasetOf(t, m, "oanda", "AUDUSD", "h1")
	assert.Equal(t, SeriesRawOnly, aud.State)
	assert.Nil(t, aud.Coverage)
	assert.Nil(t, aud.Validation)
	assert.Equal(t, Freshness{State: FreshUnknown}, aud.Freshness)

	jpy := datasetOf(t, m, "oanda", "USDJPY", "h1")
	assert.Equal(t, SeriesNeedsAttention, jpy.State)
	assert.Contains(t, jpy.Reason, "not readable")
	assert.Nil(t, jpy.Coverage)
	assert.Equal(t, FreshUnknown, jpy.Freshness.State)
}

func TestBuildManifest_AnEmptyRootHasNoDatasetsAndMarshalsThemAsAnEmptyList(t *testing.T) {
	storetest.Root(t)

	m := manifestAt(t, manifestNow)

	assert.NotNil(t, m.Datasets)
	b, err := json.Marshal(m)
	require.NoError(t, err)
	assert.JSONEq(t, `{"manifest_version":1,"as_of":"2024-01-10T12:00:00Z","datasets":[]}`, string(b))
}

func TestBuildManifest_StopsWhenCancelled(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := BuildManifest(ctx, nil, manifestNow)

	assert.ErrorIs(t, err, context.Canceled)
}

func TestFreshness_IsUnknownUnlessBothBarsAreKnown(t *testing.T) {
	at := utc(2024, 1, 10, 11)
	tests := []struct {
		name           string
		last, expected time.Time
		want           string
	}{
		{"no bar", time.Time{}, at, FreshUnknown},
		{"no expected bar", at, time.Time{}, FreshUnknown},
		{"the expected bar", at, at, FreshCurrent},
		{"a bar past the expected one", at.Add(time.Hour), at, FreshCurrent},
		{"an hour short", at.Add(-time.Hour), at, FreshBehind},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := freshness(mdservice.SeriesInventory{LastBar: tc.last, Expected: tc.expected})
			assert.Equal(t, tc.want, got.State)
		})
	}
}

// publishingAudit builds n consecutive EURUSD h1 bars from start and returns an
// Audit that, on each of its first `times` calls, first publishes the next hour's
// bar: a refresh landing between the manifest's discovery of a series and its
// audit. It also returns how often it was called.
func publishingAudit(t *testing.T, start time.Time, n, times int) (auditFunc, *int) {
	t.Helper()
	byMonth := map[time.Month][]oanda.Record{}
	publish := func(ctx context.Context, at time.Time) {
		byMonth[at.Month()] = append(byMonth[at.Month()], rec(at, true))
		key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: at.Year(), Month: at.Month()}
		require.NoError(t, oanda.WritePartition(ctx, key, byMonth[at.Month()], false))
		require.NoError(t, BuildCanonical(ctx, nil, janToMar("EURUSD"), nil))
	}
	next := start
	for range n {
		publish(context.Background(), next)
		next = next.Add(time.Hour)
	}
	calls := 0
	return func(ctx context.Context, log *slog.Logger, req AuditRequest) (AuditReport, error) {
		calls++
		if calls <= times {
			publish(ctx, next)
			next = next.Add(time.Hour)
		}
		return Audit(ctx, log, req)
	}, &calls
}

// TestBuildManifest_ARowDescribesOnePublicationWhenARefreshLandsMidRead is the
// regression for the review of #808: a publication between the inventory and the
// audit, here into a month the first listing did not reach, must not leave a row
// with the old freshness and the new coverage.
func TestBuildManifest_ARowDescribesOnePublicationWhenARefreshLandsMidRead(t *testing.T) {
	storetest.Root(t)
	// To Wednesday 31 January 22:00; the refresh adds 23:00, then 00:00 February.
	// At 01:00 the latest h1 bar expected opens at 00:00.
	audit, calls := publishingAudit(t, utc(2024, 1, 31, 21), 2, 2)
	now := utc(2024, 2, 1, 1)

	m, err := buildManifest(context.Background(), nil, now, audit)

	require.NoError(t, err)
	d := datasetOf(t, m, "oanda", "EURUSD", "h1")
	assert.Equal(t, manifestAttempts, *calls, "read again until nothing moved")
	assert.Equal(t, Freshness{State: FreshCurrent, LastBar: ptr(utc(2024, 2, 1, 0)), LatestExpected: ptr(utc(2024, 2, 1, 0))}, d.Freshness)
	assert.Equal(t, d.Freshness.LastBar, d.Coverage.LastBar, "freshness and coverage describe the same publication")
	assert.Equal(t, 4, d.Coverage.Bars, "the audit covers the month the refresh added")
	assert.True(t, d.Validation.OK)
	assert.Equal(t, SeriesCurrent, d.State)
}

func TestBuildManifest_ASeriesThatKeepsMovingIsReportedNotRetriedForever(t *testing.T) {
	storetest.Root(t)
	audit, calls := publishingAudit(t, utc(2024, 1, 10, 5), 2, 100)

	m, err := buildManifest(context.Background(), nil, manifestNow, audit)

	require.NoError(t, err)
	assert.Equal(t, manifestAttempts, *calls)
	v := datasetOf(t, m, "oanda", "EURUSD", "h1").Validation
	assert.False(t, v.OK)
	assert.Contains(t, v.LoadError, "republished while it was read")
	assert.Equal(t, marketdata.CoverageUnknown, datasetOf(t, m, "oanda", "EURUSD", "h1").Qualification.State)
}

func TestBuildManifest_ReportsEachDatasetsEnrollmentAndLastRefresh(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	buildHours(t, "GBPUSD", utc(2024, 1, 10, 9), 3)
	buildHours(t, "USDJPY", utc(2024, 1, 10, 9), 3)
	eur := SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	jpy := SeriesKey{Source: "oanda", Instrument: "USDJPY", Interval: "h1"}
	enrolledAt := utc(2024, 1, 9, 0)
	for _, k := range []SeriesKey{eur, jpy} {
		_, _, err := Enroll(ctx, Enrollment{SeriesKey: k, From: "2024-01-01"}, enrolledAt)
		require.NoError(t, err)
	}
	rec := RefreshRecord{Started: utc(2024, 1, 10, 11), Ended: utc(2024, 1, 10, 11), Result: RefreshOK,
		LastBar: utc(2024, 1, 10, 11), State: SeriesCurrent, Cutoff: utc(2024, 1, 10, 11)}
	require.NoError(t, mdservice.RecordRefresh(ctx, eur, rec))
	_, err := Withdraw(ctx, jpy, utc(2024, 1, 10, 0))
	require.NoError(t, err)

	m := manifestAt(t, manifestNow)

	e := datasetOf(t, m, "oanda", "EURUSD", "h1")
	assert.Equal(t, ManifestEnrollment{State: "active", From: "2024-01-01", EnrolledAt: ptr(enrolledAt), LastRefresh: &rec}, e.Enrollment)
	assert.True(t, e.Default, "an unqualified read of EURUSD h1 reads OANDA")
	j := datasetOf(t, m, "oanda", "USDJPY", "h1")
	assert.Equal(t, "inactive", j.Enrollment.State)
	assert.Equal(t, ptr(utc(2024, 1, 10, 0)), j.Enrollment.WithdrawnAt)
	assert.Equal(t, ManifestEnrollment{State: EnrollmentNone}, datasetOf(t, m, "oanda", "GBPUSD", "h1").Enrollment)

	data, err := json.Marshal(datasetOf(t, m, "oanda", "GBPUSD", "h1"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"default":true,"enrollment":{"state":"not_enrolled"}`, "every dataset reports enrollment")
	data, err = json.Marshal(e)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"last_refresh":{"started":"2024-01-10T11:00:00Z","ended":"2024-01-10T11:00:00Z","result":"ok","last_bar":"2024-01-10T11:00:00Z","state":"current","cutoff":"2024-01-10T11:00:00Z"}`)
}

func TestBuildManifest_AnEnrolledSeriesWithNoDataIsListed(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	buildHours(t, "USDJPY", utc(2024, 1, 10, 9), 3)
	_, _, err := Enroll(context.Background(), Enrollment{SeriesKey: SeriesKey{Source: "oanda", Instrument: "GBPUSD", Interval: "h1"}, From: "2024-01-01"}, manifestNow)
	require.NoError(t, err)

	m := manifestAt(t, manifestNow)

	var order []string
	for _, d := range m.Datasets {
		order = append(order, d.Instrument)
	}
	assert.Equal(t, []string{"EURUSD", "GBPUSD", "USDJPY"}, order, "in the manifest's order")
	g := datasetOf(t, m, "oanda", "GBPUSD", "h1")
	assert.Equal(t, SeriesUnknown, g.State)
	assert.Equal(t, "enrolled; no data held yet", g.Reason)
	assert.Equal(t, FreshUnknown, g.Freshness.State)
	assert.Nil(t, g.Coverage)
	assert.Equal(t, "active", g.Enrollment.State)
	assert.Nil(t, g.Enrollment.LastRefresh, "no attempt yet")
}

func TestBuildManifest_ReportsARequestedSeries(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	gbp := SeriesKey{Source: "oanda", Instrument: "GBPUSD", Interval: "h1"}
	eur := SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	gap := &HistoryGap{From: "2023-01-02", To: utc(2024, 1, 10, 9)}
	_, err := mdservice.ApplyRequest(context.Background(), "strategies", []Enrollment{
		{SeriesKey: eur, From: "2023-01-02", State: EnrollmentActive, UnfetchedHistory: gap},
		{SeriesKey: gbp, From: "2024-01-01", State: EnrollmentPending},
	}, nil, manifestNow, false)
	require.NoError(t, err)

	m := manifestAt(t, manifestNow)
	g := datasetOf(t, m, "oanda", "GBPUSD", "h1")
	assert.Equal(t, "pending", g.Enrollment.State)
	assert.Equal(t, "strategies", g.Enrollment.RequestedBy)
	assert.Equal(t, "requested by strategies; being acquired, no data held yet", g.Reason)
	e := datasetOf(t, m, "oanda", "EURUSD", "h1")
	assert.Equal(t, gap, e.Enrollment.UnfetchedHistory)
}

// The default is per series (#821): SPY's is the composite, so Stooq SPY is not;
// QQQ's is the composite too, so Stooq QQQ is not either.
func TestBuildManifest_OnlyTheDefaultSourceIsMarkedDefault(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, stooqRow("20240327", "10"), stooqRow("20240328", "20"))
	qqq := "QQQ.US,D,20240327,000000,440.5,441,439,440.2,10,0\r\n" + "QQQ.US,D,20240328,000000,440.5,441,439,440.2,20,0\r\n"
	require.NoError(t, store.Write(context.Background(), "stooq/raw/qqq.us.txt", []byte(stooqHeader+qqq)))
	_, err := BuildStooq(context.Background(), nil, StooqBuildRequest{Instrument: "QQQ", Interval: "d1",
		Input: "stooq/raw/qqq.us.txt", SnapshotAsOf: "2026-09-10"}, nil)
	require.NoError(t, err)

	m := manifestAt(t, utc(2024, 4, 2, 12))

	assert.False(t, datasetOf(t, m, "stooq", "SPY", "d1").Default, "an unqualified read of SPY reads the composite")
	assert.False(t, datasetOf(t, m, "stooq", "QQQ", "d1").Default, "an unqualified read of QQQ reads the composite")
}

// TestBuildManifest_ARefreshAfterARowsAuditDoesNotCertifyCoverageItDidNotSee is the
// regression for the review of #810: EUR/USD is audited through 10:00, then a
// refresh publishes 11:00 and records ok while GBP/USD is audited. The EUR/USD
// row must not pair the 10:00 coverage with the 11:00 record.
func TestBuildManifest_ARefreshAfterARowsAuditDoesNotCertifyCoverageItDidNotSee(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 2) // 09:00 and 10:00
	buildHours(t, "GBPUSD", utc(2024, 1, 10, 9), 3)
	eur := SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eur, From: "2024-01-10"}, manifestNow)
	require.NoError(t, err)
	refreshed := false
	audit := func(ctx context.Context, log *slog.Logger, req AuditRequest) (AuditReport, error) {
		if !refreshed && slices.Contains(req.Instruments, "GBPUSD") {
			refreshed = true
			// The refresh publishes 11:00.
			key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
			recs := []oanda.Record{rec(utc(2024, 1, 10, 9), true), rec(utc(2024, 1, 10, 10), true), rec(utc(2024, 1, 10, 11), true)}
			require.NoError(t, oanda.WritePartition(ctx, key, recs, false))
			require.NoError(t, BuildCanonical(ctx, nil, janToMar("EURUSD"), nil))
			require.NoError(t, mdservice.RecordRefresh(ctx, eur, RefreshRecord{Started: manifestNow, Ended: manifestNow,
				Result: RefreshOK, LastBar: utc(2024, 1, 10, 11), State: SeriesCurrent, Cutoff: utc(2024, 1, 10, 11)}))
		}
		return Audit(ctx, log, req)
	}

	m, err := buildManifest(ctx, nil, manifestNow, audit)

	require.NoError(t, err)
	require.True(t, refreshed)
	d := datasetOf(t, m, "oanda", "EURUSD", "h1")
	require.NotNil(t, d.Enrollment.LastRefresh)
	assert.Equal(t, utc(2024, 1, 10, 11), d.Enrollment.LastRefresh.LastBar)
	assert.Equal(t, ptr(utc(2024, 1, 10, 11)), d.Coverage.LastBar, "the row is read again and covers what the refresh recorded")
	assert.Equal(t, 3, d.Coverage.Bars)
	assert.Equal(t, FreshCurrent, d.Freshness.State)
	assert.True(t, d.Validation.OK)
}

func TestBuildManifest_ARecordThatNeverMatchesTheDataFailsValidation(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3) // to 11:00
	eur := SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eur, From: "2024-01-10"}, manifestNow)
	require.NoError(t, err)
	require.NoError(t, mdservice.RecordRefresh(ctx, eur, RefreshRecord{Started: manifestNow, Ended: manifestNow,
		Result: RefreshOK, LastBar: utc(2024, 1, 10, 13), Cutoff: utc(2024, 1, 10, 13)}))

	d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

	assert.False(t, d.Validation.OK, "fails closed rather than certify bars the data does not hold")
	assert.Contains(t, d.Validation.LoadError, "the last refresh reached 2024-01-10T13:00:00Z but the data read ends earlier")
	assert.Equal(t, marketdata.CoverageUnknown, d.Qualification.State)
}

// A month that holds only bad records is evidence of invalid data although no bar
// can be read from it, alone or beside a sound month (#840).
func TestBuildManifest_AMonthOfOnlyBadRecordsIsInvalid(t *testing.T) {
	build := func(t *testing.T) {
		require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	}
	t.Run("alone", func(t *testing.T) {
		storetest.Root(t)
		putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), false))
		build(t)

		d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

		assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}, counts(d.Qualification))
		assert.Nil(t, d.Coverage, "absent with no bar, as before")
		assert.Nil(t, d.Validation)
	})
	t.Run("after a sound month", func(t *testing.T) {
		storetest.Root(t)
		putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 31, 23), true))
		putRaw(t, "EURUSD", 2024, time.February, rec(utc(2024, 2, 1, 0), false))
		build(t)

		d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

		assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}, counts(d.Qualification))
		assert.False(t, d.Validation.OK)
		assert.Equal(t, 1, d.Validation.MonthsBad)
		assert.Equal(t, 1, d.Validation.BadRecords)
	})
}

// The audit covers every month held, so a change of those months alone is a
// republication too: here a month of only bad records moves from March to April
// while the row is read, with the same bars, month count and inventory reason.
func TestBuildManifest_AMonthThatMovesWhileItIsReadIsReadAgain(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 31, 23), true))
	for _, m := range []time.Month{time.February, time.March, time.April} {
		putRaw(t, "EURUSD", 2024, m, rec(utc(2024, m, 5, 0), false))
	}
	require.NoError(t, BuildCanonical(ctx, nil, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 5, 1, 0)}, nil))
	dir := filepath.Join(root, "oanda", "canonical", "EURUSD", "2024")
	require.NoError(t, os.Rename(filepath.Join(dir, "04"), filepath.Join(root, "april")))
	calls := 0
	audit := func(ctx context.Context, log *slog.Logger, req AuditRequest) (AuditReport, error) {
		if calls++; calls == 1 {
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "03")))
			require.NoError(t, os.Rename(filepath.Join(root, "april"), filepath.Join(dir, "04")))
		}
		return Audit(ctx, log, req)
	}

	m, err := buildManifest(ctx, nil, manifestNow, audit)

	require.NoError(t, err)
	assert.Equal(t, 2, calls, "read again")
	assert.Equal(t, 2, datasetOf(t, m, "oanda", "EURUSD", "h1").Qualification.InvalidMonths, "February and April")
}
