package trader

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rustyeddy/trader/indicators"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testStart is the fixed timestamp of the first test bar (a Monday).
var testStart = time.Date(2010, 1, 4, 0, 0, 0, 0, time.UTC)

// daily gives a hand-built bar the availability of a daily bar: complete a day
// after it opened. The trading path refuses a bar without one.
func daily(b marketdata.Bar) marketdata.Bar {
	b.AvailableAt = b.Time.AddDate(0, 0, 1)
	return b
}

// closes builds consecutive daily test bars for "TEST" with the given closes.
func closes(vals ...float64) []marketdata.Bar {
	bars := make([]marketdata.Bar, len(vals))
	for i, v := range vals {
		bars[i] = marketdata.Bar{
			Instrument: "TEST",
			Time:       testStart.AddDate(0, 0, i),
			Mid:        marketdata.OHLC{Open: px(int64(v * 100_000)), High: px(int64(v * 100_000)), Low: px(int64(v * 100_000)), Close: px(int64(v * 100_000))},
		}
		bars[i] = daily(bars[i])
	}
	return bars
}

// actionOf is the action of o, or noAction for a nil (do nothing) order.
func actionOf(o *order) action {
	if o == nil {
		return noAction
	}
	return o.action
}

func newTestEmax(t *testing.T, short, long int) *emax {
	t.Helper()
	e := &emax{tick: px(1), short: short, long: long, stopPct: rateOnePercent}
	require.NoError(t, e.init())
	return e
}

func TestEmax_NoOrderUntilBothWarm(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	// The long EMA needs 4 bars, so nothing is ordered on bars 0-2.
	for i, b := range closes(10, 9, 8) {
		assert.Nil(t, e.onBar(ctx, b), "bar %d", i)
	}
}

func TestEmax_LongWarmsOnSameBars(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	for _, b := range closes(1, 2, 3, 4) {
		e.onBar(ctx, b)
	}
	// Regression: the long EMA must be seeded from bars 1-4 (value 2.5). If it
	// were only fed after the short EMA warmed, the next value would differ.
	v, ok := emaOnBar(e.emaLong, marketdata.Bar{Mid: marketdata.OHLC{Close: px(4 * 100_000)}})
	require.True(t, ok)
	assert.InDelta(t, 2.5+0.4*(4-2.5), v, 1e-9)
}

// flipSeries starts bearish, flips bullish, then bearish again.
var flipSeries = []float64{10, 9, 8, 7, 6, 12, 14, 16, 8, 4, 2}

func TestEmax_Crossovers(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	var acts []action
	var dirs []direction
	for _, b := range closes(flipSeries...) {
		o := e.onBar(ctx, b)
		acts = append(acts, actionOf(o))
		if o != nil {
			dirs = append(dirs, o.direction)
		}
	}

	// Warm on bar 3, already bearish: open short. The short EMA crosses above
	// the long one on the jump to 12 (bar 5): close, then open long on bar 6.
	// It crosses back below on the drop to 8 (bar 8): close, open short on 9.
	assert.Equal(t, []action{
		noAction, noAction, noAction, open, noAction, close,
		open, noAction, close, open, noAction,
	}, acts)
	assert.Equal(t, []direction{short, noDirection, long, noDirection, short}, dirs)
}

func TestEmax_SustainedTrendOpensOnce(t *testing.T) {
	tests := []struct {
		name   string
		series []float64
		want   direction
	}{
		{"rising goes long", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, long},
		{"falling goes short", []float64{12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}, short},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEmax(t, 2, 4)
			var orders []*order
			for _, b := range closes(tt.series...) {
				if o := e.onBar(context.Background(), b); o != nil {
					orders = append(orders, o)
				}
			}
			require.Len(t, orders, 1, "a sustained trend must not re-emit open")
			assert.Equal(t, open, orders[0].action)
			assert.Equal(t, tt.want, orders[0].direction)
		})
	}
}

func TestEmax_FirstValidBarAlreadyTrending(t *testing.T) {
	// Documents current behavior: if the EMAs are already apart on the first
	// valid bar there is no crossover, but emax opens in the trend's direction.
	tests := []struct {
		name   string
		series []float64
		want   direction
	}{
		{"bullish", []float64{1, 2, 3, 4}, long},
		{"bearish", []float64{4, 3, 2, 1}, short},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEmax(t, 2, 4)
			var got []*order
			for _, b := range closes(tt.series...) {
				got = append(got, e.onBar(context.Background(), b))
			}
			require.Len(t, got, 4)
			assert.Nil(t, got[0])
			assert.Nil(t, got[1])
			assert.Nil(t, got[2])
			require.NotNil(t, got[3])
			assert.Equal(t, open, got[3].action)
			assert.Equal(t, tt.want, got[3].direction)
		})
	}
}

func TestEmax_EqualEMAsChangeNothing(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()
	// A flat series: both EMAs are identical, so there is no trend to act on.
	for i, b := range closes(5, 5, 5, 5, 5, 5, 5) {
		assert.Nil(t, e.onBar(ctx, b), "bar %d", i)
	}
}

func TestEmax_Init(t *testing.T) {
	tests := []struct {
		name        string
		short, long int
		stopPct     rate
		wantErr     bool
	}{
		{"valid", 2, 5, rateOnePercent, false},
		{"zero short", 0, 5, rateOnePercent, true},
		{"zero long", 2, 0, rateOnePercent, true},
		{"negative short", -1, 5, rateOnePercent, true},
		{"equal windows", 5, 5, rateOnePercent, true},
		{"short above long", 6, 5, rateOnePercent, true},
		{"stop not set", 2, 5, rt(0), true},
		{"negative stop", 2, 5, rt(-10_000), true},
		{"stop of 100%", 2, 5, rt(1_000_000), true},
		{"stop above 100%", 2, 5, rt(2 * 1_000_000), true},
		{"just under 100%", 2, 5, rt(1_000_000 - 1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &emax{tick: px(1), short: tt.short, long: tt.long, stopPct: tt.stopPct}
			err := e.init()
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, e.emaShort)
				assert.Nil(t, e.emaLong)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, e.emaShort)
			assert.NotNil(t, e.emaLong)
		})
	}
}

func TestEmax_OrdersCarryInstrumentDirectionAndPrice(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	var got []*order
	var at []time.Time
	for _, b := range closes(flipSeries...) {
		if o := e.onBar(ctx, b); o != nil {
			got = append(got, o)
			at = append(at, b.Time)
		}
	}
	// Each order is priced at the close of the bar that triggered it. An open
	// carries a stop 1% away on the losing side; a close takes no direction
	// and no stop.
	want := []*order{
		{instrument: "TEST", direction: short, action: open, orderType: marketOrder,
			price: px(7 * 100_000), stopLoss: px(707000)},
		{instrument: "TEST", action: close, orderType: marketOrder, price: px(12 * 100_000)},
		{instrument: "TEST", direction: long, action: open, orderType: marketOrder,
			price: px(14 * 100_000), stopLoss: px(1386000)},
		{instrument: "TEST", action: close, orderType: marketOrder, price: px(8 * 100_000)},
		{instrument: "TEST", direction: short, action: open, orderType: marketOrder,
			price: px(4 * 100_000), stopLoss: px(404000)},
	}
	require.Len(t, got, len(want))
	for i := range want {
		want[i].Time = at[i] // stamped with the bar that triggered it
	}
	assert.Equal(t, want, got)
	for _, o := range got {
		assert.Equal(t, reasonStrategy, o.reason)
	}
}

func TestEmax_OrderPriceIsTheTriggeringBarsClose(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	for i, b := range closes(flipSeries...) {
		if o := e.onBar(ctx, b); o != nil {
			assert.Equal(t, b.OHLC().Close, o.price, "bar %d (%s)", i, o.action)
			assert.NotZero(t, o.price)
		}
	}
}

// There is no atomic reverse: a flip is a close on the crossover bar, then the
// opposite open on the very next bar, never both on one bar.
func TestEmax_FlipIsCloseThenOpenOnTheNextBar(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	var seq []action
	var openBar, closeBar []int
	for i, b := range closes(flipSeries...) {
		switch a := actionOf(e.onBar(ctx, b)); a {
		case open:
			openBar = append(openBar, i)
			seq = append(seq, a)
		case close:
			closeBar = append(closeBar, i)
			seq = append(seq, a)
		}
	}

	assert.Equal(t, []action{open, close, open, close, open}, seq, "opens and closes strictly alternate")
	require.Len(t, closeBar, 2)
	for i, c := range closeBar {
		assert.Equal(t, c+1, openBar[i+1], "the opposite open follows its close by exactly one bar")
	}
}

func TestEmax_OrdersValidate(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	ctx := context.Background()

	var n int
	for i, b := range closes(flipSeries...) {
		o := e.onBar(ctx, b)
		if o == nil {
			continue
		}
		n++
		assert.Equal(t, "TEST", o.instrument, "bar %d (%s)", i, o.action)
		assert.NoError(t, o.validate(), "bar %d (%s)", i, o.action)
	}
	assert.Equal(t, 5, n)
}

func TestEmax_Name(t *testing.T) {
	var s strategy = &emax{tick: px(1), id: "emax-20-50"}
	assert.Equal(t, "emax-20-50", s.name())
}

func TestEmax_OpenOrdersCarryAStopOnTheLosingSide(t *testing.T) {
	tests := []struct {
		name    string
		series  []float64
		stopPct rate
		want    direction
		stop    price
	}{
		{"long 1%", []float64{1, 2, 3, 4}, rateOnePercent, long, px(396000)},   // 4.00 - 0.04
		{"short 1%", []float64{4, 3, 2, 1}, rateOnePercent, short, px(101000)}, // 1.00 + 0.01
		{"long 2%", []float64{1, 2, 3, 4}, rateTwoPercent, long, px(392000)},   // 4.00 - 0.08
		{"short 2%", []float64{4, 3, 2, 1}, rateTwoPercent, short, px(102000)}, // 1.00 + 0.02
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &emax{tick: px(1), short: 2, long: 4, stopPct: tt.stopPct}
			require.NoError(t, e.init())

			var got *order
			for _, b := range closes(tt.series...) {
				if o := e.onBar(context.Background(), b); o != nil {
					got = o
				}
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.direction)
			assert.Equal(t, tt.stop, got.stopLoss)
			if tt.want == long {
				priceLess(t, got.stopLoss, got.price, "a long's stop is below the entry")
			} else {
				priceGreater(t, got.stopLoss, got.price, "a short's stop is above the entry")
			}
		})
	}
}

func TestEmax_StopDistanceRoundsDownAndIsAtLeastOnePoint(t *testing.T) {
	e := &emax{tick: px(1), short: 2, long: 4, stopPct: rateOnePercent}
	require.NoError(t, e.init())

	// 1% of 12_345_678 is 123456.78, which rounds down to 123456.
	assert.Equal(t, px(12_345_678-123_456), must1(e.stopFor(px(12_345_678), long)))
	assert.Equal(t, px(12_345_678+123_456), must1(e.stopFor(px(12_345_678), short)))
	// 1% of 10 points is 0.1: never a zero-distance stop.
	assert.Equal(t, px(9), must1(e.stopFor(px(10), long)))
	assert.Equal(t, px(11), must1(e.stopFor(px(10), short)))
}

// A close between two ticks (the mid of an odd spread) still gives a stop on a
// whole tick: the stop rounds away from the entry, a long's down and a short's
// up, so the engine accepts it and it is never closer than stopPct (#750).
func TestEmax_AnEntryBetweenTicksGetsAStopOnAWholeTick(t *testing.T) {
	e := &emax{tick: px(1), short: 2, long: 4, stopPct: rateOnePercent}
	require.NoError(t, e.init())
	entry := num.MustParsePrice("1.100035") // 1% is 0.01100035: 1100 points

	assert.Equal(t, num.MustParsePrice("1.08903"), must1(e.stopFor(entry, long)), "1.089035, down")
	assert.Equal(t, num.MustParsePrice("1.11104"), must1(e.stopFor(entry, short)), "1.111035, up")
}

func TestEmax_OpenRequiresAStopWithinPriceBounds(t *testing.T) {
	for _, tt := range []struct {
		name  string
		entry price
		dir   direction
		stop  price // zero means skip the entry
	}{
		{"long stop below minimum", px(1), long, px(0)},
		{"long stop at minimum", px(2), long, px(1)},
		{"long at maximum price", maxPrice, long, px(990_000_000)},
		{"short stop at maximum", px(990_099_010), short, maxPrice},
		{"short stop above maximum", px(990_099_011), short, px(0)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEmax(t, 2, 4)
			o := e.openOrder(marketdata.Bar{Instrument: "EURUSD", Time: testStart, Mid: marketdata.OHLC{Close: tt.entry}}, tt.dir)
			if tt.stop.IsZero() {
				assert.Nil(t, o, "skip rather than clamp the configured stop")
				return
			}
			require.NotNil(t, o)
			require.NoError(t, o.validate())
			assert.Equal(t, tt.stop, o.stopLoss)
		})
	}
}

func TestEmax_ClosesCarryNoStop(t *testing.T) {
	e := newTestEmax(t, 2, 4)
	for _, b := range closes(flipSeries...) {
		if o := e.onBar(context.Background(), b); o != nil && o.action == close {
			assert.Zero(t, o.stopLoss)
		}
	}
}

func TestEmax_StopsPassAccountSizing(t *testing.T) {
	// The strategy's stops are what the account sizes from: every open order
	// emax produces must be sizeable.
	captureLogs(t)
	e := newTestEmax(t, 2, 4)
	acct := newAccount("a", usd(10000), testMarkets())
	for i, b := range closes(flipSeries...) {
		o := e.onBar(context.Background(), b)
		if o == nil || o.action != open {
			continue
		}
		o.instrument = "EURUSD" // the test bars are "TEST"; size needs a known instrument
		require.NoError(t, acct.size(o, reserving(cents(0))), "bar %d", i)
		assert.False(t, o.units.IsZero())
	}
}

func TestEmax_Warm_PrefillsTheEMAsAndTakesNoPosition(t *testing.T) {
	ctx := context.Background()
	rising := closes(1, 2, 3, 4)

	cold := newTestEmax(t, 2, 4)
	warm := newTestEmax(t, 2, 4)
	require.NoError(t, warm.warm(ctx, rising))

	next := closes(1, 2, 3, 4, 5)[4]
	assert.Nil(t, cold.onBar(ctx, next), "a cold EMAX has no signal on its first bar")
	require.NotNil(t, warm.onBar(ctx, next), "a warmed one already has its EMAs, and trades the trend")
	assert.Equal(t, noDirection, newTestEmax(t, 2, 4).pos)
	again := newTestEmax(t, 2, 4)
	require.NoError(t, again.warm(ctx, rising))
	assert.Equal(t, noDirection, again.pos, "warming takes no position")
	assert.Equal(t, noDirection, again.pending)
}

func TestEmaxEach_Warm_RoutesBarsToTheirInstrumentAndIgnoresOthers(t *testing.T) {
	ctx := context.Background()
	s := &emaxEach{id: "e", instruments: []string{"EURUSD"}, short: 2, long: 4, stopPct: rateOnePercent, markets: testMarkets()}
	require.NoError(t, s.init())
	eur := closes(1, 2, 3, 4)
	for i := range eur {
		eur[i].Instrument = "EURUSD"
	}
	other := closes(1, 2, 3, 4)
	for i := range other {
		other[i].Instrument = "GBPUSD"
	}

	require.NoError(t, s.warm(ctx, append(eur, other...)))

	next := closes(1, 2, 3, 4, 5)[4]
	next.Instrument = "EURUSD"
	next.Time = eur[3].Time.AddDate(0, 0, 1)
	require.NotNil(t, s.onBar(ctx, next), "EURUSD was warmed")
	assert.Nil(t, s.onBar(ctx, marketdata.Bar{Instrument: "GBPUSD"}), "GBPUSD is not traded")
}

// emaOnBar feeds the close and reports the EMA once it is seeded: the SMA of the
// first window closes, then the recurrence. The indicator's own behavior is tested
// in package indicators.
func TestEmaOnBar_ReportsTheEMAOfTheCloseOnceSeeded(t *testing.T) {
	e, err := indicators.NewEMA(3) // alpha = 0.5
	require.NoError(t, err)

	var got []float64
	for i, b := range closes(1, 2, 3, 4, 2) {
		v, ok := emaOnBar(e, b)
		assert.Equal(t, i >= 2, ok, "bar %d", i)
		if ok {
			got = append(got, v)
		}
	}
	assert.Equal(t, []float64{2, 3, 2.5}, got)
}

// fb is one feedback event about an order of the given action and reason.
func fb(act action, reason orderReason, state orderState) feedbackEvent {
	return feedbackEvent{order: &order{instrument: "TEST", action: act, reason: reason}, orderEvent: orderEvent{state: state}}
}

// flipActions runs EMAX over flipSeries, handing it events[i] as feedback before
// bar i, and returns the action it asked for on each bar.
func flipActions(t *testing.T, events map[int][]feedbackEvent) []action {
	t.Helper()
	e := newTestEmax(t, 2, 4)
	var acts []action
	for i, b := range closes(flipSeries...) {
		e.feedback(events[i])
		acts = append(acts, actionOf(e.onBar(context.Background(), b)))
	}
	return acts
}

// flipBase is flipSeries with no events: open short on 3, close on 5, open long
// on 6, close on 8, open short on 9 (TestEmax_Crossovers).
var flipBase = []action{noAction, noAction, noAction, open, noAction, close, open, noAction, close, open, noAction}

// flipWithoutFirstClose is flipBase with no close on bar 5: the short is already
// gone, and the long still opens on bar 6, one bar after the crossover. The next
// flip, after an open EMAX sent, closes as usual.
var flipWithoutFirstClose = []action{noAction, noAction, noAction, open, noAction, noAction, open, noAction, close, open, noAction}

// Once the trader reports the position gone, the crossover sends no close (#756).
// The report can come on the crossover bar itself or earlier, and EMAX does not
// re-enter the trend that stopped it out.
func TestEmax_Feedback_AReportedExitSkipsTheCloseAndKeepsTheOneBarWait(t *testing.T) {
	require.Equal(t, flipBase, flipActions(t, nil))
	for _, tc := range []struct {
		name string
		bar  int
		ev   feedbackEvent
	}{
		{"stop loss on the crossover bar", 5, fb(close, reasonStopLoss, stateFilled)},
		{"stop loss before the crossover", 4, fb(close, reasonStopLoss, stateFilled)},
		{"take profit", 5, fb(close, reasonTakeProfit, stateFilled)},
		{"margin closeout", 5, fb(close, reasonMarginCloseout, stateFilled)},
		{"its open rejected", 4, fb(open, reasonStrategy, stateRejected)},
		{"its open cancelled", 4, fb(open, reasonStrategy, stateCancelled)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := flipActions(t, map[int][]feedbackEvent{tc.bar: {tc.ev}})

			assert.Equal(t, flipWithoutFirstClose, got)
		})
	}
}

// Events that do not mean the position is gone change nothing: EMAX's own close
// filling or refused, any order submitted, and a broker exit that did not fill
// (a protective stop is cancelled when the position closes).
func TestEmax_Feedback_EventsThatDoNotMeanFlatChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   feedbackEvent
	}{
		{"its own close filled", fb(close, reasonStrategy, stateFilled)},
		{"its own close rejected", fb(close, reasonStrategy, stateRejected)},
		{"its open submitted", fb(open, reasonStrategy, stateSubmitted)},
		{"its open filled", fb(open, reasonStrategy, stateFilled)},
		{"a stop submitted", fb(close, reasonStopLoss, stateSubmitted)},
		{"a stop cancelled", fb(close, reasonStopLoss, stateCancelled)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := flipActions(t, map[int][]feedbackEvent{4: {tc.ev}})

			assert.Equal(t, flipBase, got)
		})
	}
}

// The exit is about the position EMAX last opened: an open it sends afterwards
// starts afresh, so a stop reported before that open does not skip a later close.
func TestEmax_Feedback_TheNextOpenEndsTheExitedState(t *testing.T) {
	stopBeforeFirstOpen := map[int][]feedbackEvent{2: {fb(close, reasonStopLoss, stateFilled)}}

	assert.Equal(t, flipBase, flipActions(t, stopBeforeFirstOpen), "the open on bar 3 clears it")
}

// EMAX opens only when it holds nothing, so a skipped open (its stop cannot be
// placed) leaves it flat, whatever it knew before, and an open that goes out
// starts a position the trader will report on.
func TestEmax_Opened_ASkippedOpenIsFlatAndASentOneIsNot(t *testing.T) {
	ceiling := marketdata.Bar{Instrument: "TEST", Mid: marketdata.OHLC{Close: maxPrice}}
	for _, before := range []bool{false, true} {
		e := newTestEmax(t, 2, 4)
		e.exited = before

		assert.Nil(t, e.opened(ceiling, short, false), "a short's stop above the largest price")
		assert.True(t, e.exited, "skipped, exited before: %v", before)
		require.NotNil(t, e.opened(closes(1)[0], long, false))
		assert.False(t, e.exited, "sent, exited before: %v", before)
	}
}

// emaxActions runs a fresh EMAX over the closes and returns what it asked on each
// bar: "-" for nothing, else the action and direction.
func emaxActions(t *testing.T, vals ...float64) []string {
	t.Helper()
	e := newTestEmax(t, 2, 4)
	var got []string
	for _, b := range closes(vals...) {
		o := e.onBar(context.Background(), b)
		if o == nil {
			got = append(got, "-")
			continue
		}
		got = append(got, o.action.String()+" "+o.direction.String())
	}
	return got
}

// A skipped open leaves nothing to close, with no event to say so: the next
// crossover sends no close, and the opposite open still follows one bar later.
// The skipped open is not retried.
func TestEmax_ASkippedOpenIsNotClosedAtTheNextCrossover(t *testing.T) {
	t.Run("the first signal", func(t *testing.T) {
		// Bar 3 signals short at 9950: its stop, 1% above, is over 10000. The
		// trend turns up on bar 5.
		got := emaxActions(t, 9990, 9990, 9990, 9950, 9940, 9990, 9999, 9999, 9999)

		assert.Equal(t, []string{"-", "-", "-", "-", "-", "-", "open long", "-", "-"}, got)
	})
	t.Run("the open after a reversal", func(t *testing.T) {
		// Long on bar 3, closed on the turn down on bar 6; the short on bar 7, at
		// 9990, is skipped. The trend turns up again on bar 8.
		got := emaxActions(t, 9900, 9910, 9920, 9930, 9960, 9920, 9910, 9990, 9999, 9999)

		assert.Equal(t, []string{"-", "-", "-", "open long", "-", "-", "close none", "-", "-", "open long"}, got)
	})
}

// An open and its protective stop can both fill on one bar: the trader reports
// them in that order, in one call, and EMAX ends up knowing it is flat.
func TestEmax_Feedback_AnOpenAndItsStopFilledOnTheSameFrame(t *testing.T) {
	got := flipActions(t, map[int][]feedbackEvent{5: {
		fb(open, reasonStrategy, stateFilled),
		fb(close, reasonStopLoss, stateFilled),
	}})

	assert.Equal(t, flipWithoutFirstClose, got)
}

// Each instrument learns only from its own events; events of instruments it was
// not given are ignored.
func TestEmaxEach_Feedback_RoutesEventsToTheirInstrument(t *testing.T) {
	s := &emaxEach{id: "e", instruments: []string{"EURUSD", "GBPUSD"}, short: 2, long: 4, stopPct: rateOnePercent, markets: testMarkets()}
	require.NoError(t, s.init())
	stop := func(instrument string) feedbackEvent {
		ev := fb(close, reasonStopLoss, stateFilled)
		ev.order.instrument = instrument
		return ev
	}

	s.feedback([]feedbackEvent{stop("EURUSD"), stop("USDJPY")})

	assert.True(t, s.byInstrument["EURUSD"].exited)
	assert.False(t, s.byInstrument["GBPUSD"].exited)
}

// EMAX's EMAs are marked from the closing bar for each EMA's horizon (3*Period
// updates) and not before it, and the other instrument's EMAs are not.
func TestEmaxEach_TheEMAsAreMarkedFromTheClosingBarForTheirHorizon(t *testing.T) {
	s := &emaxEach{id: "e", instruments: []string{"EURUSD", "GBPUSD"}, short: 2, long: 4, stopPct: rateOnePercent, markets: testMarkets()}
	require.NoError(t, s.init())
	eur, gbp := s.byInstrument["EURUSD"], s.byInstrument["GBPUSD"]
	const closing = 6 // the bar that closes the gap, counting from 0
	gap := []marketdata.Gap{holeBetween("EURUSD", 4, closing)}
	for h := range 30 {
		if h == closing {
			assert.Equal(t, indicators.GapSpan{Since: -1}, eur.emaShort.Gaps(), "told before the bar, the value is still the one before the gap")
			s.onGaps(gap)
			assert.Equal(t, indicators.GapSpan{Since: -1}, eur.emaShort.Gaps(), "a note marks nothing until the bar is fed")
		}
		_, err := s.onBars(context.Background(), []marketdata.Bar{
			hbar("EURUSD", hour(h), 100000, 100000), hbar("GBPUSD", hour(h), 100000, 100000)})
		require.NoError(t, err)
		k := h - closing
		if h >= closing {
			assert.Equal(t, indicators.GapSpan{Spans: k < 6, Since: k}, eur.emaShort.Gaps(), "short EMA, %d bars after", k)
			assert.Equal(t, indicators.GapSpan{Spans: k < 12, Since: k}, eur.emaLong.Gaps(), "long EMA, %d bars after", k)
		} else {
			assert.Equal(t, indicators.GapSpan{Since: -1}, eur.emaShort.Gaps())
		}
		assert.Equal(t, indicators.GapSpan{Since: -1}, gbp.emaShort.Gaps(), "GBPUSD has no gap")
	}
	s.onGaps([]marketdata.Gap{holeBetween("NOPE", 1, 2)}) // an instrument it does not trade
}

// Through a run: a gap in the warm-up marks the EMAs from its closing warm-up bar, and
// a gap across the boundary from the first bar of the range.
func TestEmaxEach_AWarmupGapAndABoundaryGapMarkTheEMAsInARun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hole  [2]int
		since int // the last bar is at hour 9
	}{
		{"in the warm-up", [2]int{2, 4}, 9 - 4},
		{"across the boundary", [2]int{5, 8}, 9 - 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &emaxEach{id: "e", instruments: []string{"EURUSD"}, short: 2, long: 4, stopPct: rateOnePercent, markets: testMarkets()}
			require.NoError(t, s.init())
			tr, _ := pairTrader(usd(1000), s)
			series := withHole(wave("EURUSD", 1, 100000, 100000, 100000, 100000, 100000, 100000, 100000, 100000, 100000, 100000), tc.hole[0], tc.hole[1])

			require.NoError(t, (&backtest{}).runSeriesFrom(context.Background(), tr, hour(6), series))

			assert.Equal(t, indicators.GapSpan{Spans: true, Since: tc.since}, s.byInstrument["EURUSD"].emaShort.Gaps())
		})
	}
}

// An open is marked when an EMA it was decided on spanned a gap, and not otherwise.
func TestEmax_AnOpenCarriesWhetherAnEMASpannedAGap(t *testing.T) {
	for _, gap := range []bool{false, true} {
		e := &emax{short: 2, long: 4, stopPct: rateOnePercent, tick: px(1)}
		require.NoError(t, e.init())
		for h := range 3 {
			_, _ = emaOnBar(e.emaShort, hbar("EURUSD", hour(h), 100000, 100000))
			_, _ = emaOnBar(e.emaLong, hbar("EURUSD", hour(h), 100000, 100000))
		}
		if gap {
			e.emaShort.NoteGap()
		}
		b := hbar("EURUSD", hour(4), 100000, 100000)
		_, _ = emaOnBar(e.emaShort, b)
		_, _ = emaOnBar(e.emaLong, b)

		o := e.openOrder(b, long)

		require.NotNil(t, o)
		assert.Equal(t, gap, o.gapSignal)
	}
}

// flipCloses is a flat run, a rise that makes EMAX go long, and a fall that makes it
// flip: a close on the crossover bar, then the short on the next.
func flipCloses() []int64 {
	var c []int64
	for range 14 {
		c = append(c, 100000)
	}
	for i := int64(1); i <= 6; i++ {
		c = append(c, 100000+i*500)
	}
	for i := int64(1); i <= 14; i++ {
		c = append(c, 103000-i*600)
	}
	return c
}

// driveEmax feeds the closes to EMAX one bar at a time and returns the orders by bar
// index. A gap is noted before the bar at gapAt (when it is not negative). stopAt, when
// positive, tells EMAX before that bar that the broker stopped its position out.
func driveEmax(t *testing.T, gapAt, stopAt int) map[int]*order {
	t.Helper()
	e := &emax{short: 2, long: 4, stopPct: rateOnePercent, tick: px(1)}
	require.NoError(t, e.init())
	out := map[int]*order{}
	prev := int64(100000)
	for i, c := range flipCloses() {
		if i == gapAt {
			e.emaShort.NoteGap()
			e.emaLong.NoteGap()
		}
		if i == stopAt {
			e.feedback([]feedbackEvent{{order: &order{action: close, reason: reasonStopLoss}, orderEvent: orderEvent{state: stateFilled}}})
		}
		if o := e.onBar(context.Background(), hbar("EURUSD", hour(i), prev, c)); o != nil {
			out[i] = o
		}
		prev = c
	}
	return out
}

// firstOpenAfter is the bar index and order of the first open after index i.
func openAfter(orders map[int]*order, i int) (int, *order) {
	for k := i + 1; k < 40; k++ {
		if o := orders[k]; o != nil && o.action == open {
			return k, o
		}
	}
	return -1, nil
}

// A flip's open carries the mark from the crossover that chose the side, or from the bar
// the order is sent on, either: the signal waited through the missing bars.
func TestEmax_AFlipsOpenIsMarkedFromTheCrossoverOrTheOrder(t *testing.T) {
	plain := driveEmax(t, -1, 0)
	var flip int // the crossover bar: the close
	for k, o := range plain {
		if o.action == close {
			flip = k
		}
	}
	require.NotZero(t, flip)
	at, o := openAfter(plain, flip)
	require.Equal(t, flip+1, at, "the short follows on the next bar")
	assert.False(t, o.gapSignal, "no gap anywhere")

	t.Run("marked at the crossover, expired when the order is sent", func(t *testing.T) {
		// The long EMA (reach 12) has Since 11 at the crossover and 12 at the order.
		orders := driveEmax(t, flip-11, -1)
		at, o := openAfter(orders, flip)
		require.Equal(t, flip+1, at)
		assert.True(t, o.gapSignal)
	})
	t.Run("unmarked at the crossover, marked when the order is sent", func(t *testing.T) {
		orders := driveEmax(t, flip+1, -1)
		at, o := openAfter(orders, flip)
		require.Equal(t, flip+1, at)
		assert.True(t, o.gapSignal)
	})
	t.Run("a gap that has expired before the crossover marks nothing", func(t *testing.T) {
		orders := driveEmax(t, flip-12, -1)
		_, o := openAfter(orders, flip)
		assert.False(t, o.gapSignal)
	})
	t.Run("after a broker stop the open follows the crossover too", func(t *testing.T) {
		// EMAX was told its position is gone: the crossover sends no close, and the open
		// still waits for the next bar, with the crossover's mark.
		orders := driveEmax(t, flip-11, flip)
		assert.Nil(t, orders[flip], "nothing to close")
		at, o := openAfter(orders, flip)
		require.Equal(t, flip+1, at)
		assert.True(t, o.gapSignal)
		clean := driveEmax(t, -1, flip)
		_, o = openAfter(clean, flip)
		assert.False(t, o.gapSignal)
	})
	t.Run("an immediate entry is marked by its own bar", func(t *testing.T) {
		first, o := openAfter(plain, -1)
		require.NotNil(t, o)
		assert.False(t, o.gapSignal)
		orders := driveEmax(t, first, -1)
		_, o = openAfter(orders, -1)
		assert.True(t, o.gapSignal)
	})
}

// twoFlips is flipCloses and then a rise that makes EMAX flip back to long.
func twoFlips() []int64 {
	c := flipCloses()
	last := c[len(c)-1]
	for i := int64(1); i <= 14; i++ {
		c = append(c, last+i*700)
	}
	return c
}

// driveTold feeds the closes to EMAX one bar at a time, telling it of a gap before the bars
// whose index is in told (through onGaps, as the replay does) and that the broker stopped
// its position out before the bar at stopAt (when positive). It returns the orders by bar.
func driveTold(t *testing.T, told map[int]bool, stopAt int) map[int]*order {
	t.Helper()
	e := &emax{short: 2, long: 4, stopPct: rateOnePercent, tick: px(1)}
	require.NoError(t, e.init())
	out := map[int]*order{}
	prev := int64(100000)
	for i, c := range twoFlips() {
		if told[i] {
			e.onGaps([]marketdata.Gap{{Instrument: "EURUSD", Kind: marketdata.GapKnownHole}})
		}
		if i == stopAt {
			e.feedback([]feedbackEvent{{order: &order{action: close, reason: reasonStopLoss}, orderEvent: orderEvent{state: stateFilled}}})
		}
		if o := e.onBar(context.Background(), hbar("EURUSD", hour(i), prev, c)); o != nil {
			out[i] = o
		}
		prev = c
	}
	return out
}

// ordersOf is the orders as "bar action direction", in bar order.
func ordersOf(orders map[int]*order) []string {
	var out []string
	for i := range 80 {
		if o := orders[i]; o != nil {
			out = append(out, fmt.Sprintf("%d %s %s", i, o.action, o.direction))
		}
	}
	return out
}

// A gap that falls between a flip's crossover and its opposite open uses the signal up: the
// close went out, no open follows after the gap, and EMAX enters again at its next crossover.
// A flip with no gap, a gap on the crossover bar and a gap earlier behave as before.
func TestEmax_AGapBetweenTheCrossoverAndTheOppositeOpenDropsTheOpen(t *testing.T) {
	plain := driveTold(t, nil, 0)
	var flip, back int
	for k := range 80 {
		o := plain[k]
		if o == nil {
			continue
		}
		if o.action == close && flip == 0 {
			flip = k
		} else if o.action == close {
			back = k
		}
	}
	require.NotZero(t, flip)
	require.Greater(t, back, flip, "a second flip")
	base := ordersOf(plain)
	require.Contains(t, base, fmt.Sprintf("%d open short", flip+1))
	require.Contains(t, base, fmt.Sprintf("%d open long", back+1))

	t.Run("a gap before the bar the open would go on", func(t *testing.T) {
		got := ordersOf(driveTold(t, map[int]bool{flip + 1: true}, 0))

		assert.Contains(t, got, fmt.Sprintf("%d close none", flip), "the close of the flip is not affected")
		assert.NotContains(t, got, fmt.Sprintf("%d open short", flip+1), "no open after the gap")
		assert.Contains(t, got, fmt.Sprintf("%d open long", back+1), "the next crossover enters again")
		assert.NotContains(t, got, fmt.Sprintf("%d open short", flip+2), "and the signal is not sent late")
	})
	t.Run("after a broker stop", func(t *testing.T) {
		stopped := ordersOf(driveTold(t, map[int]bool{flip + 1: true}, flip))
		assert.NotContains(t, stopped, fmt.Sprintf("%d open short", flip+1))
		assert.Contains(t, stopped, fmt.Sprintf("%d open long", back+1), "waits for its next crossover")
		assert.NotContains(t, stopped, fmt.Sprintf("%d close none", flip), "nothing to close")

		// Without the gap the open follows the stop's crossover as before.
		after := ordersOf(driveTold(t, nil, flip))
		assert.Contains(t, after, fmt.Sprintf("%d open short", flip+1))
	})
	t.Run("a gap on the crossover bar changes nothing", func(t *testing.T) {
		assert.Equal(t, base, ordersOf(driveTold(t, map[int]bool{flip: true}, 0)), "told before the crossover, when nothing is pending")
	})
	t.Run("a gap that does not lie between the crossover and the open changes nothing", func(t *testing.T) {
		// A gap well before the crossover, or between flips, changes no order.
		assert.Equal(t, base, ordersOf(driveTold(t, map[int]bool{flip - 3: true}, 0)))
		assert.Equal(t, base, ordersOf(driveTold(t, map[int]bool{flip + 4: true}, 0)))
	})
	t.Run("no gap told is the plain run", func(t *testing.T) {
		assert.Equal(t, base, ordersOf(driveTold(t, map[int]bool{}, 0)))
	})
}

// End to end: the same flip with a known hole right after the crossover closes the long and
// never opens the short; the plain run trades both.
func TestEmax_AFlipAcrossAHoleClosesTheOldPositionAndSendsNoOpposite(t *testing.T) {
	captureLogs(t)
	series := wave("EURUSD", 1, twoFlips()...)
	plain, err := RunSeries(context.Background(), "x", time.Time{}, series)
	require.NoError(t, err)
	var flip int
	told := driveTold(t, nil, 0)
	for k := range 80 {
		if o := told[k]; o != nil && o.action == close {
			flip = k
			break
		}
	}
	require.NotZero(t, flip)

	got, err := RunSeries(context.Background(), "x", time.Time{}, withHole(series, flip+1, flip+3))
	require.NoError(t, err)

	ps, gs := plain.Summary(), got.Summary()
	assert.Equal(t, 2, ps.Trades, "the long and the short close")
	assert.Equal(t, 1, gs.Trades, "only the long closed")
	require.Len(t, gs.Open, 1)
	assert.Equal(t, "long", gs.Open[0].Direction, "the next crossover entered again")
	require.NotNil(t, gs.Missing)
	assert.Equal(t, GapRule, gs.Missing.Rule)
	assert.Equal(t, 0, gs.Missing.EntriesCancelled, "EMAX never sent the open, so the engine cancelled nothing")
}
