package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/num"
)

// The made-up roll of March 2024: the session of Friday 03-08 and that of Monday
// 03-11, the first of ESM2024.
var (
	contFrom   = time.Date(2024, 3, 7, 23, 0, 0, 0, time.UTC)
	contSwitch = time.Date(2024, 3, 10, 22, 0, 0, 0, time.UTC)
	contTo     = time.Date(2024, 3, 11, 21, 0, 0, 0, time.UTC)
)

// publishContinuous publishes both sessions (23 hours each) of both contracts,
// ESM2024 60 points above ESH2024.
func publishContinuous(t *testing.T, symbols ...string) {
	t.Helper()
	for _, symbol := range symbols {
		price := num.MustParsePrice(map[string]string{"ESH2024": "5100", "ESM2024": "5160"}[symbol])
		p := marketdata.SourcePartition{Source: "databento", Instrument: symbol, Interval: "h1", Year: 2024, Month: time.March,
			Fingerprint: "sha256:" + symbol}
		for _, open := range []time.Time{contFrom, contSwitch} {
			for i := range 23 {
				p.Rows = append(p.Rows, marketdata.SourceRow{Row: len(p.Rows) + 1, Complete: true, Bar: marketdata.Bar{Instrument: symbol,
					Time: open.Add(time.Duration(i) * time.Hour), Volume: 10, Trade: marketdata.OHLC{Open: price, High: price, Low: price, Close: price}}})
			}
		}
		_, err := mdservice.BuildSeries(context.Background(), mdservice.Snapshot{Data: []byte(symbol), AsOf: "2024-12-01", File: symbol,
			Partitions: []marketdata.SourcePartition{p}}, contTo)
		require.NoError(t, err)
	}
}

func contRequest() BarsRequest {
	return BarsRequest{Instrument: "ES", Interval: "h1", From: contFrom, To: contTo}
}

func TestReadBars_ServesAContinuousSeriesPageByPage(t *testing.T) {
	storetest.Root(t)
	publishContinuous(t, "ESH2024", "ESM2024")

	whole, err := ReadBars(context.Background(), nil, contRequest())

	require.NoError(t, err)
	assert.Equal(t, SourceDatabento, whole.Source)
	assert.Equal(t, "ES", whole.Instrument)
	require.Len(t, whole.Bars, 46)
	assert.Equal(t, "ESH2024", whole.Bars[22].Instrument)
	assert.Equal(t, "ESM2024", whole.Bars[23].Instrument)
	require.NotNil(t, whole.Continuity)
	assert.Equal(t, marketdata.AdjustForwardAdditiveV1, whole.Continuity.Adjustment)
	assert.True(t, whole.Coverage.Complete)
	assert.Equal(t, marketdata.CoverageComplete, whole.Coverage.Qualification.State)
	assert.Equal(t, CoverageSummary{Months: 2, Loaded: 2}, whole.Coverage.Summary)
	require.NotNil(t, whole.Data)
	assert.Equal(t, whole.Continuity.Fingerprint, whole.Data.SnapshotFingerprint)

	var bars []marketdata.Bar
	req := contRequest()
	req.Limit, req.Source, req.Strict = 20, SourceDatabento, true
	for {
		page, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err)
		assert.Equal(t, whole.Continuity, page.Continuity)
		assert.Equal(t, whole.Data, page.Data)
		bars = append(bars, page.Bars...)
		if page.NextAfter.IsZero() {
			break
		}
		req.After = page.NextAfter
	}
	assert.Equal(t, whole.Bars, bars)
}

func TestReadBars_ContinuousChoicesAreEachTheRequestsOwn(t *testing.T) {
	storetest.Root(t)
	publishContinuous(t, "ESH2024", "ESM2024")

	req := contRequest()
	req.Adjustment = marketdata.AdjustNone
	got, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, marketdata.AdjustNone, got.Continuity.Adjustment)
	assert.Equal(t, marketdata.SwitchExpiryWeekMondayV1, got.Continuity.Switch)
	for name, change := range map[string]func(*BarsRequest){
		"an unbuilt rule":    func(r *BarsRequest) { r.Switch = "volume-crossover-v1" },
		"an unbuilt price":   func(r *BarsRequest) { r.Adjustment = "ratio-v1" },
		"a dated contract":   func(r *BarsRequest) { r.Instrument, r.Adjustment = "ESH2024", marketdata.AdjustNone },
		"quote data":         func(r *BarsRequest) { r.Instrument, r.Switch = "EURUSD", marketdata.SwitchExpiryWeekMondayV1 },
		"another source":     func(r *BarsRequest) { r.Source = SourceOANDA; r.Adjustment = marketdata.AdjustNone },
		"an unbuilt interva": func(r *BarsRequest) { r.Interval = "m1" },
	} {
		req := contRequest()
		change(&req)
		_, err := ReadBars(context.Background(), nil, req)
		assert.ErrorIs(t, err, ErrInvalidBarsRequest, name)
	}
}

func TestReadBars_ContinuousRefusals(t *testing.T) {
	t.Run("no data", func(t *testing.T) {
		storetest.Root(t)
		page, err := ReadBars(context.Background(), nil, contRequest())
		assert.ErrorIs(t, err, ErrNoData)
		assert.Empty(t, page.Bars)
	})
	t.Run("strict with a contract not held", func(t *testing.T) {
		storetest.Root(t)
		publishContinuous(t, "ESH2024")
		req := contRequest()
		page, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err)
		assert.Len(t, page.Bars, 23)
		assert.False(t, page.Coverage.Complete)
		assert.Equal(t, 1, page.Coverage.Summary.Missing)
		assert.Equal(t, 1, page.Coverage.Summary.GapsUnexplained)
		require.Len(t, page.Coverage.Months, 1)
		req.Strict = true
		page, err = ReadBars(context.Background(), nil, req)
		assert.ErrorIs(t, err, ErrBarsIncomplete)
		assert.Len(t, page.Bars, 23)
		req.AsOf = contSwitch
		_, err = ReadBars(context.Background(), nil, req)
		assert.NoError(t, err, fmt.Sprintf("at %s nothing of ESM2024 was due", req.AsOf))
	})
	t.Run("no common hour", func(t *testing.T) {
		storetest.Root(t)
		publishContinuous(t, "ESM2024")
		_, err := mdservice.BuildSeries(context.Background(), mdservice.Snapshot{Data: []byte("h"), AsOf: "2024-12-01", File: "h",
			Partitions: []marketdata.SourcePartition{{Source: "databento", Instrument: "ESH2024", Interval: "h1", Year: 2024, Month: time.March,
				Fingerprint: "sha256:h", Rows: []marketdata.SourceRow{{Row: 1, Complete: true, Bar: marketdata.Bar{Instrument: "ESH2024",
					Time: time.Date(2024, 3, 6, 15, 0, 0, 0, time.UTC), Volume: 1,
					Trade: marketdata.OHLC{Open: num.MustParsePrice("5100"), High: num.MustParsePrice("5100"), Low: num.MustParsePrice("5100"), Close: num.MustParsePrice("5100")}}}}}}}, contTo)
		require.NoError(t, err)
		_, err = ReadBars(context.Background(), nil, contRequest())
		assert.ErrorIs(t, err, ErrNoRollOffset)
	})
}

func TestReadBars_ContinuousFilesThatCannotBeReadAreIncompleteNotNoData(t *testing.T) {
	storetest.Root(t)
	publishContinuous(t, "ESH2024", "ESM2024")
	files, err := store.List("databento/versions")
	require.NoError(t, err)
	for _, f := range files {
		if strings.HasSuffix(f, "-h1.csv") {
			require.NoError(t, store.Write(context.Background(), f, []byte("not canonical")))
		}
	}
	req := contRequest()

	page, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Empty(t, page.Bars)
	assert.False(t, page.Coverage.Complete)
	assert.Equal(t, 2, page.Coverage.Summary.Stale)
	req.Strict = true
	_, err = ReadBars(context.Background(), nil, req)
	assert.ErrorIs(t, err, ErrBarsIncomplete)
}

func TestReadBars_AContinuousReplayBeforeAnyBarIsDueIsEmptyNotNoData(t *testing.T) {
	storetest.Root(t)
	publishContinuous(t, "ESH2024", "ESM2024")
	req := contRequest()
	req.AsOf, req.Strict = contFrom, true

	page, err := ReadBars(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Empty(t, page.Bars)
	assert.True(t, page.Coverage.Complete)
}

// A slice of Monday 2024-03-11 between ESM2024's first session, opened Sunday,
// and the next daily open schedules no daily bar at all. Asked as of the Friday
// before, publishing ESM2024 must still change nothing.
func TestReadBars_AFutureContractWithNoOpensInTheRangeChangesNoEarlierReplay(t *testing.T) {
	storetest.Root(t)
	publishContinuous(t, "ESH2024")
	_, err := mdservice.BuildDaily(context.Background(), "ESH2024", contTo)
	require.NoError(t, err)
	monday := time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC)
	requests := map[string]BarsRequest{}
	for _, adjustment := range []marketdata.PriceAdjustment{marketdata.AdjustNone, marketdata.AdjustForwardAdditiveV1} {
		requests[string(adjustment)] = BarsRequest{Instrument: "ES", Interval: "d1", Adjustment: adjustment, Strict: true,
			From: monday, To: monday.Add(12 * time.Hour), AsOf: time.Date(2024, 3, 8, 20, 0, 0, 0, time.UTC)}
	}
	before := map[string]BarsPage{}
	for name, req := range requests {
		page, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err, name)
		assert.Empty(t, page.Bars, name)
		before[name] = page
	}

	publishContinuous(t, "ESM2024")
	_, err = mdservice.BuildDaily(context.Background(), "ESM2024", contTo)
	require.NoError(t, err)

	for name, req := range requests {
		page, err := ReadBars(context.Background(), nil, req)
		require.NoError(t, err, name)
		assert.Equal(t, before[name], page, name)
	}
}
