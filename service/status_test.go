package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
)

// buildSPY builds a synthetic Stooq SPY daily history from the given rows
// (stooqRow) and returns its snapshot fingerprint.
func buildSPY(t *testing.T, rows ...string) string {
	t.Helper()
	var input string
	for _, r := range rows {
		input += r
	}
	built, err := BuildStooq(context.Background(), nil, putStooq(t, input), nil)
	require.NoError(t, err)
	return built.Fingerprint
}

// spyStatus asks for SPY d1 from Stooq over March and April 2024.
func spyStatus() LoadRequest {
	return LoadRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 5, 1, 0)}
}

func TestStatus_AStooqSeriesIsJudgedOnTheEquityCalendarAndNamesItsData(t *testing.T) {
	storetest.Root(t)
	// Thursday 28 March, Good Friday the 29th and a weekend, then Monday 1 April.
	fingerprint := buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))

	got, err := Status(context.Background(), nil, spyStatus())

	require.NoError(t, err)
	assert.True(t, got.OK)
	assert.Equal(t, SourceStooq, got.Source)
	require.Len(t, got.Instruments, 1)
	spy := got.Instruments[0]
	assert.Empty(t, spy.Gaps, "an exchange holiday and a weekend are closures, not gaps")
	assert.Equal(t, 2, spy.Bars)
	assert.Empty(t, spy.LoadError)
	assert.Equal(t, &SeriesData{PriceBasis: "trade", Currency: "USD", VolumeUnit: "shares", Adjustment: "total-return",
		AdjustmentEvidence: "observed", AvailabilityPolicy: "us-equity-close-v2", Calendar: "us-equity-calendar-v3",
		SnapshotFingerprint: fingerprint, SnapshotAsOf: "2026-09-10", Version: spy.Data.Version}, spy.Data)
	assert.Regexp(t, `^\d{8}T\d{6}\.\d{9}Z-`+fingerprint[len("sha256:"):][:12]+`$`, spy.Data.Version)
	assert.Equal(t, []AuditMonth{
		{Year: 2024, Month: 3, State: "loaded", Path: currentPath(t, "stooq", "SPY", utc(2024, 3, 1, 0)), Good: 1},
		{Year: 2024, Month: 4, State: "loaded", Path: currentPath(t, "stooq", "SPY", utc(2024, 4, 1, 0)), Good: 1},
	}, spy.Months)
	assert.Equal(t, StatusSummary{Months: 2, MonthsLoaded: 2, Bars: 2}, got.Summary)
}

func TestStatus_AMissingSessionIsAnUnexplainedGapAndTheReportIsStillWhole(t *testing.T) {
	storetest.Root(t)
	// Tuesday 26 and Thursday 28 March: Wednesday the 27th was a session.
	buildSPY(t, stooqRow("20240326", "10"), stooqRow("20240328", "20"))

	march := spyStatus()
	march.To = utc(2024, 4, 1, 0)

	strict, err := Status(context.Background(), nil, march)
	march.AllowMissing = true
	allowed, aerr := Status(context.Background(), nil, march)

	require.ErrorIs(t, err, ErrNotLoadable)
	assert.False(t, strict.OK)
	require.Len(t, strict.Instruments, 1)
	open := utc(2024, 3, 27, 13).Add(30 * time.Minute)
	assert.Equal(t, []AuditGap{{Kind: "unexplained", Start: open, End: open.AddDate(0, 0, 1), Bars: 1}}, strict.Instruments[0].Gaps)
	assert.NotEmpty(t, strict.Instruments[0].LoadError)
	assert.NotNil(t, strict.Instruments[0].Data, "a refused series still says what it is")
	assert.Zero(t, strict.Instruments[0].Bars)
	assert.Equal(t, 1, strict.Summary.GapsUnexplained)
	require.NoError(t, aerr)
	assert.True(t, allowed.OK)
	assert.Equal(t, 2, allowed.Instruments[0].Bars)
}

func TestStatus_ADuplicateDateIsABadRecordCountedByReason(t *testing.T) {
	storetest.Root(t)
	_, err := BuildStooq(context.Background(), nil, putStooq(t, stooqRow("20240328", "10")+stooqRow("20240328", "11")), nil)
	require.NoError(t, err, "the build publishes the bad record")

	strict, serr := Status(context.Background(), nil, spyStatus())
	req := spyStatus()
	req.AllowBad, req.AllowMissing = true, true
	allowed, aerr := Status(context.Background(), nil, req)

	require.ErrorIs(t, serr, ErrNotLoadable)
	march := strict.Instruments[0].Months[0]
	assert.Equal(t, "bad", march.State)
	assert.Equal(t, 1, march.Bad)
	assert.Equal(t, map[string]int{"duplicate": 1}, march.BadReasons)
	assert.Equal(t, 1, strict.Summary.MonthsBad)
	require.NoError(t, aerr)
	assert.Equal(t, 1, allowed.Instruments[0].Bars, "the first row of the date is the bar")
}

func TestStatus_OANDAIsTheDefaultSourceAndHasNoDataDescription(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 31, 22), 3)

	got, err := Status(context.Background(), nil, loadReq("EURUSD"))

	require.NoError(t, err)
	assert.Equal(t, SourceOANDA, got.Source)
	require.Len(t, got.Instruments, 1)
	assert.Nil(t, got.Instruments[0].Data)
	assert.Equal(t, 3, got.Instruments[0].Bars)
	require.NotNil(t, got.Instruments[0].FirstBar)
	assert.Equal(t, utc(2024, 1, 31, 22), *got.Instruments[0].FirstBar, "OANDA reports its coverage too")
	assert.Equal(t, utc(2024, 2, 1, 0), *got.Instruments[0].LastBar)
	text, err := json.Marshal(got.Instruments[0])
	require.NoError(t, err)
	assert.NotContains(t, string(text), `"data"`, "quote data has no data description")
	assert.NotContains(t, string(text), `"bad_reasons"`, "a clean month has no bad reasons")
}

func TestStatus_RefusesWhatItCannotRun(t *testing.T) {
	storetest.Root(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		req  func(*LoadRequest)
		want string
	}{
		"another source":     {req: func(r *LoadRequest) { r.Source = "bogus" }, want: `source "bogus" (oanda, stooq, alpaca, databento or composite)`},
		"another instrument": {req: func(r *LoadRequest) { r.Instruments = []string{"SPY", "DIA"} }, want: `stooq has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1, not "DIA" "d1"`},
		"another interval":   {req: func(r *LoadRequest) { r.Interval = "h1" }, want: "stooq has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1"},
		"no instrument":      {req: func(r *LoadRequest) { r.Instruments = nil }, want: "no instrument"},
		"cancelled":          {ctx: cancelled, req: func(*LoadRequest) {}, want: context.Canceled.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			req := spyStatus()
			tc.req(&req)

			got, err := Status(ctx, nil, req)

			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, got.Instruments)
		})
	}
}

// septemberSPY is SPY from Friday 28 August 2026 to Thursday 10 September, the
// last bar of the snapshot; Monday 7 September is Labor Day.
var septemberSPY = []string{stooqRow("20260828", "1"), stooqRow("20260831", "2"), stooqRow("20260901", "3"),
	stooqRow("20260902", "4"), stooqRow("20260903", "5"), stooqRow("20260904", "6"), stooqRow("20260908", "7"),
	stooqRow("20260909", "8"), stooqRow("20260910", "9")}

func TestStatus_TheCoverageIsTheBarsObservedNotTheRequestedWindow(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, septemberSPY...)
	req := LoadRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2026, 9, 1, 0), To: utc(2026, 10, 1, 0)}

	got, err := Status(context.Background(), nil, req)

	require.NoError(t, err)
	spy := got.Instruments[0]
	assert.Empty(t, spy.Gaps, "Labor Day is a closure")
	assert.Equal(t, 7, spy.Bars)
	require.NotNil(t, spy.FirstBar)
	require.NotNil(t, spy.LastBar)
	assert.Equal(t, utc(2026, 9, 1, 13).Add(30*time.Minute), *spy.FirstBar)
	assert.Equal(t, utc(2026, 9, 10, 13).Add(30*time.Minute), *spy.LastBar, "the series ends on the 10th, not at the end of the window")
}

func TestStatus_EmptyCoverageIsExplicit(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, septemberSPY...)
	req := LoadRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2026, 10, 1, 0), To: utc(2026, 11, 1, 0),
		AllowMissing: true}

	got, err := Status(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Nil(t, got.Instruments[0].FirstBar)
	assert.Nil(t, got.Instruments[0].LastBar)
	text, err := json.Marshal(got.Instruments[0])
	require.NoError(t, err)
	assert.Contains(t, string(text), `"first_bar":null,"last_bar":null`, "empty coverage is null, never left out")
}

func TestStatus_ANotLoadableSeriesStillReportsTheBoundsOfItsUsableBars(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, stooqRow("20240326", "10"), stooqRow("20240328", "20")) // the 27th is missing
	req := spyStatus()
	req.To = utc(2024, 4, 1, 0)

	got, err := Status(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrNotLoadable)
	spy := got.Instruments[0]
	assert.Zero(t, spy.Bars)
	require.NotNil(t, spy.FirstBar)
	assert.Equal(t, utc(2024, 3, 26, 13).Add(30*time.Minute), *spy.FirstBar)
	assert.Equal(t, utc(2024, 3, 28, 13).Add(30*time.Minute), *spy.LastBar)
}
