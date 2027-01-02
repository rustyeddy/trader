package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// marchHour is hour h UTC of a day of March 2024.
func marchHour(d, h int) time.Time { return utc(2024, time.March, d, h) }

// futuresSnapshot is one March 2024 month of ESH2024 rows opening at the given
// times, obtained on asOf.
func futuresSnapshot(name, asOf string, opens ...time.Time) Snapshot {
	p := marketdata.SourcePartition{Source: "databento", Instrument: "ESH2024", Interval: "h1",
		Year: 2024, Month: time.March, Fingerprint: "sha256:" + name + strconv.Itoa(len(opens))}
	for i, at := range opens {
		r := tradeRow(i+1, at)
		r.Bar.Instrument = "ESH2024"
		p.Rows = append(p.Rows, r)
	}
	return Snapshot{Data: []byte(name), AsOf: asOf, File: name, Partitions: []marketdata.SourcePartition{p}}
}

func esFile(t *testing.T) canonical.File {
	t.Helper()
	s, err := canonical.Current("databento", "ESH2024", canonical.H1)
	require.NoError(t, err)
	f, err := s.Read(context.Background(), canonical.Key{Source: "databento", Symbol: "ESH2024", Interval: canonical.H1, Year: 2024, Month: time.March})
	require.NoError(t, err)
	return f
}

func esRequest(from, to time.Time) LoadRequest {
	return LoadRequest{Source: "databento", Instrument: "ESH2024", Interval: "h1", From: from, To: to}
}

func TestSupportsSeries_FuturesContractsByTheirSymbol(t *testing.T) {
	for _, symbol := range []string{"ESH2024", "MESH2024"} {
		assert.True(t, SupportsSeries("databento", symbol, "h1"), symbol)
		assert.True(t, SupportsSeries("databento", symbol, "d1"), symbol)
		assert.False(t, SupportsSeries("databento", symbol, "m1"), symbol)
		assert.False(t, SupportsSeries("stooq", symbol, "h1"), symbol)
	}
	for _, symbol := range []string{"NQH2024", "ESF2024", "MESH2019", "SPY"} {
		assert.False(t, SupportsSeries("databento", symbol, "h1"), symbol)
	}
	assert.Empty(t, SupportedInstruments("databento", "h1"))
}

func TestBuildSeries_FuturesRowsAreHourlyBarsOrBadRecords(t *testing.T) {
	storetest.Root(t)
	// New York is UTC-4 from 2024-03-10: 2024-03-14 21:00 UTC is 17:00, and
	// 2024-03-15 13:00 and 14:00 UTC are 09:00 and 10:00.
	s := futuresSnapshot("es", "2024-03-15", marchHour(14, 20), marchHour(14, 21), marchHour(15, 13), marchHour(15, 14))

	got, err := BuildSeries(context.Background(), s, builtAt)

	require.NoError(t, err, "same-day data is not before its as-of date")
	require.Len(t, got.Months, 1)
	f := esFile(t)
	assert.Equal(t, canonical.TradeMeta{PriceBasis: "trade", Currency: "USD", VolumeUnit: "contracts",
		Adjustment: "unadjusted", AdjustmentEvidence: "documented", SnapshotFingerprint: got.Fingerprint,
		SnapshotAsOf: "2024-03-15", Calendar: "cme-equity-index-v1"}, *f.Meta.Trade)
	assert.Equal(t, "scheduled-close-v1", f.Meta.AvailabilityPolicy)
	require.Len(t, f.Bars, 2)
	assert.Equal(t, marchHour(15, 13), f.Bars[1].Time)
	assert.Equal(t, marchHour(15, 14), f.Bars[1].AvailableAt)
	require.Len(t, f.Bad, 2)
	for i, at := range []time.Time{marchHour(14, 21), marchHour(15, 14)} {
		assert.Equal(t, canonical.ReasonNonSession, f.Bad[i].Reason, "%s", at)
		assert.Equal(t, at, f.Bad[i].Time)
	}
}

func TestBuildSeries_AFuturesRowMustBeAnHourOfItsMonth(t *testing.T) {
	storetest.Root(t)
	for _, at := range []time.Time{marchHour(14, 12).Add(time.Minute), utc(2024, time.April, 1, 12)} {
		_, err := BuildSeries(context.Background(), futuresSnapshot("es", "2024-04-01", at), builtAt)
		assert.ErrorIs(t, err, marketdata.ErrInvalidSource, "%s", at)
	}
	_, err := BuildSeries(context.Background(), futuresSnapshot("es", "2024-03-14", marchHour(15, 13)), builtAt)
	assert.ErrorIs(t, err, ErrSnapshotDate)
}

func TestLoad_AMissingOpenHourIsAnUnexplainedGap(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// Friday 2024-03-08 16:00 New York, Sunday 18:00, then 20:00: Monday's 19:00
	// hour is missing, and neither the weekend nor the daily break is a gap.
	friday, sunday := marchHour(8, 21), marchHour(10, 22)
	monday := []time.Time{marchHour(10, 22), marchHour(10, 23), marchHour(11, 1)}
	_, err := BuildSeries(ctx, futuresSnapshot("es", "2024-03-15", append([]time.Time{friday}, monday...)...), builtAt)
	require.NoError(t, err)

	_, err = Load(ctx, esRequest(friday, marchHour(11, 2)))

	var incomplete *IncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.Len(t, incomplete.Gaps, 1)
	assert.Equal(t, Gap{Kind: Unexplained, Start: marchHour(11, 0), End: marchHour(11, 1), Bars: 1}, incomplete.Gaps[0])

	req := esRequest(friday, sunday.Add(time.Hour))
	got, err := Load(ctx, req)
	require.NoError(t, err)
	assert.Empty(t, got.Gaps, "a weekend is no gap")
	assert.Len(t, got.Series.Bars, 2, "nothing is filled")
}

func TestBuildSeries_AllowIncomplete(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	s := futuresSnapshot("es", "2024-03-15", marchHour(14, 18), marchHour(14, 20), marchHour(14, 21))

	s.AllowIncomplete = true
	_, err := BuildSeries(ctx, s, builtAt)
	assert.ErrorIs(t, err, ErrInvalidRequest, "without Strict")

	s.Strict, s.AllowIncomplete = true, false
	_, err = BuildSeries(ctx, s, builtAt)
	assert.ErrorIs(t, err, ErrNotPublished, "bad records and new gaps")

	s.AllowIncomplete = true
	got, err := BuildSeries(ctx, s, builtAt)
	require.NoError(t, err)
	assert.NotEmpty(t, got.Version)
	assert.Equal(t, 1, got.Changes.NewGaps)

	lacking := futuresSnapshot("less", "2024-03-15", marchHour(14, 18))
	lacking.Strict, lacking.AllowIncomplete = true, true
	after, err := BuildSeries(ctx, lacking, builtAt)
	assert.ErrorIs(t, err, ErrNotPublished, "it drops a published bar")
	assert.Equal(t, 1, after.Changes.Removed)
	assert.Len(t, esFile(t).Bars, 2)
}
