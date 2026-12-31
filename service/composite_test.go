package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader"
	"github.com/rustyeddy/trader/internal/results"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/alpaca"
)

// The fixtures of the composed SPY series use the reviewed rule (ADR-100):
// Stooq before 2022-07-05 and Alpaca from it, the ratio checked over 20
// overlapping sessions either side. Stooq runs from 2022-05-02, Alpaca from
// 2022-06-01, both to 2022-08-31; Alpaca's closes are twice Stooq's.

// sessions2022 are the US equity sessions from 2022-05-02 to 2022-08-31, as
// YYYY-MM-DD: weekdays but Memorial Day, Juneteenth (observed) and Independence Day.
func sessions2022() []string {
	holidays := map[string]bool{"2022-05-30": true, "2022-06-20": true, "2022-07-04": true}
	var out []string
	for d := utc(2022, 5, 2, 0); d.Before(utc(2022, 9, 1, 0)); d = d.AddDate(0, 0, 1) {
		if s := d.Format(time.DateOnly); d.Weekday() != time.Saturday && d.Weekday() != time.Sunday && !holidays[s] {
			out = append(out, s)
		}
	}
	return out
}

// close2022 is Stooq's close on the i-th session: 298 to 302 in halves, so twice
// it is a whole number of cents inside spyBar's range (595 to 605).
func close2022(i int) float64 { return 300 + float64((i*7)%9-4)/2 }

// buildStooq2022 publishes the Stooq half and returns its fingerprint.
func buildStooq2022(t *testing.T) string {
	t.Helper()
	var rows []string
	for i, d := range sessions2022() {
		c := fmt.Sprintf("%.1f", close2022(i))
		rows = append(rows, fmt.Sprintf("SPY.US,D,%s,000000,%s,%s,%s,%s,1000,0\r\n", strings.ReplaceAll(d, "-", ""), c, c, c, c))
	}
	return buildSPY(t, rows...)
}

// alpaca2022 are Alpaca's bars from 2022-06-01 through last, each closing at
// twice Stooq's close; skip leaves sessions out.
func alpaca2022(last string, skip ...string) []alpaca.Bar {
	var out []alpaca.Bar
	for i, d := range sessions2022() {
		if d < "2022-06-01" || d > last || slices.Contains(skip, d) {
			continue
		}
		out = append(out, spyBar(d, fmt.Sprintf("%.2f", 2*close2022(i))))
	}
	return out
}

// refreshComposite refreshes the composed series at now from f.
func refreshComposite(f *fakeDaily, now time.Time) (CompositeRefresh, error) {
	return RefreshComposite(context.Background(), nil, f, CompositeRefreshRequest{Instrument: "SPY", Now: now}, nil)
}

// readComposite reads the composed series over the fixture's months.
func readComposite(t *testing.T) SeriesResult {
	t.Helper()
	got, err := LoadSeries(context.Background(), nil, LoadRequest{Source: SourceComposite, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2022, 5, 1, 0), To: utc(2022, 9, 1, 0)})
	require.NoError(t, err)
	return got[0]
}

// Thursday 2022-09-01 06:00 New York: Wednesday's bar has been final since 04:15.
var afterAugust31 = utc(2022, 9, 1, 10)

// TestRefreshComposite_OneCallBringsTheSeriesThroughTheLatestFinalSession: one
// refresh downloads Alpaca, builds it and composes the series, which is then
// current; a day later, with no new bar on the feed, it is behind, and says so.
func TestRefreshComposite_OneCallBringsTheSeriesThroughTheLatestFinalSession(t *testing.T) {
	storetest.Root(t)
	stooq := buildStooq2022(t)
	f := &fakeDaily{bars: alpaca2022("2022-08-31")}

	got, err := refreshComposite(f, afterAugust31)

	require.NoError(t, err)
	assert.Equal(t, 64, got.Download.Bars)
	assert.NotEmpty(t, got.Alpaca.Version)
	c := got.Build.Composition
	assert.Equal(t, "2022-07-05", c.Cutover)
	assert.Equal(t, stooq, c.Before.Snapshot)
	assert.Equal(t, got.Alpaca.Fingerprint, c.From.Snapshot)
	assert.Equal(t, got.Alpaca.Version, c.From.Version)
	assert.Equal(t, "sip", c.From.Feed)
	assert.Equal(t, "2", c.Factor)
	assert.Equal(t, mdservice.Current, got.Series.State)
	assert.Equal(t, "2022-08-31", got.Series.LastBar.Format(time.DateOnly))
	series := readComposite(t)
	assert.Len(t, series.Series.Bars, len(sessions2022()))
	assert.Equal(t, got.Build.Version, series.Data.Version)
	assert.Equal(t, c, series.Data.Composition)

	later, err := refreshComposite(f, afterAugust31.Add(24*time.Hour))

	require.NoError(t, err)
	assert.Equal(t, mdservice.Behind, later.Series.State, "Thursday's bar is final and missing")
	assert.Equal(t, got.Build.Version, later.Build.PreviousVersion, "each refresh is a new version; the previous is kept")
}

// TestRefreshComposite_AFailedStepKeepsThePreviousSeries: a failed download, a
// strict Alpaca build that refuses, and inputs that no longer compose each stop
// the refresh, and the previous composed series stays current and readable.
func TestRefreshComposite_AFailedStepKeepsThePreviousSeries(t *testing.T) {
	for name, tc := range map[string]struct {
		f    *fakeDaily
		want error
	}{
		"a failed download":      {&fakeDaily{err: errors.New("503 from the feed")}, nil},
		"alpaca loses a session": {&fakeDaily{bars: alpaca2022("2022-08-31", "2022-08-10")}, ErrNotPublished},
		"a bad close after the cutover": {&fakeDaily{bars: func() []alpaca.Bar {
			bars := alpaca2022("2022-08-31")
			for i := range bars {
				if strings.HasPrefix(bars[i].T, "2022-08-10") {
					bars[i].C = "604.99"
				}
			}
			return bars
		}()}, ErrComposition},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			buildStooq2022(t)
			first, err := refreshComposite(&fakeDaily{bars: alpaca2022("2022-08-31")}, afterAugust31)
			require.NoError(t, err)

			got, err := refreshComposite(tc.f, afterAugust31.Add(24*time.Hour))

			require.Error(t, err)
			if tc.want != nil {
				assert.ErrorIs(t, err, tc.want)
			}
			assert.Empty(t, got.Build.Version, "nothing composed")
			assert.Equal(t, mdservice.Behind, got.Series.State, "freshness is still judged")
			series := readComposite(t)
			assert.Equal(t, first.Build.Version, series.Data.Version, "the previous series is current")
			assert.Len(t, series.Series.Bars, len(sessions2022()))
		})
	}
}

// TestBuildComposite_AFailurePartWayThroughPublicationKeepsThePreviousVersion: the
// new version's July file cannot be created, after May and June were written.
// The pointer still names the previous version, which reads whole; once the
// obstacle is gone the same build publishes.
func TestBuildComposite_AFailurePartWayThroughPublicationKeepsThePreviousVersion(t *testing.T) {
	storetest.Root(t)
	buildStooq2022(t)
	first, err := refreshComposite(&fakeDaily{bars: alpaca2022("2022-08-31")}, afterAugust31)
	require.NoError(t, err)
	_, err = refreshAlpaca(t, &fakeDaily{bars: alpaca2022("2022-08-31")}, afterAugust31.Add(time.Hour))
	require.NoError(t, err)
	at := afterAugust31.Add(2 * time.Hour)
	// The version the build will publish is named by its time and the composed
	// snapshot (canonical.PublishVersion); a complete-looking version of that
	// name, holding a July file, is left in its way.
	composed, err := mdservice.Compose(context.Background(), "SPY", "d1")
	require.NoError(t, err)
	sum := sha256.Sum256(composed.Snapshot.Data)
	id := at.UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(sum[:])[:12]
	dir := filepath.Join("composite/versions/SPY/d1", id)
	ctx := context.Background()
	require.NoError(t, store.Write(ctx, filepath.Join(dir, "manifest.json"), []byte("{}\n")))
	require.NoError(t, store.Write(ctx, filepath.Join(dir, "2022/07/SPY-2022-07-d1.csv"), []byte("in the way\n")))

	_, err = BuildComposite(ctx, nil, CompositeBuildRequest{Instrument: "SPY", BuiltAt: at}, nil)

	require.Error(t, err)
	for _, month := range []string{"2022/05/SPY-2022-05-d1.csv", "2022/06/SPY-2022-06-d1.csv"} {
		written, xerr := store.Exists(filepath.Join(dir, month))
		require.NoError(t, xerr)
		assert.True(t, written, "the publication failed part way, after %s", month)
	}
	series := readComposite(t)
	assert.Equal(t, first.Build.Version, series.Data.Version, "the pointer still names the previous version")
	assert.Len(t, series.Series.Bars, len(sessions2022()), "and it reads whole")

	require.NoError(t, store.Remove(ctx, dir))
	again, err := BuildComposite(ctx, nil, CompositeBuildRequest{Instrument: "SPY", BuiltAt: at}, nil)
	require.NoError(t, err)
	assert.Equal(t, id, again.Version)
	assert.Equal(t, first.Build.Version, again.PreviousVersion)
}

// TestRebuildSeries_RepublishesTheComposedSeriesFromItsArchivedSnapshot: after an
// upgrade leaves the composed months unreadable, the rebuild from the composed
// snapshot publishes it again, with its composition.
func TestRebuildSeries_RepublishesTheComposedSeriesFromItsArchivedSnapshot(t *testing.T) {
	storetest.Root(t)
	buildStooq2022(t)
	built, err := refreshComposite(&fakeDaily{bars: alpaca2022("2022-08-31")}, afterAugust31)
	require.NoError(t, err)
	retireMonths(t, SourceComposite, utc(2022, 7, 1, 0))

	got, err := RebuildSeries(context.Background(), nil, RebuildRequest{Source: SourceComposite, Instrument: "SPY",
		Snapshot: built.Build.Fingerprint, BuiltAt: afterAugust31.Add(time.Hour)}, nil)

	require.NoError(t, err)
	assert.Equal(t, built.Build.Version, got.PreviousVersion)
	series := readComposite(t)
	assert.Equal(t, got.Version, series.Data.Version)
	assert.Equal(t, built.Build.Composition, series.Data.Composition)
}

// TestRunBacktest_ACompositeRunIsResearchOnlyAndRecordsItsComposition: the
// composed series is a backtest source; a run must accept being research-only,
// records why (composed-sources among the reasons) and the composition of its
// bars, and trades SPY on the trade series. Stooq alone stays selectable.
func TestRunBacktest_ACompositeRunIsResearchOnlyAndRecordsItsComposition(t *testing.T) {
	storetest.Root(t)
	buildStooq2022(t)
	built, err := refreshComposite(&fakeDaily{bars: alpaca2022("2022-08-31")}, afterAugust31)
	require.NoError(t, err)
	req := BacktestRequest{Source: SourceComposite, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2022, 6, 1, 0), To: utc(2022, 9, 1, 0), ResultsRoot: t.TempDir()}

	_, err = RunBacktest(context.Background(), nil, req)
	require.ErrorIs(t, err, trader.ErrResearchOnly)
	assert.ErrorContains(t, err, "composed-sources")

	req.ResearchOnly = true
	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	run := readRunDir(t, res.Dir)
	assert.Equal(t, results.Completed, run.rec["status"])
	assert.Equal(t, map[string]any{"class": "research-only", "reasons": []any{"adjusted-prices", "no-bid-or-ask", "costs-none", "composed-sources"}},
		run.rec["evidence"])
	spy := run.rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "us-equity-overnight-v1", spy["availability_policy"])
	composition := spy["composition"].(map[string]any)
	assert.Equal(t, "2022-07-05", composition["cutover"])
	assert.Equal(t, built.Build.Composition.Before.Version, composition["before"].(map[string]any)["version"])
	assert.Equal(t, built.Build.Composition.From.Snapshot, composition["from"].(map[string]any)["snapshot"])
	assert.Equal(t, run.rec["data"], run.rec["result"].(map[string]any)["data"], "the summary names the dataset too")
	require.Len(t, res.Data, 1)
	assert.Equal(t, built.Build.Composition, res.Data[0].Composition)
	assert.Equal(t, res.Data, res.BacktestSummary().Data)
	fills := 0
	for _, e := range run.events {
		if e["state"] == "filled" {
			fills++
			assert.Equal(t, "trade", e["price_basis"])
		}
	}
	assert.Positive(t, fills)

	req.Source = SourceStooq
	req.From, req.To = utc(2022, 6, 1, 0), utc(2022, 7, 1, 0)
	res, err = RunBacktest(context.Background(), nil, req)
	require.NoError(t, err, "a single provider stays selectable")
	assert.NotContains(t, readRunDir(t, res.Dir).rec["data"].([]any)[0].(map[string]any), "composition")
}

// A composed series published again between the range's load and the warm-up's,
// here by a refresh that makes a new Alpaca version and so a new composition,
// fails the run with ErrDataChanged: its warm-up would be of a dataset run.json
// does not name. Running it again reads the new one throughout.
func TestRunBacktest_ACompositeRepublishedBetweenTheLoadsFailsTheRun(t *testing.T) {
	storetest.Root(t)
	buildStooq2022(t)
	f := &fakeDaily{bars: alpaca2022("2022-08-31")}
	first, err := refreshComposite(f, afterAugust31)
	require.NoError(t, err)
	var second CompositeRefresh
	betweenLoads = func() {
		second, err = refreshComposite(f, afterAugust31.Add(24*time.Hour))
		require.NoError(t, err)
	}
	t.Cleanup(func() { betweenLoads = nil })
	req := BacktestRequest{Source: SourceComposite, ResearchOnly: true, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2022, 7, 1, 0), To: utc(2022, 9, 1, 0), ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrDataChanged)
	require.NotEqual(t, first.Build.Composition, second.Build.Composition)
	run := readRunDir(t, res.Dir)
	assert.Equal(t, results.Failed, run.rec["status"])
	data := run.rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, first.Build.Version, data["version"], "run.json names the dataset the range was read from")
	assert.Empty(t, run.events, "nothing was traded")

	betweenLoads = nil
	res, err = RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	require.Len(t, res.Data, 1)
	assert.Equal(t, second.Build.Version, res.Data[0].Version)
	assert.Equal(t, second.Build.Composition, res.Data[0].Composition)
	assert.Positive(t, res.Data[0].WarmupBars)
}

func TestBuildComposite_Refusals(t *testing.T) {
	storetest.Root(t)
	_, err := BuildComposite(context.Background(), nil, CompositeBuildRequest{Instrument: "DIA"}, nil)
	assert.ErrorContains(t, err, `composite has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY,`)
	_, err = BuildComposite(context.Background(), nil, CompositeBuildRequest{Instrument: "SPY"}, nil)
	assert.ErrorIs(t, err, ErrComposition, "no published inputs")
	_, err = RefreshComposite(context.Background(), nil, &fakeDaily{}, CompositeRefreshRequest{Instrument: "DIA"}, nil)
	assert.ErrorContains(t, err, `d1, not "DIA"`)
	_, err = DownloadComposite(context.Background(), nil, AlpacaConfig{}, CompositeRefreshRequest{Instrument: "SPY"}, nil)
	assert.ErrorContains(t, err, "no credential")
	entries, err := os.ReadDir(store.Root())
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing written")
}

// TestRefresh_AnEnrolledFundCompositeRecordsALaterDifference (#878): XLF's
// composite enrolls and is refreshed by the nightly refresh like SPY's, and a
// later difference is recorded, not refused.
func TestRefresh_AnEnrolledFundCompositeRecordsALaterDifference(t *testing.T) {
	storetest.Root(t)
	var rows []string
	for i, d := range sessions2022() {
		close := close2022(i)
		if d >= "2022-08-15" {
			close *= 0.997 // a dividend Stooq does not apply
		}
		c := fmt.Sprintf("%.4f", close)
		rows = append(rows, fmt.Sprintf("XLF.US,D,%s,000000,%s,%s,%s,%s,1000,0\r\n", strings.ReplaceAll(d, "-", ""), c, c, c, c))
	}
	in := putStooq(t, strings.Join(rows, ""))
	in.Instrument = "XLF"
	_, err := BuildStooq(context.Background(), nil, in, nil)
	require.NoError(t, err)
	key := SeriesKey{Source: SourceComposite, Instrument: "XLF", Interval: "d1"}
	_, changed, err := Enroll(context.Background(), Enrollment{SeriesKey: key, From: "2022-05-02"}, afterAugust31)
	require.NoError(t, err)
	assert.True(t, changed)

	alpacaClient := &fakeDaily{bars: alpaca2022("2022-08-31")}
	got, err := refreshEnrolled(context.Background(), nil, refreshers{alpaca: func() (AlpacaFetcher, error) { return alpacaClient, nil }},
		"test", "run", afterAugust31, nil, nil)

	require.NoError(t, err)
	require.Len(t, got.Results, 1)
	assert.Equal(t, RefreshOK, got.Results[0].Record.Result)
	assert.Equal(t, mdservice.Current, got.Results[0].Record.State)
	built, err := BuildComposite(context.Background(), nil, CompositeBuildRequest{Instrument: "XLF", BuiltAt: afterAugust31}, nil)
	require.NoError(t, err)
	require.Len(t, built.Check.Recorded, 1)
	assert.Equal(t, "2022-08-15", built.Check.Recorded[0].Session)
}

// publishHistory publishes symbol's Stooq history from from to 2022-08-31,
// without the sessions skip, and its Alpaca bars from 2022-06-01, and composes
// the two.
func publishHistory(t *testing.T, symbol string, from time.Time, skip ...string) {
	t.Helper()
	ctx := context.Background()
	var rows []string
	var later []alpaca.Bar
	for d := from; d.Before(utc(2022, 9, 1, 0)); d = d.AddDate(0, 0, 1) {
		_, session, err := mdservice.FirstExpectedSession(d, d.AddDate(0, 0, 1), afterAugust31)
		require.NoError(t, err)
		date := d.Format(time.DateOnly)
		if !session || slices.Contains(skip, date) {
			continue
		}
		rows = append(rows, fmt.Sprintf("%s.US,D,%s,000000,300,300,300,300,1000,0\r\n", symbol, d.Format("20060102")))
		if date >= "2022-06-01" {
			later = append(later, spyBar(date, "600.00"))
		}
	}
	in := putStooq(t, strings.Join(rows, ""))
	in.Instrument = symbol
	_, err := BuildStooq(ctx, nil, in, nil)
	require.NoError(t, err)
	_, err = DownloadAlpacaRaw(ctx, nil, &fakeDaily{bars: later}, AlpacaDownloadRequest{Instrument: symbol, Now: afterAugust31}, nil)
	require.NoError(t, err)
	_, err = BuildAlpaca(ctx, nil, AlpacaBuildRequest{Instrument: symbol, BuiltAt: afterAugust31}, nil)
	require.NoError(t, err)
	_, err = BuildComposite(ctx, nil, CompositeBuildRequest{Instrument: symbol, BuiltAt: afterAugust31}, nil)
	require.NoError(t, err)
}

// TestReadBars_AnInverseETFFromEachSource (#884): SH and PSQ, and the stock NVDA
// (#892), download, build and read back from Stooq, Alpaca and the composite, each
// on its own bars, with no SPY or QQQ series on disk, and with the adjustment
// evidence of each source.
func TestReadBars_AnInverseETFFromEachSource(t *testing.T) {
	for _, symbol := range []string{"SH", "PSQ", "NVDA"} {
		t.Run(symbol, func(t *testing.T) {
			storetest.Root(t)
			publishHistory(t, symbol, utc(2022, 5, 2, 0))

			for source, want := range map[string]struct{ evidence, firstDate, firstClose string }{
				SourceStooq:     {"unverified", "2022-05-02", "300"},
				"alpaca":        {"documented", "2022-06-01", "600"},
				SourceComposite: {"unverified", "2022-05-02", "600"}, // Stooq's, rebased
			} {
				from, err := time.Parse(time.DateOnly, want.firstDate)
				require.NoError(t, err)
				page, err := ReadBars(context.Background(), nil, BarsRequest{Source: source, Instrument: symbol, Interval: "d1",
					From: from, To: utc(2022, 9, 1, 0), Strict: true})

				require.NoError(t, err, source)
				require.NotEmpty(t, page.Bars, source)
				assert.Equal(t, symbol, page.Bars[0].Instrument, source)
				assert.Equal(t, want.firstDate, page.Bars[0].Time.Format(time.DateOnly), source)
				assert.Equal(t, want.firstClose, page.Bars[0].Trade.Close.String(), source)
				require.NotNil(t, page.Data, source)
				assert.Equal(t, want.evidence, page.Data.AdjustmentEvidence, source)
			}
		})
	}
}

// requestComposite dry-runs a request for symbol's composite from from.
func requestComposite(t *testing.T, symbol, from string) DatasetAnswer {
	t.Helper()
	cfg := RequestConfig{Refresh: RefreshConfig{Now: afterAugust31, Owner: "test", Alpaca: AlpacaConfig{Credential: noKeys{}}}, DryRun: true}
	got, err := Request(context.Background(), nil, cfg, "strategies",
		[]DatasetRequest{ask(SeriesKey{Source: SourceComposite, Instrument: symbol, Interval: "d1"}, from)}, nil, nil)
	require.NoError(t, err)
	require.Len(t, got.Answers.Datasets, 1)
	return got.Answers.Datasets[0]
}

// TestRequest_AFundCompositeWithItsKnownHoleIsAvailable (review of #879): the
// session Stooq's archive lacks is a known hole, so the whole history passes the
// audit a request runs.
func TestRequest_AFundCompositeWithItsKnownHoleIsAvailable(t *testing.T) {
	for symbol, tc := range map[string]struct {
		from    time.Time
		missing string
	}{
		"XLF": {utc(2011, 2, 1, 0), "2011-02-17"},
		"QQQ": {utc(1999, 11, 1, 0), "1999-11-16"},
	} {
		t.Run(symbol, func(t *testing.T) {
			storetest.Root(t)
			publishHistory(t, symbol, tc.from, tc.missing)

			got := requestComposite(t, symbol, tc.from.Format(time.DateOnly))

			assert.Equal(t, AnswerAvailable, got.Answer, got.Reason)
		})
	}
}

// Any other missing session is still unexplained, and the request is refused.
func TestRequest_AFundCompositeWithAnotherMissingSessionIsUnavailable(t *testing.T) {
	storetest.Root(t)
	publishHistory(t, "XLF", utc(2011, 2, 1, 0), "2011-02-16")

	got := requestComposite(t, "XLF", "2011-02-01")

	assert.Equal(t, AnswerUnavailable, got.Answer)
	assert.Contains(t, got.Reason, "1 unexplained gaps")
}

// A composite whose Stooq history is not published cannot be acquired, and the
// request says so instead of promising it.
func TestRequest_ACompositeWithNoStooqHistoryIsUnavailable(t *testing.T) {
	storetest.Root(t)

	got := requestComposite(t, "XLF", "2011-02-01")

	assert.Equal(t, AnswerUnavailable, got.Answer)
	assert.Contains(t, got.Reason, "composed from stooq's history, and none of this series is published")
}
