package service

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

var (
	enrollNow = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	eurusdH1  = SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
)

func TestReadEnrolled_NoStoreIsEmpty(t *testing.T) {
	storetest.Root(t)
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Equal(t, EnrolledVersion, s.Version)
	assert.Empty(t, s.Series)
	assert.NotNil(t, s.Series)
}

func TestEnroll_AddsReactivatesAndIsIdempotent(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()

	got, changed, err := Enroll(ctx, Enrollment{SeriesKey: SeriesKey{Source: " oanda ", Instrument: "EURUSD", Interval: "H1"}, From: "2020-01-01"}, enrollNow)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, eurusdH1, got.SeriesKey, "names are trimmed and the interval lower-cased")
	assert.Equal(t, Active, got.State)
	assert.Equal(t, enrollNow, got.EnrolledAt)

	_, changed, err = Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2020-01-01"}, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, changed, "enrolling an active series again with the same start changes nothing")

	got, changed, err = Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2018-01-01"}, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "2018-01-01", got.From)
	assert.Equal(t, enrollNow, got.EnrolledAt, "a new start is not a re-enrollment")

	_, err = Withdraw(ctx, eurusdH1, enrollNow.Add(2*time.Hour))
	require.NoError(t, err)
	got, changed, err = Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2018-01-01"}, enrollNow.Add(3*time.Hour))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, Active, got.State)
	assert.Equal(t, enrollNow.Add(3*time.Hour), got.EnrolledAt)
	assert.True(t, got.WithdrawnAt.IsZero())
}

func TestWithdraw_MarksInactiveAndKeepsTheEntry(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2020-01-01"}, enrollNow)
	require.NoError(t, err)

	got, err := Withdraw(ctx, eurusdH1, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, Inactive, got.State)
	assert.Equal(t, enrollNow.Add(time.Hour), got.WithdrawnAt)

	again, err := Withdraw(ctx, eurusdH1, enrollNow.Add(2*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, got, again, "withdrawing an inactive series changes nothing")

	s, err := ReadEnrolled()
	require.NoError(t, err)
	require.Len(t, s.Series, 1, "a withdrawn series stays in the store")
	assert.Equal(t, Inactive, s.Series[0].State)

	_, err = Withdraw(ctx, SeriesKey{Source: "oanda", Instrument: "GBPUSD", Interval: "h1"}, enrollNow)
	require.ErrorIs(t, err, ErrNotEnrolled)
	_, err = os.Stat(filepath.Join(root, layout.EnrolledPath))
	require.NoError(t, err)
}

func TestRecordRefresh_StoresTheLastAttempt(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2020-01-01"}, enrollNow)
	require.NoError(t, err)

	rec := RefreshRecord{Started: enrollNow, Ended: enrollNow.Add(time.Minute), Result: RefreshFailed, Error: "boom", State: Behind}
	require.NoError(t, RecordRefresh(ctx, eurusdH1, rec))
	s, err := ReadEnrolled()
	require.NoError(t, err)
	require.NotNil(t, s.Series[0].LastRefresh)
	assert.Equal(t, rec, *s.Series[0].LastRefresh)

	require.ErrorIs(t, RecordRefresh(ctx, SeriesKey{Source: "oanda", Instrument: "USDJPY", Interval: "d1"}, rec), ErrNotEnrolled)
}

func TestRecordRefresh_ActivatesAPendingSeriesOnlyWhenOK(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := ApplyRequest(ctx, "strategies", []Enrollment{{SeriesKey: eurusdH1, From: "2019-01-01", State: Pending}}, nil, enrollNow, false)
	require.NoError(t, err)
	first := time.Date(2020, 1, 1, 23, 0, 0, 0, time.UTC)
	ended := enrollNow.Add(time.Minute)

	require.NoError(t, RecordRefresh(ctx, eurusdH1, RefreshRecord{Started: enrollNow, Ended: ended, Result: RefreshIncomplete, FirstBar: first}))
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Equal(t, Pending, s.Series[0].State, "an incomplete acquisition stays pending")
	require.NotNil(t, s.Series[0].UnfetchedHistory)
	assert.Equal(t, HistoryGap{From: "2019-01-01", To: first}, *s.Series[0].UnfetchedHistory)

	require.NoError(t, RecordRefresh(ctx, eurusdH1, RefreshRecord{Started: enrollNow, Ended: ended, Result: RefreshOK, FirstBar: first}))
	s, err = ReadEnrolled()
	require.NoError(t, err)
	assert.Equal(t, Active, s.Series[0].State)
	assert.Equal(t, ended, s.Series[0].EnrolledAt, "active from the acquisition that passed")
	assert.NotNil(t, s.Series[0].UnfetchedHistory, "the earlier history is still noted for a backfill")
}

func TestEnrolled_FileIsSortedYAML(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	for _, k := range []SeriesKey{
		{Source: "stooq", Instrument: "SPY", Interval: "d1"},
		{Source: "oanda", Instrument: "USDJPY", Interval: "d1"},
		{Source: "oanda", Instrument: "EURUSD", Interval: "d1"},
		eurusdH1,
	} {
		_, _, err := Enroll(ctx, Enrollment{SeriesKey: k, From: "2020-01-01"}, enrollNow)
		require.NoError(t, err)
	}
	s, err := ReadEnrolled()
	require.NoError(t, err)
	var keys []string
	for _, e := range s.Series {
		keys = append(keys, e.String())
	}
	assert.Equal(t, []string{"oanda EURUSD h1", "oanda EURUSD d1", "oanda USDJPY d1", "stooq SPY d1"}, keys,
		"by source, then interval (shortest first), then instrument")

	data, err := os.ReadFile(filepath.Join(root, layout.EnrolledPath))
	require.NoError(t, err)
	assert.Contains(t, string(data), "version: 1\n")
	assert.Contains(t, string(data), "  - source: oanda\n    instrument: EURUSD\n    interval: h1\n    from: \"2020-01-01\"\n    state: active\n")
}

func TestEnroll_RefusesMalformedSeries(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	for name, e := range map[string]Enrollment{
		"no source":     {SeriesKey: SeriesKey{Instrument: "EURUSD", Interval: "h1"}, From: "2020-01-01"},
		"no instrument": {SeriesKey: SeriesKey{Source: "oanda", Interval: "h1"}, From: "2020-01-01"},
		"path in name":  {SeriesKey: SeriesKey{Source: "oanda", Instrument: "../EURUSD", Interval: "h1"}, From: "2020-01-01"},
		"bad from":      {SeriesKey: eurusdH1, From: "2020-1-1"},
	} {
		_, _, err := Enroll(ctx, e, enrollNow)
		assert.Error(t, err, name)
	}
}

func TestReadEnrolled_RefusesABadStore(t *testing.T) {
	for name, content := range map[string]string{
		"unknown field":      "version: 1\nseries: []\nextra: true\n",
		"wrong version":      "version: 2\nseries: []\n",
		"bad state":          "version: 1\nseries:\n  - {source: oanda, instrument: EURUSD, interval: h1, from: \"2020-01-01\", state: paused, enrolled_at: 2026-12-08T09:00:00Z}\n",
		"pending, no client": "version: 1\nseries:\n  - {source: oanda, instrument: EURUSD, interval: h1, from: \"2020-01-01\", state: pending, enrolled_at: 2026-12-08T09:00:00Z}\n",
		"duplicate": "version: 1\nseries:\n" +
			"  - {source: oanda, instrument: EURUSD, interval: h1, from: \"2020-01-01\", state: active, enrolled_at: 2026-12-08T09:00:00Z}\n" +
			"  - {source: oanda, instrument: EURUSD, interval: h1, from: \"2021-01-01\", state: active, enrolled_at: 2026-12-08T09:00:00Z}\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			require.NoError(t, os.WriteFile(filepath.Join(root, layout.EnrolledPath), []byte(content), 0o644))
			_, err := ReadEnrolled()
			assert.Error(t, err)
		})
	}
}

func TestEnrolled_ConcurrentChangesAreNotLost(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	pairs := []string{"AUDUSD", "EURUSD", "GBPUSD", "NZDUSD", "USDCAD", "USDCHF", "USDJPY", "EURJPY"}
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2020-01-01"}, enrollNow)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for _, p := range pairs {
		wg.Go(func() {
			_, _, err := Enroll(ctx, Enrollment{SeriesKey: SeriesKey{Source: "oanda", Instrument: p, Interval: "d1"}, From: "2020-01-01"}, enrollNow)
			assert.NoError(t, err)
		})
		wg.Go(func() {
			assert.NoError(t, RecordRefresh(ctx, eurusdH1, RefreshRecord{Started: enrollNow, Ended: enrollNow, Result: RefreshOK}))
		})
	}
	wg.Wait()
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Len(t, s.Series, len(pairs)+1, "every enrollment survives the concurrent records")
	assert.NotNil(t, s.Series[0].LastRefresh)
}

func TestLockRefresh_NamesTheHolderAndFreesOnRelease(t *testing.T) {
	storetest.Root(t)
	release, err := LockRefresh("pid 1 on a", enrollNow)
	require.NoError(t, err)
	_, err = LockRefresh("pid 2 on b", enrollNow)
	require.ErrorIs(t, err, ErrRefreshRunning)
	assert.Contains(t, err.Error(), "pid 1 on a since 2026-12-08T09:00:00Z")
	require.NoError(t, release())
	release, err = LockRefresh("pid 2 on b", enrollNow)
	require.NoError(t, err)
	require.NoError(t, release())
}
