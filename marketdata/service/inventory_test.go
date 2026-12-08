package service

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// buildH1 builds one canonical h1 month of an OANDA instrument from good rows
// opening at the given hours, all in the same UTC month.
func buildH1(t *testing.T, instrument string, opens ...time.Time) {
	t.Helper()
	var rows []marketdata.SourceRow
	for i, open := range opens {
		rows = append(rows, row(i+1, open))
	}
	p := h1Source(rows...)
	p.Instrument, p.Year, p.Month = instrument, opens[0].Year(), opens[0].Month()
	_, err := Build(context.Background(), p, builtAt)
	require.NoError(t, err)
}

// putFile writes a file of any content at a root-relative path.
func putFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, store.Write(context.Background(), path, []byte("x")))
}

// wednesdayNoon is a mid-week instant: the latest h1 bar expected opens at 11:00.
var wednesdayNoon = utc(2024, 1, 10, 12)

func inventory(t *testing.T, now time.Time) []SeriesInventory {
	t.Helper()
	got, err := Inventory(context.Background(), now)
	require.NoError(t, err)
	return got
}

// stateOf finds one series in an inventory.
func stateOf(t *testing.T, inv []SeriesInventory, source, instrument, interval string) SeriesInventory {
	t.Helper()
	for _, s := range inv {
		if s.Source == source && s.Instrument == instrument && s.Interval == interval {
			return s
		}
	}
	t.Fatalf("no series %s %s %q in %+v", source, instrument, interval, inv)
	return SeriesInventory{}
}

func TestInventory_AnEmptyOrMissingRootHoldsNothing(t *testing.T) {
	root := storetest.Root(t)
	assert.Empty(t, inventory(t, wednesdayNoon))

	putFile(t, "notes.txt")
	putFile(t, "news_days/eurusd.txt")
	assert.Empty(t, inventory(t, wednesdayNoon), "files and directories with no stage are not sources")

	require.NoError(t, store.SetRoot(filepath.Join(root, "absent")))
	assert.Empty(t, inventory(t, wednesdayNoon))
}

// TestInventory_GroupsMixedRawAndCanonicalHoldingsInOrder lists every kind of holding
// once, sorted by source, interval (shortest first, none last) and instrument.
func TestInventory_GroupsMixedRawAndCanonicalHoldingsInOrder(t *testing.T) {
	storetest.Root(t)
	buildH1(t, "EURUSD", utc(2024, 1, 10, 10), utc(2024, 1, 10, 11))
	putFile(t, "oanda/raw/EURUSD/2024/01/EURUSD-2024-01-h1.csv") // raw and canonical: one series
	putFile(t, "oanda/raw/EURUSD/2024/01/EURUSD-2024-01-m1.csv")
	putFile(t, "oanda/raw/AUDUSD/2024/01/AUDUSD-2024-01-h1.csv")
	putFile(t, "oanda/raw/AUDUSD/2023/12/AUDUSD-2023-12-h1.csv")
	putFile(t, "dukascopy/raw/EURUSD/2024/01/02/00h_ticks.bi5")
	putFile(t, "dukascopy/raw/EURUSD/2024/01/02/01h_ticks.bi5")
	putFile(t, "stooq/raw/d_us_txt.zip") // a bundle names no instrument
	putFile(t, "stooq/unzipped/SPY/2024/01/SPY-2024-01-d1.csv")
	putFile(t, ".incoming/raw/EURUSD/2024/01/EURUSD-2024-01-h1.csv") // not a source

	got := inventory(t, wednesdayNoon)

	type id struct {
		source, instrument, interval string
		state                        SeriesState
	}
	var ids []id
	for _, s := range got {
		ids = append(ids, id{s.Source, s.Instrument, s.Interval, s.State})
	}
	assert.Equal(t, []id{
		{"dukascopy", "EURUSD", "", RawOnly},
		{"oanda", "EURUSD", "m1", RawOnly},
		{"oanda", "AUDUSD", "h1", RawOnly},
		{"oanda", "EURUSD", "h1", Current},
		{"stooq", "SPY", "d1", RawOnly},
	}, ids)
	eur := stateOf(t, got, "oanda", "EURUSD", "h1")
	assert.Equal(t, 1, eur.Months)
	assert.Equal(t, utc(2024, 1, 10, 11), eur.LastBar)
	assert.Equal(t, utc(2024, 1, 10, 11), eur.Expected)
	assert.Empty(t, eur.Reason)
}

func TestInventory_CurrentAndBehindFollowTheCalendar(t *testing.T) {
	storetest.Root(t)
	buildH1(t, "EURUSD", utc(2024, 1, 12, 20), utc(2024, 1, 12, 21)) // to Friday's last bar before the close
	buildH1(t, "GBPUSD", utc(2024, 1, 12, 19), utc(2024, 1, 12, 20))

	for name, now := range map[string]time.Time{
		"over the weekend":                       utc(2024, 1, 13, 12),
		"Sunday before the reopening bar closes": utc(2024, 1, 14, 22).Add(59 * time.Minute),
	} {
		t.Run(name, func(t *testing.T) {
			got := inventory(t, now)
			assert.Equal(t, Current, stateOf(t, got, "oanda", "EURUSD", "h1").State, "the weekly close is not missing")
			gbp := stateOf(t, got, "oanda", "GBPUSD", "h1")
			assert.Equal(t, Behind, gbp.State)
			assert.Equal(t, utc(2024, 1, 12, 21), gbp.Expected)
			assert.Equal(t, utc(2024, 1, 12, 20), gbp.LastBar)
		})
	}

	got := inventory(t, utc(2024, 1, 14, 23))
	assert.Equal(t, Behind, stateOf(t, got, "oanda", "EURUSD", "h1").State, "the reopening bar has closed")
}

func TestInventory_LaterMonthsAndTheLastBarOfAnyMonthCount(t *testing.T) {
	storetest.Root(t)
	buildHours(t, utc(2024, 1, 31, 22), 3) // into February
	got := stateOf(t, inventory(t, utc(2024, 2, 1, 1)), "oanda", "EURUSD", "h1")
	assert.Equal(t, Current, got.State)
	assert.Equal(t, 2, got.Months)
	assert.Equal(t, utc(2024, 1, 31, 22), got.FirstBar, "the earliest bar of the earliest month")
	assert.Equal(t, utc(2024, 2, 1, 0), got.LastBar)
}

// TestInventory_ASeriesThatNeedsAttentionStillSaysWhichBarIsExpected keeps freshness
// apart from soundness (#806): a month with bad records does not hide how far the
// series reaches.
func TestInventory_ASeriesThatNeedsAttentionStillSaysWhichBarIsExpected(t *testing.T) {
	storetest.Root(t)
	bad := row(2, utc(2024, 1, 10, 9))
	bad.Complete = false
	_, err := Build(context.Background(), h1Source(row(1, utc(2024, 1, 10, 8)), bad), builtAt)
	require.NoError(t, err)

	got := stateOf(t, inventory(t, wednesdayNoon), "oanda", "EURUSD", "h1")

	assert.Equal(t, NeedsAttention, got.State)
	assert.Equal(t, "2024-01 bad: 1 bad records", got.Reason, "the reason is the soundness one, not overwritten")
	assert.Equal(t, utc(2024, 1, 10, 8), got.LastBar)
	assert.Equal(t, utc(2024, 1, 10, 11), got.Expected)
}

func TestInventory_AnUnreadableSeriesExpectsNothing(t *testing.T) {
	storetest.Root(t)
	putFile(t, "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv")

	got := stateOf(t, inventory(t, wednesdayNoon), "oanda", "EURUSD", "h1")

	assert.Equal(t, NeedsAttention, got.State)
	assert.Zero(t, got.Expected)
	assert.Zero(t, got.FirstBar)
}

func TestInventory_NeedsAttention(t *testing.T) {
	tests := []struct {
		name   string
		make   func(t *testing.T)
		reason string
	}{
		{"a month with bad records", func(t *testing.T) {
			bad := row(2, utc(2024, 1, 10, 11))
			bad.Complete = false
			p := h1Source(row(1, utc(2024, 1, 10, 10)), bad)
			_, err := Build(context.Background(), p, builtAt)
			require.NoError(t, err)
		}, "2024-01 bad: 1 bad records"},
		{"a month from another build", func(t *testing.T) {
			buildMonth(t, 2024, time.January, 10)
			rewriteMeta(t, 2024, time.January, func(m *canonical.Meta) { m.BuilderVersion = "builder-v0" })
		}, `2024-01 stale: builder "builder-v0", in force "builder-v1"`},
		{"an unreadable month", func(t *testing.T) {
			buildMonth(t, 2024, time.February, 1)
			putFile(t, "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv")
		}, "2024-01 stale: not readable"},
		{"a month missing between two others", func(t *testing.T) {
			buildMonth(t, 2023, time.December, 4)
			buildMonth(t, 2024, time.February, 1)
		}, "2024-01 missing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			tc.make(t)

			got := stateOf(t, inventory(t, wednesdayNoon), "oanda", "EURUSD", "h1")

			assert.Equal(t, NeedsAttention, got.State)
			assert.Contains(t, got.Reason, tc.reason)
		})
	}
}

// TestInventory_JudgesTheSeamBetweenMonths is the regression for #787: both months
// exist and the latest expected bar is there, but January ends early and February
// starts late, so bars are missing between them that only the headers show.
func TestInventory_JudgesTheSeamBetweenMonths(t *testing.T) {
	storetest.Root(t)
	buildH1(t, "EURUSD", utc(2024, 1, 31, 17), utc(2024, 1, 31, 18)) // a Wednesday
	buildH1(t, "EURUSD", utc(2024, 2, 1, 3))

	got := stateOf(t, inventory(t, utc(2024, 2, 1, 4)), "oanda", "EURUSD", "h1")

	assert.Equal(t, NeedsAttention, got.State)
	assert.Equal(t, "2024-02: unexplained gap before its first bar: 8 bars from 2024-01-31T19:00:00Z", got.Reason)
}

func TestInventory_ASeamTheCalendarExplainsIsNotAGap(t *testing.T) {
	tests := []struct {
		name          string
		before, after time.Time // the last bar of one month, the first of the next
		now           time.Time
	}{
		{"the weekly close", utc(2024, 8, 30, 20), utc(2024, 9, 1, 21), utc(2024, 9, 1, 22)},
		{"the year-end holidays", utc(2024, 12, 31, 16), utc(2025, 1, 2, 23), utc(2025, 1, 3, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			buildH1(t, "EURUSD", tc.before)
			buildH1(t, "EURUSD", tc.after)

			got := stateOf(t, inventory(t, tc.now), "oanda", "EURUSD", "h1")

			assert.Equal(t, Current, got.State, got.Reason)
		})
	}
}

func TestInventory_AnImpossibleHeaderNeedsAttention(t *testing.T) {
	storetest.Root(t)
	buildH1(t, "EURUSD", utc(2024, 1, 10, 10), utc(2024, 1, 10, 11))
	path := "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv"
	data, err := store.Read(path)
	require.NoError(t, err)
	require.NoError(t, store.Write(context.Background(), path, bytes.Replace(data, []byte(`"bar_count":2`), []byte(`"bar_count":-1`), 1)))

	got := stateOf(t, inventory(t, wednesdayNoon), "oanda", "EURUSD", "h1")

	assert.Equal(t, NeedsAttention, got.State, "a header declaring -1 bars is not evidence of a current series")
	assert.Contains(t, got.Reason, "2024-01 stale: not readable")
	assert.Contains(t, got.Reason, "negative count")
}

func TestInventory_TradeDataFollowsTheEquityCalendar(t *testing.T) {
	storetest.Root(t)
	_, err := BuildSeries(context.Background(), days("a", day(1, 8), day(1, 9)), builtAt)
	require.NoError(t, err)

	current := stateOf(t, inventory(t, utc(2024, 1, 10, 12)), "stooq", "SPY", "d1")
	assert.Equal(t, Current, current.State, "Wednesday's session has not closed")
	assert.Equal(t, 1, current.Months)
	behind := stateOf(t, inventory(t, utc(2024, 1, 10, 21)), "stooq", "SPY", "d1")
	assert.Equal(t, Behind, behind.State, "Wednesday's bar is available at its close")
	in2027 := stateOf(t, inventory(t, utc(2027, 1, 5, 12)), "stooq", "SPY", "d1")
	assert.Equal(t, Behind, in2027.State, "2027 is judged on the calendar, not unknown (#795)")
	unknown := stateOf(t, inventory(t, utc(2029, 1, 2, 12)), "stooq", "SPY", "d1")
	assert.Equal(t, Unknown, unknown.State)
	assert.Contains(t, unknown.Reason, "outside the calendar")
}

func TestInventory_TwoSnapshotsInOneSeriesNeedAttention(t *testing.T) {
	storetest.Root(t)
	_, err := BuildSeries(context.Background(), days("a", day(1, 31), day(2, 1)), builtAt)
	require.NoError(t, err)
	f := spyFile(t, time.February)
	f.Meta.Trade.SnapshotFingerprint = canonical.Fingerprint([]byte("b"))
	tamper(t, f)

	got := stateOf(t, inventory(t, utc(2024, 2, 2, 12)), "stooq", "SPY", "d1")

	assert.Equal(t, NeedsAttention, got.State)
	assert.Contains(t, got.Reason, "2024-02 differs from 2024-01 in snapshot")
}

func TestInventory_AnIntervalCanonicalDoesNotSupportIsUnknown(t *testing.T) {
	storetest.Root(t)
	putFile(t, "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h4.csv")

	got := stateOf(t, inventory(t, wednesdayNoon), "oanda", "EURUSD", "h4")

	assert.Equal(t, Unknown, got.State)
	assert.Contains(t, got.Reason, `not "h4"`)
}

func TestInventory_StopsWhenCancelled(t *testing.T) {
	storetest.Root(t)
	buildH1(t, "EURUSD", utc(2024, 1, 10, 11))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Inventory(ctx, wednesdayNoon)

	assert.ErrorIs(t, err, context.Canceled)
}

func TestCompareIntervals(t *testing.T) {
	in := []string{"", "d1", "x9", "h4", "m1", "w1", "h1", "m15", "q", "d1"}
	got := append([]string(nil), in...)
	slices.SortStableFunc(got, compareIntervals)
	assert.Equal(t, []string{"m1", "m15", "h1", "h4", "d1", "d1", "w1", "q", "x9", ""}, got)
}

func TestInventorySeries_JudgesOneSeriesAsInventoryDoes(t *testing.T) {
	storetest.Root(t)
	_, err := BuildSeries(context.Background(), days("a", day(1, 8), day(1, 9)), builtAt)
	require.NoError(t, err)
	for now, want := range map[time.Time]SeriesState{utc(2024, 1, 10, 12): Current, utc(2024, 1, 10, 21): Behind} {
		got, err := InventorySeries(context.Background(), "stooq", "SPY", "d1", now)

		require.NoError(t, err)
		assert.Equal(t, want, got.State)
		assert.Equal(t, stateOf(t, inventory(t, now), "stooq", "SPY", "d1"), got)
	}
	none, err := InventorySeries(context.Background(), "stooq", "QQQ", "d1", utc(2024, 1, 10, 12))
	require.NoError(t, err)
	assert.Equal(t, Unknown, none.State, "a series with no canonical month")
}
