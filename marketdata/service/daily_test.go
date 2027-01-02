package service

import (
	"context"
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

func tradeDate(m time.Month, d int) time.Time { return utc(2024, m, d, 0) }

func dailyContract(t *testing.T, symbol string) canonical.CMEContract {
	t.Helper()
	c, err := marketdata.ParseFuturesContract(symbol)
	require.NoError(t, err)
	return canonical.CMEContract{Year: c.Year, Month: c.Month}
}

// sessionHours is every expected hour of the sessions of the trade dates, which
// must be in order.
func sessionHours(t *testing.T, symbol string, dates ...time.Time) []time.Time {
	t.Helper()
	c := dailyContract(t, symbol)
	var out []time.Time
	for _, d := range dates {
		s, err := canonical.CMEEquityIndexSession(c, d.Year(), d.Month(), d.Day())
		require.NoError(t, err)
		for h := s.Open; !h.After(s.LastHour); h = h.Add(time.Hour) {
			ok, err := canonical.CMEEquityIndexExpected(c, h)
			require.NoError(t, err)
			if ok {
				out = append(out, h)
			}
		}
	}
	return out
}

func esPrice(n int) num.Price { return px(strconv.Itoa(n)) }

// publishHours publishes the contract's h1 series with a row at each hour, the
// i-th priced from 5000+i with volume 10+i, after change (may be nil).
func publishHours(t *testing.T, symbol, name string, at time.Time, hours []time.Time, change func(i int, r *marketdata.SourceRow)) SeriesBuild {
	t.Helper()
	s := Snapshot{Data: []byte(name), AsOf: "2025-01-15", File: name}
	for i, h := range hours {
		r := marketdata.SourceRow{Row: i + 1, Complete: true, Bar: marketdata.Bar{Instrument: symbol, Time: h, Volume: int64(10 + i),
			Trade: marketdata.OHLC{Open: esPrice(5000 + i), High: esPrice(5003 + i), Low: esPrice(4998 + i), Close: esPrice(5001 + i)}}}
		if change != nil {
			change(i, &r)
		}
		y, m, _ := h.Date()
		if n := len(s.Partitions); n == 0 || s.Partitions[n-1].Year != y || s.Partitions[n-1].Month != m {
			s.Partitions = append(s.Partitions, marketdata.SourcePartition{Source: "databento", Instrument: symbol, Interval: "h1",
				Year: y, Month: m, Fingerprint: "sha256:" + name + m.String()})
		}
		p := &s.Partitions[len(s.Partitions)-1]
		p.Rows = append(p.Rows, r)
	}
	built, err := BuildSeries(context.Background(), s, at)
	require.NoError(t, err)
	return built
}

func buildDaily(t *testing.T, symbol string, at time.Time) DailyBuild {
	t.Helper()
	got, err := BuildDaily(context.Background(), symbol, at)
	require.NoError(t, err)
	return got
}

func dailyRequest(symbol string, from, to time.Time) LoadRequest {
	return LoadRequest{Source: "databento", Instrument: symbol, Interval: "d1", From: from, To: to}
}

// assertFromHours checks each daily bar against the published hourly bars of its
// session: it is their merge, and is not usable before the last of them is.
func assertFromHours(t *testing.T, req LoadRequest, daily []marketdata.Bar) {
	t.Helper()
	req.Interval, req.AllowMissing, req.AllowBad = "h1", true, true
	req.From = req.From.AddDate(0, -1, 0)
	// A bar that opens before req.To can have hours after it.
	for _, d := range daily {
		if d.AvailableAt.After(req.To) {
			req.To = d.AvailableAt
		}
	}
	hourly, err := Load(context.Background(), req)
	require.NoError(t, err)
	for _, d := range daily {
		var run []marketdata.Bar
		for _, h := range hourly.Series.Bars {
			if !h.Time.Before(d.Time) && h.Time.Before(d.AvailableAt) {
				run = append(run, h)
			}
		}
		require.NotEmpty(t, run, "%s", d.Time)
		assert.Equal(t, run[len(run)-1].AvailableAt, d.AvailableAt, "%s", d.Time)
		merged, err := mergeBars(run)
		require.NoError(t, err)
		assert.Equal(t, merged, d)
	}
}

func TestBuildDaily_ANormalSession(t *testing.T) {
	storetest.Root(t)
	hours := sessionHours(t, "ESH2024", tradeDate(time.March, 5))
	require.Len(t, hours, 23)
	hourly := publishHours(t, "ESH2024", "es", builtAt, hours, nil)

	got := buildDaily(t, "ESH2024", builtAt)

	assert.Equal(t, hourly.Version, got.HourlyVersion)
	assert.NotEmpty(t, got.Version)
	assert.Empty(t, got.Missing)
	require.Len(t, got.Months, 1)
	assert.Equal(t, "d1", got.Months[0].Interval)
	assert.Equal(t, 1, got.Months[0].Good)
	req := dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1))
	loaded, err := Load(context.Background(), req)
	require.NoError(t, err)
	// 18:00 New York on 4 March to 17:00 on 5 March; 23 hours of volume 10 to 32.
	assert.Equal(t, []marketdata.Bar{{Instrument: "ESH2024", Time: utc(2024, 3, 4, 23), AvailableAt: utc(2024, 3, 5, 22), Volume: 483,
		Trade: marketdata.OHLC{Open: esPrice(5000), High: esPrice(5025), Low: esPrice(4998), Close: esPrice(5023)}}}, loaded.Series.Bars)
	require.NotNil(t, loaded.Data)
	assert.Equal(t, "cme-session-close-v1", loaded.Data.AvailabilityPolicy)
	assert.Equal(t, Derivation{Interval: "h1", Version: hourly.Version}, loaded.Data.DerivedFrom)
	assert.Equal(t, hourly.Fingerprint, loaded.Data.SnapshotFingerprint)
	assert.Equal(t, hourly.AsOf, loaded.Data.SnapshotAsOf)
	assertFromHours(t, req, loaded.Series.Bars)
}

func TestBuildDaily_SessionTimes(t *testing.T) {
	type times struct{ open, available time.Time }
	for _, tc := range []struct {
		name, symbol string
		dates        []time.Time
		from, to     time.Time
		want         []times
	}{
		{"daylight saving starts", "ESH2024",
			[]time.Time{tradeDate(time.March, 8), tradeDate(time.March, 11), tradeDate(time.March, 12)},
			day(time.March, 1), day(time.April, 1),
			[]times{{utc(2024, 3, 7, 23), utc(2024, 3, 8, 22)}, {utc(2024, 3, 10, 22), utc(2024, 3, 11, 21)},
				{utc(2024, 3, 11, 22), utc(2024, 3, 12, 21)}}},
		{"daylight saving ends", "ESZ2024",
			[]time.Time{tradeDate(time.November, 1), tradeDate(time.November, 4)},
			day(time.October, 1), day(time.December, 1),
			[]times{{utc(2024, 10, 31, 22), utc(2024, 11, 1, 21)}, {utc(2024, 11, 3, 23), utc(2024, 11, 4, 22)}}},
		{"an early close", "ESU2024",
			[]time.Time{tradeDate(time.July, 3)},
			day(time.July, 1), day(time.August, 1),
			[]times{{utc(2024, 7, 2, 22), utc(2024, 7, 3, 18)}}},
		{"Presidents Day", "ESH2024",
			[]time.Time{tradeDate(time.February, 16), tradeDate(time.February, 20), tradeDate(time.February, 21)},
			day(time.February, 1), day(time.March, 1),
			[]times{{utc(2024, 2, 15, 23), utc(2024, 2, 16, 22)}, {utc(2024, 2, 18, 23), utc(2024, 2, 20, 22)},
				{utc(2024, 2, 20, 23), utc(2024, 2, 21, 22)}}},
		{"after Thanksgiving", "ESZ2024",
			[]time.Time{tradeDate(time.November, 27), tradeDate(time.November, 29), tradeDate(time.December, 2)},
			day(time.November, 1), utc(2025, 1, 1, 0),
			[]times{{utc(2024, 11, 26, 23), utc(2024, 11, 27, 22)}, {utc(2024, 11, 27, 23), utc(2024, 11, 29, 19)},
				{utc(2024, 12, 1, 23), utc(2024, 12, 2, 22)}}},
		{"the expiry day", "ESH2024",
			[]time.Time{tradeDate(time.March, 15)},
			day(time.March, 1), day(time.April, 1),
			[]times{{utc(2024, 3, 14, 22), utc(2024, 3, 15, 14)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			publishHours(t, tc.symbol, "es", builtAt, sessionHours(t, tc.symbol, tc.dates...), nil)

			got := buildDaily(t, tc.symbol, builtAt)

			assert.Empty(t, got.Missing)
			req := dailyRequest(tc.symbol, tc.from, tc.to)
			loaded, err := Load(context.Background(), req)
			require.NoError(t, err)
			var have []times
			for _, b := range loaded.Series.Bars {
				have = append(have, times{b.Time, b.AvailableAt})
			}
			assert.Equal(t, tc.want, have)
			assertFromHours(t, req, loaded.Series.Bars)
		})
	}
}

func TestBuildDaily_ADayMissingAnHourGetsNoBar(t *testing.T) {
	dates := []time.Time{tradeDate(time.March, 4), tradeDate(time.March, 5), tradeDate(time.March, 6)}
	all := sessionHours(t, "ESH2024", dates...)
	at := utc(2024, 3, 5, 10) // an hour of trade date 5 March
	for name, publish := range map[string]func(t *testing.T){
		"no row": func(t *testing.T) {
			var hours []time.Time
			for _, h := range all {
				if !h.Equal(at) {
					hours = append(hours, h)
				}
			}
			publishHours(t, "ESH2024", "gap", builtAt, hours, nil)
		},
		"a bad record": func(t *testing.T) {
			built := publishHours(t, "ESH2024", "bad", builtAt, all, func(_ int, r *marketdata.SourceRow) {
				if r.Bar.Time.Equal(at) {
					r.Bar.Trade.High = esPrice(1)
				}
			})
			require.Equal(t, 1, built.Months[0].Bad)
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			ctx := context.Background()
			publish(t)

			got := buildDaily(t, "ESH2024", builtAt)

			assert.Equal(t, []MissingDay{{TradeDate: "2024-03-05", Missing: 1, Expected: 23}}, got.Missing)
			require.Len(t, got.Months, 1)
			assert.Equal(t, 2, got.Months[0].Good, "the other days are published")
			assert.Zero(t, got.Months[0].Bad)
			req := dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1))
			_, err := Load(ctx, req)
			var incomplete *IncompleteError
			require.ErrorAs(t, err, &incomplete)
			assert.Equal(t, []Gap{{Kind: Unexplained, Start: utc(2024, 3, 4, 23), End: utc(2024, 3, 5, 23), Bars: 1}}, incomplete.Gaps)
			req.AllowMissing = true
			loaded, err := Load(ctx, req)
			require.NoError(t, err)
			assert.Len(t, loaded.Series.Bars, 2)
			assertFromHours(t, req, loaded.Series.Bars)
		})
	}
}

func TestBuildDaily_ABarIsInTheMonthItOpensIn(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// Trade date 2024-03-01 opens 2024-02-29 23:00 UTC.
	publishHours(t, "ESH2024", "es", builtAt, sessionHours(t, "ESH2024", tradeDate(time.March, 1), tradeDate(time.March, 4)), nil)

	got := buildDaily(t, "ESH2024", builtAt)

	require.Len(t, got.Months, 2)
	assert.Equal(t, []any{time.February, 1, time.March, 1},
		[]any{got.Months[0].Month, got.Months[0].Good, got.Months[1].Month, got.Months[1].Good})
	march, err := Load(ctx, dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1)))
	require.NoError(t, err)
	require.Len(t, march.Series.Bars, 1)
	assert.Equal(t, utc(2024, 3, 3, 23), march.Series.Bars[0].Time)
	february, err := Load(ctx, dailyRequest("ESH2024", day(time.February, 1), day(time.March, 1)))
	require.NoError(t, err)
	require.Len(t, february.Series.Bars, 1)
	assert.Equal(t, utc(2024, 2, 29, 23), february.Series.Bars[0].Time)
	assertFromHours(t, dailyRequest("ESH2024", day(time.February, 1), day(time.March, 1)), february.Series.Bars)
	assertFromHours(t, dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1)), march.Series.Bars)
}

func TestBuildDaily_AMonthWithNoBarStillHasAFile(t *testing.T) {
	storetest.Root(t)
	publishHours(t, "ESH2024", "es", builtAt, sessionHours(t, "ESH2024", tradeDate(time.March, 1)), nil)

	got := buildDaily(t, "ESH2024", builtAt)

	require.Len(t, got.Months, 2)
	assert.Equal(t, 1, got.Months[0].Good)
	assert.Zero(t, got.Months[1].Good)
	// The one bar opens in February; March's file has none.
	req := dailyRequest("ESH2024", day(time.February, 1), day(time.April, 1))
	loaded, err := Load(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, loaded.Series.Bars, 1)
	assertFromHours(t, req, loaded.Series.Bars)
}

func TestBuildDaily_IsStaleOnceTheHourlySeriesChanges(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	hours := sessionHours(t, "ESH2024", tradeDate(time.March, 4), tradeDate(time.March, 5))
	first := publishHours(t, "ESH2024", "es", builtAt, hours, nil)
	daily := buildDaily(t, "ESH2024", builtAt)
	req := dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1))

	second := publishHours(t, "ESH2024", "changed", builtAt.Add(time.Hour), hours, func(_ int, r *marketdata.SourceRow) {
		r.Bar.Volume++
	})

	got, err := Load(ctx, req)
	require.ErrorIs(t, err, ErrIncomplete)
	require.Len(t, got.Months, 1)
	assert.Equal(t, Stale, got.Months[0].State)
	assert.Equal(t, "built from h1 version "+first.Version+", the published one is "+second.Version+": build it again",
		got.Months[0].Reason)
	skip := req
	skip.SkipStale = true
	got, err = Load(ctx, skip)
	require.NoError(t, err)
	assert.Empty(t, got.Series.Bars, "a stale month's bars are never used")
	inv, err := InventorySeries(ctx, "databento", "ESH2024", "d1", builtAt)
	require.NoError(t, err)
	assert.Equal(t, NeedsAttention, inv.State)
	assert.Contains(t, inv.Reason, "stale: built from h1 version "+first.Version)

	again := buildDaily(t, "ESH2024", builtAt.Add(2*time.Hour))

	assert.Equal(t, daily.Version, again.PreviousVersion)
	assert.NotEqual(t, daily.Version, again.Version)
	got, err = Load(ctx, req)
	require.NoError(t, err)
	assert.Len(t, got.Series.Bars, 2)
	assert.Equal(t, second.Version, got.Data.DerivedFrom.Version)
	assertFromHours(t, req, got.Series.Bars)
}

func TestBuildDaily_AnUnchangedBuildPublishesNothingNew(t *testing.T) {
	storetest.Root(t)
	publishHours(t, "ESH2024", "es", builtAt, sessionHours(t, "ESH2024", tradeDate(time.March, 5)), nil)
	first := buildDaily(t, "ESH2024", builtAt)

	second := buildDaily(t, "ESH2024", builtAt.Add(time.Hour))

	assert.Equal(t, first.Version, second.Version)
	assert.Equal(t, first.Version, second.PreviousVersion)
	require.Len(t, second.Months, 1)
	assert.Equal(t, Unchanged, second.Months[0].Action)
	req := dailyRequest("ESH2024", day(time.March, 1), day(time.April, 1))
	loaded, err := Load(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, loaded.Series.Bars, 1)
	assertFromHours(t, req, loaded.Series.Bars)
}

func TestBuildDaily_Refusals(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()

	_, err := BuildDaily(ctx, "SPY", builtAt)
	assert.ErrorIs(t, err, ErrUnsupportedSeries)
	_, err = BuildDaily(ctx, "ESH2024", builtAt)
	require.ErrorIs(t, err, ErrNotPublished)
	assert.ErrorContains(t, err, "build the h1 series first")

	s := futuresSnapshot("es", "2024-03-15", marchHour(14, 20))
	s.Partitions[0].Interval = "d1"
	_, err = BuildSeries(ctx, s, builtAt)
	assert.ErrorIs(t, err, ErrUnsupportedSeries, "a d1 series is derived")

	// An h1 month that cannot be read.
	publishHours(t, "ESH2024", "es", builtAt, sessionHours(t, "ESH2024", tradeDate(time.March, 5)), nil)
	hourly, err := canonical.Current("databento", "ESH2024", canonical.H1)
	require.NoError(t, err)
	path, err := hourly.Path(canonical.Key{Source: "databento", Symbol: "ESH2024", Interval: canonical.H1, Year: 2024, Month: time.March})
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, path, []byte("not a canonical file\n")))
	_, err = BuildDaily(ctx, "ESH2024", builtAt)
	assert.True(t, errors.Is(err, ErrNotPublished), "%v", err)

	daily, err := canonical.Current("databento", "ESH2024", canonical.D1)
	require.NoError(t, err)
	assert.Empty(t, daily.Version, "nothing was written")
}

func TestMergeBars(t *testing.T) {
	bar := func(at time.Time, o, h, l, c int, volume int64) marketdata.Bar {
		return marketdata.Bar{Instrument: "ESH2024", Time: at, AvailableAt: at.Add(time.Hour), Volume: volume,
			Trade: marketdata.OHLC{Open: esPrice(o), High: esPrice(h), Low: esPrice(l), Close: esPrice(c)}}
	}
	// A run across two trade dates: it knows nothing of them.
	run := []marketdata.Bar{
		bar(utc(2024, 3, 5, 21), 100, 110, 95, 105, 3),
		bar(utc(2024, 3, 5, 23), 106, 120, 104, 108, 4),
		bar(utc(2024, 3, 6, 0), 108, 109, 90, 99, 5),
	}

	got, err := mergeBars(run)

	require.NoError(t, err)
	want := bar(utc(2024, 3, 5, 21), 100, 120, 90, 99, 12)
	want.AvailableAt = utc(2024, 3, 6, 1)
	assert.Equal(t, want, got)

	_, err = mergeBars(nil)
	assert.Error(t, err)
	run[0].Volume = math.MaxInt64
	_, err = mergeBars(run)
	assert.ErrorIs(t, err, marketdata.ErrInvalidBar)
}
