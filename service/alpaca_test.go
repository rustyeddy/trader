package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/provider/alpaca"
)

// fakeDaily answers FetchDaily with the bars stamped up to the request's end and
// records the requests.
type fakeDaily struct {
	bars []alpaca.Bar
	err  error
	reqs []alpaca.DailyRequest
}

func (f *fakeDaily) FetchDaily(_ context.Context, req alpaca.DailyRequest) ([]alpaca.Bar, error) {
	f.reqs = append(f.reqs, req)
	var out []alpaca.Bar
	for _, b := range f.bars {
		if t, _ := time.Parse(time.RFC3339, b.T); !t.After(req.End) {
			out = append(out, b)
		}
	}
	return out, f.err
}

// spyBar is a SIP daily bar for a New York date, YYYY-MM-DD, closing at close.
func spyBar(date, close string) alpaca.Bar {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	ny := 5 // midnight EST
	if d.Month() >= time.April && d.Month() <= time.October {
		ny = 4 // midnight EDT, for the fixture dates
	}
	return alpaca.Bar{T: d.Add(time.Duration(ny) * time.Hour).Format(time.RFC3339), O: "600", H: "605", L: "595", C: close, V: "40000000", N: "500000", VW: "601.5"}
}

// novemberBars are the last sessions of November 2024: Thanksgiving (28th) has
// none and the 29th closed early.
func novemberBars(close string) []alpaca.Bar {
	return []alpaca.Bar{spyBar("2024-11-25", close), spyBar("2024-11-26", close), spyBar("2024-11-27", close), spyBar("2024-11-29", close)}
}

func TestDownloadAlpacaRaw_AsksForTheBarsFinalAt0415NewYorkTheNextDay(t *testing.T) {
	storetest.Root(t)
	f := &fakeDaily{bars: append(novemberBars("600"), spyBar("2024-12-02", "600"))}
	now := time.Date(2024, 11, 30, 9, 14, 59, 0, time.UTC) // 04:14:59 New York the day after the early close

	var months []AlpacaRawMonth
	got, err := DownloadAlpacaRaw(context.Background(), nil, f, AlpacaDownloadRequest{Instrument: "SPY", Now: now}, func(m AlpacaRawMonth) { months = append(months, m) })

	require.NoError(t, err)
	require.Len(t, f.reqs, 1)
	assert.Equal(t, alpaca.DailyRequest{Symbol: "SPY", End: now.Add(-28*time.Hour - 15*time.Minute)}, f.reqs[0])
	assert.True(t, f.reqs[0].End.Before(now.Add(-alpaca.MinRequestAge)), "the end is old enough for the free plan")
	assert.Equal(t, 3, got.Bars, "the early close is not taken as final until 04:15 New York the next day")
	assert.Equal(t, AlpacaDownload{Feed: "sip", Adjustment: "split,dividend", Retrieved: now, End: now.Add(-28*time.Hour - 15*time.Minute), Bars: 3,
		First: utc(2024, 11, 25, 0), Last: utc(2024, 11, 27, 0)}, got)
	assert.Equal(t, []AlpacaRawMonth{{Year: 2024, Month: time.November, Path: "alpaca/raw/SPY/2024/11/SPY-2024-11-d1-sip-split-dividend.csv", Bars: 3, Action: "added"}}, months)

	got, err = DownloadAlpacaRaw(context.Background(), nil, f, AlpacaDownloadRequest{Instrument: "SPY", Now: now.Add(time.Second)}, nil)
	require.NoError(t, err)
	assert.Equal(t, 4, got.Bars, "at 04:15 New York it is")
}

func TestDownloadAlpacaRaw_Refusals(t *testing.T) {
	storetest.Root(t)
	now := utc(2024, 12, 2, 0)
	for name, tc := range map[string]struct {
		f   *fakeDaily
		req AlpacaDownloadRequest
	}{
		"unsupported symbol":  {&fakeDaily{}, AlpacaDownloadRequest{Instrument: "DIA", Now: now}},
		"no time":             {&fakeDaily{}, AlpacaDownloadRequest{Instrument: "SPY"}},
		"the provider failed": {&fakeDaily{err: errors.New("http 403")}, AlpacaDownloadRequest{Instrument: "SPY", Now: now}},
		"no bars":             {&fakeDaily{}, AlpacaDownloadRequest{Instrument: "SPY", Now: now}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DownloadAlpacaRaw(context.Background(), nil, tc.f, tc.req, nil)
			assert.Error(t, err)
			exists, eerr := store.Exists("alpaca")
			require.NoError(t, eerr)
			assert.False(t, exists, "nothing written")
		})
	}
	_, err := DownloadAlpaca(context.Background(), nil, AlpacaConfig{}, AlpacaDownloadRequest{Instrument: "SPY", Now: now}, nil)
	assert.ErrorContains(t, err, "no credential")
	_, err = DownloadAlpaca(context.Background(), nil, AlpacaConfig{BaseURL: "http://example.com", Credential: noKeys{}}, AlpacaDownloadRequest{Instrument: "SPY", Now: now}, nil)
	assert.ErrorContains(t, err, "https")
}

type noKeys struct{}

func (noKeys) Keys(context.Context) (string, string, error) { return "", "", nil }

// refreshAlpaca downloads at now and builds.
func refreshAlpaca(t *testing.T, f *fakeDaily, now time.Time) (AlpacaBuild, error) {
	t.Helper()
	_, err := DownloadAlpacaRaw(context.Background(), nil, f, AlpacaDownloadRequest{Instrument: "SPY", Now: now}, nil)
	require.NoError(t, err)
	return BuildAlpaca(context.Background(), nil, AlpacaBuildRequest{Instrument: "SPY", BuiltAt: now}, nil)
}

func readSPY(t *testing.T, from, to time.Time) BarsPage {
	t.Helper()
	page, err := ReadBars(context.Background(), nil, BarsRequest{Source: "alpaca", Instrument: "SPY", Interval: "d1", From: from, To: to})
	require.NoError(t, err)
	return page
}

// TestAlpacaRefresh_ADividendRevisesTheHistoryAsOneNewVersion: the first refresh
// publishes November; the next, after an ex-dividend date, finds every earlier
// close adjusted down and a new session. The revised history is published whole,
// as one snapshot, and the previous version is kept with its snapshot archived.
func TestAlpacaRefresh_ADividendRevisesTheHistoryAsOneNewVersion(t *testing.T) {
	storetest.Root(t)
	f := &fakeDaily{bars: novemberBars("600")}
	first, err := refreshAlpaca(t, f, utc(2024, 12, 1, 12))
	require.NoError(t, err)
	assert.Equal(t, "sip", first.Feed)
	assert.Equal(t, "split,dividend", first.Adjustment)
	assert.Equal(t, "2024-12-01", first.SnapshotAsOf)
	assert.NotEmpty(t, first.Version)
	assert.Empty(t, first.PreviousVersion)

	f.bars = append(novemberBars("598.25"), spyBar("2024-12-02", "601"))
	second, err := refreshAlpaca(t, f, utc(2024, 12, 3, 12))

	require.NoError(t, err)
	assert.NotEqual(t, first.Fingerprint, second.Fingerprint)
	assert.Equal(t, first.Version, second.PreviousVersion, "the previous version is kept")
	page := readSPY(t, utc(2024, 11, 1, 0), utc(2025, 1, 1, 0))
	require.Len(t, page.Bars, 5)
	assert.Equal(t, "598.25", page.Bars[0].Trade.Close.String(), "the earlier bars are on the new basis")
	assert.Equal(t, "601", page.Bars[4].Trade.Close.String())
	assert.Equal(t, second.Fingerprint, page.Data.SnapshotFingerprint)
	assert.Equal(t, "sip", page.Data.Feed)
	exists, err := store.Exists(first.SnapshotPath)
	require.NoError(t, err)
	assert.True(t, exists, "and its input is archived")

	again, err := BuildAlpaca(context.Background(), nil, AlpacaBuildRequest{Instrument: "SPY", BuiltAt: utc(2024, 12, 3, 13)}, nil)
	require.NoError(t, err)
	assert.Equal(t, second.Fingerprint, again.Fingerprint)
	assert.Equal(t, second.Version, again.Version, "the same raw months rebuild to the current version: nothing published")
}

// TestAlpacaRefresh_IsCurrentInTheSummary: after 04:15 New York on the Saturday
// after the early close the series ends with it and is current.
func TestAlpacaRefresh_IsCurrentInTheSummary(t *testing.T) {
	storetest.Root(t)
	now := utc(2024, 11, 30, 10) // Saturday 05:00 New York
	_, err := refreshAlpaca(t, &fakeDaily{bars: novemberBars("600")}, now)
	require.NoError(t, err)

	got, err := SummarizeData(context.Background(), nil, now)

	require.NoError(t, err)
	assert.Equal(t, []SummaryRow{{Source: "alpaca", Interval: "d1", Instruments: 1, Current: 1}}, got.Rows)
	got, err = SummarizeData(context.Background(), nil, utc(2024, 12, 3, 9)) // Tuesday 04:00 New York
	require.NoError(t, err)
	assert.Equal(t, 1, got.Rows[0].Current, "Monday's bar is not available until 04:15")
	got, err = SummarizeData(context.Background(), nil, utc(2024, 12, 3, 10)) // Tuesday 05:00 New York
	require.NoError(t, err)
	assert.Equal(t, 1, got.Rows[0].Behind, "Monday's bar is available and missing")
}

// TestAlpacaRefresh_FailuresKeepTheLastGoodSeries covers each way a refresh
// fails after the first one published.
func TestAlpacaRefresh_FailuresKeepTheLastGoodSeries(t *testing.T) {
	for name, tc := range map[string]struct {
		bars []alpaca.Bar
		now  time.Time
		want error
	}{
		"a bad bar (high below the close)": {append(novemberBars("600"), alpaca.Bar{T: "2024-12-02T05:00:00Z", O: "600", H: "601", L: "595", C: "610", V: "1"}),
			utc(2024, 12, 3, 12), ErrNotPublished},
		"a session lost":        {[]alpaca.Bar{spyBar("2024-11-25", "600"), spyBar("2024-11-27", "600"), spyBar("2024-11-29", "600")}, utc(2024, 12, 3, 12), ErrNotPublished},
		"a new missing session": {append(novemberBars("600"), spyBar("2024-12-03", "600")), utc(2024, 12, 4, 12), ErrNotPublished},
		"a date after the calendar": {append(novemberBars("600"), spyBar("2029-01-03", "600")), utc(2029, 1, 4, 12),
			nil}, // ErrOutsideCalendar from canonical, checked by text
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			first, err := refreshAlpaca(t, &fakeDaily{bars: novemberBars("600")}, utc(2024, 12, 1, 12))
			require.NoError(t, err)

			_, err = refreshAlpaca(t, &fakeDaily{bars: tc.bars}, tc.now)

			require.Error(t, err)
			if tc.want != nil {
				assert.ErrorIs(t, err, tc.want)
			} else {
				assert.ErrorContains(t, err, "outside the calendar")
			}
			page := readSPY(t, utc(2024, 11, 1, 0), utc(2024, 12, 1, 0))
			assert.Len(t, page.Bars, 4)
			assert.Equal(t, first.Fingerprint, page.Data.SnapshotFingerprint, "the last good series is still the one read")
		})
	}
}

func TestBuildAlpaca_Refusals(t *testing.T) {
	storetest.Root(t)
	_, err := BuildAlpaca(context.Background(), nil, AlpacaBuildRequest{Instrument: "DIA"}, nil)
	assert.ErrorContains(t, err, "not \"DIA\"")
	_, err = BuildAlpaca(context.Background(), nil, AlpacaBuildRequest{Instrument: "SPY"}, nil)
	assert.ErrorIs(t, err, alpaca.ErrNoRaw)
	require.NoError(t, store.Write(context.Background(), "alpaca/raw/SPY/2024/11/SPY-2024-11-d1-sip-split-dividend.csv", []byte("junk\n")))
	_, err = BuildAlpaca(context.Background(), nil, AlpacaBuildRequest{Instrument: "SPY"}, nil)
	assert.ErrorIs(t, err, alpaca.ErrMalformedData)
}

// TestAlpacaRefresh_TheDownloadCutoffIsTheBarsAvailability: alpaca.FinalAfter
// after a bar's stamp, when a download first keeps it, is exactly the AvailableAt
// the canonical policy (us-equity-overnight-v1) gives it. The provider cannot
// import the policy, so this holds the two to one cutoff.
func TestAlpacaRefresh_TheDownloadCutoffIsTheBarsAvailability(t *testing.T) {
	storetest.Root(t)
	_, err := refreshAlpaca(t, &fakeDaily{bars: novemberBars("600")}, utc(2024, 12, 1, 12))
	require.NoError(t, err)
	page := readSPY(t, utc(2024, 11, 1, 0), utc(2024, 12, 1, 0))
	require.Len(t, page.Bars, 4)
	for i, b := range novemberBars("600") {
		stamp, err := time.Parse(time.RFC3339, b.T)
		require.NoError(t, err)
		assert.Equal(t, stamp.Add(alpaca.FinalAfter), page.Bars[i].AvailableAt, b.T)
	}
}

// TestAlpacaStatusAndAudit_NameTheFeedAndApplyTheStrictCoverageCheck: status and
// audit read --source alpaca like stooq, name the feed and the version in the
// data, skip the raw cross-check, and a strict audit of a range that expects an
// available session and has no bar fails, as it does for stooq.
func TestAlpacaStatusAndAudit_NameTheFeedAndApplyTheStrictCoverageCheck(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	built, err := refreshAlpaca(t, &fakeDaily{bars: novemberBars("600")}, utc(2024, 12, 1, 12))
	require.NoError(t, err)
	november := LoadRequest{Source: SourceAlpaca, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 11, 1, 0), To: utc(2024, 12, 1, 0)}

	status, err := Status(ctx, nil, november)

	require.NoError(t, err)
	assert.Equal(t, SourceAlpaca, status.Source)
	data := status.Instruments[0].Data
	require.NotNil(t, data)
	assert.Equal(t, "sip", data.Feed)
	assert.Equal(t, "us-equity-overnight-v1", data.AvailabilityPolicy)
	assert.Equal(t, built.Fingerprint, data.SnapshotFingerprint)
	assert.Equal(t, built.Version, data.Version)

	audit, err := Audit(ctx, nil, AuditRequest{Source: SourceAlpaca, Instruments: []string{"SPY"}, Interval: "d1",
		From: november.From, To: november.To})
	require.NoError(t, err)
	assert.True(t, audit.OK)
	assert.Contains(t, audit.RawSkipped, "the alpaca series is built from one snapshot")

	// November 4 to 8 2024 are sessions, long available, in a month with a file
	// and no bar before the 25th: an empty range that expects a session fails.
	empty := AuditRequest{Source: SourceAlpaca, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 11, 4, 0), To: utc(2024, 11, 9, 0)}
	got, err := Audit(ctx, nil, empty)
	require.ErrorIs(t, err, ErrAuditFailed)
	assert.Nil(t, got.Instruments[0].FirstBar)
	assert.Contains(t, got.Instruments[0].LoadError, "2024-11-04T14:30:00Z")
	empty.AllowMissing = true
	_, err = Audit(ctx, nil, empty)
	require.NoError(t, err)
}

// A fund of #875 other than SPY and QQQ downloads, builds and reads back.
func TestAlpaca_AnotherFundDownloadsAndBuildsEndToEnd(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	f := &fakeDaily{bars: novemberBars("600")}
	now := utc(2024, 12, 1, 12)

	_, err := DownloadAlpacaRaw(ctx, nil, f, AlpacaDownloadRequest{Instrument: "XLK", Now: now}, nil)
	require.NoError(t, err)
	require.Len(t, f.reqs, 1)
	assert.Equal(t, "XLK", f.reqs[0].Symbol)
	built, err := BuildAlpaca(ctx, nil, AlpacaBuildRequest{Instrument: "XLK", BuiltAt: now}, nil)
	require.NoError(t, err)
	assert.Equal(t, "sip", built.Feed)

	req := BarsRequest{Instrument: "XLK", Interval: "d1", From: utc(2024, 11, 1, 0), To: utc(2024, 12, 1, 0)}
	_, err = ReadBars(ctx, nil, req)
	require.ErrorContains(t, err, "in source composite (the default source; none was named)", "XLK's composite is not built (#878)")
	req.Source = SourceAlpaca
	page, err := ReadBars(ctx, nil, req)
	require.NoError(t, err)
	require.Len(t, page.Bars, 4)
	require.NotNil(t, page.Data)
	assert.Equal(t, "sip", page.Data.Feed)
}
