package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader"
	"github.com/rustyeddy/trader/examples/emax/emax"
	"github.com/rustyeddy/trader/internal/id"
	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/results"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quote is a raw hourly candle of the instrument at the given bid close with a
// spread of two ticks, so its mid is a whole tick (an odd spread has a half-tick
// mid).
func quote(t time.Time, bid string, spreadTicks int64) oanda.Record {
	b := num.MustParsePrice(bid)
	tick := num.MustParsePrice("0.00001")
	a := b
	for range spreadTicks {
		var err error
		a, err = a.Add(tick)
		if err != nil {
			panic(err)
		}
	}
	hi, lo := num.MustParsePrice("0.00100"), num.MustParsePrice("0.00100")
	bh, _ := b.Add(hi)
	bl, _ := b.Sub(lo)
	ah, _ := a.Add(hi)
	al, _ := a.Sub(lo)
	return oanda.Record{Time: t, BidOpen: b, BidHigh: bh, BidLow: bl, BidClose: b,
		AskOpen: a, AskHigh: ah, AskLow: al, AskClose: a, Volume: 100, Complete: true}
}

// month puts one raw month of hourly quotes for the instrument in the store: the
// bids follow the given points (ticks above the base, in ticks), two ticks of spread.
func month(t *testing.T, instrument string, m time.Month, base int64, points ...int64) {
	t.Helper()
	monthSpread(t, instrument, m, base, 2, points...)
}

// monthSpread is month with the spread given in ticks: an odd one makes the mid a
// half tick, which is how real quotes usually look.
func monthSpread(t *testing.T, instrument string, m time.Month, base, spreadTicks int64, points ...int64) {
	t.Helper()
	var rows []oanda.Record
	for h, p := range points {
		v := base + p
		rows = append(rows, quote(utc(2024, m, 2, h), fmt.Sprintf("%d.%05d", v/100000, v%100000), spreadTicks))
	}
	putRaw(t, instrument, 2024, m, rows...)
}

// continuousMonth is month with every bar after the first opening at the close
// before it, so a market entry fills within its price bound.
func continuousMonth(t *testing.T, instrument string, m time.Month, base int64, points ...int64) {
	t.Helper()
	var rows []oanda.Record
	for h, p := range points {
		v := base + p
		r := quote(utc(2024, m, 2, h), fmt.Sprintf("%d.%05d", v/100000, v%100000), 2)
		if h > 0 {
			prev := rows[h-1]
			r.BidOpen, r.AskOpen = prev.BidClose, prev.AskClose
			r.BidHigh, r.AskHigh = num.Max(r.BidHigh, prev.BidHigh), num.Max(r.AskHigh, prev.AskHigh)
			r.BidLow, r.AskLow = num.Min(r.BidLow, prev.BidLow), num.Min(r.AskLow, prev.AskLow)
		}
		rows = append(rows, r)
	}
	putRaw(t, instrument, 2024, m, rows...)
}

var wave = []int64{0, 0, 0, 0, 500, 1000, 1500, 1000, 500, 0, -500, -1000}

// backtestReq is a request for January 2024, journaled under a temporary results root.
func backtestReq(t *testing.T, instruments ...string) BacktestRequest {
	t.Helper()
	return BacktestRequest{Instruments: instruments, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0), ResultsRoot: t.TempDir()}
}

func buildCanonical(t *testing.T, req BuildRequest) {
	t.Helper()
	_, err := run(t, req)
	require.NoError(t, err)
}

func TestRunBacktest_LoadsTwoInstrumentsFromCanonicalStorageAndRunsThem(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	month(t, "GBPUSD", time.January, 125000, wave...)
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))

	res, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURUSD", "GBPUSD"))

	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), "oanda EURUSD,GBPUSD h1 [2024-01-01T00:00:00Z, 2024-02-01T00:00:00Z): 24 bars")
	assert.Contains(t, out.String(), "orders: submitted")
	assert.NotContains(t, out.String(), "submitted 0,", "the crossovers produced orders on the shared account")
}

func TestRunBacktest_ARangeIsCutByOpeningTime(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")
	req.From, req.To = utc(2024, 1, 2, 2), utc(2024, 1, 2, 8) // opening times 02:00 to 07:00

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), ": 6 bars")
}

func TestRunBacktest_AMissingMonthFailsUnlessAllowed(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")
	req.To = utc(2024, 3, 1, 0) // February has no data

	res, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrNotLoadable)
	if res != nil { // a run that failed after it was made comes back with its RunID, never a result
		assert.Nil(t, res.Result)
	}
	for _, want := range []string{"oanda EURUSD h1", "2024-02 missing"} {
		assert.Contains(t, err.Error(), want, "the error names source, instrument, interval and the month")
	}
	req.AllowMissing = true
	res, err = RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	assert.NotNil(t, res)
}

func TestRunBacktest_ABadMonthFailsUnlessAllowedAndNothingRunsWhenOneInstrumentFails(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	// GBPUSD's raw month has a candle still forming: a bad record.
	rows := []oanda.Record{quote(utc(2024, 1, 2, 0), "1.25000", 2), quote(utc(2024, 1, 2, 1), "1.25000", 2)}
	rows[1].Complete = false
	putRaw(t, "GBPUSD", 2024, time.January, rows...)
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))

	res, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURUSD", "GBPUSD"))

	require.ErrorIs(t, err, ErrNotLoadable)
	if res != nil { // a run that failed after it was made comes back with its RunID, never a result
		assert.Nil(t, res.Result)
	}
	assert.Contains(t, err.Error(), "GBPUSD")
	assert.Contains(t, err.Error(), "2024-01 bad")
	assert.NotContains(t, err.Error(), "EURUSD: ", "the instrument that loaded is not blamed")

	req := backtestReq(t, "EURUSD", "GBPUSD")
	req.AllowBad = true
	res, err = RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	assert.NotNil(t, res)
}

func TestRunBacktest_RefusesWhatCannotBeRun(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	reversed := backtestReq(t, "EURUSD")
	reversed.From, reversed.To = reversed.To, reversed.From
	otherSource := backtestReq(t, "EURUSD")
	otherSource.Source = "alpaca"
	noInstrument := backtestReq(t)
	badInterval := backtestReq(t, "EURUSD")
	badInterval.Interval = "w1"
	nothing := backtestReq(t, "EURUSD")
	nothing.From, nothing.To = utc(2024, 1, 20, 0), utc(2024, 1, 21, 0) // the month loads, no bar opens in it
	for name, tc := range map[string]struct {
		req  BacktestRequest
		want string
	}{
		"reversed range": {reversed, "--to must be after --from"},
		"other source":   {otherSource, `source "alpaca" is not supported`},
		"no instrument":  {noInstrument, "no instrument"},
		"bad interval":   {badInterval, "w1"},
		"no bars":        {nothing, "no bars in the range"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := RunBacktest(context.Background(), nil, tc.req)

			require.Error(t, err)
			if res != nil { // a run that failed after it was made comes back with its RunID, never a result
				assert.Nil(t, res.Result)
			}
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestRunBacktest_AnInstrumentTheEngineHasNoMarketForIsRefusedByTheEngine(t *testing.T) {
	storetest.Root(t)
	month(t, "EURJPY", time.January, 14000000, wave...)
	buildCanonical(t, janToMar("EURJPY"))

	res, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURJPY"))

	require.Error(t, err)
	if res != nil { // a run that failed after it was made comes back with its RunID, never a result
		assert.Nil(t, res.Result)
	}
	assert.Contains(t, err.Error(), "EURJPY")
	assert.Contains(t, err.Error(), "oanda EURJPY h1")
}

func TestRunBacktest_ACancelledContextStopsTheRun(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := RunBacktest(ctx, nil, backtestReq(t, "EURUSD"))

	require.ErrorIs(t, err, context.Canceled)
}

// The review of #668: realistic quotes, a one-tick spread and so a half-tick mid,
// go from raw through BuildCanonical and LoadSeries to RunBacktest. The canonical
// mid stays as the file has it, and so it reaches the engine (#750).
func TestRunBacktest_ARealisticOneTickSpreadRunsAndKeepsTheHalfTickMid(t *testing.T) {
	storetest.Root(t)
	monthSpread(t, "EURUSD", time.January, 110000, 1, wave...)
	monthSpread(t, "GBPUSD", time.January, 125000, 1, wave...)
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))
	loaded, err := LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)})
	require.NoError(t, err)
	onTick, err := loaded[0].Series.Bars[0].Mid.Close.DivisibleBy(num.MustParsePrice("0.00001"))
	require.NoError(t, err)
	require.False(t, onTick, "the canonical mid sits between two ticks: %s", loaded[0].Series.Bars[0].Mid.Close)

	res, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURUSD", "GBPUSD"))

	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), ": 24 bars")
	assert.NotContains(t, out.String(), "submitted 0,", "orders were placed")
	assert.NotContains(t, out.String(), "rejected 1", "none was refused for its price")
	reloaded, err := LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)})
	require.NoError(t, err)
	assert.Equal(t, loaded[0].Series.Bars[0].Mid, reloaded[0].Series.Bars[0].Mid, "the canonical data is as it was")
}

// February is traded and has only two bars: too few for the long EMA. The bars of
// January, the month before, prefill it when they can be loaded.
func TestRunBacktest_TheMonthBeforeTheRangePrefillsTheIndicators(t *testing.T) {
	febReq := func() BacktestRequest {
		r := backtestReq(t, "EURUSD")
		r.From, r.To = utc(2024, 2, 1, 0), utc(2024, 3, 1, 0)
		return r
	}
	summary := func(t *testing.T, req BacktestRequest) string {
		t.Helper()
		res, err := RunBacktest(context.Background(), nil, req)
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, res.Write(&out))
		return out.String()
	}

	t.Run("January available", func(t *testing.T) {
		storetest.Root(t)
		month(t, "EURUSD", time.January, 110000, wave...)
		month(t, "EURUSD", time.February, 110000, 0, 500)
		buildCanonical(t, janToMar("EURUSD"))

		out := summary(t, febReq())

		assert.Contains(t, out, ": 2 bars", "only February's bars are counted")
		assert.NotContains(t, out, "submitted 0,", "the EMAs were seeded by January")
	})
	t.Run("January missing: no warm-up, the run still goes", func(t *testing.T) {
		storetest.Root(t)
		month(t, "EURUSD", time.February, 110000, 0, 500)
		buildCanonical(t, janToMar("EURUSD"))

		out := summary(t, febReq())

		assert.Contains(t, out, ": 2 bars")
		assert.Contains(t, out, "submitted 0,", "cold, two bars are too few")
	})
	t.Run("January has bad records: it is not used as a warm-up", func(t *testing.T) {
		storetest.Root(t)
		rows := []oanda.Record{quote(utc(2024, 1, 2, 0), "1.10000", 2), quote(utc(2024, 1, 2, 1), "1.10000", 2),
			quote(utc(2024, 1, 2, 2), "1.10500", 2), quote(utc(2024, 1, 2, 3), "1.11000", 2)}
		rows[3].Complete = false // a candle still forming: a bad record
		putRaw(t, "EURUSD", 2024, time.January, rows...)
		month(t, "EURUSD", time.February, 110000, 0, 500)
		buildCanonical(t, janToMar("EURUSD"))

		out := summary(t, febReq())

		assert.Contains(t, out, ": 2 bars")
		assert.Contains(t, out, "submitted 0,", "the bad month is skipped, not trusted")
	})
}

func TestRunBacktest_AnInteriorGapTheCalendarDoesNotExplainFailsUnlessAllowed(t *testing.T) {
	storetest.Root(t)
	var rows []oanda.Record
	for _, h := range []int{0, 1, 2, 3, 8, 9} { // 04:00 to 07:00 are missing
		rows = append(rows, quote(utc(2024, time.January, 9, h), "1.10000", 2))
	}
	putRaw(t, "EURUSD", 2024, time.January, rows...)
	buildCanonical(t, janToMar("EURUSD"))

	res, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURUSD"))

	require.ErrorIs(t, err, ErrNotLoadable)
	if res != nil {
		assert.Nil(t, res.Result, "nothing is replayed over a hole")
	}
	assert.Contains(t, err.Error(), "gap unexplained 2024-01-09T04:00Z 2024-01-09T08:00Z, 4 bars")
	req := backtestReq(t, "EURUSD")
	req.AllowMissing = true
	res, err = RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	assert.NotNil(t, res)
}

// A run, as a client such as Investor reads it: two files, nothing else.
type runFiles struct {
	rec    map[string]any
	events []map[string]any
}

func readRunDir(t *testing.T, dir string) runFiles {
	t.Helper()
	var r runFiles
	data, err := os.ReadFile(filepath.Join(dir, results.RunFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &r.rec))
	f, err := os.Open(filepath.Join(dir, results.EventsFile))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &e), sc.Text())
		r.events = append(r.events, e)
	}
	require.NoError(t, sc.Err())
	return r
}

// onlyRun is the one run directory under root.
func onlyRun(t *testing.T, root string) string {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	_, err = id.ParseRunID(entries[0].Name())
	require.NoError(t, err, "a run directory is named by its RunID")
	return filepath.Join(root, entries[0].Name())
}

func TestRunBacktest_JournalsTheRunInADirectoryNamedByItsRunID(t *testing.T) {
	storetest.Root(t)
	continuousMonth(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")

	res, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)

	assert.Equal(t, onlyRun(t, req.ResultsRoot), res.Dir)
	assert.Equal(t, filepath.Base(res.Dir), res.RunID.String())

	// From here on only the files are read: no trader object.
	run := readRunDir(t, res.Dir)
	assert.Equal(t, res.RunID.String(), run.rec["run_id"])
	assert.Equal(t, "backtest", run.rec["kind"])
	assert.Equal(t, map[string]any{"name": "emax", "transport": "in-process"}, run.rec["strategy"])
	assert.Equal(t, "oanda", run.rec["source"])
	assert.Equal(t, "h1", run.rec["interval"])
	assert.Equal(t, []any{"EURUSD"}, run.rec["instruments"])
	assert.Equal(t, "2024-01-01T00:00:00Z", run.rec["from"])
	assert.Equal(t, "2024-02-01T00:00:00Z", run.rec["to"])
	assert.Equal(t, "completed", run.rec["status"])
	assert.NotContains(t, run.rec, "error")
	started, err := time.Parse(time.RFC3339Nano, run.rec["started_at"].(string))
	require.NoError(t, err)
	ended, err := time.Parse(time.RFC3339Nano, run.rec["ended_at"].(string))
	require.NoError(t, err)
	assert.False(t, ended.Before(started))
	runStarted, err := res.RunID.Time()
	require.NoError(t, err)
	assert.WithinDuration(t, started, runStarted, time.Second, "the RunID carries the time the run began")

	// An opening request, its admission, its fill, and a closing fill.
	byOrder := map[float64][]map[string]any{}
	for i, e := range run.events {
		assert.EqualValues(t, i+1, e["seq"])
		byOrder[e["order"].(float64)] = append(byOrder[e["order"].(float64)], e)
	}
	open := byOrder[1]
	require.GreaterOrEqual(t, len(open), 4)
	for i, want := range []string{"requested", "sized", "submitted", "filled"} {
		assert.Equal(t, want, open[i]["state"])
	}
	assert.Equal(t, "open", open[0]["action"])
	assert.Equal(t, "EURUSD", open[0]["instrument"])
	assert.Equal(t, "strategy", open[0]["cause"])
	assert.NotEmpty(t, open[0]["stop_loss"], "the stop the strategy asked for")
	assert.NotEmpty(t, open[1]["units"], "the size the account chose")
	assert.NotEmpty(t, open[3]["fill_price"])

	var closed bool
	for _, e := range run.events {
		if e["state"] == "filled" && e["action"] == "close" {
			closed = true
		}
	}
	assert.True(t, closed, "a closing fill, by the strategy or the broker's stop")

	// The record's result is the engine's summary, and agrees with the journal: an
	// order is submitted once, and no run here amends a stop or trails one.
	result := run.rec["result"].(map[string]any)
	assert.Equal(t, "emax", result["strategy"])
	settings := result["settings"].(map[string]any)
	assert.Equal(t, run.rec["settings"], result["settings"], "the snapshot from the start is the summary's")
	assert.Equal(t, "default", settings["margin_policy"])
	assert.Equal(t, "0.01", settings["risk_per_trade"], "run.json says what sized the orders")
	assert.Equal(t, "0.5", settings["margin_closeout_level"])
	assert.Equal(t, map[string]any{"amount": "50000000", "currency": "USD"}, settings["max_order_notional"])
	assert.Len(t, settings["instruments"], 7, "every market in the catalog: AUDUSD, EURUSD, GBPUSD, NZDUSD, USDCAD, USDCHF, USDJPY")
	var submitted float64
	for _, e := range run.events {
		if e["state"] == "submitted" {
			submitted++
		}
	}
	assert.Equal(t, result["orders"].(map[string]any)["submitted"], submitted,
		"every order the engine counts as submitted has one submitted line")
}

// assertSettings checks a run's record holds the engine's settings.
func assertSettings(t *testing.T, run runFiles) {
	t.Helper()
	settings, err := trader.RunSettings()
	require.NoError(t, err)
	settings.Source = SourceOANDA
	data, err := json.Marshal(settings)
	require.NoError(t, err)
	got, err := json.Marshal(run.rec["settings"])
	require.NoError(t, err)
	assert.JSONEq(t, string(data), string(got))
}

func TestRunBacktest_ARunThatFailsIsStillJournaledAsFailed(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")
	req.To = utc(2024, 3, 1, 0) // February was never built

	res, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrNotLoadable)
	if res != nil { // a run that failed after it was made comes back with its RunID, never a result
		assert.Nil(t, res.Result)
	}
	dir := onlyRun(t, req.ResultsRoot)
	assert.ErrorContains(t, err, dir, "the error says where the run is")
	run := readRunDir(t, dir)
	assert.Equal(t, "failed", run.rec["status"])
	assert.Contains(t, run.rec["error"], "EURUSD")
	assert.NotContains(t, run.rec, "result")
	assertSettings(t, run)
	assert.Equal(t, "backtest", run.rec["kind"])
	assert.NotEmpty(t, run.rec["ended_at"])
	assert.Empty(t, run.events, "it never got as far as an order")
}

func TestRunBacktest_ARequestTheEngineRefusesIsAFailedRunToo(t *testing.T) {
	storetest.Root(t)
	req := backtestReq(t)
	req.Interval = "m5"

	_, err := RunBacktest(context.Background(), nil, req)

	require.Error(t, err)
	run := readRunDir(t, onlyRun(t, req.ResultsRoot))
	assert.Equal(t, "failed", run.rec["status"])
	assert.NotEmpty(t, run.rec["error"])
	assertSettings(t, run)
}

func TestRunBacktest_ACancelledRunIsJournaledAsCancelled(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := RunBacktest(ctx, nil, req)

	require.ErrorIs(t, err, context.Canceled)
	run := readRunDir(t, onlyRun(t, req.ResultsRoot))
	assert.Equal(t, "cancelled", run.rec["status"])
	assertSettings(t, run)
}

// run.json names the caller's version however the run ends, and "unknown" when
// the caller does not say.
func TestRunBacktest_RecordsTheCallersVersion(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for name, tc := range map[string]struct {
		ctx           context.Context
		to            time.Time
		version, want string
		status        string
	}{
		"completed":  {context.Background(), utc(2024, 2, 1, 0), "v1.2.3", "v1.2.3", results.Completed},
		"failed":     {context.Background(), utc(2024, 3, 1, 0), "v1.2.3", "v1.2.3", results.Failed}, // February is missing
		"cancelled":  {cancelled, utc(2024, 2, 1, 0), "v1.2.3", "v1.2.3", results.Cancelled},
		"no version": {context.Background(), utc(2024, 2, 1, 0), "", "unknown", results.Completed},
	} {
		t.Run(name, func(t *testing.T) {
			req := backtestReq(t, "EURUSD")
			req.To, req.Version = tc.to, tc.version

			_, err := RunBacktest(tc.ctx, nil, req)

			assert.Equal(t, tc.status == results.Completed, err == nil, "%v", err)
			run := readRunDir(t, onlyRun(t, req.ResultsRoot))
			assert.Equal(t, tc.status, run.rec["status"])
			assert.Equal(t, tc.want, run.rec["trader_version"])
		})
	}

	t.Run("a strategy client's run", func(t *testing.T) {
		req := backtestReq(t, "EURUSD")
		req.Version = "v1.2.3"
		onBars, warm := emaxClient(t, 0)

		got := runForClient(t, req, onBars, warm)

		require.NoError(t, got.runErr)
		require.NoError(t, got.clientErr)
		assert.Equal(t, "v1.2.3", readRunDir(t, got.run.Dir).rec["trader_version"])
	})
}

func TestRunBacktest_NothingRunsWithoutSomewhereToRecordIt(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))

	t.Run("no results root", func(t *testing.T) {
		req := backtestReq(t, "EURUSD")
		req.ResultsRoot = ""
		_, err := RunBacktest(context.Background(), nil, req)
		assert.ErrorContains(t, err, "no results root")
	})
	t.Run("a root that cannot be made", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
		req := backtestReq(t, "EURUSD")
		req.ResultsRoot = file
		_, err := RunBacktest(context.Background(), nil, req)
		assert.ErrorContains(t, err, "results root")
	})
	t.Run("a research policy that cannot be resolved is refused before a run exists", func(t *testing.T) {
		req := backtestReq(t, "EURUSD")
		req.Policy = PolicySelection{Name: "nope"}
		run, err := RunBacktest(context.Background(), nil, req)
		assert.Nil(t, run)
		require.ErrorIs(t, err, trader.ErrPolicy)
		entries, rerr := os.ReadDir(req.ResultsRoot)
		require.NoError(t, rerr)
		assert.Empty(t, entries, "no run, so no directory")
	})
	t.Run("an unsupported source is refused before a run exists", func(t *testing.T) {
		// stooq is now a source a backtest can trade (#736); these are not
		// sources Trader can backtest, or not spelled as Trader spells them.
		for _, source := range []string{"alpaca", "nosuch", "OANDA", " oanda", "Stooq"} {
			req := backtestReq(t, "EURUSD")
			req.Source = source
			run, err := RunBacktest(context.Background(), nil, req)
			assert.Nil(t, run, source)
			assert.ErrorContains(t, err, fmt.Sprintf("source %q is not supported (supported: oanda, stooq, composite)", source))
			entries, rerr := os.ReadDir(req.ResultsRoot)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "no run, so no directory: %q", source)
		}
	})
}

func TestBacktestSource(t *testing.T) {
	for in, want := range map[string]string{"": SourceOANDA, SourceOANDA: SourceOANDA, SourceStooq: SourceStooq, SourceComposite: SourceComposite} {
		got, err := backtestSource(in, []string{"EURUSD"}, "h1")
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"alpaca", "Oanda", "Stooq"} {
		_, err := backtestSource(in, []string{"EURUSD"}, "h1")
		assert.EqualError(t, err, fmt.Sprintf("source %q is not supported (supported: oanda, stooq, composite)", in))
	}
}

// An omitted source is the instruments' default (#821): composite for a US fund,
// OANDA for a pair; a pair and an equity have none.
func TestBacktestSource_AnOmittedSourceIsTheInstrumentsDefault(t *testing.T) {
	for _, tc := range []struct {
		instruments []string
		want        string
	}{{[]string{"SPY"}, SourceComposite}, {[]string{"QQQ"}, SourceComposite}, {[]string{"EURUSD", "USDJPY"}, SourceOANDA}} {
		got, err := backtestSource("", tc.instruments, "d1")
		require.NoError(t, err, tc.instruments)
		assert.Equal(t, tc.want, got, tc.instruments)
	}
	_, err := backtestSource("", []string{"EURUSD", "SPY"}, "d1")
	assert.EqualError(t, err, "no one default source for EURUSD,SPY: EURUSD reads from oanda and SPY from composite; name a source")
}

// A request that names oanda is the request that names no source: the same
// trading, and both record the resolved source in run.json and in the settings of
// the record and of the summary.
func TestRunBacktest_AnOmittedSourceIsOANDAAndTheResolvedSourceIsRecorded(t *testing.T) {
	storetest.Root(t)
	continuousMonth(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	runs := map[string]runFiles{}
	for name, source := range map[string]string{"omitted": "", "explicit": SourceOANDA} {
		req := backtestReq(t, "EURUSD")
		req.Source = source

		res, err := RunBacktest(context.Background(), nil, req)
		require.NoError(t, err, name)

		assert.Equal(t, SourceOANDA, res.Summary().Settings.Source, name)
		run := readRunDir(t, res.Dir)
		assert.Equal(t, SourceOANDA, run.rec["source"], name)
		assert.Equal(t, SourceOANDA, run.rec["settings"].(map[string]any)["source"], name)
		assert.Equal(t, SourceOANDA, run.rec["result"].(map[string]any)["settings"].(map[string]any)["source"], name)
		runs[name] = run
	}
	assert.Equal(t, runs["omitted"].events, runs["explicit"].events, "the same journal")
	assert.Equal(t, runs["omitted"].rec["result"], runs["explicit"].rec["result"], "the same summary")
}

func TestRunBacktest_EveryRunGetsItsOwnDirectory(t *testing.T) {
	storetest.Root(t)
	month(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")

	first, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	second, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)

	assert.NotEqual(t, first.Dir, second.Dir)
	assert.Less(t, first.RunID.String(), second.RunID.String(), "later runs sort later")
	a, b := readRunDir(t, first.Dir), readRunDir(t, second.Dir)
	assert.Equal(t, a.events, b.events, "the same run writes the same journal; only run.json carries a run's own identity")
}

// walkPoints is a seeded walk in ticks above a base, hour by hour, for a month of
// quotes with many crossovers.
func walkPoints(seed uint64, hours int) []int64 {
	rng := rand.New(rand.NewPCG(seed, seed*7+1))
	points := make([]int64, hours)
	var p int64
	for i := range points {
		p += rng.Int64N(301) - 150
		points[i] = p
	}
	return points
}

// emaxClient is examples/emax as a strategy client's two functions, through the
// public SDK only. If failAfter is positive it gives up on that group, as a
// crashing process would.
func emaxClient(t *testing.T, failAfter int) (onBars func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error), warm func([]marketdata.Bar)) {
	t.Helper()
	s, err := emax.New(emax.Config{Short: 2, Long: 4, StopPct: num.MustParseRate("0.01"), Tick: num.MustParsePrice("0.00001")})
	require.NoError(t, err)
	groups := 0
	return func(bars []marketdata.Bar, events []strategy.Event) ([]strategy.Order, error) {
		groups++
		if failAfter > 0 && groups > failAfter {
			return nil, errors.New("strategy crashed")
		}
		return s.OnBars(bars, events)
	}, s.Warm
}

// clientRun is one backtest asked for by a client: what Trader's service made of
// it, and what the client was told.
type clientRun struct {
	run       *BacktestRun // the service's side
	runErr    error
	result    *strategy.Result // the client's side
	clientErr error
	client    string // the client's address, as Trader saw it
}

// runForClient serves req to a client the way trader serve does: a strategy
// listener accepts the client's strategy.Run and its handler runs RunBacktest with
// the session as the strategy. The client trades with onBars and warm; more are further
// options of its Run.
func runForClient(t *testing.T, req BacktestRequest, onBars func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error), warm func([]marketdata.Bar), more ...strategy.Option) clientRun {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	var out clientRun
	handled := make(chan struct{})
	go func() {
		served <- strategy.ServeRuns(ctx, ln, func(ctx context.Context, asked strategy.RunRequest, s *strategy.Session) (strategy.Result, error) {
			defer close(handled)
			req.Remote, req.RemoteAddr, req.OnStart = s.Client, s.Remote, s.Accept
			req.RemoteGaps = asked.Gaps
			out.client = s.Remote
			out.run, out.runErr = RunBacktest(ctx, nil, req)
			if out.run == nil {
				return strategy.Result{}, out.runErr
			}
			res := strategy.Result{RunID: out.run.RunID.String(), Status: out.run.Status}
			if out.runErr != nil {
				res.Error = out.runErr.Error()
				return res, nil
			}
			summary, err := json.Marshal(out.run.Summary())
			res.Summary = summary
			return res, err
		})
	}()
	out.result, out.clientErr = strategy.Run(context.Background(), ln.Addr().String(),
		strategy.RunRequest{Instruments: req.Instruments, Interval: req.Interval, From: req.From, To: req.To},
		onBars, append(more, strategy.WithWarmup(warm))...)
	select {
	case <-handled:
	case <-time.After(10 * time.Second):
		t.Fatal("the run handler did not finish")
	}
	cancel()
	require.NoError(t, <-served)
	return out
}

// A real month, built into canonical bars through the store, then run with the
// built-in EMAX and with the EMAX example as a client that asked for the run, from
// the same data and settings, journaled each.
func TestRunBacktest_RemoteEMAXMatchesTheBuiltInEMAX(t *testing.T) {
	storetest.Root(t)
	// An odd spread gives half-tick mids, which the engine rounds: the parity holds
	// through that too.
	monthSpread(t, "EURUSD", time.January, 110000, 3, walkPoints(1, 600)...)
	monthSpread(t, "GBPUSD", time.January, 125000, 3, walkPoints(2, 600)...)
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))
	builtinReq := backtestReq(t, "EURUSD", "GBPUSD")
	builtin, err := RunBacktest(context.Background(), nil, builtinReq)
	require.NoError(t, err)

	onBars, warm := emaxClient(t, 0)
	got := runForClient(t, backtestReq(t, "EURUSD", "GBPUSD"), onBars, warm)
	require.NoError(t, got.runErr)
	require.NoError(t, got.clientErr, "the client ends on the run's result")

	b, r := readRunDir(t, builtin.Dir), readRunDir(t, got.run.Dir)

	// What names the run or its strategy, or reads the wall clock, may differ. Nothing else.
	assert.Equal(t, map[string]any{"name": "emax", "transport": "in-process"}, b.rec["strategy"])
	assert.Equal(t, map[string]any{"name": "remote", "transport": "tcp", "addr": got.client}, r.rec["strategy"])
	for _, rec := range []map[string]any{b.rec, r.rec} {
		delete(rec, "run_id")
		delete(rec, "strategy")
		delete(rec, "started_at")
		delete(rec, "ended_at")
		delete(rec["result"].(map[string]any), "strategy")
	}
	assert.Equal(t, b.rec, r.rec, "status, instruments, range and the engine's result: orders, trades, balance, equity, open positions")
	assert.Equal(t, "completed", b.rec["status"])
	assert.Equal(t, b.events, r.events, "every order, fill and protective exit, in order, to the price")
	require.Greater(t, len(b.events), 100, "a real comparison, not an empty one")
	assert.Positive(t, b.rec["result"].(map[string]any)["trades"])

	// The client was told the RunID before anything else, and the result is the summary.
	assert.Equal(t, got.run.RunID.String(), got.result.RunID)
	assert.Equal(t, strategy.StatusCompleted, got.result.Status)
	var summary map[string]any
	require.NoError(t, json.Unmarshal(got.result.Summary, &summary))
	assert.Equal(t, r.rec["result"].(map[string]any)["balance"], summary["balance"], "the result is the summary run.json holds")
	require.NotEmpty(t, summary["settings"])
	assert.Equal(t, r.rec["result"].(map[string]any)["settings"], summary["settings"])
}

// January is the month before From, so the built-in EMAX is warmed by it and the
// client is sent it as warm-up: the comparison covers a normal historical run. It
// is not vacuous: the same February without January trades differently.
func TestRunBacktest_RemoteEMAXMatchesTheBuiltInEMAXWhenTheMonthBeforeIsWarmup(t *testing.T) {
	febReq := func() BacktestRequest {
		r := backtestReq(t, "EURUSD", "GBPUSD")
		r.From, r.To = utc(2024, 2, 1, 0), utc(2024, 3, 1, 0)
		return r
	}
	storetest.Root(t)
	for _, m := range []time.Month{time.January, time.February} {
		monthSpread(t, "EURUSD", m, 110000, 3, walkPoints(uint64(m), 600)...)
		monthSpread(t, "GBPUSD", m, 125000, 3, walkPoints(uint64(m)+10, 600)...)
	}
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))
	builtin, err := RunBacktest(context.Background(), nil, febReq())
	require.NoError(t, err)

	onBars, warm := emaxClient(t, 0)
	got := runForClient(t, febReq(), onBars, warm)
	require.NoError(t, got.runErr)
	require.NoError(t, got.clientErr)

	b, r := readRunDir(t, builtin.Dir), readRunDir(t, got.run.Dir)
	assert.Equal(t, b.events, r.events, "every order, fill and exit, to the price")
	assert.Equal(t, b.rec["result"].(map[string]any)["balance"], r.rec["result"].(map[string]any)["balance"])
	assert.Equal(t, b.rec["result"].(map[string]any)["open"], r.rec["result"].(map[string]any)["open"])
	require.Greater(t, len(b.events), 100)

	// Without January the built-in run is cold, and it trades differently: the
	// warm-up is what the client was compared on.
	storetest.Root(t)
	monthSpread(t, "EURUSD", time.February, 110000, 3, walkPoints(uint64(time.February), 600)...)
	monthSpread(t, "GBPUSD", time.February, 125000, 3, walkPoints(uint64(time.February)+10, 600)...)
	buildCanonical(t, janToMar("EURUSD", "GBPUSD"))
	cold, err := RunBacktest(context.Background(), nil, febReq())
	require.NoError(t, err)
	assert.NotEqual(t, b.events, readRunDir(t, cold.Dir).events)
}

func TestRunBacktest_ARemoteRunThatLosesItsClientKeepsTheRunIDAndThePartialJournal(t *testing.T) {
	storetest.Root(t)
	monthSpread(t, "EURUSD", time.January, 110000, 3, walkPoints(1, 600)...)
	buildCanonical(t, janToMar("EURUSD"))
	full, err := RunBacktest(context.Background(), nil, backtestReq(t, "EURUSD"))
	require.NoError(t, err)

	onBars, warm := emaxClient(t, 250) // dies on its 251st group
	req := backtestReq(t, "EURUSD")
	got := runForClient(t, req, onBars, warm)

	require.Error(t, got.runErr)
	require.Error(t, got.clientErr, "the client that crashed is told so by its own error")
	assert.ErrorContains(t, got.runErr, "strategy remote: reading orders", "the failure says it was the client")
	require.NotNil(t, got.run, "the failed run is returned with its RunID")
	assert.Equal(t, results.Failed, got.run.Status)
	assert.Nil(t, got.run.Result)

	run := readRunDir(t, onlyRun(t, req.ResultsRoot))
	assert.Equal(t, got.run.RunID.String(), run.rec["run_id"])
	assert.Equal(t, "failed", run.rec["status"])
	assert.Contains(t, run.rec["error"], "strategy remote: reading orders")
	assert.NotContains(t, run.rec, "result")
	assertSettings(t, run) // it failed while replaying
	assert.Equal(t, map[string]any{"name": "remote", "transport": "tcp", "addr": got.client}, run.rec["strategy"])

	whole := readRunDir(t, full.Dir).events
	require.NotEmpty(t, run.events, "what was recorded before the client died is kept")
	require.Less(t, len(run.events), len(whole), "and the run did not get to the end")
	assert.Equal(t, whole[:len(run.events)], run.events, "the partial journal is the start of the full one: nothing lost, nothing invented")
}

// The RunID goes to the client before any bars, and a run that is then refused by
// the OnStart hook still keeps its directory, its RunID and a failed record.
func TestRunBacktest_OnStartGetsTheRunIDBeforeAnythingIsLoadedAndAFailureKeepsTheRun(t *testing.T) {
	storetest.Root(t) // nothing is built: loading would fail, and must not be reached
	req := backtestReq(t, "EURUSD")
	var got string
	req.OnStart = func(runID string) error {
		got = runID
		return errors.New("the client is gone")
	}

	run, err := RunBacktest(context.Background(), nil, req)

	require.Error(t, err)
	assert.ErrorContains(t, err, "the client is gone")
	require.NotNil(t, run)
	assert.Equal(t, run.RunID.String(), got)
	assert.Equal(t, results.Failed, run.Status)
	rec := readRunDir(t, onlyRun(t, req.ResultsRoot))
	assert.Equal(t, "failed", rec.rec["status"])
	assert.Equal(t, got, rec.rec["run_id"])
	assert.Empty(t, rec.events)
}

// A run that fails while loading is a failed run with a RunID, returned with the error.
func TestRunBacktest_AFailureAfterTheRunWasMadeReturnsTheRun(t *testing.T) {
	storetest.Root(t) // nothing built: the bars cannot be loaded
	req := backtestReq(t, "EURUSD")

	run, err := RunBacktest(context.Background(), nil, req)

	require.Error(t, err)
	require.NotNil(t, run)
	assert.Equal(t, results.Failed, run.Status)
	assert.NotEmpty(t, run.Dir)
	assert.Nil(t, run.Result)
}

// A cancelled run is returned too, with the cancelled status.
func TestRunBacktest_ACancelledRunIsReturnedWithTheCancelledStatus(t *testing.T) {
	storetest.Root(t)
	monthSpread(t, "EURUSD", time.January, 110000, 3, walkPoints(1, 100)...)
	buildCanonical(t, janToMar("EURUSD"))
	ctx, cancel := context.WithCancel(context.Background())
	req := backtestReq(t, "EURUSD")
	req.OnStart = func(string) error { cancel(); return nil }

	run, err := RunBacktest(ctx, nil, req)

	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, run)
	assert.Equal(t, results.Cancelled, run.Status)
}

// A request Trader refuses before a run exists has no RunID and no run.
func TestRunBacktest_ARefusedRequestReturnsNoRun(t *testing.T) {
	storetest.Root(t)
	req := backtestReq(t, "EURUSD")
	req.Source = "alpaca"

	run, err := RunBacktest(context.Background(), nil, req)

	require.Error(t, err)
	assert.Nil(t, run)
}

// The account journal is read as a client reads it, from the files alone: the
// summary's maximum drawdown in run.json equals a replay of account.jsonl, and the
// last line is the account run.json reports.
func TestRunBacktest_AccountJournalReconcilesWithTheRecord(t *testing.T) {
	storetest.Root(t)
	continuousMonth(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")

	res, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)

	var recFile struct {
		Result struct {
			Balance, Equity struct{ Amount string }
			MaxDrawdown     struct {
				Amount     struct{ Amount string }
				Pct        string
				PeakTime   time.Time `json:"peak_time"`
				TroughTime time.Time `json:"trough_time"`
			} `json:"max_drawdown"`
			MaxPercentDrawdown struct {
				Pct        string
				PeakTime   time.Time `json:"peak_time"`
				TroughTime time.Time `json:"trough_time"`
			} `json:"max_percent_drawdown"`
		}
	}
	data, err := os.ReadFile(filepath.Join(res.Dir, results.RunFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &recFile))

	f, err := os.Open(filepath.Join(res.Dir, results.AccountFile))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	type line struct {
		Time    time.Time `json:"time"`
		Kind    string    `json:"kind"`
		Balance struct{ Amount string }
		Equity  struct{ Amount string }
	}
	var lines []line
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var l line
		require.NoError(t, json.Unmarshal(sc.Bytes(), &l), sc.Text())
		lines = append(lines, l)
	}
	require.NoError(t, sc.Err())
	require.Greater(t, len(lines), 1)
	assert.Equal(t, "initial", lines[0].Kind)

	rat := func(s string) *big.Rat {
		r, ok := new(big.Rat).SetString(s)
		require.True(t, ok, s)
		return r
	}
	peak, peakAt := rat(lines[0].Equity.Amount), lines[0].Time
	depth, peakOf, troughAt := new(big.Rat), peakAt, peakAt
	pct, pctPeakOf, pctTroughAt := new(big.Rat), peakAt, peakAt
	for _, l := range lines[1:] {
		e := rat(l.Equity.Amount)
		if e.Cmp(peak) > 0 {
			peak, peakAt = e, l.Time
		}
		d := new(big.Rat).Sub(peak, e)
		if d.Cmp(depth) > 0 {
			depth, peakOf, troughAt = d, peakAt, l.Time
		}
		if p := new(big.Rat).Quo(d, peak); p.Cmp(pct) > 0 {
			pct, pctPeakOf, pctTroughAt = p, peakAt, l.Time
		}
	}
	dd := recFile.Result.MaxDrawdown
	assert.Equal(t, 0, depth.Cmp(rat(dd.Amount.Amount)), "drawdown %s vs run.json %s", depth.FloatString(8), dd.Amount.Amount)
	assert.True(t, peakOf.Equal(dd.PeakTime))
	assert.True(t, troughAt.Equal(dd.TroughTime))
	pctDD := recFile.Result.MaxPercentDrawdown
	percent := new(big.Rat).Mul(pct, big.NewRat(100, 1))
	assert.Equal(t, percent.FloatString(6), rat(pctDD.Pct).FloatString(6))
	assert.True(t, pctPeakOf.Equal(pctDD.PeakTime))
	assert.True(t, pctTroughAt.Equal(pctDD.TroughTime))
	assert.Positive(t, depth.Sign(), "the wave loses money at some point, so the check is not vacuous")
	last := lines[len(lines)-1]
	assert.Equal(t, 0, rat(last.Equity.Amount).Cmp(rat(recFile.Result.Equity.Amount)))
	assert.Equal(t, 0, rat(last.Balance.Amount).Cmp(rat(recFile.Result.Balance.Amount)))
}

// spyMarch is a Stooq SPY history of every session of March 2024 (Good Friday,
// the 29th, is a holiday) whose closes fall, rise and fall again, so EMAX both
// opens a long and is refused a short. skip leaves a session out.
func spyMarch(t *testing.T, skip string) string {
	t.Helper()
	return etfMarch(t, "SPY", skip)
}

// etfMarch is spyMarch's history as symbol's own, under its Stooq ticker.
func etfMarch(t *testing.T, symbol, skip string) string {
	t.Helper()
	closes := []int{500, 498, 496, 494, 492, 495, 499, 503, 507, 511, 509, 505, 501, 497, 493, 490, 488, 486, 485, 484}
	var rows []string
	i := 0
	for d := utc(2024, 3, 1, 0); d.Month() == time.March && i < len(closes); d = d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || d.Day() == 29 {
			continue
		}
		date := d.Format("20060102")
		c := closes[i]
		i++
		if date == skip {
			continue
		}
		rows = append(rows, fmt.Sprintf("%s.US,D,%s,000000,%d.5,%d.9,%d.1,%d,1000,0\r\n", symbol, date, c, c+1, c-1, c))
	}
	in := putStooq(t, strings.Join(rows, ""))
	in.Instrument = symbol
	built, err := BuildStooq(context.Background(), nil, in, nil)
	require.NoError(t, err)
	return built.Fingerprint
}

// The inverse ETFs (#884), QQQ (#886) and the stock NVDA (#892) are backtested on
// their own bars: a long opens and closes, and a short is refused.
func TestRunBacktest_AnETFOpensAndClosesALongOnItsOwnBars(t *testing.T) {
	for _, symbol := range []string{"SH", "PSQ", "QQQ", "NVDA"} {
		t.Run(symbol, func(t *testing.T) {
			storetest.Root(t)
			fingerprint := etfMarch(t, symbol, "")
			req := spyRequest(t)
			req.Instruments = []string{symbol}

			res, err := RunBacktest(context.Background(), nil, req)

			require.NoError(t, err)
			assert.Equal(t, results.Completed, res.Status)
			run := readRunDir(t, res.Dir)
			assert.Equal(t, results.Completed, run.rec["status"])
			data := run.rec["data"].([]any)
			require.Len(t, data, 1)
			used := data[0].(map[string]any)
			assert.Equal(t, symbol, used["instrument"])
			assert.Equal(t, fingerprint, used["snapshot_fingerprint"])
			evidence := "unverified"
			if symbol == "QQQ" {
				evidence = "observed"
			}
			assert.Equal(t, evidence, used["adjustment_evidence"])

			// A fill line names its instrument, action and direction; a close has
			// no direction of its own, so it is tied to its open by open_order.
			var opened, closed, shortsAsked, shortsRefused int
			longs, shorts := map[any]bool{}, map[any]bool{}
			for _, e := range run.events {
				if e["action"] == "open" && e["direction"] == "short" && e["state"] == "requested" {
					shorts[e["order"]] = true
					shortsAsked++
				}
				if shorts[e["order"]] {
					assert.NotEqual(t, "filled", e["state"], "no share is sold short")
					if e["state"] == "rejected" && e["reason"] == "short sale of a share: "+symbol {
						shortsRefused++
					}
				}
				if e["state"] != "filled" {
					continue
				}
				assert.Equal(t, symbol, e["instrument"])
				assert.Equal(t, "trade", e["price_basis"])
				switch {
				case e["action"] == "open" && e["direction"] == "long":
					longs[e["id"]] = true
					opened++
				case e["action"] == "close" && longs[e["open_order"]]:
					closed++
				}
			}
			assert.Positive(t, opened, "a long opens")
			assert.Positive(t, closed, "and closes")
			assert.Positive(t, shortsAsked, "a short is attempted")
			assert.Equal(t, shortsAsked, shortsRefused, "and every short is refused")
		})
	}
}

// A run's record holds its effective policy, so changing the preset afterwards
// changes what the next run records and nothing of the earlier one.
func TestRunBacktest_ChangingAPresetLeavesAnEarlierRunsRecord(t *testing.T) {
	storetest.Root(t)
	spyFebMarch(t, 470)
	preset := func(version, fraction string) trader.PolicyConfig {
		f := num.MustParseRate(fraction)
		return trader.PolicyConfig{Policies: map[string]trader.NamedPolicy{"p": {Version: version,
			PolicySettings: trader.PolicySettings{Sizing: trader.SizingEquityFraction, EquityFraction: &f}}}}
	}
	req := spyRequest(t)
	req.Policies, req.Policy = preset("1", "1"), PolicySelection{Name: "p"}
	first, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)
	before := readRunDir(t, first.Dir).rec

	*req.Policies.Policies["p"].EquityFraction = num.MustParseRate("0.5")
	req.Policies.Policies["p"] = preset("2", "0.5").Policies["p"]
	second, err := RunBacktest(context.Background(), nil, req)
	require.NoError(t, err)

	policyOf := func(settings any) map[string]any {
		return settings.(map[string]any)["policy"].(map[string]any)
	}
	after := readRunDir(t, first.Dir).rec
	assert.Equal(t, before, after)
	for _, settings := range []any{after["settings"], after["result"].(map[string]any)["settings"]} {
		assert.Equal(t, "1", policyOf(settings)["version"])
		assert.Equal(t, "1", policyOf(settings)["equity_fraction"])
	}
	changed := policyOf(readRunDir(t, second.Dir).rec["settings"])
	assert.Equal(t, "2", changed["version"])
	assert.Equal(t, "0.5", changed["equity_fraction"])
}

// spyRequest is a Stooq SPY d1 backtest of March 2024, accepted as research-only.
func spyRequest(t *testing.T) BacktestRequest {
	return BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2024, 3, 1, 0), To: utc(2024, 4, 1, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}
}

var researchOnly = map[string]any{"class": "research-only", "reasons": []any{"adjusted-prices", "no-bid-or-ask", "costs-none"}}

// A Stooq SPY run (ADR-095) trades the trade series, records that it is
// research-only from the start, and records the snapshot its bars came from.
func TestRunBacktest_AStooqSPYRunIsResearchOnlyAndRecordsItsData(t *testing.T) {
	storetest.Root(t)
	fingerprint := spyMarch(t, "")
	req := spyRequest(t)

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	run := readRunDir(t, res.Dir)
	assert.Equal(t, results.Completed, run.rec["status"])
	assert.Equal(t, SourceStooq, run.rec["source"])
	assert.Equal(t, researchOnly, run.rec["evidence"])
	assert.Equal(t, researchOnly, run.rec["result"].(map[string]any)["evidence"])
	data := run.rec["data"].([]any)
	require.Len(t, data, 1)
	spy := data[0].(map[string]any)
	assert.Regexp(t, `^\d{8}T\d{6}\.\d+Z-[0-9a-f]{12}$`, spy["version"], "the published version the bars came from (ADR-098)")
	delete(spy, "version")
	assert.Equal(t, []any{map[string]any{"instrument": "SPY", "price_basis": "trade", "currency": "USD", "volume_unit": "shares",
		"adjustment": "total-return", "adjustment_evidence": "observed", "availability_policy": "us-equity-close-v2",
		"calendar": "us-equity-calendar-v3", "snapshot_fingerprint": fingerprint, "snapshot_as_of": "2026-09-10",
		"bars": float64(20), "first_bar": "2024-03-01T14:30:00Z", "last_bar": "2024-03-28T13:30:00Z", "warmup_bars": float64(0)}}, run.rec["data"])
	instruments := run.rec["settings"].(map[string]any)["instruments"].([]any)
	require.Len(t, instruments, 4)
	assert.True(t, slices.ContainsFunc(instruments, func(i any) bool { return i.(map[string]any)["instrument"] == "SPY" }),
		"SPY's settings are recorded")

	var fills, shorts int
	for _, e := range run.events {
		if e["state"] == "filled" {
			fills++
			assert.Equal(t, "trade", e["price_basis"])
		}
		if e["state"] == "rejected" && e["reason"] == "short sale of a share: SPY" {
			shorts++
		}
	}
	assert.Positive(t, fills, "the long fills")
	assert.Positive(t, shorts, "the short is refused")
	assert.Equal(t, results.Completed, res.Status)
}

// A Stooq run that fails keeps its evidence class: it was recorded as the run began.
func TestRunBacktest_AFailedStooqRunKeepsItsEvidence(t *testing.T) {
	storetest.Root(t)
	spyMarch(t, "20240312") // a session the calendar expects

	res, err := RunBacktest(context.Background(), nil, spyRequest(t))

	require.ErrorIs(t, err, ErrNotLoadable)
	run := readRunDir(t, res.Dir)
	assert.Equal(t, results.Failed, run.rec["status"])
	assert.Equal(t, researchOnly, run.rec["evidence"])
	assert.NotContains(t, run.rec, "data", "nothing loaded")
}

// A Stooq run that does not accept being research-only is refused before a run
// exists; so is a series Stooq does not serve.
func TestRunBacktest_AStooqRunMustBeAcceptedAsResearchOnly(t *testing.T) {
	storetest.Root(t)
	spyMarch(t, "")
	req := spyRequest(t)
	req.ResearchOnly = false

	run, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, err, trader.ErrResearchOnly)
	assert.Nil(t, run)
	entries, rerr := os.ReadDir(req.ResultsRoot)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "no run, so no directory")

	req = spyRequest(t)
	req.Interval = "h1"
	_, err = RunBacktest(context.Background(), nil, req)
	require.ErrorContains(t, err, `stooq has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1`)
}

// An OANDA run records no evidence class and no data object, as before.
func TestRunBacktest_AnOANDARunHasNoEvidenceOrData(t *testing.T) {
	storetest.Root(t)
	continuousMonth(t, "EURUSD", time.January, 110000, wave...)
	buildCanonical(t, janToMar("EURUSD"))
	req := backtestReq(t, "EURUSD")
	req.ResearchOnly = true // accepting it changes nothing

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	run := readRunDir(t, res.Dir)
	assert.NotContains(t, run.rec, "evidence")
	assert.NotContains(t, run.rec, "data")
	assert.NotContains(t, run.rec["result"], "evidence")
}

// spyFebMarch is a Stooq SPY history of every session of February and March 2024
// (Presidents' Day, 19 February, and Good Friday are holidays): February's closes
// start at feb, March's are spyMarch's. It returns the snapshot's fingerprint.
func spyFebMarch(t *testing.T, feb int) string {
	t.Helper()
	closes := []int{500, 498, 496, 494, 492, 495, 499, 503, 507, 511, 509, 505, 501, 497, 493, 490, 488, 486, 485, 484}
	var rows []string
	for d := utc(2024, 2, 1, 0); d.Month() == time.February; d = d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || d.Day() == 19 {
			continue
		}
		c := feb + d.Day()
		rows = append(rows, fmt.Sprintf("SPY.US,D,%s,000000,%d.5,%d.9,%d.1,%d,1000,0\r\n", d.Format("20060102"), c, c+1, c-1, c))
	}
	i := 0
	for d := utc(2024, 3, 1, 0); d.Month() == time.March; d = d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || d.Day() == 29 {
			continue
		}
		c := closes[i]
		i++
		rows = append(rows, fmt.Sprintf("SPY.US,D,%s,000000,%d.5,%d.9,%d.1,%d,1000,0\r\n", d.Format("20060102"), c, c+1, c-1, c))
	}
	return buildSPY(t, rows...)
}

// A Stooq run's warm-up is of the snapshot its range is, and run.json records it.
func TestRunBacktest_AStooqRunRecordsItsWarmup(t *testing.T) {
	storetest.Root(t)
	fingerprint := spyFebMarch(t, 470)

	res, err := RunBacktest(context.Background(), nil, spyRequest(t))

	require.NoError(t, err)
	data := readRunDir(t, res.Dir).rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, fingerprint, data["snapshot_fingerprint"])
	assert.Equal(t, float64(20), data["bars"])
	assert.Equal(t, float64(20), data["warmup_bars"], "every session of February")
	assert.Equal(t, "2024-02-01T14:30:00Z", data["warmup_first_bar"])
	assert.Equal(t, "2024-02-29T14:30:00Z", data["warmup_last_bar"])
}

// A snapshot published between the range's load and the warm-up's, here one that
// revises only the month before the range, fails the run: its warm-up would be of
// data run.json does not name. The run keeps the range's data, and running it again
// reads the new snapshot throughout.
func TestRunBacktest_ASnapshotPublishedBetweenTheLoadsFailsTheRun(t *testing.T) {
	storetest.Root(t)
	first := spyFebMarch(t, 470)
	var second string
	betweenLoads = func() { second = spyFebMarch(t, 520) }
	t.Cleanup(func() { betweenLoads = nil })

	res, err := RunBacktest(context.Background(), nil, spyRequest(t))

	require.ErrorIs(t, err, ErrDataChanged)
	require.NotEqual(t, first, second)
	assert.ErrorContains(t, err, "SPY warm-up is snapshot "+second)
	run := readRunDir(t, res.Dir)
	assert.Equal(t, results.Failed, run.rec["status"])
	data := run.rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, first, data["snapshot_fingerprint"])
	assert.NotContains(t, data, "warmup_first_bar")
	assert.Empty(t, run.events, "nothing was traded")

	betweenLoads = nil
	res, err = RunBacktest(context.Background(), nil, spyRequest(t))
	require.NoError(t, err)
	data = readRunDir(t, res.Dir).rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, second, data["snapshot_fingerprint"])
	assert.Equal(t, float64(20), data["warmup_bars"])
}

// spyFebruary2011 builds Stooq SPY d1 for February 2011 without the session on
// skip (YYYYMMDD). The 21st is Washington's Birthday, a closure.
func spyFebruary2011(t *testing.T, skip string) {
	t.Helper()
	var rows []string
	c := 500
	for d := utc(2011, 2, 1, 0); d.Month() == time.February; d = d.AddDate(0, 0, 1) {
		date := d.Format("20060102")
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || d.Day() == 21 || date == skip {
			continue
		}
		c += 2 * (d.Day()%3 - 1)
		rows = append(rows, fmt.Sprintf("SPY.US,D,%s,000000,%d.5,%d.9,%d.1,%d,1000,0\r\n", date, c, c+1, c-1, c))
	}
	buildSPY(t, rows...)
}

// A run across a known provider hole, the session Stooq does not have on
// 2011-02-17 (#822), completes and warns in run.json and its result.
func TestRunBacktest_AKnownProviderHoleInTheRangeIsAWarningNotAFailure(t *testing.T) {
	storetest.Root(t)
	spyFebruary2011(t, "20110217")
	req := BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2011, 2, 1, 0), To: utc(2011, 3, 1, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, results.Completed, res.Status)
	want := RunWarning{Instrument: "SPY", Kind: GapKnownHole, Start: utc(2011, 2, 17, 14).Add(30 * time.Minute),
		End: utc(2011, 2, 18, 14).Add(30 * time.Minute), Bars: 1}
	assert.Equal(t, []RunWarning{want}, res.Warnings)
	assert.Equal(t, "SPY: known_hole, 1 bars missing from 2011-02-17T14:30:00Z to 2011-02-18T14:30:00Z", want.String())
	run := readRunDir(t, res.Dir)
	assert.Equal(t, []any{map[string]any{"instrument": "SPY", "kind": "known_hole",
		"start": "2011-02-17T14:30:00Z", "end": "2011-02-18T14:30:00Z", "bars": float64(1)}}, run.rec["warnings"])
}

// A session missing that is not on the list still fails the run, and a run with
// no known hole has no warnings.
func TestRunBacktest_AnUnlistedMissingSessionStillFailsAndACompleteRangeHasNoWarnings(t *testing.T) {
	req := func(t *testing.T) BacktestRequest {
		return BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
			From: utc(2011, 2, 1, 0), To: utc(2011, 3, 1, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}
	}
	t.Run("unlisted", func(t *testing.T) {
		storetest.Root(t)
		spyFebruary2011(t, "20110216")

		res, err := RunBacktest(context.Background(), nil, req(t))

		require.ErrorIs(t, err, ErrNotLoadable)
		assert.Equal(t, results.Failed, res.Status)
		assert.Empty(t, res.Warnings)
	})
	t.Run("complete", func(t *testing.T) {
		storetest.Root(t)
		spyFebruary2011(t, "")

		res, err := RunBacktest(context.Background(), nil, req(t))

		require.NoError(t, err)
		assert.Empty(t, res.Warnings)
		_, ok := readRunDir(t, res.Dir).rec["warnings"]
		assert.False(t, ok, "no warnings key when there are none")
	})
}

// A listed session at either end of the range, before the first bar or after the
// last, warns as one between bars does, and a strict read of the range is
// complete (review of #824): [Feb 1, Feb 18) ends on the missing 17th, and
// [Feb 17, Mar 1) starts on it.
func TestRunBacktest_AKnownProviderHoleAtTheRangesEndsIsAWarning(t *testing.T) {
	hole := RunWarning{Instrument: "SPY", Kind: GapKnownHole, Start: utc(2011, 2, 17, 14).Add(30 * time.Minute), Bars: 1}
	for name, tc := range map[string]struct {
		from, to time.Time
		end      time.Time
	}{
		"at the end":   {utc(2011, 2, 1, 0), utc(2011, 2, 18, 0), utc(2011, 2, 18, 0)},
		"at the start": {utc(2011, 2, 17, 0), utc(2011, 3, 1, 0), utc(2011, 2, 18, 14).Add(30 * time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			spyFebruary2011(t, "20110217")
			req := BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
				From: tc.from, To: tc.to, ResearchOnly: true, ResultsRoot: t.TempDir()}

			page, rerr := ReadBars(context.Background(), nil, BarsRequest{Source: SourceStooq, Instrument: "SPY", Interval: "d1",
				From: tc.from, To: tc.to, Strict: true})
			res, err := RunBacktest(context.Background(), nil, req)

			require.NoError(t, rerr, "a strict read is complete")
			assert.Zero(t, page.Coverage.Summary.TailMissingBars)
			require.NoError(t, err)
			want := hole
			want.End = tc.end
			assert.Equal(t, []RunWarning{want}, res.Warnings)
			w := readRunDir(t, res.Dir).rec["warnings"].([]any)
			require.Len(t, w, 1)
			assert.Equal(t, "2011-02-17T14:30:00Z", w[0].(map[string]any)["start"])
		})
	}
}

// A run whose range holds a spread shift completes and warns in run.json and its
// result; a range that starts after the shift, or has none, does not (#834).
func TestRunBacktest_ASpreadShiftInTheRangeIsAWarningNotAFailure(t *testing.T) {
	storetest.Root(t)
	buildSpreadWeeks(t, "EURUSD", narrowing)
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 2, 5, 0), To: utc(2024, 3, 1, 0), ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, results.Completed, res.Status)
	require.Len(t, res.Warnings, 1)
	w := res.Warnings[0]
	assert.Equal(t, "EURUSD", w.Instrument)
	assert.Equal(t, WarnSpreadShift, w.Kind)
	assert.Equal(t, narrowedFrom, w.Start)
	assert.Less(t, w.Spread.Ratio, 0.2)
	assert.Contains(t, w.String(), "EURUSD: spread narrowed from 2024-02-19T00:00:00Z")
	warnings := readRunDir(t, res.Dir).rec["warnings"].([]any)
	require.Len(t, warnings, 1)
	assert.Equal(t, "spread_shift", warnings[0].(map[string]any)["kind"])
	assert.NotContains(t, warnings[0], "end", "a shift has no end or bar count")
	assert.NotContains(t, warnings[0], "bars")
}

func TestRunBacktest_ARangeAfterTheSpreadShiftOrWithoutOneHasNoWarning(t *testing.T) {
	storetest.Root(t)
	buildSpreadWeeks(t, "EURUSD", narrowing)
	after := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 2, 20, 0), To: utc(2024, 3, 1, 0), ResultsRoot: t.TempDir()}
	before := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 15, 0), To: utc(2024, 2, 15, 0), ResultsRoot: t.TempDir()}

	for name, req := range map[string]BacktestRequest{"after": after, "before": before} {
		res, err := RunBacktest(context.Background(), nil, req)

		require.NoError(t, err, name)
		assert.Empty(t, res.Warnings, name)
	}
}

// sessionMonth writes January 2024 quotes for every hour from Friday the 5th to
// Monday the 8th. Each regular bar opens at the close before it, so market orders
// fill; with weekend, the weekly close also holds bars, at a price far away.
func sessionMonth(t *testing.T, weekend bool) {
	t.Helper()
	var rows []oanda.Record
	var prev *oanda.Record
	n := 0
	for at := utc(2024, 1, 5, 0); at.Before(utc(2024, 1, 9, 0)); at = at.Add(time.Hour) {
		if !at.Before(utc(2024, 1, 5, 22)) && at.Before(utc(2024, 1, 7, 22)) {
			if weekend {
				rows = append(rows, quote(at, fmt.Sprintf("1.%02d000", 30+at.Hour()%7), 2))
			}
			continue
		}
		v := 110000 + wave[n%len(wave)]
		n++
		r := quote(at, fmt.Sprintf("%d.%05d", v/100000, v%100000), 2)
		if prev != nil {
			r.BidOpen, r.AskOpen = prev.BidClose, prev.AskClose
			r.BidHigh, r.AskHigh = num.Max(r.BidHigh, prev.BidHigh), num.Max(r.AskHigh, prev.AskHigh)
			r.BidLow, r.AskLow = num.Min(r.BidLow, prev.BidLow), num.Min(r.AskLow, prev.AskLow)
		}
		rows = append(rows, r)
		prev = &rows[len(rows)-1]
	}
	putRaw(t, "EURUSD", 2024, time.January, rows...)
	buildCanonical(t, janToMar("EURUSD"))
}

func TestRunBacktest_ExcludedBarsAffectNeitherWarmupNorSignalsNorFills(t *testing.T) {
	type outcome struct {
		summary, events, account string
		session                  any
		run                      RunSession
	}
	backtest := func(t *testing.T, weekend, asRecorded bool, from time.Time) outcome {
		t.Helper()
		storetest.Root(t)
		sessionMonth(t, weekend)
		req := backtestReq(t, "EURUSD")
		req.From, req.AsRecorded = from, asRecorded
		res, err := RunBacktest(context.Background(), nil, req)
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, res.Write(&out))
		events, err := os.ReadFile(filepath.Join(res.Dir, results.EventsFile))
		require.NoError(t, err)
		account, err := os.ReadFile(filepath.Join(res.Dir, results.AccountFile))
		require.NoError(t, err)
		return outcome{summary: out.String(), events: string(events), account: string(account),
			session: readRunDir(t, res.Dir).rec["session"], run: res.Session}
	}
	for _, tc := range []struct {
		name             string
		from             time.Time
		excluded, warmup int
	}{
		{"the weekly close is in the range", utc(2024, 1, 5, 0), 48, 0},
		{"the weekly close is in the warm-up", utc(2024, 1, 8, 0), 0, 48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			without := backtest(t, false, false, tc.from)
			with := backtest(t, true, false, tc.from)
			recorded := backtest(t, true, true, tc.from)

			require.NotEmpty(t, without.events, "the run trades")
			assert.Equal(t, without.summary, with.summary)
			assert.Equal(t, without.events, with.events)
			assert.Equal(t, without.account, with.account)
			assert.NotEqual(t, with.events, recorded.events, "as recorded, the weekend bars are traded on")

			want := RunExcluded{Instrument: "EURUSD", ExcludedBars: &tc.excluded, WarmupExcludedBars: &tc.warmup}
			recordedWant := RunExcluded{Instrument: "EURUSD", ExcludedBars: new(int), WarmupExcludedBars: new(int)}
			wantJSON := map[string]any{"instrument": "EURUSD", "excluded_bars": float64(tc.excluded), "warmup_excluded_bars": float64(tc.warmup)}
			// run.json identifies the months the range and the warm-up were read from.
			row := with.session.(map[string]any)["instruments"].([]any)[0].(map[string]any)
			for _, key := range []string{"inputs", "warmup_inputs"} {
				inputs, _ := row[key].([]any)
				require.Len(t, inputs, 1, key)
				assert.NotEmpty(t, inputs[0].(map[string]any)["raw_fingerprint"], key)
				delete(row, key)
			}
			for _, got := range []*RunExcluded{&with.run.Instruments[0], &recorded.run.Instruments[0]} {
				require.Len(t, got.Inputs, 1)
				require.Len(t, got.WarmupInputs, 1)
				got.Inputs, got.WarmupInputs = nil, nil
			}
			assert.Equal(t, RunSession{Selection: SessionRegular, Instruments: []RunExcluded{want}}, with.run)
			assert.Equal(t, map[string]any{"selection": "regular", "instruments": []any{wantJSON}}, with.session)
			assert.Equal(t, RunSession{Selection: SessionAsRecorded, Instruments: []RunExcluded{recordedWant}}, recorded.run)
		})
	}
}

func TestRunBacktest_ARunThatLoadsNothingStillRecordsItsSelection(t *testing.T) {
	storetest.Root(t)
	req := backtestReq(t, "EURUSD")
	req.AsRecorded = true

	res, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrNotLoadable)
	assert.Equal(t, SessionAsRecorded, readRunDir(t, res.Dir).rec["session"].(map[string]any)["selection"])
}

func TestStatusAndAudit_ReadTheFilesAsRecorded(t *testing.T) {
	storetest.Root(t)
	sessionMonth(t, true)
	req := LoadRequest{Source: SourceOANDA, Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 5, 0), To: utc(2024, 1, 9, 0)}

	regular, err := LoadSeries(context.Background(), nil, req)
	require.NoError(t, err)
	status, err := Status(context.Background(), nil, req)
	require.NoError(t, err)
	audit, err := Audit(context.Background(), nil, AuditRequest{Source: req.Source, Instruments: req.Instruments,
		Interval: req.Interval, From: req.From, To: req.To})
	require.NoError(t, err)

	assert.Len(t, regular[0].Series.Bars, 48)
	assert.Equal(t, 48, regular[0].Excluded)
	assert.Equal(t, 96, status.Instruments[0].Bars)
	assert.Equal(t, 96, audit.Instruments[0].Bars)
}

func TestSessionSelection(t *testing.T) {
	assert.Equal(t, "regular", SessionSelection(false))
	assert.Equal(t, "as_recorded", SessionSelection(true))
}

func TestRunBacktest_CountsNotMeasuredAreAbsentAndAMeasuredZeroStays(t *testing.T) {
	session := func(t *testing.T, req BacktestRequest) map[string]any {
		t.Helper()
		res, _ := RunBacktest(context.Background(), nil, req)
		require.NotNil(t, res)
		rows := readRunDir(t, res.Dir).rec["session"].(map[string]any)["instruments"].([]any)
		require.Len(t, rows, 1)
		row := rows[0].(map[string]any)
		_, measured := row["excluded_bars"]
		_, identified := row["inputs"]
		assert.Equal(t, measured, identified, "the range's inputs come with its count")
		delete(row, "inputs")
		return row // any warmup_inputs left would fail the comparisons below
	}
	t.Run("the range does not load", func(t *testing.T) {
		storetest.Root(t)

		got := session(t, backtestReq(t, "EURUSD"))

		assert.Equal(t, map[string]any{"instrument": "EURUSD"}, got)
	})
	t.Run("the range loads months but an unexplained gap fails it", func(t *testing.T) {
		storetest.Root(t)
		var rows []oanda.Record
		for _, h := range []int{0, 1, 2, 3, 8, 9} { // 04:00 to 07:00 are missing
			rows = append(rows, quote(utc(2024, time.January, 9, h), "1.10000", 2))
		}
		putRaw(t, "EURUSD", 2024, time.January, rows...)
		buildCanonical(t, janToMar("EURUSD"))

		got := session(t, backtestReq(t, "EURUSD"))

		assert.Equal(t, map[string]any{"instrument": "EURUSD"}, got, "bars that were not served were not counted")
	})
	t.Run("the run stops before the warm-up", func(t *testing.T) {
		storetest.Root(t)
		month(t, "EURUSD", time.January, 110000, wave...)
		buildCanonical(t, janToMar("EURUSD"))
		req := backtestReq(t, "EURUSD")
		req.From, req.To = utc(2024, 1, 6, 0), utc(2024, 1, 7, 0) // a Saturday with no bar

		got := session(t, req)

		assert.Equal(t, map[string]any{"instrument": "EURUSD", "excluded_bars": float64(0)}, got)
	})
	t.Run("a completed run with no warm-up month at all", func(t *testing.T) {
		storetest.Root(t)
		month(t, "EURUSD", time.February, 110000, wave...)
		buildCanonical(t, janToMar("EURUSD"))
		req := backtestReq(t, "EURUSD")
		req.From, req.To = utc(2024, 2, 1, 0), utc(2024, 3, 1, 0)

		got := session(t, req)

		assert.Equal(t, map[string]any{"instrument": "EURUSD", "excluded_bars": float64(0)}, got)
	})
	t.Run("a completed run with an unusable warm-up", func(t *testing.T) {
		storetest.Root(t)
		bad := quote(utc(2024, 1, 2, 0), "1.10000", 2)
		bad.Complete = false // a bad record: January is not used as a warm-up
		putRaw(t, "EURUSD", 2024, time.January, bad)
		month(t, "EURUSD", time.February, 110000, wave...)
		buildCanonical(t, janToMar("EURUSD"))
		req := backtestReq(t, "EURUSD")
		req.From, req.To = utc(2024, 2, 1, 0), utc(2024, 3, 1, 0)

		got := session(t, req)

		assert.Equal(t, map[string]any{"instrument": "EURUSD", "excluded_bars": float64(0)}, got)
	})
}

// spyFebMarch2011 builds Stooq SPY d1 for February and March 2011 without the session
// on skip (YYYYMMDD). The 21st of February is Washington's Birthday, a closure.
func spyFebMarch2011(t *testing.T, skip string) { spyFebMarch2011From(t, skip, 500) }

// spyFebMarch2011From is spyFebMarch2011 with closes that start at base.
func spyFebMarch2011From(t *testing.T, skip string, base int) {
	t.Helper()
	var rows []string
	c := base
	for d := utc(2011, 2, 1, 0); d.Before(utc(2011, 4, 1, 0)); d = d.AddDate(0, 0, 1) {
		date := d.Format("20060102")
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || date == "20110221" || date == skip {
			continue
		}
		c += 2 * (d.Day()%3 - 1)
		rows = append(rows, fmt.Sprintf("SPY.US,D,%s,000000,%d.5,%d.9,%d.1,%d,1000,0\r\n", date, c, c+1, c-1, c))
	}
	buildSPY(t, rows...)
}

var spyHole = RunWarning{Instrument: "SPY", Kind: GapKnownHole, Start: utc(2011, 2, 17, 14).Add(30 * time.Minute),
	End: utc(2011, 2, 18, 14).Add(30 * time.Minute), Bars: 1}

func spyMarch2011(t *testing.T) BacktestRequest {
	return BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2011, 3, 1, 0), To: utc(2011, 4, 1, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}
}

// A known hole in the month before the range, which prefills the indicators, is a
// warning too: the warm-up is part of the history the run replays.
func TestRunBacktest_AKnownProviderHoleInTheWarmupIsAWarning(t *testing.T) {
	storetest.Root(t)
	spyFebMarch2011(t, "20110217")

	res, err := RunBacktest(context.Background(), nil, spyMarch2011(t))

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{spyHole}, res.Warnings)
	w := readRunDir(t, res.Dir).rec["warnings"].([]any)
	require.Len(t, w, 1)
	assert.Equal(t, "known_hole", w[0].(map[string]any)["kind"])
}

// A hole that straddles the start of the range is one gap, from where it began: the
// range alone sees none of it and the warm-up only the part before the start.
func TestRunBacktest_AKnownProviderHoleAcrossTheStartOfTheRangeIsOneWarning(t *testing.T) {
	storetest.Root(t)
	spyFebMarch2011(t, "20110217")
	req := spyMarch2011(t)
	req.From = utc(2011, 2, 17, 18)

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{spyHole}, res.Warnings, "from 14:30, not cut at the range's 18:00")
}

// runGaps puts the warm-up, the stretch between it and the range, and the range in
// one list that validates against the bars the engine is given.
func TestRunGaps(t *testing.T) {
	storetest.Root(t)
	spyFebMarch2011(t, "20110217")
	load := func(from, to time.Time) SeriesResult {
		got, err := LoadSeries(context.Background(), nil, LoadRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
			From: from, To: to, AllowMissing: true})
		require.NoError(t, err)
		return got[0]
	}
	hole := func(g marketdata.Gap) marketdata.Gap { g.Instrument = "SPY"; return g }
	whole := marketdata.Gap{Kind: GapKnownHole, Start: spyHole.Start, End: spyHole.End, Bars: 1}

	t.Run("without a warm-up bar the range's own gaps are the answer", func(t *testing.T) {
		r := load(utc(2011, 2, 1, 0), utc(2011, 3, 1, 0))
		for _, warm := range []*SeriesResult{nil, {}} {
			got, err := runGaps(SourceStooq, "d1", utc(2011, 2, 1, 0), utc(2011, 3, 1, 0), r, warm)
			require.NoError(t, err)
			assert.Equal(t, []marketdata.Gap{hole(whole)}, got)
		}
	})
	t.Run("a hole across the boundary is one gap, uncut", func(t *testing.T) {
		from := utc(2011, 2, 17, 18)
		r, w := load(from, utc(2011, 3, 1, 0)), load(from.AddDate(0, -1, 0), from)
		require.Empty(t, r.Series.Gaps, "the range alone has no bar of the hole left in it, so it sees nothing")
		require.Len(t, w.Series.Gaps, 1)
		assert.Equal(t, marketdata.Gap{Instrument: "SPY", Kind: GapKnownHole, Start: whole.Start, End: from, Bars: 1}, w.Series.Gaps[0],
			"and the warm-up sees it as a tail, cut at its end")

		got, err := runGaps(SourceStooq, "d1", from, utc(2011, 3, 1, 0), r, &w)

		require.NoError(t, err)
		assert.Equal(t, []marketdata.Gap{hole(whole)}, got)
		s := marketdata.Series{Source: "stooq", Instrument: "SPY", Interval: "d1", Gaps: got,
			Bars: append(append([]marketdata.Bar{}, w.Series.Bars...), r.Series.Bars...)}
		assert.NoError(t, s.Validate(), "against the warm-up and range bars together")
	})
	t.Run("a hole inside the warm-up, and a gap in the range", func(t *testing.T) {
		r, w := load(utc(2011, 3, 1, 0), utc(2011, 4, 1, 0)), load(utc(2011, 2, 1, 0), utc(2011, 3, 1, 0))

		got, err := runGaps(SourceStooq, "d1", utc(2011, 3, 1, 0), utc(2011, 4, 1, 0), r, &w)

		require.NoError(t, err)
		assert.Equal(t, []marketdata.Gap{hole(whole)}, got)
	})
}

// A run that allows missing data goes on across a gap nothing explains and says so,
// with its kind, beside the known holes of another instrument: each instrument's
// warnings are its own, in instrument order. Strictness is as before.
func TestRunBacktest_AnAllowedUnexplainedGapAndAKnownHoleAreWarningsOfTheirInstruments(t *testing.T) {
	storetest.Root(t)
	holes2007(t)
	req := BacktestRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1",
		From: utc(2007, 1, 8, 0), To: utc(2007, 1, 10, 0), ResultsRoot: t.TempDir()}

	strict, serr := RunBacktest(context.Background(), nil, req)
	req.AllowMissing = true
	res, err := RunBacktest(context.Background(), nil, req)

	require.ErrorIs(t, serr, ErrNotLoadable, "an unexplained gap still fails a strict run")
	assert.Equal(t, results.Failed, strict.Status)
	assert.Empty(t, strict.Warnings, "nothing was loaded")
	require.NoError(t, err)
	assert.Equal(t, []RunWarning{
		{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22},
		{Instrument: "GBPUSD", Kind: GapUnexplained, Start: utc(2007, 1, 9, 0), End: utc(2007, 1, 9, 2), Bars: 2},
	}, res.Warnings)
	assert.Equal(t, "GBPUSD: unexplained, 2 bars missing from 2007-01-09T00:00:00Z to 2007-01-09T02:00:00Z", res.Warnings[1].String())
	w := readRunDir(t, res.Dir).rec["warnings"].([]any)
	require.Len(t, w, 2)
	assert.Equal(t, "unexplained", w[1].(map[string]any)["kind"])
}

// run.json's result reports what the run did not observe when its range has gaps, an
// allowed unexplained gap included, and has no "missing" key for a run without any.
func TestRunBacktest_TheResultReportsMissingObservationsOnlyForARunWithGaps(t *testing.T) {
	storetest.Root(t)
	holes2007(t)
	req := BacktestRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1",
		From: utc(2007, 1, 8, 0), To: utc(2007, 1, 10, 0), AllowMissing: true, ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	result := readRunDir(t, res.Dir).rec["result"].(map[string]any)
	missing, ok := result["missing"].(map[string]any)
	require.True(t, ok, "a run with gaps has a missing object")
	assert.Equal(t, float64(2), missing["gaps"], "the known hole and the allowed unexplained gap")
	assert.Equal(t, float64(len(res.Warnings)), missing["gaps"], "as many as the run's gap warnings")
	assert.Equal(t, float64(24), missing["missing_bars"])
	assert.Equal(t, true, missing["signal_known"])
	assert.Equal(t, trader.GapRule, missing["rule"], "the record names the rule applied to entries across gaps")
	assert.Contains(t, missing, "entries_cancelled")

	// A hole in the warm-up is a warning, and is in the report as the warm-up's.
	storetest.Root(t)
	spyFebMarch2011(t, "20110217")
	res, err = RunBacktest(context.Background(), nil, spyMarch2011(t))
	require.NoError(t, err)
	require.Len(t, res.Warnings, 1)
	missing, ok = readRunDir(t, res.Dir).rec["result"].(map[string]any)["missing"].(map[string]any)
	require.True(t, ok, "a hole only in the warm-up is reported")
	assert.Equal(t, float64(len(res.Warnings)), missing["gaps"])
	assert.Equal(t, float64(1), missing["warmup_gaps"])

	storetest.Root(t)
	spyFebruary2011(t, "")
	spy := BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2011, 2, 1, 0), To: utc(2011, 3, 1, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}
	res, err = RunBacktest(context.Background(), nil, spy)
	require.NoError(t, err)
	result = readRunDir(t, res.Dir).rec["result"].(map[string]any)
	_, ok = result["missing"]
	assert.False(t, ok, "no gap: no key")
}

// A year-end closure and a weekend are never warnings, with missing data allowed or not.
func TestRunBacktest_AClosureAndAWeekendAreNoWarnings(t *testing.T) {
	storetest.Root(t)
	var rows []oanda.Record
	// Christmas closure from the 24th 21:00 UTC to the 26th 23:00, the 27th in full,
	// then the weekend.
	ats := []time.Time{utc(2024, 12, 24, 20), utc(2024, 12, 24, 21)}
	ats = append(ats, utc(2024, 12, 26, 23))
	for h := 0; h <= 21; h++ {
		ats = append(ats, utc(2024, 12, 27, h))
	}
	ats = append(ats, utc(2024, 12, 29, 22), utc(2024, 12, 29, 23))
	for _, at := range ats {
		rows = append(rows, quote(at, "1.10000", 2))
	}
	putRaw(t, "EURUSD", 2024, time.December, rows...)
	buildCanonical(t, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0), BuiltAt: utc(2026, 11, 15, 12)})
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0), ResultsRoot: t.TempDir()}

	for _, allow := range []bool{false, true} {
		req.AllowMissing = allow
		res, err := RunBacktest(context.Background(), nil, req)

		require.NoError(t, err)
		assert.Empty(t, res.Warnings)
	}
}

// The sessions around the weekly close of January 5 to 7 2024: 21:00 Friday, the
// Saturday 12:00 bar the regular session excludes, and the Sunday 23:00 bar after the
// missing 22:00 reopening bar.
func edgeWeekend(t *testing.T, hours ...time.Time) {
	t.Helper()
	var rows []oanda.Record
	for _, at := range hours {
		rows = append(rows, quote(at, "1.10000", 2))
	}
	putRaw(t, "EURUSD", 2024, time.January, rows...)
	buildCanonical(t, janToMar("EURUSD"))
}

func loadForJoin(t *testing.T, from, to time.Time) SeriesResult {
	t.Helper()
	got, err := LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: from, To: to, AllowMissing: true})
	require.NoError(t, err)
	return got[0]
}

// An unexplained gap that a load classified, bounded by an excluded bar, survives the
// join at either side of the boundary between warm-up and range, and is listed once:
// the stretch between the two loads is judged from that excluded bar.
func TestRunGaps_AnUnexplainedGapBoundedByAnExcludedBarIsKept(t *testing.T) {
	t.Run("before the range's first bar", func(t *testing.T) {
		storetest.Root(t)
		edgeWeekend(t, utc(2024, 1, 5, 21), utc(2024, 1, 6, 12), utc(2024, 1, 7, 23))
		from := utc(2024, 1, 6, 12)
		r, w := loadForJoin(t, from, utc(2024, 1, 8, 0)), loadForJoin(t, from.AddDate(0, -1, 0), from)
		require.Equal(t, utc(2024, 1, 7, 23), r.FirstBar)

		got, err := runGaps(SourceOANDA, "h1", from, utc(2024, 1, 8, 0), r, &w)

		require.NoError(t, err)
		assert.Equal(t, []marketdata.Gap{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 7, 22), End: utc(2024, 1, 7, 23), Bars: 1}}, got)
	})
	t.Run("after the warm-up's last bar", func(t *testing.T) {
		storetest.Root(t)
		edgeWeekend(t, utc(2024, 1, 5, 19), utc(2024, 1, 6, 12), utc(2024, 1, 7, 22), utc(2024, 1, 7, 23))
		from := utc(2024, 1, 6, 13)
		r, w := loadForJoin(t, from, utc(2024, 1, 8, 0)), loadForJoin(t, from.AddDate(0, -1, 0), from)
		require.Equal(t, utc(2024, 1, 5, 19), w.LastBar)

		got, err := runGaps(SourceOANDA, "h1", from, utc(2024, 1, 8, 0), r, &w)

		require.NoError(t, err)
		assert.Equal(t, []marketdata.Gap{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 5, 20), End: utc(2024, 1, 5, 22), Bars: 2}}, got)
	})
	t.Run("a run with missing data allowed replays and says so", func(t *testing.T) {
		storetest.Root(t)
		edgeWeekend(t, utc(2024, 1, 5, 21), utc(2024, 1, 6, 12), utc(2024, 1, 7, 23))
		req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 6, 12), To: utc(2024, 1, 8, 0),
			AllowMissing: true, ResultsRoot: t.TempDir()}

		res, err := RunBacktest(context.Background(), nil, req)

		require.NoError(t, err)
		assert.Equal(t, []RunWarning{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 7, 22), End: utc(2024, 1, 7, 23), Bars: 1}}, res.Warnings)
		req.AllowMissing = false
		_, err = RunBacktest(context.Background(), nil, req)
		assert.ErrorIs(t, err, ErrNotLoadable, "strictness is as before")
	})
}

// Whatever of the two loads is empty, what the other has is kept.
func TestRunGaps_AnEmptyWarmupOrRangeKeepsTheOthersGaps(t *testing.T) {
	storetest.Root(t)
	holes2007(t)
	load := func(inst string, from, to time.Time) SeriesResult {
		got, err := LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{inst}, Interval: "h1", From: from, To: to, AllowMissing: true})
		require.NoError(t, err)
		return got[0]
	}
	from := utc(2007, 1, 9, 12)
	rangeOf := load("GBPUSD", from, utc(2007, 1, 10, 0)) // no bar
	warm := load("GBPUSD", from.AddDate(0, -1, 0), from) // bars on both sides of 00:00-02:00 on the 9th
	full := load("EURUSD", from, utc(2007, 1, 10, 0))
	require.Empty(t, rangeOf.Series.Bars)
	require.NotEmpty(t, warm.Series.Gaps)
	want := []marketdata.Gap{{Instrument: "GBPUSD", Kind: GapUnexplained, Start: utc(2007, 1, 9, 0), End: utc(2007, 1, 9, 2), Bars: 2}}

	t.Run("no range bar: the warm-up's gaps", func(t *testing.T) {
		got, err := runGaps(SourceOANDA, "h1", from, utc(2007, 1, 10, 0), rangeOf, &warm)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("no warm-up bar: the range's gaps", func(t *testing.T) {
		for _, w := range []*SeriesResult{nil, {}} {
			got, err := runGaps(SourceOANDA, "h1", from, utc(2007, 1, 10, 0), full, w)
			require.NoError(t, err)
			assert.Equal(t, full.Series.Gaps, got)
		}
	})
	t.Run("neither", func(t *testing.T) {
		got, err := runGaps(SourceOANDA, "h1", from, utc(2007, 1, 10, 0), rangeOf, &SeriesResult{})
		require.NoError(t, err)
		assert.Empty(t, got)
		got, err = runGaps(SourceOANDA, "h1", from, utc(2007, 1, 10, 0), rangeOf, nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// An instrument that has only warm-up bars still has the gaps of them in a run.
func TestRunBacktest_AnInstrumentWithOnlyWarmupBarsKeepsItsGapWarnings(t *testing.T) {
	storetest.Root(t)
	holes2007(t)
	req := BacktestRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1",
		From: utc(2007, 1, 9, 12), To: utc(2007, 1, 10, 0), AllowMissing: true, ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{
		{Instrument: "EURUSD", Kind: GapKnownHole, Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22},
		{Instrument: "GBPUSD", Kind: GapUnexplained, Start: utc(2007, 1, 9, 0), End: utc(2007, 1, 9, 2), Bars: 2},
	}, res.Warnings)
}

func warnLines(buf *bytes.Buffer) (n int) {
	for _, l := range bytes.Split(buf.Bytes(), []byte("\n")) {
		if bytes.Contains(l, []byte("known_hole")) || bytes.Contains(l, []byte("unexplained")) {
			n++
		}
	}
	return n
}

// A hole across the start of the range is logged once, as the joined gap.
func TestRunBacktest_AHoleAcrossTheStartOfTheRangeIsLoggedOnce(t *testing.T) {
	storetest.Root(t)
	holes2007(t)
	var buf bytes.Buffer
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2007, 1, 9, 12), To: utc(2007, 1, 10, 0), ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), req)

	require.NoError(t, err)
	require.Len(t, res.Warnings, 1)
	assert.Equal(t, 22, res.Warnings[0].Bars)
	assert.Equal(t, 1, warnLines(&buf), "one line, not the range's cut piece and then the whole")
	assert.Contains(t, buf.String(), "22 bars missing")
}

// Before the join is complete the range-only warnings are the ones returned and
// logged: here the warm-up's data changed under the run.
func TestRunBacktest_AFailureBeforeTheJoinReturnsAndLogsTheRangeWarnings(t *testing.T) {
	storetest.Root(t)
	spyFebMarch2011From(t, "20110217", 500)
	betweenLoads = func() { spyFebMarch2011From(t, "20110217", 520) }
	t.Cleanup(func() { betweenLoads = nil })
	var buf bytes.Buffer
	req := spyMarch2011(t)
	req.From, req.To = utc(2011, 2, 10, 0), utc(2011, 3, 1, 0)

	res, err := RunBacktest(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), req)

	require.ErrorIs(t, err, ErrDataChanged)
	assert.Equal(t, []RunWarning{spyHole}, res.Warnings)
	assert.Equal(t, 1, warnLines(&buf))
}

// joinCase is one row of TestRunGaps_Table: EURUSD h1 bars in January 2007, the ones of
// the warm-up and of the range, and what the joined history lists. A bar on a Saturday
// is excluded by the regular session, so a side that has only those has no selected bar,
// though its bars still bound a gap. The listed hole is 2007-01-08 23:00 to 2007-01-09
// 21:00 (the reviewed list). The bars are sparse, so most rows have gaps between them.
type joinCase struct {
	name      string
	warm, rng []time.Time
	from, to  time.Time
	want      []marketdata.Gap
}

func TestRunGaps_Table(t *testing.T) {
	at := func(d, h int) time.Time { return utc(2007, time.January, d, h) }
	hole := func(s, e time.Time, n int) marketdata.Gap {
		return marketdata.Gap{Instrument: "EURUSD", Kind: GapKnownHole, Start: s, End: e, Bars: n}
	}
	gap := func(s, e time.Time, n int) marketdata.Gap {
		return marketdata.Gap{Instrument: "EURUSD", Kind: GapUnexplained, Start: s, End: e, Bars: n}
	}
	whole := hole(at(8, 23), at(9, 21), 22)
	for _, tc := range []joinCase{
		// A known hole.
		{name: "known hole inside the warm-up", warm: []time.Time{at(8, 22), at(9, 21)}, rng: []time.Time{at(9, 22), at(9, 23)},
			from: at(9, 22), to: at(10, 0), want: []marketdata.Gap{whole}},
		{name: "known hole across the boundary, both sides have bars", warm: []time.Time{at(8, 21), at(8, 22)}, rng: []time.Time{at(9, 21), at(9, 22)},
			from: at(9, 12), to: at(10, 0), want: []marketdata.Gap{whole}},
		{name: "known hole inside the range", warm: []time.Time{at(5, 10)}, rng: []time.Time{at(8, 22), at(9, 21)},
			from: at(8, 0), to: at(10, 0), want: []marketdata.Gap{gap(at(5, 11), at(5, 22), 11), gap(at(7, 22), at(8, 22), 24), whole}},
		{name: "known hole across the boundary, no warm-up bar: cut at From, there is no history before it",
			rng: []time.Time{at(9, 21), at(9, 22)}, from: at(9, 12), to: at(10, 0), want: []marketdata.Gap{hole(at(9, 12), at(9, 21), 9)}},
		{name: "known hole across the boundary, warm-up has only excluded bars: cut at From too",
			warm: []time.Time{at(6, 12)}, rng: []time.Time{at(9, 21), at(9, 22)}, from: at(9, 12), to: at(10, 0),
			want: []marketdata.Gap{gap(at(7, 22), at(8, 23), 25), hole(at(9, 12), at(9, 21), 9)}},
		{name: "known hole across the boundary, no range bar: through To",
			warm: []time.Time{at(8, 21), at(8, 22)}, from: at(9, 2), to: at(9, 12), want: []marketdata.Gap{hole(at(8, 23), at(9, 12), 13)}},
		{name: "known hole across the boundary, range has only excluded bars: the whole hole",
			warm: []time.Time{at(8, 21), at(8, 22)}, rng: []time.Time{at(13, 12)}, from: at(9, 2), to: at(14, 0),
			want: []marketdata.Gap{whole, gap(at(9, 21), at(12, 22), 73)}},
		// An unexplained gap (a run that allows missing data).
		{name: "unexplained gap inside the warm-up", warm: []time.Time{at(3, 10), at(3, 13)}, rng: []time.Time{at(4, 10)},
			from: at(4, 0), to: at(5, 0), want: []marketdata.Gap{gap(at(3, 11), at(3, 13), 2), gap(at(3, 14), at(4, 10), 20)}},
		{name: "unexplained gap inside the range", warm: []time.Time{at(3, 10)}, rng: []time.Time{at(4, 10), at(4, 13)},
			from: at(4, 0), to: at(5, 0), want: []marketdata.Gap{gap(at(3, 11), at(4, 10), 23), gap(at(4, 11), at(4, 13), 2)}},
		{name: "unexplained stretch across the boundary: judged by the join, whole", warm: []time.Time{at(3, 10)}, rng: []time.Time{at(3, 14)},
			from: at(3, 12), to: at(4, 0), want: []marketdata.Gap{gap(at(3, 11), at(3, 14), 3)}},
		{name: "a known hole and unexplained bars across the boundary", warm: []time.Time{at(8, 20)}, rng: []time.Time{at(9, 23)},
			from: at(9, 0), to: at(10, 0), want: []marketdata.Gap{gap(at(8, 21), at(8, 23), 2), whole, gap(at(9, 21), at(9, 23), 2)}},
		{name: "warm-up of only excluded bars keeps what its load classified",
			warm: []time.Time{at(6, 12), at(13, 12)}, rng: []time.Time{at(15, 3), at(15, 4)}, from: at(15, 0), to: at(16, 0),
			want: []marketdata.Gap{gap(at(7, 22), at(8, 23), 25), whole, gap(at(9, 21), at(12, 22), 73), gap(at(14, 22), at(15, 3), 5)}},
		{name: "range of only excluded bars keeps what its load classified",
			warm: []time.Time{at(3, 10)}, rng: []time.Time{at(20, 12), at(27, 12)}, from: at(15, 0), to: at(30, 0),
			want: []marketdata.Gap{gap(at(3, 11), at(5, 22), 59), gap(at(7, 22), at(8, 23), 25), whole, gap(at(9, 21), at(12, 22), 73),
				gap(at(14, 22), at(19, 22), 120), gap(at(21, 22), at(26, 22), 120)}},
		// Nothing selected anywhere: the instrument adds no bar, so it has no gap.
		{name: "only excluded bars on both sides", warm: []time.Time{at(6, 12), at(13, 12)}, rng: []time.Time{at(20, 12), at(27, 12)}, from: at(15, 0), to: at(30, 0), want: nil},
		{name: "no bar at all", from: at(15, 0), to: at(30, 0), want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			var rows []oanda.Record
			for _, b := range slices.Concat(tc.warm, tc.rng) {
				rows = append(rows, quote(b, "1.30000", 2))
			}
			if len(rows) > 0 {
				putRaw(t, "EURUSD", 2007, time.January, rows...)
				buildCanonical(t, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0), BuiltAt: utc(2026, 11, 15, 12)})
			}
			load := func(from, to time.Time) SeriesResult {
				got, err := LoadSeries(context.Background(), nil, LoadRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: from, To: to, AllowMissing: true})
				require.NoError(t, err)
				return got[0]
			}
			r, w := load(tc.from, tc.to), load(tc.from.AddDate(0, -1, 0), tc.from)

			got, err := runGaps(SourceOANDA, "h1", tc.from, tc.to, r, &w)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			s := marketdata.Series{Source: "oanda", Instrument: "EURUSD", Interval: "h1", Gaps: got,
				Bars: slices.Concat(w.Series.Bars, r.Series.Bars)}
			assert.NoError(t, s.Validate(), "the joined series is valid, so no known hole lies over a stored bar")
		})
	}
}

// A spread shift is logged once, under its own message, not as a missing observation.
func TestRunBacktest_ASpreadShiftIsLoggedOnceAsASpreadShift(t *testing.T) {
	storetest.Root(t)
	buildSpreadWeeks(t, "EURUSD", narrowing)
	var buf bytes.Buffer
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 2, 5, 0), To: utc(2024, 3, 1, 0), ResultsRoot: t.TempDir()}

	_, err := RunBacktest(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), req)

	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(buf.String(), `msg="spread shift in the range"`))
	assert.NotContains(t, buf.String(), "missing observations")
}

// A client that asked is told of the known hole, once, with the bar after it, in the
// range or in the warm-up; the weekends and the holiday (Washington's Birthday) among
// the same bars are never sent. One that did not ask is told nothing.
func TestRunBacktest_AClientThatAskedIsToldOfTheHoleAndNeverOfAClosure(t *testing.T) {
	storetest.Root(t)
	spyFebMarch2011(t, "20110217")
	inRange := spyMarch2011(t)
	inRange.From = utc(2011, 2, 1, 0)
	want := []strategy.Gap{{Instrument: "SPY", Kind: "known_hole", Start: spyHole.Start, End: spyHole.End, Bars: 1}}

	for name, tt := range map[string]struct {
		req    BacktestRequest
		asks   bool
		warmup bool
	}{
		"in the range":   {req: inRange, asks: true},
		"in the warm-up": {req: spyMarch2011(t), asks: true, warmup: true},
		"not asked":      {req: inRange},
	} {
		t.Run(name, func(t *testing.T) {
			var told, waiting []strategy.Gap
			var closedBy []time.Time // the bar each gap came with
			var inWarmup []bool
			sawBars := func(bars []marketdata.Bar, warm bool) {
				for range waiting {
					closedBy, inWarmup = append(closedBy, bars[0].Time.UTC()), append(inWarmup, warm)
				}
				waiting = nil
			}
			var opts []strategy.Option
			if tt.asks {
				opts = append(opts, strategy.WithGaps(func(gaps []strategy.Gap) {
					told, waiting = append(told, gaps...), append(waiting, gaps...)
				}))
			}

			got := runForClient(t, tt.req, func(bars []marketdata.Bar, _ []strategy.Event) ([]strategy.Order, error) {
				sawBars(bars, false)
				return nil, nil
			}, func(bars []marketdata.Bar) { sawBars(bars, true) }, opts...)

			require.NoError(t, got.runErr)
			require.NoError(t, got.clientErr)
			assert.Equal(t, []RunWarning{spyHole}, got.run.Warnings, "the run has the hole either way")
			wantRec := map[string]any{"name": "remote", "transport": "tcp", "addr": got.client}
			if tt.asks {
				wantRec["gaps"] = true
			}
			assert.Equal(t, wantRec, readRunDir(t, got.run.Dir).rec["strategy"], "run.json says whether the client asked")
			if !tt.asks {
				assert.Empty(t, told)
				return
			}
			assert.Equal(t, want, told)
			assert.Equal(t, []time.Time{spyHole.End}, closedBy)
			assert.Equal(t, []bool{tt.warmup}, inWarmup)
		})
	}
}

// The warm-up is loaded with missing data allowed, so a client of a strict run can be
// told of an unexplained gap there, though one in the range fails the run.
func TestRunBacktest_AClientIsToldOfAnUnexplainedGapInTheWarmup(t *testing.T) {
	storetest.Root(t)
	holes2007(t) // GBPUSD lacks hours 0 and 1 of the 9th
	req := BacktestRequest{Instruments: []string{"GBPUSD"}, Interval: "h1",
		From: utc(2007, 1, 9, 3), To: utc(2007, 1, 10, 0), ResultsRoot: t.TempDir()}
	var told []strategy.Gap
	idle := func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil }
	ask := strategy.WithGaps(func(gaps []strategy.Gap) { told = append(told, gaps...) })

	got := runForClient(t, req, idle, nil, ask)

	require.NoError(t, got.runErr)
	require.NoError(t, got.clientErr)
	assert.Equal(t, []strategy.Gap{{Instrument: "GBPUSD", Kind: "unexplained", Start: utc(2007, 1, 9, 0), End: utc(2007, 1, 9, 2), Bars: 2}}, told)

	told = nil
	req.From = utc(2007, 1, 8, 0)
	got = runForClient(t, req, idle, nil, ask)
	require.ErrorIs(t, got.runErr, ErrNotLoadable)
	assert.Empty(t, told)
}

// quotesAt puts and builds one month of hourly quotes of the instrument at the times.
func quotesAt(t *testing.T, instrument string, at ...time.Time) {
	t.Helper()
	var rows []oanda.Record
	for _, x := range at {
		rows = append(rows, quote(x, "1.30000", 2))
	}
	y, m := at[0].Year(), at[0].Month()
	putRaw(t, instrument, y, m, rows...)
	ms := utc(y, m, 1, 0)
	buildCanonical(t, BuildRequest{Instruments: []string{instrument}, Interval: "h1", From: ms, To: ms.AddDate(0, 1, 0), BuiltAt: utc(2026, 11, 15, 12)})
}

// Unexplained bars missing across the start of the range are one warning, whole,
// wherever From falls in or after them, and a strict run completes (#869).
func TestRunBacktest_AnUnexplainedGapAcrossTheStartOfTheRangeIsOneWarning(t *testing.T) {
	t.Run("h1", func(t *testing.T) {
		storetest.Root(t)
		holes2007(t) // GBPUSD lacks hours 0 and 1 of the 9th
		want := []RunWarning{{Instrument: "GBPUSD", Kind: GapUnexplained, Start: utc(2007, 1, 9, 0), End: utc(2007, 1, 9, 2), Bars: 2}}
		for name, from := range map[string]time.Time{
			"it starts at From":        utc(2007, 1, 9, 0),
			"it straddles From":        utc(2007, 1, 9, 1),
			"From inside its last bar": utc(2007, 1, 9, 1).Add(30 * time.Minute),
			"it is all before From":    utc(2007, 1, 9, 2),
			"it is in the warm-up":     utc(2007, 1, 9, 3),
		} {
			t.Run(name, func(t *testing.T) {
				req := BacktestRequest{Instruments: []string{"GBPUSD"}, Interval: "h1", From: from, To: utc(2007, 1, 10, 0), ResultsRoot: t.TempDir()}

				res, err := RunBacktest(context.Background(), nil, req)

				require.NoError(t, err)
				assert.Equal(t, results.Completed, res.Status)
				assert.Equal(t, want, res.Warnings)
				require.NotNil(t, res.Summary().Missing)
				assert.Equal(t, 1, res.Summary().Missing.Gaps)
				assert.Equal(t, 2, res.Summary().Missing.MissingBars)
			})
		}
	})
	t.Run("d1", func(t *testing.T) {
		storetest.Root(t)
		var rows []oanda.Record
		// Sunday the 7th to Thursday the 11th, without the bar of Tuesday the 9th.
		for _, d := range []int{7, 8, 10, 11} {
			rows = append(rows, quote(utc(2024, 1, d, 22), "1.10000", 2))
		}
		key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawD1, Year: 2024, Month: time.January}
		require.NoError(t, oanda.WritePartition(context.Background(), key, rows, true))
		buildCanonical(t, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "d1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0), BuiltAt: utc(2026, 11, 15, 12)})
		want := []RunWarning{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 9, 22), End: utc(2024, 1, 10, 22), Bars: 1}}
		for name, from := range map[string]time.Time{
			"it starts at From":     utc(2024, 1, 9, 22),
			"it straddles From":     utc(2024, 1, 10, 0),
			"it is all before From": utc(2024, 1, 10, 22),
			"it is in the warm-up":  utc(2024, 1, 11, 22),
		} {
			t.Run(name, func(t *testing.T) {
				req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "d1", From: from, To: utc(2024, 1, 13, 0), ResultsRoot: t.TempDir()}

				res, err := RunBacktest(context.Background(), nil, req)

				require.NoError(t, err)
				assert.Equal(t, want, res.Warnings)
			})
		}
	})
	t.Run("d1 trade bars", func(t *testing.T) {
		storetest.Root(t)
		spyFebMarch2011(t, "20110228")
		open := func(m time.Month, d int) time.Time { return utc(2011, m, d, 14).Add(30 * time.Minute) }
		want := []RunWarning{{Instrument: "SPY", Kind: GapUnexplained, Start: open(2, 28), End: open(3, 1), Bars: 1}}
		for name, from := range map[string]time.Time{
			"it starts at From":     open(2, 28),
			"it straddles From":     utc(2011, 2, 28, 18),
			"it is all before From": utc(2011, 3, 1, 0),
		} {
			t.Run(name, func(t *testing.T) {
				req := spyMarch2011(t)
				req.From = from

				res, err := RunBacktest(context.Background(), nil, req)

				require.NoError(t, err)
				assert.Equal(t, want, res.Warnings)
			})
		}
	})
}

// What the calendar explains across the start of the range is still no warning, and
// with no bar on one side of it nothing is judged.
func TestRunBacktest_NothingUnexplainedAcrossTheStartOfTheRangeIsNoWarning(t *testing.T) {
	for name, tc := range map[string]struct {
		bars     []time.Time
		from, to time.Time
	}{
		"a weekend": {bars: []time.Time{utc(2024, 1, 5, 20), utc(2024, 1, 5, 21), utc(2024, 1, 7, 22), utc(2024, 1, 7, 23)},
			from: utc(2024, 1, 6, 0), to: utc(2024, 1, 8, 0)},
		"a year-end closure": {bars: []time.Time{utc(2024, 12, 24, 20), utc(2024, 12, 24, 21), utc(2024, 12, 26, 23)},
			from: utc(2024, 12, 25, 0), to: utc(2024, 12, 27, 0)},
		"no warm-up bar before the range starts late": {bars: []time.Time{utc(2024, 1, 9, 5), utc(2024, 1, 9, 6)},
			from: utc(2024, 1, 9, 0), to: utc(2024, 1, 9, 7)},
		"no bar after the warm-up's last": {bars: []time.Time{utc(2024, 1, 9, 5), utc(2024, 1, 9, 6)},
			from: utc(2024, 1, 9, 5), to: utc(2024, 1, 9, 12)},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			quotesAt(t, "EURUSD", tc.bars...)
			req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: tc.from, To: tc.to, ResultsRoot: t.TempDir()}

			res, err := RunBacktest(context.Background(), nil, req)

			require.NoError(t, err)
			assert.Empty(t, res.Warnings)
		})
	}
}

// A bar the regular session leaves out bounds a gap across the start of the range: it
// is not counted as missing, and what one load already judged is listed once. The
// second gap lies between two observed bars of one load, and fails a strict run where
// that load is the range's, so the run allows missing data.
func TestRunBacktest_AnExcludedBarBoundsAGapAcrossTheStartOfTheRange(t *testing.T) {
	friday, saturday := utc(2024, 1, 5, 19), utc(2024, 1, 6, 12)
	gap := func(s, e time.Time, n int) RunWarning {
		return RunWarning{Instrument: "EURUSD", Kind: GapUnexplained, Start: s, End: e, Bars: n}
	}
	before, after := gap(utc(2024, 1, 5, 20), utc(2024, 1, 5, 22), 2), gap(utc(2024, 1, 7, 22), utc(2024, 1, 7, 23), 1)
	bars := []time.Time{friday, saturday, utc(2024, 1, 7, 23)}
	for name, tc := range map[string]struct {
		from, to   time.Time
		asRecorded bool
		want       []RunWarning
	}{
		"it ends the warm-up":                 {from: utc(2024, 1, 6, 13), to: utc(2024, 1, 8, 0), want: []RunWarning{before, after}},
		"it starts the range":                 {from: utc(2024, 1, 5, 22), to: utc(2024, 1, 8, 0), want: []RunWarning{before, after}},
		"it is a bar like any as recorded":    {from: utc(2024, 1, 5, 22), to: utc(2024, 1, 8, 0), asRecorded: true, want: []RunWarning{before, after}},
		"and ends the warm-up as recorded so": {from: utc(2024, 1, 6, 13), to: utc(2024, 1, 8, 0), asRecorded: true, want: []RunWarning{before, after}},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			quotesAt(t, "EURUSD", bars...)
			req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: tc.from, To: tc.to,
				AllowMissing: true, AsRecorded: tc.asRecorded, ResultsRoot: t.TempDir()}

			res, err := RunBacktest(context.Background(), nil, req)

			require.NoError(t, err)
			assert.Equal(t, tc.want, res.Warnings)
		})
	}
}

// An instrument whose range holds only excluded bars adds nothing to the replay, and
// the bars missing before the first of them are still its warning.
func TestRunBacktest_ARangeOfOnlyExcludedBarsStillBoundsAGapFromTheWarmup(t *testing.T) {
	storetest.Root(t)
	quotesAt(t, "EURUSD", utc(2024, 1, 5, 19), utc(2024, 1, 6, 12))
	quotesAt(t, "GBPUSD", utc(2024, 1, 5, 19), utc(2024, 1, 5, 20), utc(2024, 1, 5, 21))
	req := BacktestRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1", From: utc(2024, 1, 5, 20), To: utc(2024, 1, 7, 0),
		ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 5, 20), End: utc(2024, 1, 5, 22), Bars: 2}}, res.Warnings)
}

// An excluded bar at the end of the warm-up bounds the gap before it, and the run is
// strict: nothing is missing between it and the range's first bar.
func TestRunBacktest_AStrictRunWhoseWarmupEndsInAnExcludedBar(t *testing.T) {
	storetest.Root(t)
	quotesAt(t, "EURUSD", utc(2024, 1, 5, 19), utc(2024, 1, 6, 12), utc(2024, 1, 7, 22))
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 6, 13), To: utc(2024, 1, 8, 0),
		ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{{Instrument: "EURUSD", Kind: GapUnexplained, Start: utc(2024, 1, 5, 20), End: utc(2024, 1, 5, 22), Bars: 2}}, res.Warnings)
}

// EMAX is told of a gap across the start of the range with the first bar after it: the
// entry it sends on that bar is flagged as resting on EMAs that span it.
func TestRunBacktest_EMAXIsToldOfAGapAcrossTheStartOfTheRange(t *testing.T) {
	storetest.Root(t)
	var warm, ranged []time.Time
	for h := range 24 {
		warm = append(warm, utc(2024, 1, 31, h))
	}
	for h := 2; h < 12; h++ { // Thursday the 1st lacks hours 0 and 1
		ranged = append(ranged, utc(2024, 2, 1, h))
	}
	price := 130000
	for _, month := range [][]time.Time{warm, ranged} {
		var rows []oanda.Record
		for _, at := range month {
			price += 10
			rows = append(rows, quote(at, fmt.Sprintf("%d.%05d", price/100000, price%100000), 2))
		}
		putRaw(t, "EURUSD", month[0].Year(), month[0].Month(), rows...)
	}
	buildCanonical(t, janToMar("EURUSD"))
	req := BacktestRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 2, 1, 0), To: utc(2024, 2, 2, 0), ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	missing := res.Summary().Missing
	require.NotNil(t, missing)
	assert.Equal(t, 1, missing.Gaps)
	assert.Zero(t, missing.WarmupGaps, "a bar of the range closes it")
	require.Len(t, missing.Open, 1)
	assert.True(t, missing.Open[0].Signal, "EMAX chose the side on EMAs it was told span the gap")
	assert.Equal(t, utc(2024, 2, 1, 3), missing.Open[0].EntryTime, "decided on the first bar after the gap, so kept")
}

// An instrument whose range starts late while another is already trading: a worker
// that asked is told of the gap with the first bar after it, and an entry it ordered
// before that bar is cancelled by the entry rule (#849).
func TestRunBacktest_AGapAcrossTheStartOfTheRangeCancelsAnEntryWaitingThroughIt(t *testing.T) {
	storetest.Root(t)
	at := func(d, h int) time.Time { return utc(2007, 1, d, h) }
	quotesAt(t, "EURUSD", at(8, 22), at(8, 23), at(9, 0), at(9, 1), at(9, 2), at(9, 3))
	quotesAt(t, "GBPUSD", at(8, 22), at(8, 23), at(9, 2), at(9, 3))
	req := BacktestRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1", From: at(9, 0), To: at(10, 0), ResultsRoot: t.TempDir()}
	var told []strategy.Gap
	var toldAt []time.Time // the bar the gap came with
	var waiting int
	var events []strategy.Event
	ask := strategy.WithGaps(func(gaps []strategy.Gap) { told, waiting = append(told, gaps...), len(gaps) })
	onBars := func(bars []marketdata.Bar, got []strategy.Event) ([]strategy.Order, error) {
		for range waiting {
			toldAt = append(toldAt, bars[0].Time.UTC())
		}
		waiting = 0
		events = append(events, got...)
		if !bars[0].Time.Equal(at(9, 0)) {
			return nil, nil
		}
		// A limit order: a market order needs a bar of its instrument to be sized.
		return []strategy.Order{{Instrument: "GBPUSD", Action: "open", Direction: "long", Type: "limit",
			Price: num.MustParsePrice("1.30100"), StopLoss: num.MustParsePrice("1.29000"), Ref: "late"}}, nil
	}

	got := runForClient(t, req, onBars, func([]marketdata.Bar) {}, ask)

	require.NoError(t, got.runErr)
	require.NoError(t, got.clientErr)
	assert.Equal(t, []strategy.Gap{{Instrument: "GBPUSD", Kind: "unexplained", Start: at(9, 0), End: at(9, 2), Bars: 2}}, told)
	assert.Equal(t, []time.Time{at(9, 2)}, toldAt)
	require.NotNil(t, got.run.Summary().Missing)
	assert.Equal(t, 1, got.run.Summary().Missing.EntriesCancelled)
	var cancelled []strategy.Event
	for _, e := range events {
		if e.Ref == "late" && e.Kind == "cancelled" {
			cancelled = append(cancelled, e)
		}
	}
	require.Len(t, cancelled, 1)
	assert.Contains(t, cancelled[0].Reason, "across a unexplained gap: 2 bars missing")
	assert.Zero(t, got.run.Summary().Trades)
	assert.Empty(t, got.run.Summary().Open)
}

// legacyTradeSPY puts the SPY d1 trade bars of one month, built from the Stooq rows, at
// the pre-version path of a fresh root, beside which other legacy partitions can lie.
func legacyTradeSPY(t *testing.T, year int, month time.Month, rows ...string) {
	t.Helper()
	storetest.Root(t)
	buildSPY(t, rows...)
	data, err := store.Read(currentPath(t, SourceStooq, "SPY", utc(year, month, 1, 0)))
	require.NoError(t, err)
	path, err := layout.Partition{Source: "stooq", Instrument: "SPY", Stage: layout.Canonical, Year: year, Month: month, Interval: "d1"}.Path()
	require.NoError(t, err)
	storetest.Root(t)
	require.NoError(t, store.Write(context.Background(), path, data))
}

// legacyQuoteSPY puts quote bars where SPY d1 of Stooq lies. No normal provider build
// path writes such a month (the generic Build used here does); a load accepts it.
func legacyQuoteSPY(t *testing.T, at ...time.Time) {
	t.Helper()
	var rows []marketdata.SourceRow
	for i, x := range at {
		r := quote(x, "1.10000", 2)
		rows = append(rows, marketdata.SourceRow{Row: i + 1, Complete: true, Bar: marketdata.Bar{Time: x, Volume: 100,
			Bid: marketdata.OHLC{Open: r.BidOpen, High: r.BidHigh, Low: r.BidLow, Close: r.BidClose},
			Ask: marketdata.OHLC{Open: r.AskOpen, High: r.AskHigh, Low: r.AskLow, Close: r.AskClose}}})
	}
	_, err := mdservice.Build(context.Background(), marketdata.SourcePartition{Source: "stooq", Instrument: "SPY", Interval: "d1",
		Year: at[0].Year(), Month: at[0].Month(), Fingerprint: "sha256:aaa", Rows: rows}, utc(2026, 11, 15, 12))
	require.NoError(t, err)
}

// A warm-up of which the regular session left out every bar is not checked against the
// range's data (warmupBars), so it can hold quote bars before a range of trade bars.
// The trade calendar cannot place them: the boundary is left unjudged, and the run
// completes as it did (#870 review).
func TestRunBacktest_AnExcludedOnlyQuoteWarmupBeforeTradeBarsIsNotJudged(t *testing.T) {
	for name, saturday := range map[string]time.Time{
		"before the calendar starts": utc(1998, 12, 26, 22),
		"inside the calendar":        utc(2011, 1, 29, 22),
	} {
		t.Run(name, func(t *testing.T) {
			// The first two sessions of the month after the Saturday.
			from := utc(saturday.Year(), saturday.Month()+1, 1, 0)
			days := []int{4, 5}
			if from.Year() == 2011 {
				days = []int{1, 2}
			}
			var rows []string
			for _, d := range days {
				rows = append(rows, fmt.Sprintf("SPY.US,D,%04d%02d%02d,000000,100.5,101.9,99.1,100,1000,0\r\n", from.Year(), int(from.Month()), d))
			}
			legacyTradeSPY(t, from.Year(), from.Month(), rows...)
			legacyQuoteSPY(t, saturday)
			req := BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
				From: from, To: from.AddDate(0, 0, days[1]), ResearchOnly: true, ResultsRoot: t.TempDir()}

			res, err := RunBacktest(context.Background(), nil, req)

			require.NoError(t, err)
			assert.Empty(t, res.Warnings)
			assert.Nil(t, res.Summary().Missing)
			require.Len(t, res.Session.Instruments, 1)
			require.NotNil(t, res.Session.Instruments[0].WarmupExcludedBars, "the warm-up was read")
			assert.Equal(t, 1, *res.Session.Instruments[0].WarmupExcludedBars)
		})
	}
}

// Quote bars under a trade source on both sides are not what it publishes, and the
// known holes of that source are written for its sessions: judging the boundary by the
// FX calendar would list a gap over one of them, which no series may.
func TestRunBacktest_QuoteBarsUnderATradeSourceAreNotJudgedAcrossTheBoundary(t *testing.T) {
	storetest.Root(t)
	legacyQuoteSPY(t, utc(2011, 1, 31, 22))
	legacyQuoteSPY(t, utc(2011, 2, 21, 22))
	req := BacktestRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2011, 2, 1, 0), To: utc(2011, 2, 23, 0), ResearchOnly: true, ResultsRoot: t.TempDir()}

	res, err := RunBacktest(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, []RunWarning{spyHole}, res.Warnings, "the known hole, and nothing judged by the FX calendar")
}
