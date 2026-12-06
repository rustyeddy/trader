package service

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

func TestSummarizeData_CountsEachSeriesOnceInItsSourceAndIntervalRow(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3) // to 11:00: current at noon
	buildHours(t, "GBPUSD", utc(2024, 1, 10, 5), 3) // to 07:00: behind
	putRaw(t, "AUDUSD", 2024, 1, rec(utc(2024, 1, 10, 5), true))
	for _, p := range []string{
		"oanda/canonical/USDJPY/2024/01/USDJPY-2024-01-h1.csv", // unreadable: needs attention
		"oanda/canonical/USDJPY/2024/01/USDJPY-2024-01-h4.csv", // an interval canonical lacks: unknown
		"dukascopy/raw/EURUSD/2024/01/02/00h_ticks.bi5",
		"dukascopy/raw/GBPUSD/2024/01/02/00h_ticks.bi5",
	} {
		require.NoError(t, store.Write(ctx, p, []byte("x")))
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	got, err := SummarizeData(ctx, log, utc(2024, 1, 10, 12).In(time.FixedZone("EST", -5*3600)))

	require.NoError(t, err)
	assert.Equal(t, utc(2024, 1, 10, 12), got.AsOf)
	assert.Equal(t, time.UTC, got.AsOf.Location())
	assert.Equal(t, []SummaryRow{
		{Source: "dukascopy", Interval: "", Instruments: 2, RawOnly: 2},
		{Source: "oanda", Interval: "h1", Instruments: 4, Current: 1, Behind: 1, NeedsAttention: 1, RawOnly: 1},
		{Source: "oanda", Interval: "h4", Instruments: 1, Unknown: 1},
	}, got.Rows)
	assert.Regexp(t, `level=DEBUG msg=series source=oanda instrument=USDJPY interval=h1 state=needs_attention .* reason="2024-01 stale: not readable`, logs.String())
	assert.Regexp(t, `level=DEBUG msg=series source=oanda instrument=EURUSD interval=h1 state=current months=1`, logs.String())
	assert.NotContains(t, logs.String(), "level=INFO", "the reasons are detail: the default output is the table (#787)")
}

func TestSummarizeData_AnEmptyStoreHasNoRows(t *testing.T) {
	storetest.Root(t)

	got, err := SummarizeData(context.Background(), nil, utc(2024, 1, 10, 12))

	require.NoError(t, err)
	assert.NotNil(t, got.Rows, "empty, not null, in JSON")
	assert.Empty(t, got.Rows)
}

func TestSummarizeData_StopsWhenCancelled(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 10, 9), 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := SummarizeData(ctx, nil, utc(2024, 1, 10, 12))

	assert.ErrorIs(t, err, context.Canceled)
}
