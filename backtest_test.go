package trader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/num"
	remotestrat "github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptStrategy returns a fixed order per bar index (nil means no order) and
// records the bars it was shown.
type scriptStrategy struct {
	orders []*order
	seen   []marketdata.Bar
}

func (s *scriptStrategy) name() string { return "script" }

func (s *scriptStrategy) init() error { return nil }

func (s *scriptStrategy) onBar(_ context.Context, b marketdata.Bar) *order {
	i := len(s.seen)
	s.seen = append(s.seen, b)
	if i < len(s.orders) && s.orders[i] != nil {
		s.orders[i].Time = b.Time // a strategy stamps its orders with the bar
		return s.orders[i]
	}
	return nil
}

func (s *scriptStrategy) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, s.onBar)
}

// openOrder is a valid open-long order for EURUSD.
func openOrder() *order {
	return &order{Time: testStart, instrument: "EURUSD", direction: long, action: open, orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900)}
}

// eurBars is closes for EURUSD, the instrument the test account can size.
func eurBars(vals ...float64) []marketdata.Bar {
	bars := closes(vals...)
	for i := range bars {
		bars[i].Instrument = "EURUSD"
	}
	return bars
}

// runTrader runs the bars through a trader built on the strategy.
func runTrader(ctx context.Context, tr *trader, strat strategy, bars iter.Seq2[marketdata.Bar, error]) error {
	tr.strategy = strat
	return (&backtest{}).run(ctx, bars, tr)
}

// opens returns n distinct valid open orders, one per bar.
func opens(n int) []*order {
	orders := make([]*order, n)
	for i := range orders {
		orders[i] = openOrder()
	}
	return orders
}

func seq(bars []marketdata.Bar, errAt int, err error) iter.Seq2[marketdata.Bar, error] {
	return func(yield func(marketdata.Bar, error) bool) {
		for i, b := range bars {
			if i == errAt {
				yield(marketdata.Bar{}, err)
				return
			}
			if !yield(b, nil) {
				return
			}
		}
	}
}

func TestBacktestRun_AcceptedRequests(t *testing.T) {
	captureLogs(t)
	bars := eurBars(1.1, 1.2, 1.3)
	o1 := openOrder()
	o3 := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}
	strat := &scriptStrategy{orders: []*order{o1, nil, o3}}
	tr := newTestTrader()
	// Bars 10% apart: the open fills far from where it was sized, which the
	// aggregate risk limit would reject at the fill; this test is about the run.
	aboutAnotherLimit(tr.account)

	err := runTrader(context.Background(), tr, strat, seq(bars, -1, nil))

	require.NoError(t, err)
	assert.Equal(t, bars, strat.seen, "every bar reaches the strategy")
	assert.Equal(t, stateFilled, o1.state, "filled on the bar after it was made")
	assert.Equal(t, stateSubmitted, o3.state, "made on the last bar, so still waiting")
	assert.Equal(t, "a", o1.accountID)
}

func TestBacktestRun_NoOrderNothingSubmitted(t *testing.T) {
	strat := &scriptStrategy{} // returns nil on every bar
	tr := newTestTrader()

	require.NoError(t, runTrader(context.Background(), tr, strat, seq(eurBars(1.1, 1.2, 1.3), -1, nil)))
	assert.Len(t, strat.seen, 3)
	assert.Zero(t, tr.broker.seq, "nothing reached the broker")
}

func TestBacktestRun_NoBarsNoCalls(t *testing.T) {
	strat := &scriptStrategy{}

	require.NoError(t, runTrader(context.Background(), newTestTrader(), strat, seq(nil, -1, nil)))
	assert.Empty(t, strat.seen)
}

func TestBacktestRun_RecordsLifecycleInHistory(t *testing.T) {
	captureLogs(t)
	o := openOrder()
	strat := &scriptStrategy{orders: []*order{nil, o}}
	bars := eurBars(1.1, 1.2)

	require.NoError(t, runTrader(context.Background(), newTestTrader(), strat, seq(bars, -1, nil)))

	require.Len(t, o.history, 3)
	for _, e := range o.history {
		assert.Equal(t, bars[1].Time, e.time, "history carries the bar time, not the wall clock")
	}
	assert.Equal(t, []orderState{stateRequested, stateSized, stateSubmitted},
		[]orderState{o.history[0].state, o.history[1].state, o.history[2].state})
}

func TestBacktestRun_FatalHandlerErrorStopsRun(t *testing.T) {
	captureLogs(t)
	strat := &scriptStrategy{orders: opens(4)}
	tr := &trader{broker: newBroker("t", testMarkets()), account: newAccount("ghost", usd(1000), testMarkets())} // the broker has no such account

	err := runTrader(context.Background(), tr, strat, seq(eurBars(1.1, 1.2, 1.3, 1.4), -1, nil))

	require.ErrorIs(t, err, errUnknownAccount)
	assert.Len(t, strat.seen, 1, "no bars processed after the failure")
}

func TestBacktestRun_FatalHandlerErrorHasInstrumentAndTimeContext(t *testing.T) {
	captureLogs(t)
	strat := &scriptStrategy{orders: []*order{nil, openOrder()}}
	tr := &trader{broker: newBroker("t", testMarkets()), account: newAccount("ghost", usd(1000), testMarkets())}

	err := runTrader(context.Background(), tr, strat, seq(eurBars(1.1, 1.2, 1.3), -1, nil))

	require.ErrorIs(t, err, errUnknownAccount, "cause preserved")
	assert.Contains(t, err.Error(), "EURUSD")
	assert.Contains(t, err.Error(), "2010-01-05", "time of the second bar")
}

func TestBacktestRun_FatalErrorIsNotLoggedAsRejection(t *testing.T) {
	logs := captureLogs(t)
	o := openOrder()
	tr := &trader{broker: newBroker("t", testMarkets()), account: newAccount("ghost", usd(1000), testMarkets())}

	err := runTrader(context.Background(), tr, &scriptStrategy{orders: []*order{o}}, seq(eurBars(1.1, 1.2), -1, nil))

	require.Error(t, err)
	assert.NotContains(t, logs.String(), "order rejected")
	assert.Equal(t, stateRequested, o.state, "a fatal error is not recorded as a rejection")
}

func TestBacktestRun_DataErrorStopsRun(t *testing.T) {
	boom := errors.New("bad data")
	strat := &scriptStrategy{}

	err := runTrader(context.Background(), newTestTrader(), strat, seq(eurBars(1.1, 1.2, 1.3), 2, boom))

	require.ErrorIs(t, err, boom)
	assert.Len(t, strat.seen, 2, "bars before the error are processed, none after")
}

func TestBacktestRun_DataErrorHasContext(t *testing.T) {
	boom := errors.New("bad data")

	// error on the first bar: nothing processed yet
	err := runTrader(context.Background(), newTestTrader(), &scriptStrategy{}, seq(eurBars(1.1, 1.2), 0, boom))
	require.ErrorIs(t, err, boom)

	// error after bars were processed: mentions the last good bar
	err = runTrader(context.Background(), newTestTrader(), &scriptStrategy{}, seq(eurBars(1.1, 1.2, 1.3), 2, boom))
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "EURUSD")
	assert.Contains(t, err.Error(), "2010-01-05", "last successfully processed bar")
}

// cancelStrategy cancels the context as it sees its first bar.
type cancelStrategy struct {
	scriptStrategy
	cancel context.CancelFunc
}

func (s *cancelStrategy) onBar(ctx context.Context, b marketdata.Bar) *order {
	s.cancel()
	return s.scriptStrategy.onBar(ctx, b)
}

func (s *cancelStrategy) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, s.onBar)
}

func TestBacktestRun_ContextCancelled(t *testing.T) {
	md := marketdata.Series{Bars: eurBars(1.1, 1.2, 1.3, 1.4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strat := &cancelStrategy{cancel: cancel}

	err := runTrader(ctx, newTestTrader(), strat, seriesBars(ctx, md))

	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, strat.seen, 1)
}

// captureLogs routes the default slog logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestBacktestRun_ExpectedRejectionIsRecordedLoggedAndRunContinues(t *testing.T) {
	logs := captureLogs(t)
	o := openOrder()
	strat := &scriptStrategy{orders: []*order{o}}

	err := runTrader(context.Background(), newTestTraderWithBalance(usd(0)), strat, seq(eurBars(1.1, 1.2, 1.3), -1, nil))

	require.NoError(t, err, "a margin rejection must not stop the run")
	assert.Len(t, strat.seen, 3, "bars after the rejection are still processed")

	assert.Equal(t, stateRejected, o.state)
	require.Len(t, o.history, 2)
	assert.Equal(t, stateRequested, o.history[0].state)
	assert.Equal(t, stateRejected, o.history[1].state)
	assert.Contains(t, o.history[1].reason, "insufficient margin")
	assert.Equal(t, closes(1)[0].Time, o.history[1].time, "stamped with the bar time")

	out := logs.String()
	assert.Contains(t, out, "to=rejected", "the state change is logged too")
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "order rejected")
	assert.Contains(t, out, "insufficient margin available")
	assert.Contains(t, out, "time=2010-01-04")
	assert.Contains(t, out, "instrument=EURUSD")
	assert.Contains(t, out, "action=open")
	assert.Contains(t, out, "direction=long")
}

func TestBacktestRun_OrderTooSmallIsARejectionToo(t *testing.T) {
	captureLogs(t)
	// A balance of 1 buys less than one unit: a rejection, not a failure.
	o := openOrder()

	err := runTrader(context.Background(), newTestTraderWithBalance(usd(1)), &scriptStrategy{orders: []*order{o, nil}}, seq(eurBars(1.1, 1.2), -1, nil))

	require.NoError(t, err)
	assert.Equal(t, stateRejected, o.state)
}

func TestBacktestRun_InvalidOrderStopsRunBeforeSizing(t *testing.T) {
	bad := &order{Time: testStart, instrument: "EURUSD", action: open, orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900)} // open without a direction
	strat := &scriptStrategy{orders: []*order{nil, bad, openOrder()}}
	tr := newTestTrader()

	err := runTrader(context.Background(), tr, strat, seq(eurBars(1.1, 1.2, 1.3, 1.4), -1, nil))

	require.ErrorIs(t, err, errInvalidOrder)
	assert.Contains(t, err.Error(), "EURUSD")
	assert.Contains(t, err.Error(), "2010-01-05", "time of the offending bar")
	assert.Len(t, strat.seen, 2, "no bars processed after the invalid order")
	assert.Empty(t, bad.history, "an invalid order is never recorded as requested")
	assert.Zero(t, tr.broker.seq)
}

func TestBacktestRun_OpenWithoutAStopStopsRunBeforeSizing(t *testing.T) {
	// The strategy, not the account, must set the stop.
	noStop := &order{Time: testStart, instrument: "EURUSD", direction: long, action: open, orderType: marketOrder, price: eurusd1_10}
	strat := &scriptStrategy{orders: []*order{nil, noStop, openOrder()}}

	err := runTrader(context.Background(), newTestTrader(), strat, seq(eurBars(1.1, 1.2, 1.3, 1.4), -1, nil))

	require.ErrorIs(t, err, errInvalidOrder)
	assert.Contains(t, err.Error(), "stop loss")
	assert.Contains(t, err.Error(), "2010-01-05", "time of the offending bar")
	assert.Len(t, strat.seen, 2, "no bars processed after the invalid order")
	assert.Empty(t, noStop.history)
}

// rejectFirstOpen wraps a strategy, records every order it emits with the bar
// index, and starves the account of margin until the bar after its first open,
// so that open is rejected and every later one is accepted.
type rejectFirstOpen struct {
	strategy
	act  *account
	cash money
	bars int
	got  []*order
	at   []int
}

func (s *rejectFirstOpen) onBar(ctx context.Context, b marketdata.Bar) *order {
	if len(s.got) > 0 {
		s.act.balance = s.cash // margin becomes available on the bar after the open
	}
	o := first(s.strategy.onBars(ctx, []marketdata.Bar{b}))
	if o != nil {
		s.got = append(s.got, o)
		s.at = append(s.at, s.bars)
	}
	s.bars++
	return o
}

func (s *rejectFirstOpen) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, s.onBar)
}

func actions(orders []*order) (as []action) {
	for _, o := range orders {
		as = append(as, o.action)
	}
	return as
}

func newRejectFirstOpen(t *testing.T) (*trader, *rejectFirstOpen) {
	t.Helper()
	tr := newTestTrader()
	// These price series swing far enough to wipe out the account; the tests
	// are about missed entries, not liquidation.
	tr.broker.margin = func(*account) (marginStatus, error) { return marginHealthy, nil }
	s := &rejectFirstOpen{strategy: newTestEmax(t, 2, 4), act: tr.account, cash: tr.account.balance}
	tr.account.balance = usd(0)
	return tr, s
}

// §2 critical regression: a rejected entry must not become a late fill.
func TestMissedEntry_RejectedOpenIsNotRetried(t *testing.T) {
	captureLogs(t)
	tr, s := newRejectFirstOpen(t)

	// Bullish from the first valid bar (3) and bullish for many bars after,
	// while margin "becomes available".
	err := runTrader(context.Background(), tr, s, seq(eurBars(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12), -1, nil))

	require.NoError(t, err)
	require.Equal(t, []action{open}, actions(s.got), "the strategy asked once and never again")
	assert.Equal(t, stateRejected, s.got[0].state)
	assert.Equal(t, []int{3}, s.at, "the one entry opportunity, bar 3")
}

// §2: a rejected entry must not suppress re-entry forever.
func TestMissedEntry_FreshSignalAfterRejectionIsAllowed(t *testing.T) {
	captureLogs(t)
	tr, s := newRejectFirstOpen(t)
	// Bars that move 20% or more: the short fills far from where it was sized,
	// which the aggregate risk limit would reject at the fill; this test is about
	// re-entry after a rejection.
	aboutAnotherLimit(tr.account)

	// Rising (open long at 3, rejected), a drop (close at 8, open short at 9),
	// then a rise again (close at 12, open long at 13).
	err := runTrader(context.Background(), tr, s, seq(eurBars(1, 2, 3, 4, 5, 6, 7, 8, 4, 2, 1, 0.5, 6, 9, 12), -1, nil))

	require.NoError(t, err)
	require.Equal(t, []action{open, close, open, close, open}, actions(s.got))
	assert.Equal(t, []int{3, 8, 9, 12, 13}, s.at)
	assert.Equal(t, stateRejected, s.got[0].state, "first opportunity was rejected")
	assert.Equal(t, short, s.got[2].direction)
	assert.Equal(t, stateRejected, s.got[1].state, "the close has no position: its open was rejected")
	assert.Contains(t, s.got[1].history[len(s.got[1].history)-1].reason, "no position")
	assert.Equal(t, stateFilled, s.got[2].state, "the fresh opportunity is accepted")
	// The rise to 6 gaps through the short's protective stop, so the position
	// is already closed when the strategy's own close arrives.
	assert.Equal(t, stateRejected, s.got[3].state, "stopped out before the strategy closed")
	assert.Contains(t, s.got[3].history[len(s.got[3].history)-1].reason, "no position")
	assert.Equal(t, stateFilled, s.got[4].state)
	require.Contains(t, tr.account.positions, "EURUSD")
	assert.Equal(t, long, tr.account.positions["EURUSD"].direction)
}

// seenStrategy records every bar it is shown as instrument@availability, in the
// order it was shown, and places no order.
type seenStrategy struct{ seen []string }

func (s *seenStrategy) name() string { return "seen" }
func (s *seenStrategy) init() error  { return nil }
func (s *seenStrategy) onBar(_ context.Context, b marketdata.Bar) *order {
	s.seen = append(s.seen, b.Instrument+"@"+b.AvailableAt.Format("Mon 15:04"))
	return nil
}

func (s *seenStrategy) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, s.onBar)
}

// hSeries is an hourly series of the instrument with a bar opening at each given
// hour (hour(h) = pairStart + h), available an hour later.
func hSeries(instrument string, hours ...int) marketdata.Series {
	s := marketdata.Series{Source: "test", Instrument: instrument, Interval: "h1"}
	for _, h := range hours {
		s.Bars = append(s.Bars, hbar(instrument, hour(h), 100000, 100000))
	}
	return s
}

func runSeriesSeen(t *testing.T, series ...marketdata.Series) ([]string, error) {
	t.Helper()
	spy := &seenStrategy{}
	tr, _ := pairTrader(usd(1000), spy)
	tr.broker.markets = withMarket(t, testMarkets(), testInstrument("USDCHF"))
	err := (&backtest{}).runSeries(context.Background(), tr, series...)
	return spy.seen, err
}

func TestBacktestRunSeries_ThreeInstrumentsStaggeredAndSparse(t *testing.T) {
	// EURUSD opens at hours 0, 1, 2; GBPUSD at 0 and 2 (none at 1); USDCHF at 1 and 2.
	got, err := runSeriesSeen(t, hSeries("USDCHF", 1, 2), hSeries("EURUSD", 0, 1, 2), hSeries("GBPUSD", 0, 2))

	require.NoError(t, err)
	assert.Equal(t, []string{
		"EURUSD@" + hour(1).Format("Mon 15:04"), "GBPUSD@" + hour(1).Format("Mon 15:04"), // group 1: USDCHF has no bar yet
		"EURUSD@" + hour(2).Format("Mon 15:04"), "USDCHF@" + hour(2).Format("Mon 15:04"), // group 2: GBPUSD absent, not carried forward
		"EURUSD@" + hour(3).Format("Mon 15:04"), "GBPUSD@" + hour(3).Format("Mon 15:04"), "USDCHF@" + hour(3).Format("Mon 15:04"),
	}, got, "by availability, then instrument name; the argument order does not matter")
}

func TestBacktestRunSeries_AGroupSpansTheUTCDayBoundary(t *testing.T) {
	// Bars opening at 22:00 and 23:00 UTC: the 23:00 bar is available at 00:00 of the next day.
	late := func(instrument string, hours ...int) marketdata.Series {
		s := marketdata.Series{Source: "test", Instrument: instrument, Interval: "h1"}
		for _, h := range hours {
			s.Bars = append(s.Bars, hbar(instrument, time.Date(2010, time.January, 8, h, 0, 0, 0, time.UTC), 100000, 100000))
		}
		return s
	}

	got, err := runSeriesSeen(t, late("EURUSD", 22, 23), late("GBPUSD", 23))

	require.NoError(t, err)
	assert.Equal(t, []string{"EURUSD@Fri 23:00", "EURUSD@Sat 00:00", "GBPUSD@Sat 00:00"}, got)
}

func TestBacktestRunSeries_AnEmptySeriesContributesNothing(t *testing.T) {
	got, err := runSeriesSeen(t, hSeries("EURUSD"), hSeries("GBPUSD", 0))
	require.NoError(t, err)
	assert.Equal(t, []string{"GBPUSD@" + hour(1).Format("Mon 15:04")}, got)

	got, err = runSeriesSeen(t, hSeries("EURUSD"), hSeries("GBPUSD"))
	require.NoError(t, err)
	assert.Empty(t, got, "all empty: no group, no error")

	got, err = runSeriesSeen(t)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// An opening time never authorises delivery: a bar is delivered at its stored
// availability, and the broker refuses a group whose bars opened before an earlier
// group was available, which is what mixing bar lengths would do.
func TestBacktestRunSeries_RefusesABarThatOpenedBeforeAnEarlierGroupWasAvailable(t *testing.T) {
	long := hSeries("EURUSD", 0)
	long.Bars[0].AvailableAt = hour(24) // opens first, lasts a day
	short := hSeries("GBPUSD", 1, 2, 3)

	got, err := runSeriesSeen(t, long, short)

	require.ErrorContains(t, err, "overlaps the previous one")
	assert.Len(t, got, 3, "the day-long bar was never delivered before it was available")
}

func TestBacktestRunSeries_RefusesMixedIntervalsBeforeDeliveringAnything(t *testing.T) {
	daily := hSeries("GBPUSD", 0)
	daily.Interval = "d1"

	got, err := runSeriesSeen(t, hSeries("EURUSD", 0), daily)

	require.ErrorContains(t, err, "one interval")
	assert.Empty(t, got)
}

func TestBacktestRunSeries_ACancelledContextStopsTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spy := &seenStrategy{}
	tr, _ := pairTrader(usd(1000), spy)

	err := (&backtest{}).runSeries(ctx, tr, hSeries("EURUSD", 0, 1))

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, spy.seen)
}

// A single-instrument run through runSeries is the same run as the per-bar one.
func TestBacktestRunSeries_SingleInstrumentMatchesThePerBarRun(t *testing.T) {
	for _, scenario := range []string{"a-reversal-exit", "b2-stop-cross", "c-reversal"} {
		t.Run(scenario, func(t *testing.T) {
			perBar := runEMAX(t, scenario)
			grouped := newEMAXRun(t, usd(10000))
			require.NoError(t, (&backtest{}).runSeries(context.Background(), grouped.trader, scenarioPrices(t, scenario)))

			want, err := newResult(scenario, 0, perBar.trader)
			require.NoError(t, err)
			got, err := newResult(scenario, 0, grouped.trader)
			require.NoError(t, err)
			var wantOut, gotOut bytes.Buffer
			require.NoError(t, want.write(&wantOut))
			require.NoError(t, got.write(&gotOut))
			assert.Equal(t, wantOut.String(), gotOut.String())
		})
	}
}

// resultOf is the result of act as it stands, with its settings.
func resultOf(t *testing.T, act *account) *result {
	t.Helper()
	br := newBroker("t", act.markets)
	r, err := newResult("fees", 0, &trader{broker: br, account: act})
	require.NoError(t, err)
	r.settings = settingsOf(br, act)
	return r
}

func TestNewResult_GrossFeesAndNetReconcileWithTheBalance(t *testing.T) {
	act := newAccount("a", usd(10000), feeMarkets("0.001"))
	require.NoError(t, fillOn(act, feeOpen(10000)))
	require.NoError(t, fillOn(act, feeClose(px(111000))))
	require.NoError(t, fillOn(act, feeOpen(5000))) // still open: its entry fee is paid

	r := resultOf(t, act)
	s := (&Result{r: r}).Summary()

	assert.Equal(t, usd(100), s.Realized, "gross")
	require.NotNil(t, s.Fees)
	require.NotNil(t, s.NetRealized)
	assert.Equal(t, usd(25), *s.Fees)
	assert.Equal(t, usd(75), *s.NetRealized)
	assert.Equal(t, usd(10075), s.Balance)
	assert.Equal(t, madd(usd(10000), *s.NetRealized), s.Balance)
}

func TestNewResult_AZeroFeeIsReportedAsZero(t *testing.T) {
	act := newAccount("a", usd(100000), futuresMarkets(t))
	hold(act, "ESH2024", long, qty(1), "5000")

	s := (&Result{r: resultOf(t, act)}).Summary()

	require.NotNil(t, s.Fees)
	require.NotNil(t, s.NetRealized)
	assert.Equal(t, usd(0), *s.Fees)
	assert.Equal(t, usd(0), *s.NetRealized)
}

func TestNewResult_WithoutFeesReportsNoCosts(t *testing.T) {
	act := newAccount("a", usd(10000), testMarkets())
	require.NoError(t, fillOn(act, feeOpen(10000)))
	require.NoError(t, fillOn(act, feeClose(px(111000))))
	r := resultOf(t, act)

	s := (&Result{r: r}).Summary()
	got, err := json.Marshal(s)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, r.write(&out))

	assert.Nil(t, s.Fees)
	assert.Nil(t, s.NetRealized)
	assert.NotContains(t, string(got), `"fees"`)
	assert.NotContains(t, string(got), `"net_realized"`)
	assert.NotContains(t, out.String(), "costs:")
}

// The costs line is exact, so that it adds up and the fees are what was paid.
func TestResult_Write_CostsKeepSubCentAmounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit num.Price
		want string
	}{
		{"a gain", px(111000), "  costs: gross $100.01, fees $2.50025, net $97.50975\n"},
		{"flat", eurusd1_10, "  costs: gross $0.00, fees $2.50025, net -$2.50025\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := newAccount("a", usd(10000), feeMarkets("0.000125"))
			require.NoError(t, fillOn(act, feeOpen(10001)))
			require.NoError(t, fillOn(act, feeClose(tc.exit)))
			var out bytes.Buffer

			require.NoError(t, resultOf(t, act).write(&out))

			assert.Contains(t, out.String(), tc.want)
		})
	}
}

// first is the first order a strategy's onBars returned, or nil. The strategies it
// wraps cannot fail, so an error is a bug in the test.
func first(orders []*order, err error) *order {
	if err != nil {
		panic(err)
	}
	if len(orders) == 0 {
		return nil
	}
	return orders[0]
}

// canonicalMonth builds one UTC month of raw hourly rows for the instrument into the
// canonical store (the market-data service's Build) and reads it back (its Load):
// the series a backtest gets from disk. A row is opened at each given hour of
// 2024-01-02, at the given bid close with a two-tick spread, so every mid is a
// whole tick. The partition is built from rows by hand, not read from a provider.
func canonicalMonth(t *testing.T, instrument string, bid int64, hours ...int) marketdata.Series {
	t.Helper()
	two := px(2)
	p := marketdata.SourcePartition{Source: "oanda", Instrument: instrument, Interval: "h1", Year: 2024, Month: time.January,
		Fingerprint: "sha256:" + instrument}
	for i, h := range hours {
		b := px(bid + int64(i))
		a, err := b.Add(two)
		require.NoError(t, err)
		ohlc := func(p num.Price) marketdata.OHLC { return marketdata.OHLC{Open: p, High: p, Low: p, Close: p} }
		p.Rows = append(p.Rows, marketdata.SourceRow{Row: i + 1, Complete: true, Bar: marketdata.Bar{
			Time: time.Date(2024, time.January, 2, h, 0, 0, 0, time.UTC), Volume: 10, Bid: ohlc(b), Ask: ohlc(a)}})
	}
	_, err := mdservice.Build(context.Background(), p, time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	got, err := mdservice.Load(context.Background(), mdservice.LoadRequest{Source: "oanda", Instrument: instrument, Interval: "h1",
		From: time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2024, time.February, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	return got.Series
}

// The grouped replay on series that came through canonical storage: EURUSD has a
// bar every hour, GBPUSD none for the hours opening at 03:00 and 07:00. A group
// holds exactly the bars available at its instant, GBPUSD is absent where it has
// none (nothing carried forward), and a bar is never shown before its stored
// availability.
func TestBacktestRunSeries_OnSeriesLoadedFromCanonicalStorage(t *testing.T) {
	storetest.Root(t)
	captureLogs(t)
	eur := canonicalMonth(t, "EURUSD", 100000, 0, 1, 2, 3, 4, 5, 6, 7, 8)
	gbp := canonicalMonth(t, "GBPUSD", 200000, 0, 1, 2, 4, 5, 6, 8)
	require.Len(t, eur.Bars, 9)
	require.Len(t, gbp.Bars, 7)

	spy := &seenStrategy{}
	tr, _ := pairTrader(usd(10000), spy)
	require.NoError(t, (&backtest{}).runSeries(context.Background(), tr, gbp, eur))

	// Expected: every instant any bar is available, EURUSD then GBPUSD, from the
	// loaded series' own stored availability.
	has := map[string]map[time.Time]bool{"EURUSD": {}, "GBPUSD": {}}
	var instants []time.Time
	for _, s := range []marketdata.Series{eur, gbp} {
		for _, b := range s.Bars {
			has[s.Instrument][b.AvailableAt] = true
			instants = append(instants, b.AvailableAt)
		}
	}
	slices.SortFunc(instants, time.Time.Compare)
	instants = slices.Compact(instants)
	var want []string
	for _, at := range instants {
		for _, inst := range []string{"EURUSD", "GBPUSD"} {
			if has[inst][at] {
				want = append(want, inst+"@"+at.Format("Mon 15:04"))
			}
		}
	}
	assert.Equal(t, want, spy.seen, "one fresh group per stored availability instant, in instrument order")
	assert.Len(t, instants, 9)
	assert.Len(t, spy.seen, 16, "9 + 7 bars: nothing added, nothing carried forward")
	for _, b := range gbp.Bars {
		assert.False(t, b.AvailableAt.Equal(eur.Bars[3].AvailableAt) || b.AvailableAt.Equal(eur.Bars[7].AvailableAt),
			"GBPUSD has no bar at the instants EURUSD is alone")
	}
}

// warmSpy is a strategy that can be warmed: it records the bars it was warmed
// with and the groups it was asked about, and places no order.
type warmSpy struct {
	seenStrategy
	warmed []string
}

func (s *warmSpy) warm(_ context.Context, bars []marketdata.Bar) error {
	for _, b := range bars {
		s.warmed = append(s.warmed, b.Instrument+"@"+b.AvailableAt.Format("Mon 15:04"))
	}
	return nil
}

func TestBacktestRunSeriesFrom_WarmBarsPrefillTheStrategyAndAreNeverTraded(t *testing.T) {
	spy := &warmSpy{}
	tr, _ := pairTrader(usd(1000), spy)
	// EURUSD opens at hours 0..4, GBPUSD at 1 and 3; trading starts at hour 2.
	err := (&backtest{}).runSeriesFrom(context.Background(), tr, hour(2), hSeries("EURUSD", 0, 1, 2, 3, 4), hSeries("GBPUSD", 1, 3))

	require.NoError(t, err)
	at := func(h int) string { return hour(h).Format("Mon 15:04") }
	assert.Equal(t, []string{"EURUSD@" + at(1), "EURUSD@" + at(2), "GBPUSD@" + at(2)}, spy.warmed,
		"the bars that opened before hour 2, in availability order")
	assert.Equal(t, []string{"EURUSD@" + at(3), "EURUSD@" + at(4), "GBPUSD@" + at(4), "EURUSD@" + at(5)}, spy.seen,
		"the strategy decides only on bars that opened at or after hour 2")
}

func TestBacktestRunSeriesFrom_AStrategyThatCannotBeWarmedIsJustNotWarmed(t *testing.T) {
	spy := &seenStrategy{}
	tr, _ := pairTrader(usd(1000), spy)

	err := (&backtest{}).runSeriesFrom(context.Background(), tr, hour(2), hSeries("EURUSD", 0, 1, 2, 3))

	require.NoError(t, err)
	assert.Len(t, spy.seen, 2, "only the traded bars reach it")
}

func TestBacktestRunSeriesFrom_ZeroTradeFromTradesEverything(t *testing.T) {
	spy := &warmSpy{}
	tr, _ := pairTrader(usd(1000), spy)

	require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, time.Time{}, hSeries("EURUSD", 0, 1, 2)))

	assert.Empty(t, spy.warmed)
	assert.Len(t, spy.seen, 3)
}

// gapSpy is a gapAware, warmable strategy that records, in order, what it is told
// of: each gap (gap INST end), each warm-up bar (warm INST@time) and each bar of a
// frame (bar INST@time), and places no order.
type gapSpy struct {
	events []spyEvent
}

type spyEvent struct {
	kind, instrument string
	at               time.Time      // a bar's opening time, or a gap's End
	available        time.Time      // a bar's availability
	gap              marketdata.Gap // a gap event
}

func (s *gapSpy) name() string { return "gapspy" }
func (s *gapSpy) init() error  { return nil }
func (s *gapSpy) onGaps(gaps []marketdata.Gap) {
	for _, g := range gaps {
		s.events = append(s.events, spyEvent{kind: "gap", instrument: g.Instrument, at: g.End, gap: g})
	}
}

func (s *gapSpy) warm(_ context.Context, bars []marketdata.Bar) error {
	for _, b := range bars {
		s.events = append(s.events, spyEvent{kind: "warm", instrument: b.Instrument, at: b.Time, available: b.AvailableAt})
	}
	return nil
}

func (s *gapSpy) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	for _, b := range bars {
		s.events = append(s.events, spyEvent{kind: "bar", instrument: b.Instrument, at: b.Time, available: b.AvailableAt})
	}
	return nil, nil
}

// text is the log as short words: "gap EURUSD@5" is a gap that ends at hour 5, "bar
// EURUSD@5" a bar that opens at hour 5.
func (s *gapSpy) text() []string {
	var out []string
	for _, e := range s.events {
		out = append(out, fmt.Sprintf("%s %s@%d", e.kind, e.instrument, int(e.at.Sub(pairStart)/time.Hour)))
	}
	return out
}

// requireCausal checks what must hold for every gap the spy was told of: it is told
// once, it ends at or before the bar that closes it (the first bar of its instrument
// with Time >= End), it is told in that bar's frame before any bar of the frame, and
// in no earlier frame.
func (s *gapSpy) requireCausal(t *testing.T) {
	t.Helper()
	told := map[string]bool{}
	lastOf := map[string]time.Time{} // the instrument's latest bar so far
	for i, e := range s.events {
		switch e.kind {
		case "bar", "warm":
			lastOf[e.instrument] = e.at
		case "gap":
			key := e.instrument + e.gap.Start.String()
			require.False(t, told[key], "gap %s told twice", key)
			told[key] = true
			j := i
			for j < len(s.events) && s.events[j].kind == "gap" {
				j++
			}
			require.Less(t, j, len(s.events), "a gap is told with a bar that closes it")
			frameAt := s.events[j].available
			var closing *spyEvent
			for k := j; k < len(s.events) && s.events[k].available.Equal(frameAt); k++ {
				if s.events[k].instrument == e.instrument {
					closing = &s.events[k]
					break
				}
			}
			require.NotNil(t, closing, "the gap's closing bar is in the frame it is told in")
			assert.False(t, closing.at.Before(e.gap.End), "the closing bar is at or after End")
			if last, ok := lastOf[e.instrument]; ok {
				assert.True(t, last.Before(e.gap.End), "no earlier bar of the instrument was at or after End: %s", last)
			}
		}
	}
}

// gapped puts the gaps on the series.
func gapped(s marketdata.Series, gaps ...marketdata.Gap) marketdata.Series {
	s.Gaps = gaps
	return s
}

// holeBetween is a known hole of the instrument from hour from (the first missing
// bar) to hour to (when the bar after the last missing one would open).
func holeBetween(instrument string, from, to int) marketdata.Gap {
	return marketdata.Gap{Instrument: instrument, Kind: marketdata.GapKnownHole,
		Start: hour(from), End: hour(to), Bars: to - from}
}

func runGapSpy(t *testing.T, tradeFrom time.Time, spy strategy, series ...marketdata.Series) {
	t.Helper()
	tr, _ := pairTrader(usd(1000), spy)
	tr.broker.markets = withMarket(t, testMarkets(), testInstrument("USDCHF"))
	require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, tradeFrom, series...))
}

// A gap is told once, in the frame of the first bar after it, before that frame's
// bars, and not before.
func TestBacktestRunSeries_AGapIsToldInTheFrameOfItsClosingBarAndNotBefore(t *testing.T) {
	spy := &gapSpy{}
	runGapSpy(t, time.Time{}, spy, gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)))

	assert.Equal(t, []string{"bar EURUSD@0", "bar EURUSD@1", "gap EURUSD@4", "bar EURUSD@4", "bar EURUSD@5"}, spy.text())
	spy.requireCausal(t)
}

func TestBacktestRunSeries_AGapBeforeTheFirstBarOrAfterTheLastIsNeverTold(t *testing.T) {
	spy := &gapSpy{}
	runGapSpy(t, time.Time{}, spy, gapped(hSeries("EURUSD", 3, 4, 5),
		holeBetween("EURUSD", 1, 3), holeBetween("EURUSD", 6, 9)))

	assert.Equal(t, []string{"bar EURUSD@3", "bar EURUSD@4", "bar EURUSD@5"}, spy.text())
}

func TestBacktestRunSeries_SeveralGapsClosingOnOneBarAreToldTogetherBeforeIt(t *testing.T) {
	spy := &gapSpy{}
	g2 := holeBetween("EURUSD", 3, 5)
	g2.Kind = marketdata.GapUnexplained
	runGapSpy(t, time.Time{}, spy, gapped(hSeries("EURUSD", 0, 1, 5), holeBetween("EURUSD", 2, 3), g2))

	assert.Equal(t, []string{"bar EURUSD@0", "bar EURUSD@1", "gap EURUSD@3", "gap EURUSD@5", "bar EURUSD@5"}, spy.text())
	assert.Equal(t, marketdata.GapUnexplained, spy.events[3].gap.Kind, "an unexplained gap a run allowed is told like any other")
	spy.requireCausal(t)
}

// A weekend between the last missing bar and the next stored one ends a gap before the
// bar that closes it: the bar closing it is the first with Time >= End.
func TestBacktestRunSeries_AGapEndingBeforeTheBarThatClosesItIsToldWithThatBar(t *testing.T) {
	spy := &gapSpy{}
	runGapSpy(t, time.Time{}, spy, gapped(hSeries("EURUSD", 0, 1, 50), holeBetween("EURUSD", 2, 4)))

	assert.Equal(t, []string{"bar EURUSD@0", "bar EURUSD@1", "gap EURUSD@4", "bar EURUSD@50"}, spy.text())
	spy.requireCausal(t)
}

// Two instruments with a gap in only one, and with different closing times: the gap is
// told in the frame of its own instrument's closing bar, and the other instrument's
// frames carry nothing.
func TestBacktestRunSeries_AGapOfOneInstrumentIsToldOnlyInItsOwnClosingFrame(t *testing.T) {
	spy := &gapSpy{}
	runGapSpy(t, time.Time{}, spy,
		gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)),
		hSeries("GBPUSD", 0, 1, 2, 3, 4, 5))

	assert.Equal(t, []string{
		"bar EURUSD@0", "bar GBPUSD@0", "bar EURUSD@1", "bar GBPUSD@1", "bar GBPUSD@2", "bar GBPUSD@3",
		"gap EURUSD@4", "bar EURUSD@4", "bar GBPUSD@4", "bar EURUSD@5", "bar GBPUSD@5"}, spy.text())
	spy.requireCausal(t)

	spy = &gapSpy{}
	runGapSpy(t, time.Time{}, spy,
		gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)),
		gapped(hSeries("GBPUSD", 0, 3, 4, 5), holeBetween("GBPUSD", 1, 3)))
	assert.Equal(t, []string{"bar EURUSD@0", "bar GBPUSD@0", "bar EURUSD@1", "gap GBPUSD@3", "bar GBPUSD@3",
		"gap EURUSD@4", "bar EURUSD@4", "bar GBPUSD@4", "bar EURUSD@5", "bar GBPUSD@5"}, spy.text(), "closing at different times")
	spy.requireCausal(t)
}

// Warm-up bars are told their gaps the same way, before they are given to warm; a gap
// across the warm-up boundary is told with the first bar of the range.
func TestBacktestRunSeriesFrom_AWarmupGapAndTheBoundaryGapAreToldWithTheirClosingBars(t *testing.T) {
	spy := &gapSpy{}
	// Warm-up bars at 0, 1, 4, 5; the range starts at 6; the first range bar is at 8.
	runGapSpy(t, hour(6), spy, gapped(hSeries("EURUSD", 0, 1, 4, 5, 8, 9),
		holeBetween("EURUSD", 2, 4), holeBetween("EURUSD", 6, 8)))

	assert.Equal(t, []string{"warm EURUSD@0", "warm EURUSD@1", "gap EURUSD@4", "warm EURUSD@4", "warm EURUSD@5",
		"gap EURUSD@8", "bar EURUSD@8", "bar EURUSD@9"}, spy.text())
	spy.requireCausal(t)
}

// An instrument with only warm-up bars is still told the gaps of them.
func TestBacktestRunSeriesFrom_AnInstrumentWithOnlyWarmupBarsIsToldItsGaps(t *testing.T) {
	spy := &gapSpy{}
	runGapSpy(t, hour(6), spy,
		gapped(hSeries("GBPUSD", 0, 1, 4, 5), holeBetween("GBPUSD", 2, 4), holeBetween("GBPUSD", 6, 9)),
		hSeries("EURUSD", 0, 1, 2, 3, 4, 5, 6, 7))

	got := spy.text()
	assert.Contains(t, got, "gap GBPUSD@4")
	assert.Len(t, slices.DeleteFunc(slices.Clone(got), func(e string) bool { return !strings.HasPrefix(e, "gap ") }), 1,
		"the tail gap after the last warm-up bar is not told")
	assert.Less(t, slices.Index(got, "gap GBPUSD@4"), slices.Index(got, "warm GBPUSD@4"))
	spy.requireCausal(t)
}

// A strategy that cannot be warmed never sees the warm-up bars, so the gaps among them
// and the one before its first bar reveal nothing to it.
func TestBacktestRunSeriesFrom_AStrategyThatIsNotWarmedIsNotToldGapsOfBarsItNeverSaw(t *testing.T) {
	spy := &gapOnly{}
	tr, _ := pairTrader(usd(1000), spy)

	require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, hour(6), gapped(hSeries("EURUSD", 0, 1, 4, 5, 8, 9),
		holeBetween("EURUSD", 2, 4), holeBetween("EURUSD", 6, 8), holeBetween("EURUSD", 10, 12))))

	assert.Empty(t, spy.told, "the boundary gap lies before the first bar it saw")
}

// gapOnly is gapAware but not warmable.
type gapOnly struct {
	seenStrategy
	told []marketdata.Gap
}

func (g *gapOnly) onGaps(gaps []marketdata.Gap) { g.told = append(g.told, gaps...) }

// A strategy that is not gapAware, a run with gaps or without, sees the same bars.
func TestBacktestRunSeries_AStrategyThatIsNotGapAwareIsUnaffectedByGaps(t *testing.T) {
	plain, err := runSeriesSeen(t, hSeries("EURUSD", 0, 1, 4, 5))
	require.NoError(t, err)
	withGaps, err := runSeriesSeen(t, gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)))
	require.NoError(t, err)
	assert.Equal(t, plain, withGaps)
}

// orderSpy sends an open on the first bar and records, at each call, what became of it:
// the strategy is told of a gap after the broker has processed the frame (the open
// decided before the gap is cancelled there), and sees the bars after.
type orderSpy struct {
	account *account
	order   *order
	log     []string
}

func (s *orderSpy) name() string { return "orderspy" }
func (s *orderSpy) init() error  { return nil }
func (s *orderSpy) onGaps(gaps []marketdata.Gap) {
	s.log = append(s.log, fmt.Sprintf("gap cancelled=%t", s.order.state == stateCancelled))
}

func (s *orderSpy) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	s.log = append(s.log, fmt.Sprintf("bars positions=%d", len(s.account.positions)))
	if s.order != nil {
		return nil, nil
	}
	s.order = &order{instrument: "EURUSD", direction: long, action: open, orderType: marketOrder,
		price: px(100000), stopLoss: px(99000), Time: bars[0].Time}
	return []*order{s.order}, nil
}

// The order inside the frame: the broker processes the frame first (it cancels the open
// decided on the bar before the gap), then the strategy is told of the gap, and only then
// sees the frame's bars. The callback therefore cannot influence the frame's execution.
func TestBacktestRunSeries_AGapIsToldAfterTheBrokerProcessesTheFrameAndBeforeTheBars(t *testing.T) {
	spy := &orderSpy{}
	tr, act := pairTrader(usd(100000), spy)
	spy.account = act

	require.NoError(t, (&backtest{}).runSeries(context.Background(), tr,
		gapped(hSeries("EURUSD", 0, 3), holeBetween("EURUSD", 1, 3))))

	assert.Equal(t, []string{"bars positions=0", "gap cancelled=true", "bars positions=0"}, spy.log)
}

// kinds is the log without times: what was told, in order.
func (s *gapSpy) kinds() []string {
	var out []string
	for _, e := range s.events {
		out = append(out, e.kind+" "+e.instrument)
	}
	return out
}

// A frame can hold a warm-up bar and a live bar that became available together. The
// warm-up bar's gap is told before the bar is given to warm, the live bar's gap after the
// broker has processed the live bars and before they are seen: the actual sequence.
func TestBacktestRunSeriesFrom_AMixedWarmAndLiveFrameTellsEachGapWithItsOwnBars(t *testing.T) {
	spy := &gapSpy{}
	eur := gapped(hSeries("EURUSD", 0, 5), holeBetween("EURUSD", 1, 5))
	gbp := marketdata.Series{Source: "test", Instrument: "GBPUSD", Interval: "h1", Bars: []marketdata.Bar{
		hbar("GBPUSD", hour(2), 100000, 100000), hbar("GBPUSD", hour(4).Add(30*time.Minute), 100000, 100000)}}
	gbp.Bars[1].AvailableAt = hour(6) // with EURUSD's hour-5 bar
	gbp.Gaps = []marketdata.Gap{{Instrument: "GBPUSD", Kind: marketdata.GapKnownHole, Start: hour(3), End: hour(4).Add(30 * time.Minute), Bars: 1}}
	tr, _ := pairTrader(usd(1000), spy)

	require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, hour(5).Add(-10*time.Minute), eur, gbp))

	assert.Equal(t, []string{"warm EURUSD", "warm GBPUSD", // the first frames, warm-up only
		"gap GBPUSD", "warm GBPUSD", // the mixed frame's warm-up bar, with its gap before it
		"gap EURUSD", "bar EURUSD"}, // its live bar, with its gap before it
		spy.kinds())
	assert.Equal(t, []marketdata.Gap{eur.Gaps[0]}, closedOf(tr), "the warm-up bar's gap is not in the live record")
}

// A closing frame the broker refuses tells the strategy nothing. Both series validate;
// the frame mixes opening times, which the broker refuses.
func TestBacktestRunSeries_ARefusedClosingFrameTellsTheStrategyNothing(t *testing.T) {
	spy := &gapSpy{}
	eur := gapped(hSeries("EURUSD", 0, 6), holeBetween("EURUSD", 1, 6))
	eur.Bars[1].AvailableAt = hour(8)
	gbp := hSeries("GBPUSD", 0, 7)
	gbp.Bars[1].AvailableAt = hour(8)
	tr, _ := pairTrader(usd(1000), spy)

	err := (&backtest{}).runSeries(context.Background(), tr, eur, gbp)

	require.ErrorContains(t, err, "mixed opening times")
	assert.Equal(t, []string{"bar EURUSD", "bar GBPUSD"}, spy.kinds(), "only the first frame; no gap, no bars of the refused one")
}

// closedOf is the gaps the trader recorded as closed by traded frames: the engine's own
// record, the same for every strategy.
func closedOf(tr *trader) []marketdata.Gap {
	var out []marketdata.Gap
	for _, c := range tr.closed {
		out = append(out, c.gap)
	}
	return out
}

// runRecord runs the series and returns the engine's record of the gaps it closed.
func runRecord(t *testing.T, strat strategy, tradeFrom time.Time, series ...marketdata.Series) []marketdata.Gap {
	t.Helper()
	tr, _ := pairTrader(usd(1000), strat)
	require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, tradeFrom, series...))
	return closedOf(tr)
}

// The engine attaches each live gap to its closing frame whatever the strategy, so a
// rule of the engine's own can use it: a strategy that is not gapAware, and a remote one.
// A gapAware one is told of it as well.
func TestBacktestRunSeries_TheEnginesRecordHasTheGapsForEveryStrategy(t *testing.T) {
	series := gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4))
	t.Run("not gapAware", func(t *testing.T) {
		assert.Equal(t, series.Gaps, runRecord(t, &seenStrategy{}, time.Time{}, series))
	})
	t.Run("gapAware", func(t *testing.T) {
		g := &gapOnly{}
		assert.Equal(t, series.Gaps, runRecord(t, g, time.Time{}, series))
		assert.Equal(t, series.Gaps, g.told, "the strategy was given the earlier bar, so it is told")
	})
	t.Run("remote", func(t *testing.T) {
		captureLogs(t)
		w := startWorker(t, workerOpts{})
		got := runRecord(t, w.remote("remote"), time.Time{}, series)
		w.finish()
		assert.Equal(t, series.Gaps, got)
	})
}

// A strategy that is not given warm-up bars still has the boundary gap in the engine's
// record, and is not told, since it was never given the bar before it. The same series
// with a warmable strategy tells it.
func TestBacktestRunSeriesFrom_TheBoundaryGapIsInTheRecordForAStrategyWithoutWarmup(t *testing.T) {
	series := gapped(hSeries("EURUSD", 0, 1, 8, 9), holeBetween("EURUSD", 2, 8))

	g := &gapOnly{}
	assert.Equal(t, series.Gaps, runRecord(t, g, hour(6), series), "the engine's record")
	assert.Empty(t, g.told)
	spy := &gapSpy{}
	assert.Equal(t, series.Gaps, runRecord(t, spy, hour(6), series))
	assert.Contains(t, spy.kinds(), "gap EURUSD")
}

// A gap before an instrument's first bar is attached to that bar like any other, for the
// engine's own rule, and no strategy is told of it: it follows no bar it was given.
func TestBacktestRunSeriesFrom_AGapBeforeTheFirstLiveBarIsInTheRecordAndNotTold(t *testing.T) {
	series := gapped(hSeries("EURUSD", 3, 4), holeBetween("EURUSD", 0, 3))
	g := &gapOnly{}
	assert.Equal(t, series.Gaps, runRecord(t, g, time.Time{}, series))
	assert.Empty(t, g.told)
	s := &gapSpy{}
	assert.Equal(t, series.Gaps, runRecord(t, s, hour(2), series), "trading from before the first bar: the same")
	assert.NotContains(t, s.kinds(), "gap EURUSD")
}

// When the first bar is a warm-up bar, the gap before it belongs to that warm-up bar, in
// no live record, and is not told.
func TestBacktestRunSeriesFrom_AGapBeforeAWarmupFirstBarIsInNoLiveRecord(t *testing.T) {
	series := gapped(hSeries("EURUSD", 3, 8, 9), holeBetween("EURUSD", 0, 3))
	spy := &gapSpy{}
	assert.Empty(t, runRecord(t, spy, hour(6), series))
	assert.NotContains(t, spy.kinds(), "gap EURUSD")
}

// A remote worker is sent the same feedback groups with gaps listed or not.
func TestRemoteStrategy_GapsDoNotChangeWhatTheWorkerIsSent(t *testing.T) {
	run := func(withGaps bool) [][]remotestrat.Event {
		bars := stopBars([4]int64{110000, 110100, 109900, 110000}, [4]int64{110000, 110100, 109900, 110050},
			[4]int64{110050, 110200, 110000, 110100}, [4]int64{110100, 110300, 110000, 110200})
		if withGaps {
			bars = withHole(bars, 1, 3)
		} else {
			bars.Bars = append(bars.Bars[:1:1], bars.Bars[3:]...)
		}
		lines, events, err := runStops(t, bars, nil)
		require.NoError(t, err)
		_ = lines
		return events
	}
	assert.Equal(t, run(false), run(true))
}
