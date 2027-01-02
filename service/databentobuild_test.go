package service

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/provider/databento"
)

// The made-up ESH2024 sample: the last hours of the contract, which stops
// trading at 09:30 New York (13:30 UTC) on Friday 2024-03-15. Every hour from
// 2024-03-14 18:00 New York (22:00 UTC) to 09:00 on the 15th is expected.
var (
	esFirst = time.Date(2024, 3, 14, 22, 0, 0, 0, time.UTC)
	esLast  = time.Date(2024, 3, 15, 13, 0, 0, 0, time.UTC)
)

func esHours() []time.Time {
	var out []time.Time
	for h := esFirst; !h.After(esLast); h = h.Add(time.Hour) {
		out = append(out, h)
	}
	return out
}

// esDownload writes the raw files of one made-up download of hourly bars.
func esDownload(t *testing.T, retrieved time.Time, hours []time.Time) {
	t.Helper()
	ctx := context.Background()
	c, err := marketdata.ParseFuturesContract("ESH2024")
	require.NoError(t, err)
	var b strings.Builder
	b.WriteString("ts_event,open,high,low,close,volume,symbol\n")
	for i, h := range hours {
		fmt.Fprintf(&b, "%s,5100.25,5102.00,5099.50,5101.75,%d,ESH4\n", h.Format(time.RFC3339), 100+i)
	}
	start, end := databento.SchemaRange(c, databento.SchemaBars)
	body := []byte(b.String())
	record, err := databento.SaveResponse(ctx, databento.Request{Contract: c, Schema: databento.SchemaBars, Start: start, End: end},
		"0.5", retrieved, databento.Response{Body: body, Status: 200})
	require.NoError(t, err)
	_, err = databento.WriteRaw(ctx, record, body)
	require.NoError(t, err)
}

var esRetrieved = time.Date(2024, 4, 1, 12, 0, 0, 0, time.UTC)

func esBuild(t *testing.T) (DatabentoBuild, error) {
	t.Helper()
	return BuildDatabento(context.Background(), nil, DatabentoBuildRequest{Instrument: "ESH2024", BuiltAt: esRetrieved}, nil)
}

func esLoad(allowBad, allowMissing bool) ([]SeriesResult, error) {
	return LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{"ESH2024"}, Interval: "h1",
		From: esFirst, To: esLast.Add(time.Hour), AllowBad: allowBad, AllowMissing: allowMissing})
}

func TestBuildDatabento_PublishesAContiguousSample(t *testing.T) {
	storetest.Root(t)
	esDownload(t, esRetrieved, esHours())
	var reported []PartitionResult

	got, err := BuildDatabento(context.Background(), nil, DatabentoBuildRequest{Instrument: "ESH2024", BuiltAt: esRetrieved},
		func(r PartitionResult) { reported = append(reported, r) })

	require.NoError(t, err)
	assert.Equal(t, "2024-04-01", got.SnapshotAsOf)
	assert.NotEmpty(t, got.Version)
	assert.Zero(t, got.Bad)
	assert.Zero(t, got.Missing)
	require.Len(t, reported, 1)
	assert.Equal(t, 16, reported[0].Good)

	loaded, err := esLoad(false, false)
	require.NoError(t, err)
	require.Len(t, loaded[0].Series.Bars, 16)
	for i, b := range loaded[0].Series.Bars {
		assert.Equal(t, esHours()[i], b.Time)
		assert.Equal(t, b.Time.Add(time.Hour), b.AvailableAt)
	}
	require.NotNil(t, loaded[0].Data)
	assert.Equal(t, []string{"unadjusted", "documented", "contracts", "cme-equity-index-v1", "USD"},
		[]string{loaded[0].Data.Adjustment, loaded[0].Data.AdjustmentEvidence, loaded[0].Data.VolumeUnit,
			loaded[0].Data.Calendar, loaded[0].Data.Currency})
}

func TestBuildDatabento_PublishesWithAMissingHour(t *testing.T) {
	storetest.Root(t)
	gap := esFirst.Add(3 * time.Hour)
	esDownload(t, esRetrieved, slices.DeleteFunc(esHours(), func(h time.Time) bool { return h.Equal(gap) }))

	got, err := esBuild(t)

	require.NoError(t, err)
	assert.Equal(t, 1, got.Missing)
	assert.Zero(t, got.Bad)
	strict, err := esLoad(false, false)
	require.ErrorIs(t, err, ErrNotLoadable)
	require.Error(t, strict[0].Err)
	require.Len(t, strict[0].Gaps, 1)
	assert.Equal(t, GapUnexplained, strict[0].Gaps[0].Kind)
	assert.Equal(t, gap, strict[0].Gaps[0].Start)

	allowed, err := esLoad(false, true)
	require.NoError(t, err)
	assert.Len(t, allowed[0].Series.Bars, 15, "no bar is made up")
	require.Len(t, allowed[0].Series.Gaps, 1)
	assert.Equal(t, gap, allowed[0].Series.Gaps[0].Start)
}

func TestBuildDatabento_PublishesWithABadRow(t *testing.T) {
	storetest.Root(t)
	// 10:00 New York, after the last trade.
	esDownload(t, esRetrieved, append(esHours(), esLast.Add(time.Hour)))

	got, err := esBuild(t)

	require.NoError(t, err)
	assert.Equal(t, 1, got.Bad)
	assert.Zero(t, got.Missing)
	strict, err := esLoad(false, false)
	require.ErrorIs(t, err, ErrNotLoadable)
	require.Len(t, strict[0].Months, 1)
	assert.Equal(t, map[string]int{"non-session": 1}, strict[0].Months[0].BadReasons)
	allowed, err := esLoad(true, false)
	require.NoError(t, err)
	assert.Len(t, allowed[0].Series.Bars, 16)
}

// esFetcher serves ESH2024's definition and the bars body.
type esFetcher struct{ bars string }

func (f esFetcher) Cost(context.Context, databento.Request) (string, error) { return "0.1", nil }

func (f esFetcher) Fetch(_ context.Context, req databento.Request) (databento.Response, error) {
	body := f.bars
	if req.Schema == databento.SchemaDefinition {
		body = "raw_symbol,min_price_increment,unit_of_measure_qty,currency,expiration,symbol\n" +
			"ESH4,0.250000000,50.000000000,USD,2024-03-15T13:30:00.000000000Z,ESH4\n"
	}
	return databento.Response{Body: []byte(body), Status: 200}, nil
}

func TestBuildDatabento_ADownloadWithWrongRowsPublishesTheGoodOnes(t *testing.T) {
	storetest.Root(t)
	var rows []string
	for i, h := range esHours() {
		high := "5102.00"
		if i == 3 {
			high = "5100.00" // below the open
		}
		rows = append(rows, fmt.Sprintf("%s,5100.25,%s,5099.50,5101.75,100,ESH4\n", h.Format(time.RFC3339), high))
	}
	rows[8], rows[9] = rows[9], rows[8]
	rows = slices.Insert(rows, 6, rows[5])
	fetcher := esFetcher{bars: "ts_event,open,high,low,close,volume,symbol\n" + strings.Join(rows, "")}
	var files []DatabentoEvent

	err := DownloadDatabentoFrom(context.Background(), nil, fetcher,
		DatabentoRequest{Instrument: "ESH2024", MaxCost: "1", Now: esRetrieved},
		func(e DatabentoEvent) {
			if e.Kind == DatabentoFile && e.Schema == databento.SchemaBars {
				files = append(files, e)
			}
		})

	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, 17, files[0].Rows)
	assert.Equal(t, 3, files[0].Bad)
	got, err := esBuild(t)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Bad)
	assert.Equal(t, 2, got.Missing)
	strict, err := esLoad(false, false)
	require.ErrorIs(t, err, ErrNotLoadable)
	require.Len(t, strict[0].Months, 1)
	assert.Equal(t, map[string]int{"invalid": 1, "duplicate": 1, "out-of-order": 1}, strict[0].Months[0].BadReasons)
	allowed, err := esLoad(true, true)
	require.NoError(t, err)
	assert.Len(t, allowed[0].Series.Bars, 14)
}

func TestBuildDatabento_ALaterDownloadThatLosesABarPublishesNothing(t *testing.T) {
	storetest.Root(t)
	esDownload(t, esRetrieved, esHours())
	first, err := esBuild(t)
	require.NoError(t, err)

	esDownload(t, esRetrieved.Add(time.Hour), esHours()[1:])
	second, err := esBuild(t)

	assert.ErrorIs(t, err, ErrNotPublished)
	assert.Empty(t, second.Version)
	loaded, err := esLoad(false, false)
	require.NoError(t, err)
	assert.Len(t, loaded[0].Series.Bars, 16)
	assert.Equal(t, first.Version, loaded[0].Data.Version)
}

func TestRebuildSeries_DatabentoFromItsArchivedInput(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	esDownload(t, esRetrieved, esHours())
	built, err := esBuild(t)
	require.NoError(t, err)
	before, err := esLoad(false, false)
	require.NoError(t, err)

	rebuild := func() {
		t.Helper()
		got, err := RebuildSeries(ctx, nil, RebuildRequest{Source: SourceDatabento, Instrument: "ESH2024",
			Snapshot: built.Fingerprint, BuiltAt: esRetrieved.Add(24 * time.Hour)}, nil)
		require.NoError(t, err)
		assert.Equal(t, built.Fingerprint, got.Fingerprint)
		after, err := esLoad(false, false)
		require.NoError(t, err)
		assert.Equal(t, before[0].Series.Bars, after[0].Series.Bars)
	}
	rebuild()
	raw, err := store.List(filepath.Join("databento", "raw", "ESH2024"))
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	for _, f := range raw {
		require.NoError(t, store.Remove(ctx, f))
	}
	_, err = esBuild(t)
	assert.ErrorIs(t, err, databento.ErrNoRaw)
	rebuild()
}

func TestDatabentoSeries_ReadByStatusAuditBarsAndSummary(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	esDownload(t, esRetrieved, esHours())
	_, err := esBuild(t)
	require.NoError(t, err)
	// A range past the expiry, in its month: nothing more is expected.
	req := LoadRequest{Instruments: []string{"ESH2024"}, Interval: "h1", From: esFirst, To: time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)}

	status, err := Status(ctx, nil, req)
	require.NoError(t, err)
	assert.Equal(t, SourceDatabento, status.Source)
	assert.True(t, status.OK)

	audit := AuditRequest{Instruments: req.Instruments, Interval: "h1", From: req.From, To: req.To}
	report, err := Audit(ctx, nil, audit)
	require.NoError(t, err)
	assert.Nil(t, report.Instruments[0].MissingTail)
	assert.Equal(t, marketdata.CoverageComplete, report.Instruments[0].Qualification.State)

	page, err := ReadBars(ctx, nil, BarsRequest{Source: SourceDatabento, Instrument: "ESH2024", Interval: "h1",
		From: req.From, To: req.To, Strict: true})
	require.NoError(t, err)
	assert.Len(t, page.Bars, 16)

	summary, err := SummarizeData(ctx, nil, esRetrieved)
	require.NoError(t, err)
	require.Len(t, summary.Rows, 1)
	assert.Equal(t, SummaryRow{Source: SourceDatabento, Interval: "h1", Instruments: 1, Current: 1}, summary.Rows[0])
}

func TestDatabentoSeries_AMissingHourFailsStatusAndAudit(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	esDownload(t, esRetrieved, slices.Delete(esHours(), 3, 4))
	_, err := esBuild(t)
	require.NoError(t, err)
	req := LoadRequest{Instruments: []string{"ESH2024"}, Interval: "h1", From: esFirst, To: esLast.Add(time.Hour)}

	_, err = Status(ctx, nil, req)
	assert.ErrorIs(t, err, ErrNotLoadable)
	_, err = Audit(ctx, nil, AuditRequest{Instruments: req.Instruments, Interval: "h1", From: req.From, To: req.To})
	assert.ErrorIs(t, err, ErrAuditFailed)
}

func TestBuildDatabentoDaily_ReadByStatusAndAudit(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	esDownload(t, esRetrieved, esHours())
	hourly, err := esBuild(t)
	require.NoError(t, err)
	var reported []PartitionResult

	got, err := BuildDatabentoDaily(ctx, nil, DatabentoBuildRequest{Instrument: "ESH2024", BuiltAt: esRetrieved},
		func(r PartitionResult) { reported = append(reported, r) })

	require.NoError(t, err)
	assert.Equal(t, hourly.Version, got.HourlyVersion)
	assert.NotEmpty(t, got.Version)
	assert.Empty(t, got.Missing)
	require.Len(t, reported, 1)
	assert.Equal(t, 1, reported[0].Good)

	// No source is named: a contract at d1 reads from databento.
	req := LoadRequest{Instruments: []string{"ESH2024"}, Interval: "d1",
		From: esFirst, To: time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)}
	status, err := Status(ctx, nil, req)
	require.NoError(t, err)
	assert.Equal(t, SourceDatabento, status.Source)
	require.NotNil(t, status.Instruments[0].Data)
	assert.Equal(t, Derivation{Interval: "h1", Version: hourly.Version}, status.Instruments[0].Data.DerivedFrom)
	assert.Equal(t, 1, status.Instruments[0].Bars)

	report, err := Audit(ctx, nil, AuditRequest{Instruments: req.Instruments, Interval: "d1", From: req.From, To: req.To})
	require.NoError(t, err)
	assert.Nil(t, report.Instruments[0].MissingTail)
	assert.Equal(t, marketdata.CoverageComplete, report.Instruments[0].Qualification.State)

	for _, source := range []string{"", SourceDatabento} {
		_, err := RunBacktest(ctx, nil, BacktestRequest{Source: source, Instruments: []string{"ESH2024"},
			Interval: "d1", From: req.From, To: req.To})
		assert.ErrorContains(t, err, `source "databento" is not supported`, "source %q", source)
	}
}

func TestDatabento_BacktestAndUnknownContractsAreRefused(t *testing.T) {
	storetest.Root(t)
	for _, source := range []string{"", SourceDatabento} {
		_, err := RunBacktest(context.Background(), nil, BacktestRequest{Source: source, Instruments: []string{"ESH2024"},
			Interval: "h1", From: esFirst, To: esLast})
		assert.ErrorContains(t, err, `source "databento" is not supported`, "source %q", source)
	}
	for _, symbol := range []string{"NQH2024", "MESH2019", "SPY"} {
		_, err := BuildDatabento(context.Background(), nil, DatabentoBuildRequest{Instrument: symbol}, nil)
		assert.ErrorIs(t, err, marketdata.ErrFuturesSymbol, symbol)
	}
	_, err := LoadSeries(context.Background(), nil, LoadRequest{Source: SourceDatabento, Instruments: []string{"NQH2024"},
		Interval: "h1", From: esFirst, To: esLast})
	assert.ErrorContains(t, err, `databento has only h1 and d1, for ES and MES contracts, such as ESH2024, not "NQH2024" "h1"`)
}
