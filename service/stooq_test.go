package service

import (
	"archive/zip"
	"bytes"
	"context"
	"github.com/rustyeddy/trader/num"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/stooq"
)

const stooqHeader = "<TICKER>,<PER>,<DATE>,<TIME>,<OPEN>,<HIGH>,<LOW>,<CLOSE>,<VOL>,<OPENINT>\r\n"

func stooqRow(date, volume string) string {
	return "SPY.US,D," + date + ",000000,500.1234,501,499,500.5," + volume + ",0\r\n"
}

// currentPath is where the current version of a trade-price series keeps the
// month starting at month, as a read reports it.
func currentPath(t *testing.T, source, symbol string, month time.Time) string {
	t.Helper()
	got, _ := Status(context.Background(), nil, LoadRequest{Source: source, Instruments: []string{symbol}, Interval: "d1",
		From: month, To: month.AddDate(0, 1, 0), AllowBad: true, AllowMissing: true})
	require.Len(t, got.Instruments, 1)
	require.Len(t, got.Instruments[0].Months, 1)
	return got.Instruments[0].Months[0].Path
}

// putStooq writes synthetic input and returns the request that builds it.
func putStooq(t *testing.T, rows string) StooqBuildRequest {
	t.Helper()
	require.NoError(t, store.Write(context.Background(), "stooq/raw/spy.us.txt", []byte(stooqHeader+rows)))
	return StooqBuildRequest{Instrument: "SPY", Interval: "d1", Input: "stooq/raw/spy.us.txt", SnapshotAsOf: "2026-09-10"}
}

func TestBuildStooq_BuildsEveryMonthAndReadBarsServesItWithItsData(t *testing.T) {
	storetest.Root(t)
	req := putStooq(t, stooqRow("20240328", "10")+stooqRow("20240401", "20"))
	var got []PartitionResult

	built, err := BuildStooq(context.Background(), nil, req, func(r PartitionResult) { got = append(got, r) })

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, PartitionResult{Instrument: "SPY", Year: 2024, Month: time.April,
		Path: currentPath(t, "stooq", "SPY", utc(2024, 4, 1, 0)), Action: Built, Good: 1}, got[1])
	assert.Regexp(t, `^stooq/versions/SPY/d1/[^/]+/2024/04/SPY-2024-04-d1\.csv$`, got[1].Path)
	assert.Equal(t, "2026-09-10", built.SnapshotAsOf)
	raw, err := store.Read(built.SnapshotPath)
	require.NoError(t, err)
	input, err := store.Read(req.Input)
	require.NoError(t, err)
	assert.Equal(t, input, raw)

	page, err := ReadBars(context.Background(), nil, BarsRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 4, 2, 0), Strict: true})
	require.NoError(t, err)
	require.Len(t, page.Bars, 2)
	assert.Equal(t, "500.1234", page.Bars[0].Trade.Open.String())
	assert.True(t, page.Coverage.Complete)
	require.NotNil(t, page.Data)
	assert.Equal(t, built.Fingerprint, page.Data.SnapshotFingerprint)

	asOf, err := ReadBars(context.Background(), nil, BarsRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 5, 1, 0), AsOf: page.Bars[1].AvailableAt.Add(-time.Nanosecond)})
	require.NoError(t, err)
	assert.Len(t, asOf.Bars, 1, "a bar is not served before it is available")
}

func TestBuildStooq_Errors(t *testing.T) {
	storetest.Root(t)
	good := putStooq(t, stooqRow("20240328", "10"))
	for name, tc := range map[string]struct {
		mutate func(*StooqBuildRequest)
		want   string
		is     error
	}{
		"another instrument": {mutate: func(r *StooqBuildRequest) { r.Instrument = "DIA" }, want: "only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1"},
		"another interval":   {mutate: func(r *StooqBuildRequest) { r.Interval = "h1" }, want: "only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1"},
		"no input":           {mutate: func(r *StooqBuildRequest) { r.Input = "" }, want: "no input"},
		"missing input":      {mutate: func(r *StooqBuildRequest) { r.Input = "stooq/raw/none" }, is: fs.ErrNotExist},
		"no date":            {mutate: func(r *StooqBuildRequest) { r.SnapshotAsOf = "" }, is: mdservice.ErrSnapshotDate},
	} {
		t.Run(name, func(t *testing.T) {
			req := good
			tc.mutate(&req)

			_, err := BuildStooq(context.Background(), nil, req, nil)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
		})
	}
	bad := putStooq(t, "junk\r\n")
	_, err := BuildStooq(context.Background(), nil, bad, nil)
	assert.ErrorContains(t, err, "malformed")
}

func TestReadBars_RefusesOtherStooqSeriesAndMixedSnapshots(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	req := BarsRequest{Source: "stooq", Instrument: "SPY", Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 5, 1, 0)}
	for _, mutate := range []func(*BarsRequest){
		func(r *BarsRequest) { r.Instrument = "DIA" }, func(r *BarsRequest) { r.Interval = "h1" },
		func(r *BarsRequest) { r.Source = "dukascopy" },
	} {
		other := req
		mutate(&other)
		_, err := ReadBars(ctx, nil, other)
		assert.ErrorIs(t, err, ErrInvalidBarsRequest)
	}

	_, err := BuildStooq(ctx, nil, putStooq(t, stooqRow("20240328", "10")+stooqRow("20240401", "20")), nil)
	require.NoError(t, err)
	old, err := store.Read(currentPath(t, "stooq", "SPY", utc(2024, 3, 1, 0)))
	require.NoError(t, err)
	_, err = BuildStooq(ctx, nil, putStooq(t, stooqRow("20240328", "11")+stooqRow("20240401", "20")), nil)
	require.NoError(t, err)
	// Damage: publication never mixes versions, and a file changed by hand is not
	// the one its version's manifest records, so it is never served, mixed or not.
	require.NoError(t, store.Write(ctx, currentPath(t, "stooq", "SPY", utc(2024, 3, 1, 0)), old))

	page, err := ReadBars(ctx, nil, req)

	require.NoError(t, err, "partial by default")
	assert.Equal(t, 1, page.Coverage.Summary.Stale)
	for _, b := range page.Bars {
		assert.NotEqual(t, time.March, b.Time.Month(), "the changed month is not served")
	}
	strict := req
	strict.Strict = true
	_, err = ReadBars(ctx, nil, strict)
	assert.Error(t, err)
}

func TestBuildStooq_QQQFromItsFirstYearAndAnOldCalendarIsRebuilt(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	row := "QQQ.US,D,19990310,000000,43.3466,43.3734,42.6342,43.2932,12341014,0\n"
	require.NoError(t, store.Write(ctx, "stooq/raw/qqq.us.txt", []byte(stooqHeader+row)))
	req := StooqBuildRequest{Instrument: "QQQ", Interval: "d1", Input: "stooq/raw/qqq.us.txt", SnapshotAsOf: "2026-09-10"}
	_, err := BuildStooq(ctx, nil, req, nil)
	require.NoError(t, err)
	read := BarsRequest{Source: "stooq", Instrument: "QQQ", Interval: "d1", From: utc(1999, 3, 1, 0), To: utc(1999, 4, 1, 0)}
	page, err := ReadBars(ctx, nil, read)
	require.NoError(t, err)
	require.Len(t, page.Bars, 1)
	assert.Equal(t, "total-return", page.Data.Adjustment)

	// A file of a retired calendar is never served, and a build replaces it.
	for _, retired := range []string{"us-equity-calendar-v1", "us-equity-calendar-v2"} {
		path := currentPath(t, "stooq", "QQQ", utc(1999, 3, 1, 0))
		data, err := store.Read(path)
		require.NoError(t, err)
		old := bytes.Replace(data, []byte("us-equity-calendar-v3"), []byte(retired), 1)
		require.NotEqual(t, data, old, retired)
		require.NoError(t, store.Write(ctx, path, old))

		page, err = ReadBars(ctx, nil, read)
		require.NoError(t, err)
		assert.Empty(t, page.Bars, retired)
		assert.Equal(t, 1, page.Coverage.Summary.Stale, retired)
		var got []PartitionResult
		_, err = BuildStooq(ctx, nil, req, func(r PartitionResult) { got = append(got, r) })
		require.NoError(t, err)
		require.Len(t, got, 1, retired)
		assert.Equal(t, Replaced, got[0].Action, retired)
	}
}

// A replay just after the 16:00 stock close of a 2000 session must not see that
// day's bar: the fund still traded (#741 review).
func TestReadBars_A2000BarIsNotAvailableAtTheStockClose(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	rows := "QQQ.US,D,20000301,000000,100,101,99,100.5,10,0\nQQQ.US,D,20000302,000000,100,101,99,100.5,10,0\n"
	require.NoError(t, store.Write(ctx, "stooq/raw/qqq.us.txt", []byte(stooqHeader+rows)))
	_, err := BuildStooq(ctx, nil, StooqBuildRequest{Instrument: "QQQ", Interval: "d1", Input: "stooq/raw/qqq.us.txt", SnapshotAsOf: "2026-09-10"}, nil)
	require.NoError(t, err)
	req := BarsRequest{Source: "stooq", Instrument: "QQQ", Interval: "d1", From: utc(2000, 3, 1, 0), To: utc(2000, 4, 1, 0)}
	stockClose := utc(2000, 3, 2, 21) // 16:00 New York on the second session

	for asOf, bars := range map[time.Time]int{
		stockClose.Add(time.Minute):                      1,
		stockClose.Add(15*time.Minute - time.Nanosecond): 1,
		stockClose.Add(15 * time.Minute):                 2,
	} {
		req.AsOf = asOf
		page, err := ReadBars(ctx, nil, req)
		require.NoError(t, err)
		assert.Len(t, page.Bars, bars, asOf.Format(time.RFC3339Nano))
		assert.Equal(t, "us-equity-close-v2", page.Data.AvailabilityPolicy)
	}
}

// fakeStooq answers FetchDaily from bodies, by symbol; a symbol in fail fails.
type fakeStooq struct {
	bodies    map[string]string
	fail      map[string]error
	retrieved time.Time
	calls     []string
}

func (f *fakeStooq) FetchDaily(_ context.Context, symbol string) (stooq.Download, error) {
	f.calls = append(f.calls, symbol)
	if err := f.fail[symbol]; err != nil {
		return stooq.Download{}, err
	}
	return stooq.Download{Data: []byte(f.bodies[symbol]), URL: "https://stooq.example/q/d/l/?s=" + strings.ToLower(symbol) + ".us&i=d",
		File: strings.ToLower(symbol) + "_us_d.csv", RetrievedAt: f.retrieved}, nil
}

const downloadHeader = "Date,Open,High,Low,Close,Volume\r\n"

// downloadRows is a single-symbol download with one good row per date, all with
// the close given.
func downloadRows(close string, dates ...string) string {
	out := downloadHeader
	for _, d := range dates {
		out += d + ",500.1234,501,499," + close + ",1000\r\n"
	}
	return out
}

// refresh runs RefreshStooq at now and returns what it reported.
func refresh(t *testing.T, f *fakeStooq, now time.Time, symbols ...string) ([]StooqRefresh, error) {
	t.Helper()
	var got []StooqRefresh
	err := RefreshStooq(context.Background(), nil, f, StooqRefreshRequest{Instruments: symbols, Now: now},
		func(r StooqRefresh) { got = append(got, r) })
	return got, err
}

// After the 2024-03-05 session's bar is available, before the next one's.
var afterTuesday = utc(2024, 3, 5, 22)

func TestRefreshStooq_BuildsADownloadAsANewSnapshotThatIsCurrent(t *testing.T) {
	storetest.Root(t)
	body := downloadRows("500.5", "2024-03-04", "2024-03-05")
	f := &fakeStooq{bodies: map[string]string{"SPY": body}, retrieved: afterTuesday.Add(-time.Minute)}

	got, err := refresh(t, f, afterTuesday, "SPY")

	require.NoError(t, err)
	require.Len(t, got, 1)
	r := got[0]
	require.NoError(t, r.Err)
	assert.Equal(t, []string{"SPY"}, f.calls, "one request")
	assert.Equal(t, len(body), r.Bytes)
	assert.Equal(t, "2024-03-05", r.SnapshotAsOf, "the UTC day it was retrieved")
	assert.Empty(t, r.Previous)
	assert.Equal(t, mdservice.Changes{Added: 2}, r.Changes)
	assert.Equal(t, []int{1, 0, 0, 2, 0}, []int{r.Built, r.Unchanged, r.Replaced, r.Good, r.Bad})
	assert.Equal(t, mdservice.Current, r.Series.State)
	assert.Equal(t, r.Series.Expected, r.Series.LastBar)
	raw, err := store.Read(r.SnapshotPath)
	require.NoError(t, err)
	assert.Equal(t, body, string(raw), "kept as received")
	record, err := store.Read(strings.TrimSuffix(r.SnapshotPath, ".raw") + ".json")
	require.NoError(t, err)
	assert.Contains(t, string(record), `"retrieved_at": "2024-03-05T21:59:00Z"`)
	assert.Contains(t, string(record), `"file": "spy_us_d.csv"`)

	page, err := ReadBars(context.Background(), nil, BarsRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 3, 6, 0), Strict: true})
	require.NoError(t, err)
	assert.Len(t, page.Bars, 2)
	assert.Equal(t, r.Fingerprint, page.Data.SnapshotFingerprint)
}

func TestRefreshStooq_AReAdjustedHistoryIsANewSnapshotAndTheOldOneStaysArchived(t *testing.T) {
	storetest.Root(t)
	f := &fakeStooq{bodies: map[string]string{"SPY": downloadRows("500.5", "2024-03-04", "2024-03-05")}, retrieved: afterTuesday}
	first, err := refresh(t, f, afterTuesday, "SPY")
	require.NoError(t, err)
	f.bodies["SPY"] = downloadRows("500", "2024-03-04", "2024-03-05", "2024-03-06") // an ex-dividend day rewrote the past
	f.retrieved = afterTuesday.Add(24 * time.Hour)

	got, err := refresh(t, f, f.retrieved, "SPY")

	require.NoError(t, err)
	r := got[0]
	assert.NotEqual(t, first[0].Fingerprint, r.Fingerprint)
	assert.Equal(t, first[0].Fingerprint, r.Previous)
	assert.Equal(t, mdservice.Changes{Changed: 2, Added: 1}, r.Changes)
	assert.Equal(t, 1, r.Replaced)
	assert.Equal(t, mdservice.Current, r.Series.State)
	old, err := store.Read(first[0].SnapshotPath)
	require.NoError(t, err)
	assert.Equal(t, downloadRows("500.5", "2024-03-04", "2024-03-05"), string(old), "the previous snapshot is retrievable")

	again, err := refresh(t, f, f.retrieved.Add(time.Hour), "SPY")
	require.NoError(t, err)
	assert.Equal(t, r.Fingerprint, again[0].Fingerprint, "the same bytes are the same snapshot")
	assert.Equal(t, mdservice.Changes{}, again[0].Changes)
	assert.Equal(t, 1, again[0].Unchanged)
}

func TestRefreshStooq_AFailedRefreshKeepsTheLastGoodSeriesAndTheRestCarryOn(t *testing.T) {
	good := downloadRows("500.5", "2024-03-04", "2024-03-05")
	for name, tc := range map[string]struct {
		body    string
		fail    error
		want    error
		archive bool // whether the download is archived
	}{
		"download fails":    {fail: stooq.ErrDownload, want: stooq.ErrDownload},
		"an HTML page":      {body: "<!DOCTYPE html><html></html>", want: stooq.ErrMalformedData},
		"another ticker":    {body: stooqHeader + strings.Replace(stooqRow("20240304", "10"), "SPY", "QQQ", 1), want: stooq.ErrUnsupportedSeries},
		"a bad record":      {body: good + "2024-03-09,500,501,499,500,1000\r\n", want: mdservice.ErrNotPublished, archive: true},
		"bars removed":      {body: downloadRows("500.5", "2024-03-04"), want: mdservice.ErrNotPublished, archive: true},
		"an old month lost": {body: downloadRows("500.5", "2024-04-01"), want: mdservice.ErrSnapshotConflict},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			f := &fakeStooq{bodies: map[string]string{"SPY": good, "QQQ": strings.ReplaceAll(good, "500.5", "500.25")}, retrieved: afterTuesday}
			_, err := refresh(t, f, afterTuesday, "SPY")
			require.NoError(t, err)
			march := currentPath(t, "stooq", "SPY", utc(2024, 3, 1, 0))
			before, err := store.Read(march)
			require.NoError(t, err)
			f.bodies["SPY"], f.fail = tc.body, map[string]error{"SPY": tc.fail}
			f.retrieved = utc(2024, 4, 2, 0)

			got, err := refresh(t, f, afterTuesday.Add(time.Hour), "SPY", "QQQ")

			require.ErrorIs(t, err, ErrRefreshFailed)
			assert.ErrorContains(t, err, "SPY")
			require.Len(t, got, 2)
			assert.ErrorIs(t, got[0].Err, tc.want)
			assert.Zero(t, got[0].Built+got[0].Replaced, "nothing published")
			after, err := store.Read(march)
			require.NoError(t, err)
			assert.Equal(t, before, after, "the last good series stays in place")
			snapshots, err := store.List("stooq/snapshots/SPY")
			require.NoError(t, err)
			if tc.archive {
				assert.Len(t, snapshots, 4, "the download is kept beside the good one")
			} else {
				assert.Len(t, snapshots, 2)
			}
			require.NoError(t, got[1].Err, "QQQ is still refreshed")
			assert.Equal(t, mdservice.Current, got[1].Series.State)
		})
	}
}

func TestRefreshStooq_RefreshesEverySupportedSymbolByDefault(t *testing.T) {
	storetest.Root(t)
	body := downloadRows("500.5", "2024-03-05")
	all := mdservice.SupportedInstruments("stooq", "d1")
	f := &fakeStooq{bodies: map[string]string{}, retrieved: afterTuesday}
	for _, symbol := range all {
		f.bodies[symbol] = body
	}

	got, err := refresh(t, f, afterTuesday)

	require.NoError(t, err)
	assert.Equal(t, all, f.calls)
	assert.Len(t, got, len(all))
}

func TestRefreshStooq_RefusesBeforeAnyRequest(t *testing.T) {
	storetest.Root(t)
	f := &fakeStooq{}

	_, err := refresh(t, f, afterTuesday, "SPY", "DIA")

	assert.ErrorContains(t, err, `stooq supports only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1, not "DIA"`)
	assert.Empty(t, f.calls)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = RefreshStooq(cancelled, nil, f, StooqRefreshRequest{}, nil)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.calls)
	files, err := store.List("")
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestDownloadStooq_RefusesABadBaseURLBeforeAnyRequest(t *testing.T) {
	storetest.Root(t)

	err := DownloadStooq(context.Background(), nil, StooqConfig{BaseURL: "ftp://stooq.com"}, StooqRefreshRequest{}, nil)

	assert.ErrorContains(t, err, "not an absolute http or https URL")
}

// A fund of #875 other than SPY and QQQ builds from a bundle member and reads back.
func TestBuildStooq_AnotherFundFromABundleEndToEnd(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("data/daily/us/nasdaq etfs/tlt.us.txt")
	require.NoError(t, err)
	_, err = w.Write([]byte(stooqHeader + "TLT.US,D,20240327,000000,94.5,95,94,94.8,100,0\r\n" +
		"TLT.US,D,20240328,000000,94.8,95.5,94.6,95.2,200,0\r\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, store.Write(ctx, "stooq/raw/bundle.zip", buf.Bytes()))

	got, err := BuildStooq(ctx, nil, StooqBuildRequest{Instrument: "TLT", Interval: "d1", Input: "stooq/raw/bundle.zip",
		Member: "data/daily/us/nasdaq etfs/tlt.us.txt", SnapshotAsOf: "2026-09-10"}, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, got.Version)

	page, err := ReadBars(ctx, nil, BarsRequest{Source: "stooq", Instrument: "TLT", Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 4, 1, 0)})
	require.NoError(t, err)
	require.Len(t, page.Bars, 2)
	assert.Equal(t, "TLT", page.Bars[1].Instrument)
	assert.Equal(t, num.MustParsePrice("95.2"), page.Bars[1].Trade.Close)
	require.NotNil(t, page.Data)
	assert.Equal(t, "total-return", page.Data.Adjustment)
	assert.Equal(t, "unverified", page.Data.AdjustmentEvidence, "TLT's adjustment was not measured")
}

// Fractional volumes, as Stooq's adjusted histories of some funds have, build
// with no bad record (ADR-095, owner decision 2026-12-25).
func TestBuildStooq_FractionalVolumesAreRoundedNotBad(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	require.NoError(t, store.Write(ctx, "stooq/raw/iwm.us.txt", []byte(stooqHeader+
		"IWM.US,D,20240327,000000,200,201,199,200.5,100.5,0\r\n"+
		"IWM.US,D,20240328,000000,200,201,199,200.5,101.5,0\r\n")))
	var months []PartitionResult

	_, err := BuildStooq(ctx, nil, StooqBuildRequest{Instrument: "IWM", Interval: "d1", Input: "stooq/raw/iwm.us.txt",
		SnapshotAsOf: "2026-09-10"}, func(r PartitionResult) { months = append(months, r) })

	require.NoError(t, err)
	require.Len(t, months, 1)
	assert.Equal(t, 2, months[0].Good)
	assert.Zero(t, months[0].Bad)
	page, err := ReadBars(ctx, nil, BarsRequest{Source: "stooq", Instrument: "IWM", Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 4, 1, 0)})
	require.NoError(t, err)
	require.Len(t, page.Bars, 2)
	assert.EqualValues(t, 100, page.Bars[0].Volume)
	assert.EqualValues(t, 102, page.Bars[1].Volume)
}

// A read that names no source and finds nothing says which source it read: a
// root with only Stooq's QQQ reads the composite by default (#878), and naming stooq
// reads the history that is there. There is no fallback.
func TestReadBars_NoDataNamesTheSourceItResolvedTo(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	require.NoError(t, store.Write(ctx, "stooq/raw/qqq.us.txt", []byte(stooqHeader+
		"QQQ.US,D,20240327,000000,440.5,441,439,440.2,10,0\r\n")))
	_, err := BuildStooq(ctx, nil, StooqBuildRequest{Instrument: "QQQ", Interval: "d1", Input: "stooq/raw/qqq.us.txt",
		SnapshotAsOf: "2026-09-10"}, nil)
	require.NoError(t, err)
	req := BarsRequest{Instrument: "QQQ", Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 4, 1, 0)}

	_, err = ReadBars(ctx, nil, req)

	require.ErrorIs(t, err, ErrNoData)
	assert.ErrorContains(t, err, "in source composite (the default source; none was named)")
	req.Source = SourceAlpaca
	_, err = ReadBars(ctx, nil, req)
	require.ErrorIs(t, err, ErrNoData)
	assert.ErrorContains(t, err, "in source alpaca")
	assert.NotContains(t, err.Error(), "none was named")
	req.Source = SourceStooq
	page, err := ReadBars(ctx, nil, req)
	require.NoError(t, err)
	assert.Len(t, page.Bars, 1)
	assert.Equal(t, "observed", page.Data.AdjustmentEvidence)
}
