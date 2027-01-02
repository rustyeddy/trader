package trader

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wave is an hourly series of the instrument whose closes follow the given
// points, each bar opening at the previous close: up, then down, so a
// short/long EMA crossover happens on both.
func wave(instrument string, scale int64, points ...int64) marketdata.Series {
	s := marketdata.Series{Source: "test", Instrument: instrument, Interval: "h1"}
	prev := points[0]
	for h, p := range points {
		s.Bars = append(s.Bars, hbar(instrument, hour(h), prev*scale, p*scale))
		prev = p
	}
	return s
}

var upThenDown = []int64{100000, 100000, 100000, 100000, 100500, 101000, 101500, 101000, 100500, 100000, 99500, 99000}

func TestRunSeries_TradesTwoInstrumentsOnOneAccountAndSummarises(t *testing.T) {
	captureLogs(t)
	eur, gbp := wave("EURUSD", 1, upThenDown...), wave("GBPUSD", 2, upThenDown...)

	res, err := RunSeries(context.Background(), "oanda h1 test", time.Time{}, gbp, eur)

	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), "oanda h1 test: 24 bars")
	assert.Contains(t, out.String(), "orders: submitted")
	assert.NotContains(t, out.String(), "submitted 0,", "the crossovers produced orders")
}

func TestRunSeries_IsTheSameWhateverTheSeriesOrder(t *testing.T) {
	captureLogs(t)
	eur, gbp := wave("EURUSD", 1, upThenDown...), wave("GBPUSD", 2, upThenDown...)
	write := func(series ...marketdata.Series) string {
		res, err := RunSeries(context.Background(), "x", time.Time{}, series...)
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, res.Write(&out))
		return out.String()
	}

	assert.Equal(t, write(eur, gbp), write(gbp, eur))
}

func TestRunSeries_LeavesTheCallersSeriesAlone(t *testing.T) {
	captureLogs(t)
	eur := wave("EURUSD", 1, upThenDown...)
	want := append([]marketdata.Bar(nil), eur.Bars...)

	_, err := RunSeries(context.Background(), "x", time.Time{}, eur)

	require.NoError(t, err)
	assert.Equal(t, want, eur.Bars)
}

func TestRunSeries_RefusesWhatItCannotRunWithAClearError(t *testing.T) {
	noSource := wave("EURUSD", 1, upThenDown...)
	noSource.Source = ""
	crossed := wave("EURUSD", 1, upThenDown...)
	crossed.Bars[2].Bid = marketdata.OHLC{Open: px(100100), High: px(100100), Low: px(100100), Close: px(100100)}
	crossed.Bars[2].Ask = marketdata.OHLC{Open: px(100000), High: px(100000), Low: px(100000), Close: px(100000)}
	daily := wave("GBPUSD", 2, upThenDown...)
	daily.Interval = "d1"
	otherSource := wave("GBPUSD", 2, upThenDown...)
	otherSource.Source = "other"
	for name, tc := range map[string]struct {
		series []marketdata.Series
		want   string
		is     error
	}{
		"no series":           {nil, "no series", nil},
		"no market":           {[]marketdata.Series{wave("EURGBP", 1, upThenDown...)}, "EURGBP", errUnknownInstrument},
		"invalid series":      {[]marketdata.Series{noSource}, "EURUSD", marketdata.ErrInvalidSeries},
		"crossed bid and ask": {[]marketdata.Series{crossed}, "EURUSD", marketdata.ErrCrossed},
		"mixed intervals":     {[]marketdata.Series{wave("EURUSD", 1, upThenDown...), daily}, "one interval", nil},
		"mixed sources":       {[]marketdata.Series{wave("EURUSD", 1, upThenDown...), otherSource}, "one source", nil},
		"same instrument two": {[]marketdata.Series{wave("EURUSD", 1, upThenDown...), wave("EURUSD", 1, upThenDown...)}, "twice", nil},
	} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)

			res, err := RunSeries(context.Background(), "x", time.Time{}, tc.series...)

			require.Error(t, err)
			assert.Nil(t, res)
			assert.Contains(t, err.Error(), tc.want)
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
		})
	}
}

func TestRunSeries_ACancelledContextStopsTheRun(t *testing.T) {
	captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := RunSeries(ctx, "x", time.Time{}, wave("EURUSD", 1, upThenDown...))

	require.ErrorIs(t, err, context.Canceled)
}

func TestRunSeries_WarmBarsPrefillTheIndicatorsAndAreNotCounted(t *testing.T) {
	captureLogs(t)
	s := wave("EURUSD", 1, 100000, 100100, 100200, 100300, 100400, 100500) // rising throughout
	traded := func(withWarm bool) string {
		series := s
		if !withWarm {
			series.Bars = s.Bars[4:] // only the two bars that are traded
		}
		res, err := RunSeries(context.Background(), "x", s.Bars[4].Time, series)
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, res.Write(&out))
		return out.String()
	}

	warm, cold := traded(true), traded(false)

	assert.Contains(t, warm, "x: 2 bars", "the four warm-up bars are not counted")
	assert.Contains(t, cold, "x: 2 bars")
	assert.NotContains(t, warm, "submitted 0,", "with the EMAs prefilled the trend is traded from the first bar")
	assert.Contains(t, cold, "submitted 0,", "cold, two bars are too few for the long EMA")
}

// A mid price half a tick from a whole tick, which an odd bid/ask spread gives,
// trades like any other: only order prices are rounded, and the series passed in
// is not changed.
func TestRunSeries_RunsOnHalfTickMidsWithoutChangingThem(t *testing.T) {
	captureLogs(t)
	s := wave("EURUSD", 1, upThenDown...)
	half := num.MustParsePrice("0.000005")
	for i := range s.Bars {
		for _, p := range []*num.Price{&s.Bars[i].Mid.Open, &s.Bars[i].Mid.High, &s.Bars[i].Mid.Low, &s.Bars[i].Mid.Close} {
			v, err := p.Add(half)
			require.NoError(t, err)
			*p = v
		}
	}
	want := append([]marketdata.Bar(nil), s.Bars...)

	res, err := RunSeries(context.Background(), "x", time.Time{}, s)

	require.NoError(t, err, "no off-tick order stops the run")
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.NotContains(t, out.String(), "submitted 0,")
	assert.NotContains(t, out.String(), "rejected 1", "no order was refused")
	assert.Equal(t, want, s.Bars, "the observations are untouched")
}

// The real-data tests below replay canonical OANDA bars that were copied byte for
// byte from the archive into testdata/data (see testdata/data/PROVENANCE.md), read
// back through the public market-data read path (marketdata/service.Load) as any
// consumer reads them. They need no archive, credential or network, so they run in
// CI; the same read path over the whole archive is the optional smoke test in
// docs/real-data-replay.md.

var (
	utc = time.UTC
	// The one week of March 2024 in which the US moved to daylight saving time
	// (Sunday 10 March), and the January 2007 window in which OANDA has no EURUSD
	// candles for 22 hours while it has every GBPUSD candle.
	marchFrom, marchTo = time.Date(2024, 3, 1, 0, 0, 0, 0, utc), time.Date(2024, 4, 1, 0, 0, 0, 0, utc)
	janFrom, janTo     = time.Date(2007, 1, 1, 0, 0, 0, 0, utc), time.Date(2007, 2, 1, 0, 0, 0, 0, utc)
)

// copyFixtureTree copies the checked-in real data into dst, so a test reads it
// through the store at a root of its own and never changes the fixture.
func copyFixtureTree(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if filepath.Ext(path) != ".csv" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	}))
}

// loadReal reads one instrument's real H1 bars for [from, to) through the public
// market-data read path, with the strict default policy: a month that is missing,
// bad or stale, or a gap the calendar and the reviewed list do not explain, fails.
func loadReal(t *testing.T, instrument string, from, to time.Time) mdservice.LoadResult {
	t.Helper()
	copyFixtureTree(t, filepath.Join("testdata", "data"), storetest.Root(t))
	res, err := mdservice.Load(context.Background(), mdservice.LoadRequest{
		Source: "oanda", Instrument: instrument, Interval: "h1", From: from, To: to})
	require.NoError(t, err)
	return res
}

func realPair(t *testing.T, from, to time.Time) (eur, gbp marketdata.Series) {
	t.Helper()
	return loadReal(t, "EURUSD", from, to).Series, loadReal(t, "GBPUSD", from, to).Series
}

// engineSeries is realPair as the engine takes it in (RunSeries does the same):
// under the engine keys, every price series as it was.
func engineSeries(t *testing.T, load func(*testing.T, time.Time, time.Time) (marketdata.Series, marketdata.Series), from, to time.Time) (marketdata.Series, marketdata.Series) {
	t.Helper()
	markets, err := defaultCatalog()
	require.NoError(t, err)
	a, b := load(t, from, to)
	for _, s := range []*marketdata.Series{&a, &b} {
		s.Bars = slices.Clone(s.Bars)
		require.NoError(t, markets.normalize(s))
	}
	return a, b
}

func TestRealData_PublicReadPathYieldsCanonicalBarsWithTheirProvenance(t *testing.T) {
	for _, instrument := range []string{"EURUSD", "GBPUSD"} {
		res := loadReal(t, instrument, marchFrom, marchTo)

		s := res.Series
		assert.Equal(t, "oanda", s.Source)
		assert.Equal(t, instrument, s.Instrument)
		assert.Equal(t, "h1", s.Interval)
		require.NoError(t, s.Validate())
		require.Len(t, res.Months, 1)
		assert.Equal(t, mdservice.Loaded, res.Months[0].State)
		assert.Equal(t, len(s.Bars), res.Months[0].Good)
		assert.Equal(t, 505, len(s.Bars), "March 2024 H1 in the archive's canonical file")
		for _, g := range res.Gaps {
			assert.NotEqual(t, mdservice.Unexplained, g.Kind, "no gap is unexplained: %v", g)
		}
		for _, b := range s.Bars {
			assert.Equal(t, b.Time.Add(time.Hour), b.AvailableAt, "persisted availability is the close of the hour")
			assert.False(t, b.Bid.IsZero() || b.Ask.IsZero() || b.Mid.IsZero(), "bid, ask and mid are all present")
		}
	}
}

func TestRealData_FramesGroupByPersistedAvailabilityInInstrumentOrder(t *testing.T) {
	eur, gbp := realPair(t, marchFrom, marchTo)

	var got []frame
	for f, err := range frames(mergedBars(context.Background(), gbp, eur)) {
		require.NoError(t, err)
		got = append(got, f)
	}

	require.NotEmpty(t, got)
	total := 0
	for i, f := range got {
		if i > 0 {
			assert.True(t, f.availableAt.After(got[i-1].availableAt), "frames are strictly ascending")
		}
		for j, b := range f.bars {
			assert.True(t, b.AvailableAt.Equal(f.availableAt), "a frame holds only the bars available at its instant")
			assert.True(t, b.Time.Before(f.availableAt), "a bar still open at the instant is never in the frame")
			if j > 0 {
				assert.Less(t, f.bars[j-1].Instrument, b.Instrument, "one bar per instrument, in instrument order")
			}
		}
		total += len(f.bars)
	}
	assert.Equal(t, len(eur.Bars)+len(gbp.Bars), total, "every bar is delivered once and none is added")
	assert.Equal(t, 505, len(got), "the two pairs share every hour of the month: one frame each")
}

func TestRealData_AMissingInstrumentIsAbsentFromItsFramesNotFilled(t *testing.T) {
	eur, gbp := realPair(t, janFrom, janTo)
	// OANDA has no EURUSD candle opening from 2007-01-08 23:00Z to 2007-01-09 20:00Z.
	holeStart, holeEnd := time.Date(2007, 1, 8, 23, 0, 0, 0, utc), time.Date(2007, 1, 9, 21, 0, 0, 0, utc)
	for _, b := range eur.Bars {
		require.False(t, !b.Time.Before(holeStart) && b.Time.Before(holeEnd), "the fixture's EURUSD hole: %s", b.Time)
	}

	sparse, both := 0, 0
	for f, err := range frames(mergedBars(context.Background(), eur, gbp)) {
		require.NoError(t, err)
		opened := f.availableAt.Add(-time.Hour)
		if !opened.Before(holeStart) && opened.Before(holeEnd) {
			sparse++
			require.Len(t, f.bars, 1, "frame %s", f.availableAt)
			assert.Equal(t, "GBPUSD", f.bars[0].Instrument)
			assert.True(t, f.bars[0].Time.Equal(opened), "the GBPUSD bar of that hour, not an older one")
		} else if len(f.bars) == 2 {
			both++
		}
	}

	assert.Equal(t, 22, sparse, "22 sparse frames: one per missing EURUSD hour")
	assert.Positive(t, both)
}

func TestRealData_TheStrategySeesEachBarOnlyOnceItHasClosedAndNothingCarriedForward(t *testing.T) {
	eur, gbp := engineSeries(t, realPair, janFrom, janTo)
	rec := &recordingStrategy{}
	tr, _ := pairTrader(usd(10000), rec)

	require.NoError(t, (&backtest{}).runSeries(context.Background(), tr, gbp, eur))

	require.NotEmpty(t, rec.calls)
	delivered := map[string]int{}
	var prev time.Time
	for _, call := range rec.calls {
		at := call[0].AvailableAt
		assert.True(t, at.After(prev), "calls are in availability order, one per instant")
		prev = at
		for _, b := range call {
			assert.True(t, b.AvailableAt.Equal(at))
			assert.True(t, b.Time.Add(time.Hour).Equal(at), "the bar had closed when it was delivered, so no open or future bar was used")
			delivered[b.Instrument]++
		}
	}
	assert.Equal(t, len(eur.Bars), delivered["EURUSD"], "no EURUSD bar was synthesized for its hole")
	assert.Equal(t, len(gbp.Bars), delivered["GBPUSD"])
}

func TestRealData_ReplayAcrossTheDaylightSavingChangeFollowsPersistedAvailability(t *testing.T) {
	eur, gbp := realPair(t, marchFrom, marchTo)
	// The week closes Friday 17:00 New York: 22:00Z in winter. It reopens Sunday 17:00:
	// 22:00Z before the change (3 March) and 21:00Z after it (10 March).
	opens := map[time.Time]bool{}
	for _, b := range eur.Bars {
		if b.Time.Weekday() == time.Sunday {
			opens[b.Time] = true
		}
	}
	assert.True(t, opens[time.Date(2024, 3, 3, 22, 0, 0, 0, utc)], "reopening before the change")
	assert.True(t, opens[time.Date(2024, 3, 10, 21, 0, 0, 0, utc)], "reopening after the change, an hour earlier in UTC")

	var instants []time.Time
	for f, err := range frames(mergedBars(context.Background(), eur, gbp)) {
		require.NoError(t, err)
		instants = append(instants, f.availableAt)
	}

	assert.True(t, slices.IsSortedFunc(instants, func(a, b time.Time) int { return a.Compare(b) }))
	assert.Contains(t, instants, time.Date(2024, 3, 10, 22, 0, 0, 0, utc), "the first frame after the change is at 22:00Z, the close of the 21:00Z bar")
	assert.NotContains(t, instants, time.Date(2024, 3, 10, 21, 0, 0, 0, utc), "nothing is available at 21:00Z, when the first bar opens")
}

func TestRealData_RunSeriesIsDeterministicWhateverTheSeriesOrder(t *testing.T) {
	captureLogs(t)
	eur, gbp := realPair(t, marchFrom, marchTo)
	write := func(series ...marketdata.Series) string {
		res, err := RunSeries(context.Background(), "oanda h1 2024-03", time.Time{}, series...)
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, res.Write(&out))
		return out.String()
	}

	first := write(eur, gbp)

	assert.Equal(t, first, write(eur, gbp), "a repeat run")
	assert.Equal(t, first, write(gbp, eur), "the other order")
	assert.Contains(t, first, "oanda h1 2024-03: 1010 bars")
	// Both markets have an entry buffer (#754), so EMAX trades both. The one
	// rejections are entries past their bound; EMAX, told of one, sends no close
	// for it later (#756). EMAX decides on the unrounded mids, every fill trades on
	// its side of the quotes (#761) and is rounded to a whole tick against the
	// order (#750). Before #761 (entries and closes on the mid) this month realized
	// -$108.26 over 212 trades; the difference is the spread paid.
	assert.Contains(t, first, "orders: submitted 638, filled 423, rejected 2, cancelled 211, pending 2", "EMAX traded the real month")
	assert.Contains(t, first, "trades: closed 211, wins 50, losses 160, break-even 1")
	assert.Contains(t, first, "money: realized -$408.56, unrealized $8.25, balance $9591.44, equity $9599.69", "the result is reproducible to the cent")
}

func TestRealData_ATRStudyReadsTheSamePublicSeries(t *testing.T) {
	eur, _ := realPair(t, marchFrom, marchTo)
	const window = 14

	obs, err := runATRStudy(seriesBars(context.Background(), eur), window)

	require.NoError(t, err)
	require.Len(t, obs, len(eur.Bars)-window, "one value per bar once the window and the close before it are known")
	assert.True(t, obs[0].opened.Equal(eur.Bars[window].Time), "the first value waits for a full window of closed bars")
	again, err := runATRStudy(seriesBars(context.Background(), eur), window)
	require.NoError(t, err)
	assert.Equal(t, obs, again)
}

// recordingStrategy keeps what each callback was shown and trades nothing.
type recordingStrategy struct{ calls [][]marketdata.Bar }

func (*recordingStrategy) name() string { return "recording" }
func (*recordingStrategy) init() error  { return nil }
func (r *recordingStrategy) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	r.calls = append(r.calls, slices.Clone(bars))
	return nil, nil
}

// Through the engine's own entry, quoted data keeps its bid and ask for the
// broker's resting exits (#750): every traded bar of the March 2024 fixture is
// quoted, the summary says so, and every fill names its basis, the mid for EMAX's
// market entries and closes and the exit side for any stop.
func TestRealData_AQuotedRunRecordsThePriceBasis(t *testing.T) {
	captureLogs(t)
	eur, gbp := realPair(t, marchFrom, marchTo)
	var journal bytes.Buffer

	res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, eur, gbp)

	require.NoError(t, err)
	s := res.Summary()
	assert.Equal(t, FillPricePolicyTradingSide, s.Settings.FillPricePolicy)
	assert.Equal(t, []PriceSeries{{Instrument: "EURUSD", Bars: 505, QuotedBars: 505},
		{Instrument: "GBPUSD", Bars: 505, QuotedBars: 505}}, s.PriceSeries)
	bases := map[string]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
		var l journalLine
		require.NoError(t, json.Unmarshal(line, &l))
		if l.State != "filled" {
			continue
		}
		require.NotEmpty(t, l.PriceBasis, "every fill names its basis: %s", line)
		assert.False(t, l.Spread.IsZero(), "a fill on a quoted bar journals its spread: %s", line)
		bases[l.Cause+" "+l.Direction+" "+l.PriceBasis]++
	}
	t.Logf("fills by cause, direction and basis: %v", bases)
	// Every bar is quoted, so every fill trades on its side (#761): an open long
	// and a short's exit buy at the ask, an open short and a long's exit sell at
	// the bid. A strategy close names no direction; it is on a side all the same.
	for k := range bases {
		switch k {
		case "strategy long ask", "strategy short bid", "strategy  bid", "strategy  ask",
			"stop loss long bid", "stop loss short ask", "take profit long bid", "take profit short ask":
		default:
			assert.Fail(t, "a fill off its side", "%s", k)
		}
	}
}

// quote gives every bar of s a bid spread points below its mid and an ask the
// same above, so the mid is still their midpoint.
func quote(s marketdata.Series, spread int64) marketdata.Series {
	s.Bars = slices.Clone(s.Bars)
	shift := func(o marketdata.OHLC, by int64) marketdata.OHLC {
		return marketdata.OHLC{Open: px(points(o.Open) + by), High: px(points(o.High) + by),
			Low: px(points(o.Low) + by), Close: px(points(o.Close) + by)}
	}
	for i := range s.Bars {
		s.Bars[i].Bid, s.Bars[i].Ask = shift(s.Bars[i].Mid, -spread), shift(s.Bars[i].Mid, spread)
	}
	return s
}

// The built-in EMAX decides on the whole bar too (#750): each open asks for the
// close it saw, a mid half a tick off a whole one, and is sized at the close of
// the side it trades (#761): the ask's for a long, the bid's for a short, here
// 3.5 points either side of that mid and on a whole tick. Every fill is on a
// whole tick.
func TestRunSeriesWith_TheBuiltInStrategySeesTheWholeBarAndTradesWholeTicks(t *testing.T) {
	captureLogs(t)
	walk := halfTicks(t, randomWalk("EURUSD", 110000, 300, 5))
	var journal bytes.Buffer

	_, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, walk)

	require.NoError(t, err)
	byOrder := map[int][]journalLine{}
	fills := 0
	for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
		var l journalLine
		require.NoError(t, json.Unmarshal(line, &l))
		byOrder[l.Order] = append(byOrder[l.Order], l)
		if l.State == "filled" {
			fills++
			assert.True(t, onTick(t, l.FillPrice), "order %d filled at %s", l.Order, l.FillPrice)
		}
	}
	opens := map[string]int{}
	for n, lines := range byOrder {
		req := lines[0]
		if req.Action != "open" || req.Cause != "strategy" {
			continue
		}
		require.Equal(t, "requested", req.State)
		assert.False(t, onTick(t, req.Price), "order %d asked at the mid it saw, %s", n, req.Price)
		halfSpread := num.MustParsePrice("0.000035") // halfTicks quotes a 7-point spread
		want, err := req.Price.Sub(halfSpread)
		if req.Direction == "long" {
			want, err = req.Price.Add(halfSpread)
		}
		require.NoError(t, err)
		require.True(t, onTick(t, want))
		require.Greater(t, len(lines), 1)
		assert.Equal(t, "sized", lines[1].State)
		assert.Equal(t, want, lines[1].Price, "order %d, %s: sized from %s", n, req.Direction, req.Price)
		opens[req.Direction]++
	}
	assert.Positive(t, opens["long"], "a long was opened")
	assert.Positive(t, opens["short"], "a short was opened")
	assert.Positive(t, fills)
}

// End to end through RunSeriesWith: EMAX buys at 1.00500 with its stop at
// 0.99495, and a later bar's mid dips to 0.99500, five points above the stop, while
// its bid, 10 points below the mid, passes it. On the mid alone the position is
// still open; with the quotes the stop fills at its level, on the bid.
func TestRunSeriesWith_AStopTheBidReachesFillsOnTheBid(t *testing.T) {
	captureLogs(t)
	mids := wave("EURUSD", 1, 100000, 100000, 100000, 100000, 100500, 101000, 101500, 101500, 101500)
	mids.Bars[7].Mid.Low = px(99500)
	run := func(s marketdata.Series) (Summary, []journalLine) {
		var journal bytes.Buffer
		res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, s)
		require.NoError(t, err)
		var stops []journalLine
		for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
			var l journalLine
			require.NoError(t, json.Unmarshal(line, &l))
			if l.State == "filled" && l.Cause == "stop loss" {
				stops = append(stops, l)
			}
		}
		return res.Summary(), stops
	}

	plain, none := run(mids)
	quoted, stops := run(quote(mids, 10))

	assert.Empty(t, none, "the mid stayed above the stop")
	assert.Len(t, plain.Open, 1)
	assert.Equal(t, []PriceSeries{{Instrument: "EURUSD", Bars: 9, QuotedBars: 0}}, plain.PriceSeries)
	require.Len(t, stops, 1)
	assert.Equal(t, px(99495), stops[0].FillPrice)
	assert.Equal(t, basisBid, stops[0].PriceBasis)
	assert.Empty(t, quoted.Open)
	assert.Equal(t, []PriceSeries{{Instrument: "EURUSD", Bars: 9, QuotedBars: 9}}, quoted.PriceSeries)
}

// AUDUSD end to end through the public entry point (#770), on bid/ask bars with a
// 7-point half spread. EMAX decides long on the 14:00 close, mid 0.70350, so the
// open is sized at the ask close, 0.70357, against its stop 0.69647 and AUDUSD's
// 3-pip buffer: 1% of 10,000 USD over 0.00740 is 13,513 units, which risk
// 95.9423 USD to the stop at the sizing price and 99.9962 at the bound, 0.70387,
// both within the 100 USD budget. The next bar opens 2 pips higher, so the fill is
// at the ask open, 0.70377, inside the bound, risking 98.6449. EMAX closes on the
// bid open, 0.71043: 13,513 x 0.00666 = 89.99658 USD, booked in USD with no
// conversion. A gap of 3.1 pips is past the bound, and the open is rejected.
func TestRunSeriesWith_AnAUDUSDRoundTripTradesOnItsSidesInUSD(t *testing.T) {
	captureLogs(t)
	run := func(fillOpen int64) (Summary, map[int][]journalLine) {
		mids := wave("AUDUSD", 1, 70000, 70000, 70000, 70000, 70350, 70700, 71050, 71400, 71750, 71400, 71050, 70700)
		mids.Bars[5].Mid.Open = px(fillOpen) // the bar the long fills on
		var journal bytes.Buffer
		res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, quote(mids, 7))
		require.NoError(t, err)
		byOrder := map[int][]journalLine{}
		for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
			var l journalLine
			require.NoError(t, json.Unmarshal(line, &l))
			byOrder[l.Order] = append(byOrder[l.Order], l)
		}
		return res.Summary(), byOrder
	}
	money := func(s string) *num.Money { m := num.MustParseMoney(s, usdCurrency); return &m }
	stateOf := func(lines []journalLine, state string) journalLine {
		t.Helper()
		for _, l := range lines {
			if l.State == state {
				return l
			}
		}
		require.Failf(t, "no line", "state %s in %+v", state, lines)
		return journalLine{}
	}

	s, orders := run(70370)

	open := orders[1]
	require.Equal(t, "requested", open[0].State)
	assert.Equal(t, "AUDUSD", open[0].Instrument)
	assert.Equal(t, "long", open[0].Direction)
	assert.Equal(t, px(69647), open[0].StopLoss)
	sized := stateOf(open, "sized")
	assert.Equal(t, px(70357), sized.Price, "sized at the ask close")
	assert.Equal(t, qty(13513), sized.Units)
	assert.Equal(t, "risk", sized.BindingLimit)
	assert.Equal(t, px(30), *sized.EntryBuffer)
	assert.Equal(t, px(70387), sized.PriceBound)
	assert.Equal(t, money("95.9423"), sized.PlannedRisk)
	assert.Equal(t, money("99.9962"), sized.RiskAtBound)
	budget := num.MustParseMoney("100", usdCurrency) // 1% of 10,000
	for _, risk := range []*num.Money{sized.PlannedRisk, sized.RiskAtBound} {
		c, err := risk.Cmp(budget)
		require.NoError(t, err)
		assert.LessOrEqual(t, c, 0, "%s is within the budget", risk)
	}
	filled := stateOf(open, "filled")
	assert.Equal(t, px(70377), filled.FillPrice)
	assert.Equal(t, basisAsk, filled.PriceBasis)
	assert.Equal(t, px(14), filled.Spread)
	assert.Equal(t, money("98.6449"), filled.RiskAtFill)

	closed := stateOf(orders[3], "filled")
	assert.Equal(t, "close", closed.Action)
	assert.Equal(t, px(71043), closed.FillPrice)
	assert.Equal(t, basisBid, closed.PriceBasis)
	assert.Equal(t, "sim-1", closed.OpenOrder)
	assert.Nil(t, closed.ExcessLoss)
	assert.Equal(t, 1, s.Wins)
	assert.Equal(t, num.MustParseMoney("89.99658", usdCurrency), s.Realized)
	assert.Equal(t, num.MustParseMoney("10089.99658", usdCurrency), s.Balance)
	assert.Equal(t, []PriceSeries{{Instrument: "AUDUSD", Bars: 12, QuotedBars: 12}}, s.PriceSeries)
	assert.Equal(t, "short", orders[4][0].Direction, "the crossover down opens a short")
	assert.Equal(t, px(70693), stateOf(orders[4], "sized").Price, "sized at the bid close")

	s, orders = run(70381) // the ask opens at 0.70388, a point past the bound

	assert.Equal(t, "rejected", orders[1][len(orders[1])-1].State)
	assert.Equal(t, 1, s.Orders.OutsideBound)
	assert.Equal(t, 0, s.Trades)
}

// NZDUSD end to end through the public entry point (#775), on bid/ask bars with a
// 7-point half spread. EMAX decides long on the 14:00 close, mid 0.60300, so the
// open is sized at the ask close, 0.60307, against its stop 0.59697 and NZDUSD's
// 4-pip buffer: 1% of 10,000 USD over 0.00650 is 15,384 units, which risk
// 93.8424 USD to the stop at the sizing price and 99.996 at the bound, 0.60347,
// both within the 100 USD budget. The next bar opens 2 pips higher, so the fill is
// at the ask open, 0.60327, inside the bound, risking 96.9192. EMAX closes on the
// bid open, 0.60893: 15,384 x 0.00566 = 87.07344 USD, booked in USD with no
// conversion. A gap of 4.1 pips is past the bound, and the open is rejected.
func TestRunSeriesWith_AnNZDUSDRoundTripTradesOnItsSidesInUSD(t *testing.T) {
	captureLogs(t)
	run := func(fillOpen int64) (Summary, map[int][]journalLine) {
		mids := wave("NZDUSD", 1, 60000, 60000, 60000, 60000, 60300, 60600, 60900, 61200, 61500, 61200, 60900, 60600)
		mids.Bars[5].Mid.Open = px(fillOpen) // the bar the long fills on
		var journal bytes.Buffer
		res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, quote(mids, 7))
		require.NoError(t, err)
		byOrder := map[int][]journalLine{}
		for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
			var l journalLine
			require.NoError(t, json.Unmarshal(line, &l))
			byOrder[l.Order] = append(byOrder[l.Order], l)
		}
		return res.Summary(), byOrder
	}
	money := func(s string) *num.Money { m := num.MustParseMoney(s, usdCurrency); return &m }
	stateOf := func(lines []journalLine, state string) journalLine {
		t.Helper()
		for _, l := range lines {
			if l.State == state {
				return l
			}
		}
		require.Failf(t, "no line", "state %s in %+v", state, lines)
		return journalLine{}
	}

	s, orders := run(60320)

	open := orders[1]
	require.Equal(t, "requested", open[0].State)
	assert.Equal(t, "NZDUSD", open[0].Instrument)
	assert.Equal(t, "long", open[0].Direction)
	assert.Equal(t, px(59697), open[0].StopLoss)
	sized := stateOf(open, "sized")
	assert.Equal(t, px(60307), sized.Price, "sized at the ask close")
	assert.Equal(t, qty(15384), sized.Units)
	assert.Equal(t, "risk", sized.BindingLimit)
	assert.Equal(t, px(40), *sized.EntryBuffer)
	assert.Equal(t, px(60347), sized.PriceBound)
	assert.Equal(t, money("93.8424"), sized.PlannedRisk)
	assert.Equal(t, money("99.996"), sized.RiskAtBound)
	budget := num.MustParseMoney("100", usdCurrency) // 1% of 10,000
	for _, risk := range []*num.Money{sized.PlannedRisk, sized.RiskAtBound} {
		c, err := risk.Cmp(budget)
		require.NoError(t, err)
		assert.LessOrEqual(t, c, 0, "%s is within the budget", risk)
	}
	filled := stateOf(open, "filled")
	assert.Equal(t, px(60327), filled.FillPrice)
	assert.Equal(t, basisAsk, filled.PriceBasis)
	assert.Equal(t, px(14), filled.Spread)
	assert.Equal(t, money("96.9192"), filled.RiskAtFill)

	closed := stateOf(orders[3], "filled")
	assert.Equal(t, "close", closed.Action)
	assert.Equal(t, px(60893), closed.FillPrice)
	assert.Equal(t, basisBid, closed.PriceBasis)
	assert.Equal(t, "sim-1", closed.OpenOrder)
	assert.Nil(t, closed.ExcessLoss)
	assert.True(t, closed.ConversionRate.IsZero(), "NZDUSD is quoted in USD: no conversion")
	assert.Equal(t, 1, s.Wins)
	assert.Equal(t, num.MustParseMoney("87.07344", usdCurrency), s.Realized)
	assert.Equal(t, num.MustParseMoney("10087.07344", usdCurrency), s.Balance)
	assert.Equal(t, []PriceSeries{{Instrument: "NZDUSD", Bars: 12, QuotedBars: 12}}, s.PriceSeries)
	assert.Equal(t, "short", orders[4][0].Direction, "the crossover down opens a short")
	assert.Equal(t, px(60593), stateOf(orders[4], "sized").Price, "sized at the bid close")

	s, orders = run(60341) // the ask opens at 0.60348, a point past the bound

	assert.Equal(t, "rejected", orders[1][len(orders[1])-1].State)
	assert.Equal(t, 1, s.Orders.OutsideBound)
	assert.Equal(t, 0, s.Trades)
}

// The USD-base pairs end to end through the public entry point (#771, #775,
// ADR-096): EMAX trades a quoted wave of USDCAD, USDCHF and USDJPY (in yen, at its
// 0.001 tick) on the USD account. Every amount the journal and the summary give is
// in USD, and each close's can be recomputed from its own line: its quote-currency
// profit or loss is its units times the move from the entry fill to the exit
// fill, and its USD is that divided by the recorded rate, rounded once at 1e-8.
// The account journal names the quotes each open position was marked with. The
// same run journals the same bytes again. A EURUSD run's journal has none of the
// conversion fields.
func TestRunSeriesWith_AUSDBaseRunIsInUSDAndReproducibleFromItsJournal(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		key    string
		quote  string
		mids   marketdata.Series
		spread int64 // in points, each side of the mid
	}{
		{"USDCAD", "CAD", wave("USDCAD", 1, 132000, 132000, 132000, 132000, 132350, 132700, 133050, 133400, 133750, 133400, 133050, 132700, 132350, 132000), 7},
		{"USDCHF", "CHF", wave("USDCHF", 1, 90000, 90000, 90000, 90000, 90350, 90700, 91050, 91400, 91750, 91400, 91050, 90700, 90350, 90000), 7},
		// 150.000 yen moving 0.35 a bar, with the bid and ask 0.007 either side.
		{"USDJPY", "JPY", wave("USDJPY", 100, 150000, 150000, 150000, 150000, 150350, 150700, 151050, 151400, 151750, 151400, 151050, 150700, 150350, 150000), 700},
	} {
		t.Run(tc.key, func(t *testing.T) {
			quoteCurrency := num.MustParseCurrency(tc.quote)
			run := func() (*Result, []byte, []byte) {
				var journal, accounts bytes.Buffer
				res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal, Account: &accounts}, "x", time.Time{}, quote(tc.mids, tc.spread))
				require.NoError(t, err)
				return res, journal.Bytes(), accounts.Bytes()
			}
			res, journal, accounts := run()
			s := res.Summary()

			var lines []journalLine
			for _, line := range bytes.Split(bytes.TrimSpace(journal), []byte("\n")) {
				var l journalLine
				require.NoError(t, json.Unmarshal(line, &l))
				lines = append(lines, l)
			}
			entries := map[string]journalLine{} // filled opens, by id
			realized := zeroMoney(usdCurrency)
			closes := 0
			for _, l := range lines {
				switch {
				case l.State == "sized" && l.PlannedRisk != nil:
					assert.False(t, l.RiskRate.IsZero(), "a sized open records its risk rate")
				case l.State == "filled" && l.Action == "open":
					assert.False(t, l.RiskRate.IsZero(), "the filled open records its risk rate")
					entries[l.ID] = l
				case l.State == "filled" && l.Action == "close":
					closes++
					entry, ok := entries[l.OpenOrder]
					require.True(t, ok)
					require.NotNil(t, l.PnLQuote)
					require.NotNil(t, l.PnL)
					dist, up, err := priceDiff(l.FillPrice, entry.FillPrice)
					require.NoError(t, err)
					quoted := must1(dist.MulQuantity(l.Units, quoteCurrency))
					if up != (entry.Direction == "long") {
						quoted = mneg(quoted)
					}
					assert.Equal(t, quoted, *l.PnLQuote, "units x the move, in the quote currency")
					assert.Equal(t, usdOf(new(big.Rat).Quo(ratM(quoted), ratP(l.ConversionRate))), *l.PnL, "divided by the recorded rate")
					want := basisAsk // a gain at the ask, a loss at the bid
					if sign, _ := moneySign(quoted); sign < 0 {
						want = basisBid
					}
					assert.Equal(t, want, l.ConversionSide)
					realized = madd(realized, *l.PnL)
				}
			}
			require.Positive(t, closes, "the run closed at least one position")
			assert.Equal(t, realized, s.Realized, "the summary's realized is the journal's USD")
			assert.Equal(t, usdCurrency, s.Balance.Currency())

			var withQuotes int
			for _, line := range bytes.Split(bytes.TrimSpace(accounts), []byte("\n")) {
				var l accountLine
				require.NoError(t, json.Unmarshal(line, &l))
				if l.Open > 0 {
					require.Contains(t, l.Quotes, tc.key, "an open position names its mark quote")
					withQuotes++
				} else {
					assert.Empty(t, l.Quotes)
				}
			}
			assert.Positive(t, withQuotes)

			_, again, againAccounts := run()
			assert.Equal(t, string(journal), string(again), "the same run journals the same bytes")
			assert.Equal(t, string(accounts), string(againAccounts))
		})
	}

	var eurJournal bytes.Buffer
	_, err := RunSeriesWith(context.Background(), RunOptions{Journal: &eurJournal}, "x", time.Time{}, quote(wave("EURUSD", 1, upThenDown...), 7))
	require.NoError(t, err)
	for _, field := range []string{"risk_rate", "spread_allowance", "pnl_quote", `"pnl"`, "conversion_"} {
		assert.NotContains(t, eurJournal.String(), field, "a market in the account currency converts nothing")
	}
}

// spyDays is a Stooq SPY daily series (ADR-095) of trade bars only, one per
// weekday from Monday 4 March 2024: each opens at 09:30 New York (14:30 UTC) and is
// available at the 16:00 close (21:00 UTC). Each day is open, high, low, close.
func spyDays(days ...[4]string) marketdata.Series {
	s := marketdata.Series{Source: "stooq", Instrument: "SPY", Interval: "d1"}
	day := time.Date(2024, 3, 4, 14, 30, 0, 0, time.UTC)
	for _, d := range days {
		for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			day = day.AddDate(0, 0, 1)
		}
		s.Bars = append(s.Bars, marketdata.Bar{Instrument: "SPY", Time: day, AvailableAt: day.Add(6*time.Hour + 30*time.Minute),
			Trade: marketdata.OHLC{Open: num.MustParsePrice(d[0]), High: num.MustParsePrice(d[1]),
				Low: num.MustParsePrice(d[2]), Close: num.MustParsePrice(d[3])}, Volume: 1000})
		day = day.AddDate(0, 0, 1)
	}
	return s
}

// spyScenario is the fixed-data SPY scenario (#736): EMAX's first signal is short
// and is refused; its long, decided at the 13 March close of 104, fills at the
// next session's open, 104.5, on the trade series; the 18 March open gaps below its
// stop, 102.96, and the stop fills at that open, 101; the next short is refused;
// the next long, decided at the 22 March close of 110.5, would fill at the 25 March
// open of 113, past its 2% bound of 112.71, and is rejected.
var spyScenario = spyDays(
	[4]string{"100", "100.5", "99.5", "100"},    // Mon 4 March
	[4]string{"100", "100.2", "98.8", "99"},     // Tue 5
	[4]string{"99", "99.1", "97.9", "98"},       // Wed 6
	[4]string{"98", "98.1", "96.9", "97"},       // Thu 7: short, refused
	[4]string{"97", "97.1", "95.9", "96"},       // Fri 8
	[4]string{"96.5", "98.2", "96.4", "98"},     // Mon 11
	[4]string{"98.5", "101.2", "98.4", "101"},   // Tue 12
	[4]string{"101.5", "104.2", "101.4", "104"}, // Wed 13: long decided at 104
	[4]string{"104.5", "106.2", "104.4", "106"}, // Thu 14: fills at the open, 104.5
	[4]string{"105", "107.2", "104.9", "107"},   // Fri 15: the stop holds
	[4]string{"101", "101.5", "99", "100"},      // Mon 18: gaps through the stop, filled at 101
	[4]string{"100", "100.5", "99", "99.5"},     // Tue 19: short, refused
	[4]string{"99.5", "101.2", "99.4", "101"},   // Wed 20
	[4]string{"101", "103.2", "100.9", "103"},   // Thu 21
	[4]string{"110", "111", "109", "110.5"},     // Fri 22: long decided at 110.5, bound 112.71
	[4]string{"113", "114", "112", "113.5"},     // Mon 25: opens past the bound, rejected
	[4]string{"113.5", "114", "113", "113.8"},   // Tue 26
)

// runSPYScenario runs spyScenario, accepted as research-only, and returns its
// result, its journal and its account journal.
func runSPYScenario(t *testing.T) (*Result, string, string) {
	t.Helper()
	var journal, account bytes.Buffer
	res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal, Account: &account, ResearchOnly: true},
		"spy", time.Time{}, spyScenario)
	require.NoError(t, err)
	return res, journal.String(), account.String()
}

func TestRunSeriesWith_SPYTradeBarsScenario(t *testing.T) {
	captureLogs(t)
	res, journal, _ := runSPYScenario(t)

	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Equal(t, `spy: 17 bars
  orders: submitted 3, filled 2, rejected 3, cancelled 0, pending 0
  trades: closed 1, wins 0, losses 1, break-even 0
  money: realized -$112.00, unrealized $0.00, balance $9888.00, equity $9888.00
  open: none
  evidence: research-only (adjusted-prices, no-bid-or-ask, costs-none)
`, out.String())

	lines := journalLines(t, journal)
	byOrder := func(order int, state string) map[string]any {
		t.Helper()
		for _, l := range lines {
			if l["order"] == float64(order) && l["state"] == state {
				return l
			}
		}
		t.Fatalf("no %s line for order %d", state, order)
		return nil
	}
	// The first short is refused before it is sized: no share is sold short.
	assert.Equal(t, "short sale of a share: SPY", byOrder(1, "rejected")["reason"])
	assert.Equal(t, "2024-03-07T14:30:00Z", byOrder(1, "requested")["time"])
	// The long is sized at its decision close, 104: a 1.04 stop distance (1%) and a
	// 2.08 entry buffer (2% of 104), so 100 of risk / 3.12 = 32 whole shares.
	sized := byOrder(2, "sized")
	assert.Equal(t, "32", sized["units"])
	assert.Equal(t, "risk", sized["binding_limit"])
	assert.Equal(t, "2.08", sized["entry_buffer"])
	assert.Equal(t, "106.08", sized["price_bound"])
	assert.Equal(t, map[string]any{"amount": "33.28", "currency": "USD"}, sized["planned_risk"])
	assert.Equal(t, map[string]any{"amount": "99.84", "currency": "USD"}, sized["risk_at_bound"])
	// It fills at the next session's open on the trade series, with no spread.
	fill := byOrder(2, "filled")
	assert.Equal(t, "2024-03-14T14:30:00Z", fill["time"])
	assert.Equal(t, "104.5", fill["fill_price"])
	assert.Equal(t, "trade", fill["price_basis"])
	assert.NotContains(t, fill, "spread", "a trade bar has no spread")
	// The stop, 104 less 1.04, is gapped through: it fills at the open, 101.
	assert.Equal(t, "102.96", byOrder(3, "requested")["price"])
	stop := byOrder(3, "filled")
	assert.Equal(t, "2024-03-18T14:30:00Z", stop["time"])
	assert.Equal(t, "101", stop["fill_price"])
	assert.Equal(t, "trade", stop["price_basis"])
	assert.Equal(t, map[string]any{"amount": "78.72", "currency": "USD"}, stop["excess_loss"], "32 x (104.5 - 101) = 112, less 33.28 planned")
	assert.Equal(t, "short sale of a share: SPY", byOrder(4, "rejected")["reason"])
	// The last long would open past its bound, 110.5 + 2.21, and is rejected.
	assert.Equal(t, "112.71", byOrder(5, "sized")["price_bound"])
	assert.Equal(t, "fill price outside the entry bound: SPY would fill at 113, the bound is 112.71", byOrder(5, "rejected")["reason"])

	s := res.Summary()
	assert.Equal(t, &Evidence{Class: EvidenceResearchOnly, Reasons: []string{"adjusted-prices", "no-bid-or-ask", "costs-none"}}, s.Evidence)
	assert.Equal(t, 1, s.Orders.OutsideBound)
	assert.Equal(t, []PriceSeries{{Instrument: "SPY", Bars: 17, QuotedBars: 0}}, s.PriceSeries)
	// Equity peaked at 10080 (32 x (107 - 104.5)) on 15 March and fell to 9888.
	require.NotNil(t, s.MaxDrawdown)
	assert.Equal(t, num.MustParseMoney("192", usdCurrency), s.MaxDrawdown.Amount)
	assert.Equal(t, num.MustParseRate("1.9047619"), s.MaxDrawdown.Pct)
	assert.Equal(t, num.MustParseRate("-1.12"), s.NetReturnPct)
	require.Len(t, s.Settings.Instruments, 5)
	i := slices.IndexFunc(s.Settings.Instruments, func(l InstrumentLimits) bool { return l.Instrument == "SPY" })
	require.GreaterOrEqual(t, i, 0)
	spy := s.Settings.Instruments[i]
	assert.Equal(t, rateOne, spy.MarginRate)
	assert.Equal(t, num.MustParseRate("0.02"), *spy.EntryBufferRate)
	assert.Nil(t, spy.EntryBuffer)
	assert.Equal(t, ConversionNone, spy.Conversion)
}

// The same frozen bars give the same run, byte for byte: the journal, the account
// journal and the summary. Nothing in them is wall-clock time.
func TestRunSeriesWith_SPYTradeBarsScenarioIsDeterministic(t *testing.T) {
	captureLogs(t)
	first, journal1, account1 := runSPYScenario(t)
	second, journal2, account2 := runSPYScenario(t)

	assert.Equal(t, journal1, journal2)
	assert.Equal(t, account1, account2)
	assert.Equal(t, first.Summary(), second.Summary())
}

func TestRunSeriesWith_AStooqRunMustBeAcceptedAsResearchOnly(t *testing.T) {
	captureLogs(t)
	var journal bytes.Buffer

	_, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "spy", time.Time{}, spyScenario)

	require.ErrorIs(t, err, ErrResearchOnly)
	assert.Contains(t, err.Error(), "adjusted-prices, no-bid-or-ask, costs-none")
	assert.Empty(t, journal.String(), "nothing is traded")
}

func TestRequireAccepted_AFuturesRunNeedsAcceptance(t *testing.T) {
	c, err := futuresCatalog(feesPerSide("2.50", "0.62"), contracts(t, "ESH2024")...)
	require.NoError(t, err)

	err = requireAccepted("databento", c.evidence(), false)

	require.ErrorIs(t, err, ErrResearchOnly)
	assert.Contains(t, err.Error(), "databento bars are research-only (no-bid-or-ask, assumed-margin, no-daily-settlement)")
	assert.NoError(t, requireAccepted("databento", c.evidence(), true))
	assert.NoError(t, requireAccepted("oanda", nil, false), "no evidence needs no acceptance")
}

func TestRunSeriesWith_TheSourceChoosesTheMarkets(t *testing.T) {
	captureLogs(t)
	fx := spyScenario
	fx.Source = "oanda"
	_, err := RunSeriesWith(context.Background(), RunOptions{ResearchOnly: true}, "spy", time.Time{}, fx)
	require.ErrorIs(t, err, errUnknownInstrument, "SPY is not an FX market")

	eur := wave("EURUSD", 1, upThenDown...)
	eur.Source = "stooq"
	_, err = RunSeriesWith(context.Background(), RunOptions{ResearchOnly: true}, "eur", time.Time{}, eur)
	require.ErrorIs(t, err, errUnknownInstrument, "a Stooq run has the US ETFs alone")

	eur.Source = "oanda"
	_, err = RunSeriesWith(context.Background(), RunOptions{ResearchOnly: true}, "mixed", time.Time{}, eur, spyScenario)
	require.ErrorContains(t, err, "a run trades one source")
}

// summaryKeys is Summary as the JSON object a run record keeps. The additive
// trade-statistics keys are read from it by name, so a Summary that does not yet
// carry them fails these tests on the absent key, not at compile time.
func summaryKeys(t *testing.T, s Summary) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// assertTradeStats checks the four keys against the given values: a nil value is
// JSON null, anything else is compared as its own JSON encoding (num.Money, num.Rate).
func assertTradeStats(t *testing.T, s Summary, avgWin, avgLoss, factor, expectancy any) {
	t.Helper()
	got := summaryKeys(t, s)
	for key, want := range map[string]any{"average_win": avgWin, "average_loss": avgLoss,
		"profit_factor": factor, "expectancy": expectancy} {
		raw, ok := got[key]
		require.True(t, ok, "summary JSON has the key %q", key)
		wantJSON, err := json.Marshal(want)
		require.NoError(t, err)
		assert.JSONEq(t, string(wantJSON), string(raw), key)
	}
}

// A run that closed nothing has nothing to average or divide: all four are null,
// not zero. The AUDUSD wave's long is refused one point past its bound (#770).
func TestSummaryJSON_NoClosedTradesGivesNullTradeStatistics(t *testing.T) {
	captureLogs(t)
	mids := wave("AUDUSD", 1, 70000, 70000, 70000, 70000, 70350, 70700, 71050, 71400, 71750, 71400, 71050, 70700)
	mids.Bars[5].Mid.Open = px(70381)

	res, err := RunSeriesWith(context.Background(), RunOptions{}, "x", time.Time{}, quote(mids, 7))

	require.NoError(t, err)
	s := res.Summary()
	require.Equal(t, 0, s.Trades)
	assertTradeStats(t, s, nil, nil, nil, nil)
}

// Only winners: no losers means no average loss and no profit factor (a gross
// profit over nothing is not a number); the average win and the expectancy are the
// one trade's profit, 13,513 x 0.00666 = 89.99658 USD (#770).
func TestSummaryJSON_OnlyWinnersHasNullAverageLossAndProfitFactor(t *testing.T) {
	captureLogs(t)
	mids := wave("AUDUSD", 1, 70000, 70000, 70000, 70000, 70350, 70700, 71050, 71400, 71750, 71400, 71050, 70700)
	mids.Bars[5].Mid.Open = px(70370)

	res, err := RunSeriesWith(context.Background(), RunOptions{}, "x", time.Time{}, quote(mids, 7))

	require.NoError(t, err)
	s := res.Summary()
	require.Equal(t, 1, s.Wins)
	require.Equal(t, 0, s.Losses)
	require.Equal(t, 0, s.BreakEven)
	win := num.MustParseMoney("89.99658", usdCurrency)
	require.Equal(t, win, s.Realized, "the only closed trade is the whole of realized")
	assertTradeStats(t, s, win, nil, nil, win)
}

// Only losers: no average win, a profit factor of zero (there are losses and no
// profit), and the signed loss as both average loss and expectancy. The SPY
// scenario's one close is 32 x (104.5 - 101) = 112 USD lost.
func TestSummaryJSON_OnlyLosersHasNullAverageWinAndZeroProfitFactor(t *testing.T) {
	captureLogs(t)
	res, _, _ := runSPYScenario(t)

	s := res.Summary()

	require.Equal(t, 0, s.Wins)
	require.Equal(t, 1, s.Losses)
	require.Equal(t, 0, s.BreakEven)
	loss := num.MustParseMoney("-112", usdCurrency)
	require.Equal(t, loss, s.Realized)
	assertTradeStats(t, s, nil, loss, num.MustParseRate("0"), loss)
}

// A mixed run with a break-even trade: the real March 2024 EURUSD and GBPUSD
// replay (50 wins, 160 losses, 1 break-even). Each close's profit is recomputed
// from its own journal lines (units x the move from entry fill to exit fill, in
// USD, which both pairs are quoted in), then:
//
//	average_win   = gross profit / wins          (positive)
//	average_loss  = gross loss / losses          (negative)
//	profit_factor = gross profit / |gross loss|  (a rate)
//	expectancy    = realized / all closed trades (the break-even one counts)
func TestSummaryJSON_MixedRunHasExactAveragesProfitFactorAndExpectancy(t *testing.T) {
	captureLogs(t)
	eur, gbp := realPair(t, marchFrom, marchTo)
	var journal bytes.Buffer

	res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &journal}, "x", time.Time{}, eur, gbp)

	require.NoError(t, err)
	s := res.Summary()
	require.Equal(t, 50, s.Wins)
	require.Equal(t, 160, s.Losses)
	require.Equal(t, 1, s.BreakEven)
	entries := map[string]journalLine{}
	profit, loss, all := new(big.Rat), new(big.Rat), new(big.Rat)
	wins, losses, closed := 0, 0, 0
	for _, line := range bytes.Split(bytes.TrimSpace(journal.Bytes()), []byte("\n")) {
		var l journalLine
		require.NoError(t, json.Unmarshal(line, &l))
		switch {
		case l.State == "filled" && l.Action == "open":
			entries[l.ID] = l
		case l.State == "filled" && l.Action == "close":
			entry, ok := entries[l.OpenOrder]
			require.True(t, ok)
			dist, up, err := priceDiff(l.FillPrice, entry.FillPrice)
			require.NoError(t, err)
			pnl := must1(dist.MulQuantity(l.Units, usdCurrency))
			if up != (entry.Direction == "long") {
				pnl = mneg(pnl)
			}
			r := ratM(pnl)
			all.Add(all, r)
			closed++
			switch r.Sign() {
			case 1:
				profit.Add(profit, r)
				wins++
			case -1:
				loss.Add(loss, r)
				losses++
			}
		}
	}
	require.Equal(t, s.Trades, closed)
	require.Equal(t, s.Wins, wins)
	require.Equal(t, s.Losses, losses)
	require.Equal(t, s.Realized, usdOf(all), "the journal's closes add up to the summary's realized")

	avgWin := usdOf(new(big.Rat).Quo(profit, big.NewRat(int64(wins), 1)))
	avgLoss := usdOf(new(big.Rat).Quo(loss, big.NewRat(int64(losses), 1)))
	expectancy := usdOf(new(big.Rat).Quo(all, big.NewRat(int64(closed), 1)))
	grossLoss := new(big.Rat).Neg(loss)
	factor, err := num.MustParseRate(round8(profit)).DivRate(num.MustParseRate(round8(grossLoss)))
	require.NoError(t, err)
	assert.Positive(t, ratM(avgWin).Sign())
	assert.Negative(t, ratM(avgLoss).Sign())
	assertTradeStats(t, s, avgWin, avgLoss, factor, expectancy)
}

// journalLines decodes a journal, one JSON object per line.
func journalLines(t *testing.T, journal string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(journal), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		lines = append(lines, m)
	}
	return lines
}

// withHole removes the bars from..to-1 and lists the hole they leave as a
// known hole of the series.
func withHole(s marketdata.Series, from, to int) marketdata.Series {
	out := s
	out.Bars = append(slices.Clone(s.Bars[:from]), s.Bars[to:]...)
	out.Gaps = []marketdata.Gap{{Instrument: s.Instrument, Kind: marketdata.GapKnownHole,
		Start: s.Bars[from].Time, End: s.Bars[to].Time, Bars: to - from}}
	return out
}

// A gap in the warm-up, or across its boundary, changes no order, fill, trade or journal:
// the run is byte for byte the run over the same bars with no gap listed, but for the
// report of what was not observed (the summary's "missing" and its text lines). Every
// order is decided after such a gap. A gap inside the range can cancel an entry (#849) and
// is tested where the rule is.
func TestRunSeriesWith_AGapBeforeTheTradedRangeChangesNothingItWrites(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name     string
		from, to int
		tradeAt  time.Time
	}{
		{"inside the warm-up", 2, 4, hour(6)},
		{"across the boundary", 4, 8, hour(6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(withGaps bool) (summary, journal, account string) {
				eur, gbp := withHole(wave("EURUSD", 1, upThenDown...), tc.from, tc.to), wave("GBPUSD", 2, upThenDown...)
				if !withGaps {
					eur.Gaps = nil
				}
				var j, a bytes.Buffer
				res, err := RunSeriesWith(context.Background(), RunOptions{Journal: &j, Account: &a}, "x", tc.tradeAt, eur, gbp)
				require.NoError(t, err)
				sum := res.Summary()
				sum.Missing = nil // the report of the gap is the one addition; see exposure_test.go
				b, err := json.Marshal(sum)
				require.NoError(t, err)
				return string(b), j.String(), a.String()
			}
			s1, j1, a1 := run(false)
			s2, j2, a2 := run(true)
			assert.Equal(t, s1, s2)
			assert.Equal(t, j1, j2)
			assert.Equal(t, a1, a2)
			assert.NotEmpty(t, j1, "the run traded")
		})
	}
}
