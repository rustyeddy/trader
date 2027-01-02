package trader

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldWithStopClose is a broker whose account holds a long filled on day 1, with
// a stop close resting at price.
func heldWithStopClose(t *testing.T, price int64) (*broker, *account, *order) {
	t.Helper()
	br, act := newFillBroker()
	submittedOrder(t, br, open, long)
	require.NoError(t, br.onBar(context.Background(), fillBar(1, 110000)))
	o := &order{Time: testStart.AddDate(0, 0, 1), accountID: "a", instrument: "EURUSD",
		action: close, orderType: stopOrder, price: px(price)}
	require.NoError(t, br.submit(context.Background(), o))
	return br, act, o
}

func TestBroker_Submit_BindsAStopCloseToThePosition(t *testing.T) {
	captureLogs(t)
	_, act, o := heldWithStopClose(t, 109500)

	assert.Equal(t, long, o.direction)
	assert.Equal(t, act.positions["EURUSD"].openOrder, o.boundOpen)
	assert.NotEmpty(t, o.boundOpen)
	assert.Equal(t, stateSubmitted, o.state)
}

func TestBroker_Submit_AStopCloseOfAnUnknownInstrumentIsAnError(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	err := br.submit(context.Background(), &order{Time: testStart, accountID: "a", instrument: "NOPE",
		action: close, orderType: stopOrder, price: px(109500)})

	require.ErrorIs(t, err, errUnknownInstrument)
	assert.False(t, isRejection(err))
}

// A stop close closes what is left of its position: the engine has no reduce yet,
// so the position is shrunk by hand.
func TestBroker_OnBar_AStopCloseClosesTheRemainingUnits(t *testing.T) {
	captureLogs(t)
	br, act, o := heldWithStopClose(t, 109500)
	act.positions["EURUSD"].units = qty(100)

	require.NoError(t, br.onBar(context.Background(), fillBar(2, 109000)))

	assert.Equal(t, stateFilled, o.state)
	assert.Equal(t, qty(100), o.units)
	assert.Empty(t, act.positions)
	require.Len(t, act.trades, 1)
	assert.Equal(t, qty(100), act.trades[0].units)
}

// A long's stop close sells, so a quoted bar triggers it on the bid.
func TestBroker_OnBar_AStopCloseTriggersOnItsExitSide(t *testing.T) {
	captureLogs(t)
	br, _, o := heldWithStopClose(t, 109500)

	// The bid's low is 1.09500; the mid's and the ask's stay above it.
	require.NoError(t, br.onBar(context.Background(),
		quotedBar("EURUSD", 2, [4]int64{109700, 109800, 109500, 109600}, 20, 20)))

	assert.Equal(t, stateFilled, o.state)
	assert.Equal(t, px(109500), o.fillPrice)
	assert.Equal(t, basisBid, o.priceBasis)
}

func TestBroker_ACloseoutRetiresTheStopClose(t *testing.T) {
	captureLogs(t)
	br, act, o := heldWithStopClose(t, 109500)
	b := fillBar(2, 110000)

	require.NoError(t, br.closePosition(b, act, act.positions["EURUSD"], reasonMarginCloseout, px(110000), "mid"))

	assert.Equal(t, stateCancelled, o.state)
	assert.Equal(t, "position closed", lastReason(o))
	assert.Empty(t, br.orders["EURUSD"])
}

// A pending future reserves its margin, notional and risk with the multiplier.
// It is queued directly: submit refuses a future.
func TestBroker_Reserved_APendingFuturesOpen(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", bufferedFutures(t))
	act := br.addAccount("a", usd(100000))
	o := futuresOpen("ESH2024", long, "4990")
	require.NoError(t, sizeFuture(act, o, noOthers()))
	br.enqueue(o)

	r, err := br.reserved(act, nil)

	require.NoError(t, err)
	assert.Equal(t, usd(25000), r.margin)
	assert.Equal(t, usd(250000), r.notional)
	assert.Equal(t, usd(550), r.risk)
}

func TestBroker_Reserved_AHeldFuturesPosition(t *testing.T) {
	for key, want := range map[string]int64{"ESH2024": 500, "MESH2024": 50} {
		t.Run(key, func(t *testing.T) {
			br := newBroker("t", futuresMarkets(t))
			act := br.addAccount("a", usd(100000))
			hold(act, key, long, qty(1), "5000")
			br.enqueue(&order{Time: testStart, accountID: "a", instrument: key, direction: long, action: close,
				orderType: stopOrder, reason: reasonStopLoss, price: num.MustParsePrice("4990")})

			r, err := br.reserved(act, nil)

			require.NoError(t, err)
			assert.Equal(t, usd(want), r.heldRisk)
		})
	}
}

// One MES at 5000 needs 10% of 5 x price: half a dollar of margin a point.
func TestBroker_OnBar_FuturesMarginThresholds(t *testing.T) {
	for _, tc := range []struct {
		name           string
		balance        int64
		close          string
		warned, closed bool
	}{
		{"exactly 100% is healthy", 7000, "4000", false, false},
		{"under 100% warns", 7000, "3999.75", true, false},
		{"exactly 50% only warns", 6000, "4000", true, false},
		{"under 50% liquidates", 6000, "3999.75", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			br := newBroker("t", futuresMarkets(t))
			act := br.addAccount("a", usd(tc.balance))
			hold(act, "MESH2024", long, qty(1), "5000")

			require.NoError(t, br.onBar(context.Background(), closingAt("MESH2024", tc.close)))

			assert.Equal(t, tc.warned, strings.Contains(logs.String(), "margin warning"))
			if !tc.closed {
				assert.Contains(t, act.positions, "MESH2024")
				assert.Empty(t, act.trades)
				return
			}
			assert.Empty(t, act.positions)
			require.Len(t, act.trades, 1)
			assert.Equal(t, num.MustParsePrice(tc.close), act.trades[0].exitPrice)
			assert.Equal(t, dollars("998.75"), act.balance)
		})
	}
}

// ADR-105's closeout example: 18 MES long at 5000 on $100,000.
func TestBroker_OnBar_FuturesCloseoutExample(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", futuresMarkets(t))
	act := br.addAccount("a", usd(100000))
	hold(act, "MESH2024", long, qty(18), "5000")

	require.NoError(t, br.onBar(context.Background(), closingAt("MESH2024", "4093.75")))
	require.Contains(t, act.positions, "MESH2024", "held")

	next := closingAt("MESH2024", "4093.50")
	next.Time = testStart.AddDate(0, 0, 2)
	require.NoError(t, br.onBar(context.Background(), daily(next)))

	assert.Empty(t, act.positions)
	require.Len(t, act.trades, 1)
	assert.Equal(t, num.MustParsePrice("4093.50"), act.trades[0].exitPrice)
	assert.Equal(t, usd(18415), act.balance)
}

func TestBroker_AddAccount(t *testing.T) {
	b := newBroker("b", testMarkets())
	act := b.addAccount("a1", usd(500))

	require.NotNil(t, act)
	assert.Equal(t, "a1", act.id)
	assert.Equal(t, usd(500), act.balance)

	assert.Same(t, act, b.accounts["a1"])
}

func TestBroker_AddAccountReplacesSameID(t *testing.T) {
	b := newBroker("b", testMarkets())
	b.addAccount("a1", usd(500))
	second := b.addAccount("a1", usd(900))

	assert.Same(t, second, b.accounts["a1"])
	assert.Equal(t, usd(900), second.balance)
}

func TestNewAccount(t *testing.T) {
	a := newAccount("x", usd(123), testMarkets())
	assert.Equal(t, "x", a.id)
	assert.Equal(t, usd(123), a.balance)
}

func TestBroker_SubmitMarksSubmittedAssignsIDAndLogs(t *testing.T) {
	logs := captureLogs(t)
	ts := time.Date(2010, 1, 4, 0, 0, 0, 0, time.UTC)
	b := newBroker("sim", testMarkets())
	b.addAccount("acct", usd(1000))
	o := &order{
		accountID:  "acct",
		instrument: "EURUSD",
		direction:  long,
		action:     open,
		orderType:  marketOrder,
		price:      eurusd1_10,
		stopLoss:   px(108900),
		Time:       ts,
	}

	require.NoError(t, b.submit(context.Background(), o))

	assert.Equal(t, "sim-1", o.id)
	assert.Equal(t, stateSubmitted, o.state)
	assert.Equal(t, qty(909), o.units, "the account sized it: floor($1000 / 1.1)")
	require.Len(t, o.history, 2)
	assert.Equal(t, stateSized, o.history[0].state)
	assert.Equal(t, stateSubmitted, o.history[1].state)
	assert.Equal(t, ts, o.history[1].time, "stamped with the order's bar time")
	out := logs.String()
	assert.Contains(t, out, "to=submitted", "the state change is logged")
	assert.Contains(t, out, "order submitted")
	assert.Contains(t, out, "broker=sim")
	assert.Contains(t, out, "account=acct")
	assert.Contains(t, out, "order=sim-1")
	assert.Contains(t, out, "instrument=EURUSD")
	assert.Contains(t, out, "action=open")
	assert.Contains(t, out, "direction=long")
	assert.Contains(t, out, "type=market")
	assert.Contains(t, out, "units=909")
}

func TestBroker_SubmitIDsAreSequentialAndKept(t *testing.T) {
	captureLogs(t)
	b := newBroker("sim", testMarkets())
	b.addAccount("acct", usd(1000))
	ctx := context.Background()

	o1, o2 := brokerOpen("acct"), &order{Time: testStart, accountID: "acct", instrument: "EURUSD", action: close}
	require.NoError(t, b.submit(ctx, o1))
	require.NoError(t, b.submit(ctx, o2))
	assert.Equal(t, "sim-1", o1.id)
	assert.Equal(t, "sim-2", o2.id)

	b.addAccount("other", usd(1000))
	pre := brokerOpen("other")
	pre.id = "mine"
	require.NoError(t, b.submit(ctx, pre))
	assert.Equal(t, "mine", pre.id, "an existing id is not overwritten")
}

func TestBroker_SubmitUnknownAccount(t *testing.T) {
	logs := captureLogs(t)
	b := newBroker("sim", testMarkets())
	o := &order{Time: testStart, accountID: "ghost", action: open}

	err := b.submit(context.Background(), o)

	require.ErrorIs(t, err, errUnknownAccount)
	assert.Equal(t, stateRequested, o.state)
	assert.Empty(t, o.id)
	assert.Empty(t, o.history)
	assert.NotContains(t, logs.String(), "order submitted")
}

func TestBroker_SubmitCancelledContext(t *testing.T) {
	captureLogs(t)
	b := newBroker("sim", testMarkets())
	b.addAccount("acct", usd(1000))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := &order{Time: testStart, accountID: "acct", action: open}

	require.ErrorIs(t, b.submit(ctx, o), context.Canceled)
	assert.Empty(t, o.id)
	assert.Equal(t, stateRequested, o.state)
	assert.Empty(t, o.history)
}

func TestBroker_SubmitOrderWithoutAnAccountIsRejectedAsUnknown(t *testing.T) {
	logs := captureLogs(t)
	b := newBroker("sim", testMarkets())
	b.addAccount("acct", usd(1000))
	o := &order{Time: testStart, action: open} // the trader never set an account

	err := b.submit(context.Background(), o)

	require.ErrorIs(t, err, errUnknownAccount)
	assert.Contains(t, err.Error(), "no account")
	assert.Empty(t, o.id)
	assert.Empty(t, o.history)
	assert.NotContains(t, logs.String(), "order submitted")
}

func TestBroker_SubmitUsesTheOrdersAccountForTheLog(t *testing.T) {
	logs := captureLogs(t)
	b := newBroker("sim", testMarkets())
	b.addAccount("one", usd(1000))
	b.addAccount("two", usd(1000))

	require.NoError(t, b.submit(context.Background(), brokerOpen("two")))

	assert.Contains(t, logs.String(), "account=two")
	assert.NotContains(t, logs.String(), "account=one")
}

// brokerOpen is a valid EURUSD open for the account.
func brokerOpen(accountID string) *order {
	return &order{
		Time: testStart, accountID: accountID, instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900),
	}
}

// fillBar is a EURUSD bar on day d (0 = testStart) opening at o.
func fillBar(d int, oN int64) marketdata.Bar {
	o := px(oN)
	return daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, d), Mid: marketdata.OHLC{Open: o, High: px(oN + 100), Low: o, Close: px(oN + 100)}})
}

// submitted is an order the broker has accepted on day 0.
func submittedOrder(t *testing.T, br *broker, a action, d direction) *order {
	t.Helper()
	o := openOrderAt("EURUSD", d, eurusd1_10)
	o.action, o.accountID, o.Time = a, "a", testStart
	if a != open {
		o.direction, o.stopLoss = noDirection, num.Price{}
	}
	require.NoError(t, br.submit(context.Background(), o))
	return o
}

func newFillBroker() (*broker, *account) {
	br := newBroker("t", testMarkets())
	return br, br.addAccount("a", usd(10000))
}

func TestBroker_SubmitQueuesTheOrderOnTheAccount(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()

	o := submittedOrder(t, br, open, long)

	assert.Equal(t, []*order{o}, br.orders["EURUSD"])
}

func TestBroker_OnBar_MarketOrderFillsAtTheNextBarsOpen(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	o := submittedOrder(t, br, open, long)
	ctx := context.Background()

	require.NoError(t, br.onBar(ctx, fillBar(0, 111000)))
	assert.Equal(t, stateSubmitted, o.state, "never fills on the bar that produced it")
	assert.Empty(t, act.positions)

	require.NoError(t, br.onBar(ctx, fillBar(1, 111500)))
	assert.Equal(t, stateFilled, o.state)
	assert.Equal(t, px(111500), o.fillPrice, "the open of the next bar")
	assert.Equal(t, testStart.AddDate(0, 0, 1), o.Time, "stamped with the fill bar")
	assert.Equal(t, stateFilled, o.history[len(o.history)-1].state)
	assert.Equal(t, testStart.AddDate(0, 0, 1), o.history[len(o.history)-1].time)
	assert.Equal(t, &position{instrument: "EURUSD", direction: long, units: o.units, entryPrice: px(111500), entryTime: o.Time, markPrice: px(111600),
		openOrder: o.id, plannedRisk: o.risk.planned}, act.positions["EURUSD"])
	require.Len(t, br.orders["EURUSD"], 1, "the filled open left the queue; only its stop waits")
	assert.Equal(t, reasonStopLoss, br.orders["EURUSD"][0].reason)
}

func TestBroker_OnBar_IgnoresOtherInstrumentsAndUntouchedLimits(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	market := submittedOrder(t, br, open, long)
	br.addAccount("b", usd(10000))
	limit := brokerOpen("b")
	limit.orderType = limitOrder
	require.NoError(t, br.submit(context.Background(), limit))

	other := fillBar(1, 111500)
	other.Instrument = "GBPUSD"
	require.NoError(t, br.onBar(context.Background(), other))
	assert.Equal(t, stateSubmitted, market.state, "a bar for another instrument does not fill it")

	require.NoError(t, br.onBar(context.Background(), fillBar(2, 111500)))
	assert.Equal(t, stateFilled, market.state)
	assert.Equal(t, stateSubmitted, limit.state, "the limit is below the bar: not touched")
	require.Len(t, br.orders["EURUSD"], 2)
	assert.Same(t, limit, br.orders["EURUSD"][0])
	assert.Equal(t, reasonStopLoss, br.orders["EURUSD"][1].reason, "the filled open's stop")
}

func TestBroker_OnBar_CloseTakesThePositionsSizeAndRemovesIt(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	open1 := submittedOrder(t, br, open, short)
	require.NoError(t, br.onBar(ctx, fillBar(1, 110500)))
	require.Equal(t, stateFilled, open1.state)
	assert.Equal(t, px(110500), act.positions["EURUSD"].entryPrice, "the position remembers its fill price")

	cl := &order{accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder, Time: testStart.AddDate(0, 0, 1)}
	require.NoError(t, br.submit(ctx, cl))
	require.NoError(t, br.onBar(ctx, fillBar(2, 112000)))

	assert.Equal(t, stateFilled, cl.state)
	assert.Equal(t, px(110500), open1.fillPrice)
	assert.Equal(t, open1.units, cl.units, "the order records what was closed")
	assert.Equal(t, px(112000), cl.fillPrice)
	assert.Empty(t, act.positions)
}

func TestBroker_OnBar_CloseWithoutAPositionIsRejectedNotFatal(t *testing.T) {
	logs := captureLogs(t)
	br, _ := newFillBroker()
	cl := &order{accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder, Time: testStart}
	require.NoError(t, br.submit(context.Background(), cl))

	require.NoError(t, br.onBar(context.Background(), fillBar(1, 111000)))

	assert.Equal(t, stateRejected, cl.state)
	assert.Contains(t, cl.history[len(cl.history)-1].reason, "no position to close")
	assert.Zero(t, cl.fillPrice)
	assert.Contains(t, logs.String(), "order rejected")
	assert.Empty(t, br.orders["EURUSD"], "a rejected order is no longer waiting")
}

// A close with no position is rejected before its price is rounded: on a valid
// bar below one tick, rounding first made it a fatal errNoExecutablePrice.
func TestBroker_OnBar_CloseWithoutAPositionIsRejectedBeforeRounding(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	cl := &order{accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder, Time: testStart}
	require.NoError(t, br.submit(context.Background(), cl))
	sub := num.MustParsePrice("0.000009") // under EURUSD's 0.00001 tick
	b := daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, 1),
		Mid: marketdata.OHLC{Open: sub, High: sub, Low: sub, Close: sub}})
	require.NoError(t, b.Validate())

	require.NoError(t, br.onBar(context.Background(), b))

	assert.Equal(t, stateRejected, cl.state)
	assert.Contains(t, cl.history[len(cl.history)-1].reason, "no position to close")
	assert.Empty(t, br.orders["EURUSD"])
}

func TestBroker_OnBar_OpenOverAnExistingPositionIsFatal(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	aboutAnotherLimit(act) // a position made with no stop
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10)}
	o := submittedOrder(t, br, open, long)

	err := br.onBar(context.Background(), fillBar(1, 111000))

	require.ErrorIs(t, err, errPositionExists)
	assert.False(t, isRejection(err))
	assert.Equal(t, stateSubmitted, o.state)
}

func TestAccount_ApplyFill_AddAndReduceAreUnsupported(t *testing.T) {
	act := newAccount("a", usd(1000), testMarkets())
	for _, a := range []action{add, reduce} {
		require.ErrorIs(t, fillOn(act, &order{instrument: "EURUSD", action: a}), errUnsupportedAction, a.String())
	}
}

func TestBroker_Fill_UnknownAccount(t *testing.T) {
	br := newBroker("t", testMarkets())
	err := br.fill(&order{id: "t-1", accountID: "ghost", instrument: "EURUSD", action: open}, px(1), time.Time{})
	require.ErrorIs(t, err, errUnknownAccount)
}

func TestBroker_OnOrderBar_CancelledContext(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := submittedOrder(t, br, open, long)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, br.processOrder(ctx, fillBar(1, 111000), o), context.Canceled)
	assert.Equal(t, stateSubmitted, o.state)
}

// With no order waiting nothing else consults the context, so onFrame must: a
// cancelled run neither marks nor closes anything and reports the cancellation.
func TestBroker_OnFrame_CancelledContextWithNothingQueued(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	b := fillBar(1, 111000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	clock := br.clock

	err := br.onFrame(ctx, frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}})

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, clock, br.clock, "no state moved")
}

// Documents current behavior, not a goal: when one order in a batch fails, the
// run stops before cleanup, so an order that already filled stays in
// the broker's orders. Live recovery will need to reconcile such partial batches;
// until then the backtest simply stops on the error.
func TestBroker_OnBar_ErrorMidBatchKeepsTheQueueConsistent(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	aboutAnotherLimit(act) // the orders queued directly were never sized
	first := submittedOrder(t, br, open, long)
	// Queued directly: submit refuses a second pending open, but a fill can
	// still meet an existing position (fatal: the first one's position exists by then).
	queued := func(id string) *order {
		o := brokerOpen("a")
		o.id, o.units, o.state = id, qty(100), stateSubmitted
		br.orders["EURUSD"] = append(br.orders["EURUSD"], o)
		return o
	}
	second := queued("t-q2")
	third := queued("t-q3")

	err := br.onBar(context.Background(), fillBar(1, 111000))

	require.ErrorIs(t, err, errPositionExists)
	assert.Equal(t, stateFilled, first.state, "processed before the failure")
	assert.Equal(t, stateSubmitted, second.state, "the failing order is untouched")
	assert.Equal(t, stateSubmitted, third.state, "later orders are not processed")
	// The queue holds exactly the waiting orders even after a failure: the
	// filled order left it the moment it completed, before the error.
	require.Len(t, br.orders["EURUSD"], 3)
	assert.Equal(t, []*order{second, third}, br.orders["EURUSD"][:2], "the unprocessed orders still wait")
	assert.Equal(t, reasonStopLoss, br.orders["EURUSD"][2].reason, "with the first fill's stop")
	assert.Equal(t, []*order{first}, br.completed)
}

func TestBroker_Submit_HasTheAccountSizeTheOrder(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := brokerOpen("a")
	o.units = qty(7) // a strategy does not choose units; the account does

	require.NoError(t, br.submit(context.Background(), o))

	assert.Equal(t, qty(9090), o.units, "floor($10000 / 1.1)")
}

func TestBroker_Submit_SizingRejectionIsReturnedRecordedAndNotQueued(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", testMarkets())
	br.addAccount("a", usd(0))
	o := brokerOpen("a")

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errInsufficientMargin)
	assert.True(t, isRejection(err))
	assert.Equal(t, stateRejected, o.state)
	assert.Empty(t, o.id, "a rejected order never gets a broker id")
	assert.Empty(t, br.orders["EURUSD"])
}

func TestBroker_Submit_UnknownInstrumentIsFatal(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := brokerOpen("a")
	o.instrument = "XXXYYY"

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errUnknownInstrument)
	assert.False(t, isRejection(err))
	assert.Empty(t, br.orders["XXXYYY"])
}

// The account's pending opens reserve their margin and their notional at their
// reference prices, and their risk (planned here: the test markets bypass the
// price bound); closes and other accounts' orders reserve nothing, and the order
// being filled is left out of its own reservation.
func TestBroker_Reserved(t *testing.T) {
	captureLogs(t)
	second := &order{accountID: "a", instrument: "EURUSD", action: open, units: qty(5000), price: px(110000), state: stateSubmitted, // $110 margin, $5500 notional
		risk: orderRisk{planned: usd(50)}}
	br := &broker{id: "t", markets: testMarkets(), orders: map[string][]*order{"EURUSD": {
		{accountID: "a", instrument: "EURUSD", action: open, units: qty(10000), price: px(110000), state: stateSubmitted, // $220, $11000
			risk: orderRisk{planned: usd(100), atBound: usd(102)}}, // no bound in these markets: planned
		second,
		{accountID: "a", instrument: "EURUSD", action: close, state: stateSubmitted},                                      // frees, never reserves
		{accountID: "b", instrument: "EURUSD", action: open, units: qty(99999), price: px(110000), state: stateSubmitted}, // another account's
	}}}
	act := &account{id: "a", currency: usdCurrency}
	zero := cents(0)

	got, err := br.reserved(act, nil)
	require.NoError(t, err)
	assert.Equal(t, reservation{margin: usd(330), notional: usd(16500), risk: usd(150), heldRisk: zero}, got)

	without, err := br.reserved(act, second)
	require.NoError(t, err)
	assert.Equal(t, reservation{margin: usd(220), notional: usd(11000), risk: usd(100), heldRisk: zero}, without,
		"the order being filled is not its own reservation")

	none, err := br.reserved(&account{id: "nobody", currency: usdCurrency}, nil)
	require.NoError(t, err)
	assert.Equal(t, reservation{margin: zero, notional: zero, risk: zero, heldRisk: zero}, none)
}

// In a market with a price bound a pending open reserves its risk at the bound,
// never the smaller planned risk: one without it is unknown, however much it
// planned. A recorded zero is a risk of zero, not a missing one.
func TestBroker_Reserved_ABoundedOpenReservesItsRiskAtTheBound(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name    string
		risk    orderRisk
		want    string
		unknown string
	}{
		{"at the bound", orderRisk{planned: usd(100), atBound: usd(102)}, "102", ""},
		{"zero at the bound", orderRisk{planned: cents(0), atBound: cents(0)}, "0", ""},
		{"planned but no risk at the bound", orderRisk{planned: usd(100)}, "0",
			"pending open t-1 on EURUSD has no risk at its price bound"},
		{"neither", orderRisk{}, "0", "pending open t-1 on EURUSD has no risk at its price bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := boundedBroker()
			br.orders["EURUSD"] = []*order{{id: "t-1", accountID: "a", instrument: "EURUSD", action: open,
				units: qty(10000), price: eurusd1_10, state: stateSubmitted, risk: tc.risk}}

			got, err := br.reserved(act, nil)

			require.NoError(t, err)
			assert.Equal(t, usdText(tc.want), got.risk)
			assert.Equal(t, tc.unknown, got.unknown)
		})
	}
	t.Run("a market that bypasses the bound uses the planned risk, and needs it", func(t *testing.T) {
		br, act := newFillBroker()
		o := &order{id: "t-1", accountID: "a", instrument: "EURUSD", action: open,
			units: qty(10000), price: eurusd1_10, state: stateSubmitted, risk: orderRisk{planned: cents(0)}}
		br.orders["EURUSD"] = []*order{o}
		got, err := br.reserved(act, nil)
		require.NoError(t, err)
		assert.Empty(t, got.unknown, "a recorded zero")

		o.risk = orderRisk{atBound: usd(102)}
		got, err = br.reserved(act, nil)
		require.NoError(t, err)
		assert.Equal(t, "pending open t-1 on EURUSD has no planned risk", got.unknown)
	})
}

// A position's risk is what it loses from its mark to its live stop, the one the
// broker holds as amends and trails left it, on the losing side only: a stop that
// locks in profit still counts the distance from the mark, and a mark at or past
// the stop counts nothing. 10,000 units, a long and a short.
func TestBroker_Reserved_APositionRisksTheDistanceFromItsMarkToItsStop(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name       string
		dir        direction
		entry      int64
		mark, stop int64
		risk       string
	}{
		{"long, losing side", long, 110000, 110000, 109000, "100"},
		{"long, stop past the entry", long, 110000, 112000, 111000, "100"},
		{"long, stop at the entry", long, 110000, 112000, 110000, "200"},
		{"long, mark past the stop", long, 110000, 108900, 109000, "0"},
		{"short, losing side", short, 110000, 110000, 111000, "100"},
		{"short, stop past the entry", short, 110000, 108000, 109000, "100"},
		{"short, mark past the stop", short, 110000, 111100, 111000, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := newFillBroker()
			act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: tc.dir, units: qty(10000),
				entryPrice: px(tc.entry), markPrice: px(tc.mark)}
			br.orders["EURUSD"] = []*order{
				{accountID: "a", instrument: "EURUSD", direction: tc.dir, action: close, orderType: stopOrder,
					reason: reasonStopLoss, price: px(tc.stop), state: stateSubmitted},
				{accountID: "a", instrument: "EURUSD", direction: tc.dir, action: close, orderType: limitOrder,
					reason: reasonTakeProfit, price: px(tc.entry), state: stateSubmitted}, // not a stop
			}

			got, err := br.reserved(act, nil)

			require.NoError(t, err)
			assert.Equal(t, usdText(tc.risk), got.heldRisk)
			assert.Empty(t, got.unknown)
		})
	}
}

// What the broker cannot tell the risk of is named, never counted as zero: an
// open that was never sized, or a position with no stop or with two.
func TestBroker_Reserved_NamesWhatHasNoKnownRisk(t *testing.T) {
	captureLogs(t)
	stop := func(account string) *order {
		return &order{accountID: account, instrument: "EURUSD", direction: long, action: close, orderType: stopOrder,
			reason: reasonStopLoss, price: px(109000), state: stateSubmitted}
	}
	for _, tc := range []struct {
		name    string
		stops   int      // the position's own stops
		others  []*order // other orders waiting
		unknown string
	}{
		{"an unsized open", 1, []*order{{id: "t-9", accountID: "a", instrument: "GBPUSD", action: open, units: qty(1), price: px(130000)}},
			"pending open t-9 on GBPUSD has no planned risk"},
		{"no stop", 0, nil, "position on EURUSD has 0 stops"},
		{"another account's stop", 0, []*order{stop("b")}, "position on EURUSD has 0 stops"},
		{"two stops", 2, nil, "position on EURUSD has 2 stops"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := newFillBroker()
			act.positions["EURUSD"] = longAt("EURUSD", 10000, 110000, 110000)
			for range tc.stops {
				br.orders["EURUSD"] = append(br.orders["EURUSD"], stop("a"))
			}
			for _, o := range tc.others {
				br.orders[o.instrument] = append(br.orders[o.instrument], o)
			}

			got, err := br.reserved(act, nil)

			require.NoError(t, err)
			assert.Equal(t, tc.unknown, got.unknown)
		})
	}
}

func TestBroker_Submit_ReservedMarginShrinksTheNextOrder(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	br := newBroker("t", cat)
	act := br.addAccount("a", usd(10000))
	aboutAnotherLimit(act)
	act.riskPct = rateOne // only the margin can limit the orders
	ctx := context.Background()

	first := brokerOpen("a")
	require.NoError(t, br.submit(ctx, first))
	assert.Equal(t, qty(454545), first.units, "all the margin")

	second := brokerOpen("a")
	second.instrument = "GBPUSD" // another instrument, so only the margin can refuse it
	err := br.submit(ctx, second)

	require.ErrorIs(t, err, errInsufficientMargin, "the first order holds the margin until it fills")
	assert.Equal(t, stateRejected, second.state)
}

func TestBroker_OnBar_BooksRealizedPnLToTheBalance(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	op := submittedOrder(t, br, open, short)
	require.NoError(t, br.onBar(ctx, fillBar(1, 110500)))
	require.Equal(t, usd(10000), act.balance, "an open realizes nothing")

	cl := &order{accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder, Time: testStart.AddDate(0, 0, 1)}
	require.NoError(t, br.submit(ctx, cl))
	require.NoError(t, br.onBar(ctx, fillBar(2, 112000)))

	// A short from 1.10500 to 1.12000 loses 1500 points a unit: 1.5 cents a unit.
	assert.Equal(t, msub(usd(10000), cents(whole(op.units)*3/2)), act.balance)
}

func TestBroker_OnBar_RejectedCloseLeavesTheBalance(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	cl := &order{accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder, Time: testStart}
	require.NoError(t, br.submit(context.Background(), cl))

	require.NoError(t, br.onBar(context.Background(), fillBar(1, 111000)))

	assert.Equal(t, usd(10000), act.balance)
}

func TestBroker_OnBar_MarksEveryAccountsPosition(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", testMarkets())
	one := br.addAccount("one", usd(1))
	two := br.addAccount("two", usd(1))
	one.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(1), entryPrice: px(110000), markPrice: px(110000)}
	two.positions["EURUSD"] = &position{instrument: "EURUSD", direction: short, units: qty(1), entryPrice: px(110000), markPrice: px(110000)}

	require.NoError(t, br.onBar(context.Background(), fillBar(1, 111500)))

	assert.Equal(t, px(111600), one.positions["EURUSD"].markPrice)
	assert.Equal(t, px(111600), two.positions["EURUSD"].markPrice)
}

func TestBroker_OnBar_AppliesFillsToTheOrdersOwnAccount(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", testMarkets())
	one := br.addAccount("one", usd(10000))
	two := br.addAccount("two", usd(10000))
	o := brokerOpen("two")
	require.NoError(t, br.submit(context.Background(), o))

	require.NoError(t, br.onBar(context.Background(), fillBar(1, 111000)))

	assert.Empty(t, one.positions)
	assert.Contains(t, two.positions, "EURUSD")
}

func TestBroker_Submit_RefusesOpensOnTheBarOfAMarginCloseout(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	closeoutBar := fillBar(0, points(eurusd1_10))
	act.closedOutAt = closeoutBar.AvailableAt

	o := brokerOpen("a")
	o.decidedAt = closeoutBar.AvailableAt // decided on the closeout bar
	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errCloseoutGuard)
	assert.True(t, isRejection(err))
	assert.Empty(t, br.orders["EURUSD"])

	// A close is still allowed, and so is an open on a later bar.
	cl := &order{Time: testStart, accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, br.submit(context.Background(), cl))
	next := fillBar(1, points(eurusd1_10))
	later := brokerOpen("a")
	later.Time, later.decidedAt = next.Time, next.AvailableAt // decided on the next bar
	require.NoError(t, br.submit(context.Background(), later))
}

func TestBroker_OnBar_CloseoutBlocksTheStrategyOpenOnTheSameBar(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	act.balance = usd(1000)
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000),
		entryPrice: eurusd1_10, markPrice: eurusd1_10}
	b := fillBar(1, 90000) // a crash: the account is liquidated on this bar

	require.NoError(t, br.onBar(context.Background(), b))
	require.Empty(t, act.positions, "liquidated")

	o := brokerOpen("a")
	o.Time, o.decidedAt = b.Time, b.AvailableAt // decided on the closeout bar
	require.ErrorIs(t, br.submit(context.Background(), o), errCloseoutGuard)
}

func TestBroker_OnBar_RetainsCompletedOrdersInCompletionOrder(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	ctx := context.Background()
	filled := submittedOrder(t, br, open, long)
	br.addAccount("b", usd(10000))
	limit := brokerOpen("b")
	limit.orderType = limitOrder
	require.NoError(t, br.submit(ctx, limit))
	assert.Empty(t, br.completed, "nothing has completed yet")

	require.NoError(t, br.onBar(ctx, fillBar(1, 111500)))
	cl := submittedOrder(t, br, close, noDirection)
	cl.Time = fillBar(1, 0).Time
	require.NoError(t, br.onBar(ctx, fillBar(2, 112000)))

	require.Len(t, br.completed, 3)
	assert.Same(t, filled, br.completed[0], "filled orders are kept, in the order they completed")
	assert.Same(t, cl, br.completed[1])
	assert.Equal(t, stateCancelled, br.completed[2].state, "the open's stop, cancelled by the close")
	assert.Equal(t, []*order{limit}, br.orders["EURUSD"], "a waiting order is not completed")
	assert.Empty(t, br.closeouts(), "strategy orders are not closeouts")
}

func TestBroker_OnBar_RetainsRejectedOrders(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	cl := submittedOrder(t, br, close, noDirection) // no position: rejected on fill

	require.NoError(t, br.onBar(context.Background(), fillBar(1, 111500)))

	assert.Equal(t, stateRejected, cl.state)
	assert.Equal(t, []*order{cl}, br.completed)
}

func TestBroker_OnBar_MarginCloseoutRecordsATrade(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	act.balance = usd(1000)
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000),
		entryPrice: eurusd1_10, entryTime: testStart, markPrice: eurusd1_10}
	b := fillBar(1, 90000)

	require.NoError(t, br.onBar(context.Background(), b))

	assert.Equal(t, []trade{{instrument: "EURUSD", direction: long, units: qty(10000),
		entryPrice: eurusd1_10, entryTime: testStart, exitPrice: b.OHLC().Close, exitTime: b.Time,
		reason: reasonMarginCloseout, pnl: mneg(usd(1990))}}, act.trades)
}

func TestOpenOnly_CollapsesEachPresentSeriesToItsOwnOpenAndInventsNone(t *testing.T) {
	flat := func(o num.Price) marketdata.OHLC { return marketdata.OHLC{Open: o, High: o, Low: o, Close: o} }
	bid := marketdata.OHLC{Open: px(109990), High: px(110390), Low: px(109490), Close: px(110190)}
	ask := marketdata.OHLC{Open: px(110010), High: px(110410), Low: px(109510), Close: px(110210)}
	mid, err := marketdata.MidOf(bid, ask)
	require.NoError(t, err)
	trade := marketdata.OHLC{Open: px(110005), High: px(110300), Low: px(109600), Close: px(110100)}
	open := testStart
	mk := func(mutate func(*marketdata.Bar)) marketdata.Bar {
		b := marketdata.Bar{Instrument: "EURUSD", Time: open, AvailableAt: open.Add(time.Hour), Volume: 7, Bid: bid, Ask: ask, Mid: mid}
		mutate(&b)
		return b
	}
	for name, tc := range map[string]struct {
		in   marketdata.Bar
		want marketdata.Bar
	}{
		"mid only": {
			mk(func(b *marketdata.Bar) { b.Bid, b.Ask = marketdata.OHLC{}, marketdata.OHLC{} }),
			mk(func(b *marketdata.Bar) { b.Bid, b.Ask, b.Mid = marketdata.OHLC{}, marketdata.OHLC{}, flat(mid.Open) }),
		},
		"bid only: no mid is made up": {
			mk(func(b *marketdata.Bar) { b.Ask, b.Mid = marketdata.OHLC{}, marketdata.OHLC{} }),
			mk(func(b *marketdata.Bar) { b.Ask, b.Mid, b.Bid = marketdata.OHLC{}, marketdata.OHLC{}, flat(bid.Open) }),
		},
		"ask only: no mid is made up": {
			mk(func(b *marketdata.Bar) { b.Bid, b.Mid = marketdata.OHLC{}, marketdata.OHLC{} }),
			mk(func(b *marketdata.Bar) { b.Bid, b.Mid, b.Ask = marketdata.OHLC{}, marketdata.OHLC{}, flat(ask.Open) }),
		},
		"bid, ask and mid": {
			mk(func(*marketdata.Bar) {}),
			mk(func(b *marketdata.Bar) { b.Bid, b.Ask, b.Mid = flat(bid.Open), flat(ask.Open), flat(mid.Open) }),
		},
		"trade only": {
			mk(func(b *marketdata.Bar) {
				b.Bid, b.Ask, b.Mid, b.Trade = marketdata.OHLC{}, marketdata.OHLC{}, marketdata.OHLC{}, trade
			}),
			mk(func(b *marketdata.Bar) {
				b.Bid, b.Ask, b.Mid, b.Trade = marketdata.OHLC{}, marketdata.OHLC{}, marketdata.OHLC{}, flat(trade.Open)
			}),
		},
		"every series, trade too": {
			mk(func(b *marketdata.Bar) { b.Trade = trade }),
			mk(func(b *marketdata.Bar) {
				b.Bid, b.Ask, b.Mid, b.Trade = flat(bid.Open), flat(ask.Open), flat(mid.Open), flat(trade.Open)
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			original := tc.in
			require.NoError(t, original.Validate(), "the fixture is a valid bar")

			got := openOnly(tc.in)

			assert.Equal(t, tc.want, got)
			assert.NoError(t, got.Validate(), "the open-only copy of a valid bar is valid")
			assert.Equal(t, original, tc.in, "the original is untouched")
			assert.Equal(t, original.OHLC().Open, got.OHLC().Open, "the engine's price at the open is the same")
			assert.Equal(t, got.OHLC().Open, got.OHLC().Close)
		})
	}
}

// fixedEntry fills a market open at 1.10000 on day 1 with the 1% stop of
// openOrderAt (1.08900 for a long, 1.11100 for a short), no trail and no
// target, and returns the account and the resting stop.
func fixedEntry(t *testing.T, br *broker, act *account, d direction) *order {
	t.Helper()
	op := openOrderAt("EURUSD", d, eurusd1_10)
	op.accountID = act.id
	require.NoError(t, br.submit(context.Background(), op))
	require.NoError(t, br.onBar(context.Background(), dayBar(1, 110000, 110000, 110000, 110000)))
	require.Equal(t, stateFilled, op.state)
	require.Len(t, br.orders["EURUSD"], 1)
	stop := br.orders["EURUSD"][0]
	require.Equal(t, reasonStopLoss, stop.reason)
	require.True(t, stop.trail.IsZero())
	return stop
}

// amendOrder is an amend of the account's EURUSD position, decided on day 1.
func amendOrder(stopN, targetN, trailN int64) *order {
	o := &order{Time: day(1), accountID: "a", instrument: "EURUSD", action: amend, orderType: marketOrder}
	if stopN != 0 {
		o.stopLoss = px(stopN)
	}
	if targetN != 0 {
		o.takeProfit = px(targetN)
	}
	if trailN != 0 {
		o.trail = px(trailN)
	}
	return o
}

func TestBroker_Amend_MovesALongsStopUpAndKeepsTheHistory(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	o := amendOrder(109500, 0, 0)

	require.NoError(t, br.submit(context.Background(), o))

	assert.Equal(t, px(109500), stop.price)
	assert.Equal(t, stateSubmitted, stop.state, "the stop is still resting")
	assert.Equal(t, "stop amended from 1.089 to 1.095 by "+o.id, stop.history[len(stop.history)-1].reason)
	assert.Equal(t, stateFilled, o.state)
	assert.Equal(t, "stop 1.089 to 1.095", o.history[len(o.history)-1].reason)
	assert.NotEmpty(t, o.id)
	assert.Equal(t, []*order{o}, br.amended)
	assert.NotContains(t, br.completed, o, "an amend is not an execution")
}

func TestBroker_Amend_MovesAShortsStopDown(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, short)
	require.Equal(t, px(111100), stop.price)

	require.NoError(t, br.submit(context.Background(), amendOrder(110500, 0, 0)))

	assert.Equal(t, px(110500), stop.price)
}

func TestBroker_Amend_NeverLoosensAStop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		d     direction
		stopN int64
	}{
		{"long stop moved down", long, 108000},
		{"long stop unchanged", long, 108900},
		{"short stop moved up", short, 112000},
		{"short stop unchanged", short, 111100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, act := newFillBroker()
			stop := fixedEntry(t, br, act, tc.d)
			before := stop.price
			o := amendOrder(tc.stopN, 0, 0)

			err := br.submit(context.Background(), o)

			require.ErrorIs(t, err, errLoosensStop)
			assert.True(t, isRejection(err), "the run goes on")
			assert.Equal(t, stateRejected, o.state)
			assert.Equal(t, before, stop.price)
			assert.Empty(t, br.amended)
		})
	}
}

func TestBroker_Amend_AStopMustBeOnTheLosingSideOfTheLatestPrice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		d     direction
		stopN int64
	}{
		{"long stop at the price", long, 110000},
		{"long stop above the price", long, 111000},
		{"short stop at the price", short, 110000},
		{"short stop below the price", short, 109000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, act := newFillBroker()
			stop := fixedEntry(t, br, act, tc.d)
			before := stop.price

			err := br.submit(context.Background(), amendOrder(tc.stopN, 0, 0))

			require.True(t, isRejection(err), "%v", err)
			assert.Equal(t, before, stop.price)
		})
	}
}

func TestBroker_Amend_ALongsStopCanLockInProfitPastTheEntry(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	require.NoError(t, br.onBar(context.Background(), dayBar(2, 110000, 112000, 110000, 111500)))

	require.NoError(t, br.submit(context.Background(), amendOrder(110500, 0, 0)))

	assert.Equal(t, px(110500), stop.price, "above the 1.10000 entry, below the 1.11500 latest price")
}

func TestBroker_Amend_TurnsAFixedStopIntoATrailingOne(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	o := amendOrder(0, 0, 1500)

	require.NoError(t, br.submit(context.Background(), o))

	assert.Equal(t, px(108900), stop.price, "the stop keeps its level now")
	assert.Equal(t, px(1500), stop.trail)
	assert.Equal(t, "trail amended from 0 to 0.015 by "+o.id, stop.history[len(stop.history)-1].reason)

	// From the next bar it ratchets toward profit, and never back.
	require.NoError(t, br.onBar(context.Background(), dayBar(2, 110500, 112000, 110200, 111500)))
	assert.Equal(t, px(110500), stop.price)
	require.NoError(t, br.onBar(context.Background(), dayBar(3, 111000, 111500, 110600, 111000)))
	assert.Equal(t, px(110500), stop.price)
	assert.Contains(t, act.positions, "EURUSD")
}

func TestBroker_Amend_ATrailCanOnlyBeShortened(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trailN  int64
		wantErr bool
	}{
		{"shorter", 1000, false},
		{"equal", 1500, true},
		{"longer", 2500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, _ := newFillBroker()
			_, stop := trailingEntry(t, br, long, 1500)

			err := br.submit(context.Background(), amendOrder(0, 0, tc.trailN))

			if tc.wantErr {
				require.ErrorIs(t, err, errLoosensStop)
				assert.Equal(t, px(1500), stop.trail)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, px(tc.trailN), stop.trail)
		})
	}
}

func TestBroker_Amend_StopAndTrailTogetherApplyTheStopFirst(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	o := amendOrder(109500, 0, 1000)

	require.NoError(t, br.submit(context.Background(), o))

	assert.Equal(t, px(109500), stop.price)
	assert.Equal(t, px(1000), stop.trail)
	assert.Equal(t, "stop 1.089 to 1.095, trail 0 to 0.01", o.history[len(o.history)-1].reason)
}

func TestBroker_Amend_AddsAndMovesATakeProfit(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	fixedEntry(t, br, act, long)
	targets := func() []*order {
		var out []*order
		for _, x := range br.orders["EURUSD"] {
			if x.reason == reasonTakeProfit {
				out = append(out, x)
			}
		}
		return out
	}
	require.Empty(t, targets())

	require.NoError(t, br.submit(context.Background(), amendOrder(0, 112000, 0)))
	require.Len(t, targets(), 1)
	target := targets()[0]
	assert.Equal(t, px(112000), target.price)
	assert.Equal(t, limitOrder, target.orderType)
	assert.Equal(t, close, target.action)
	assert.Equal(t, long, target.direction, "the direction of the position it closes")

	// A target may move either way on the winning side: it carries no risk.
	require.NoError(t, br.submit(context.Background(), amendOrder(0, 111000, 0)))
	assert.Equal(t, px(111000), target.price)
	require.NoError(t, br.submit(context.Background(), amendOrder(0, 113000, 0)))
	assert.Equal(t, px(113000), target.price)
	assert.Len(t, targets(), 1)

	// The target then fills like any target.
	require.NoError(t, br.onBar(context.Background(), dayBar(2, 112000, 113500, 111900, 113000)))
	assert.Equal(t, stateFilled, target.state)
	assert.Equal(t, px(113000), target.fillPrice)
	assert.Empty(t, act.positions)
	assert.Empty(t, br.orders["EURUSD"], "the stop went with the position")
}

func TestBroker_Amend_ATargetMustBeOnTheWinningSideOfTheLatestPrice(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	fixedEntry(t, br, act, long)

	err := br.submit(context.Background(), amendOrder(0, 109000, 0))

	require.ErrorIs(t, err, errStopWrongSide)
	assert.True(t, isRejection(err))
	assert.Len(t, br.orders["EURUSD"], 1, "no target was placed")
}

func TestBroker_Amend_ARefusedChangeChangesNothing(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)

	// A good stop and an impossible target: all or nothing.
	err := br.submit(context.Background(), amendOrder(109500, 109000, 1000))

	require.True(t, isRejection(err))
	assert.Equal(t, px(108900), stop.price)
	assert.True(t, stop.trail.IsZero())
	assert.Len(t, br.orders["EURUSD"], 1)
	assert.Empty(t, br.amended)
}

func TestBroker_Amend_WithoutAPositionIsRejectedNotFatal(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := amendOrder(109500, 0, 0)

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errNoPosition)
	assert.True(t, isRejection(err))
	assert.Equal(t, stateRejected, o.state)
}

func TestBroker_Amend_AfterTheStopClosedThePositionIsRejected(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	fixedEntry(t, br, act, long)
	require.NoError(t, br.onBar(context.Background(), dayBar(2, 109000, 109100, 108000, 108500)))
	require.Empty(t, act.positions)

	err := br.submit(context.Background(), amendOrder(109000, 0, 0))

	require.ErrorIs(t, err, errNoPosition)
}

func TestBroker_Amend_OffTickPricesAreAFailureNotARejection(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	fixedEntry(t, br, act, long)
	o := amendOrder(0, 0, 0)
	o.stopLoss = num.MustParsePrice("1.0950001")

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errInvalidOrder)
	assert.False(t, isRejection(err), "a strategy bug stops the run")
}

func TestBroker_Amend_UnknownInstrumentAndCancelledContext(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	fixedEntry(t, br, act, long)

	o := amendOrder(109500, 0, 0)
	o.instrument = "NOSUCH"
	require.ErrorIs(t, br.submit(context.Background(), o), errUnknownInstrument)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, br.submit(ctx, amendOrder(109500, 0, 0)), context.Canceled)
}

func TestBroker_Amend_OnlyChangesTheOrdersOwnAccount(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	other := br.addAccount("b", usd(10000))
	o := amendOrder(109500, 0, 0)
	o.accountID = other.id

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errNoPosition, "b has no position")
	assert.Equal(t, px(108900), stop.price, "a's stop is untouched")
}

func TestBroker_Amend_TheNewStopTriggersOnALaterBarAtItsLevel(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	require.NoError(t, br.submit(context.Background(), amendOrder(109500, 0, 0)))

	// Day 2 trades down through 1.09500 but never to the old 1.08900.
	require.NoError(t, br.onBar(context.Background(), dayBar(2, 110000, 110200, 109400, 109600)))

	assert.Equal(t, stateFilled, stop.state)
	assert.Equal(t, px(109500), stop.fillPrice)
	assert.Empty(t, act.positions)
}

func TestBroker_Amend_ADecidedStopDoesNotTriggerOnABarThatOpenedBeforeIt(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	o := amendOrder(109500, 0, 0)
	o.Time = day(3) // decided on a later bar than the bar below
	require.NoError(t, br.submit(context.Background(), o))

	_, ok := stop.execution(dayBar(2, 110000, 110200, 109000, 109600))

	assert.False(t, ok, "the bar opened before the amend was decided")
	assert.Equal(t, day(3), stop.Time)
}

func TestBroker_Amend_ExitHistoryRebuildsTheStopAtEveryChange(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	stop := fixedEntry(t, br, act, long)
	first, second := amendOrder(109500, 0, 0), amendOrder(109800, 0, 1000)
	require.NoError(t, br.submit(context.Background(), first))
	require.NoError(t, br.submit(context.Background(), second))

	var reasons []string
	for _, e := range stop.history {
		if e.reason != "" {
			reasons = append(reasons, e.reason)
		}
	}

	assert.Equal(t, []string{
		"stop amended from 1.089 to 1.095 by " + first.id,
		"stop amended from 1.095 to 1.098 by " + second.id,
		"trail amended from 0 to 0.01 by " + second.id,
	}, reasons, "each change names the amend and both values")
	assert.NotEqual(t, first.id, second.id)
}

// The #743 audit tests. A name with KnownDefect743 characterizes unsafe current
// behaviour and links the issue that will replace its assertions; the others are
// safety invariants that a fix must keep. See docs/reviews/risk-audit-743.org.

// riskOpen submits a EURUSD market or resting open on 10,000, decided on day 0.
func riskOpen(t *testing.T, br *broker, d direction, typ orderType, ref, stop int64) *order {
	t.Helper()
	o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: d, action: open,
		orderType: typ, price: px(ref), stopLoss: px(stop)}
	require.NoError(t, br.submit(context.Background(), o))
	return o
}

// riskBar is a EURUSD bar on day d.
func riskBar(d int, o, h, l, c int64) marketdata.Bar {
	return daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, d),
		Mid: marketdata.OHLC{Open: px(o), High: px(h), Low: px(l), Close: px(c)}})
}

// boundedBroker is a broker on 10,000 trading the markets as a run does.
func boundedBroker() (*broker, *account) {
	br := newBroker("t", boundedMarkets())
	return br, br.addAccount("a", usd(10000))
}

// Issue #746: an entry is sized over its stop distance plus the buffer and bound
// to the sizing price moved by the buffer. A fill at the bound or better is
// accepted and risks no more than 1% to the stop; one tick worse is rejected,
// leaving no position, exit or reserved margin.
func TestBroker_Fill_AnEntryFillsOnlyWithinItsPriceBound(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dir         direction
		typ         orderType
		stop, bound int64
		open        int64
		accepted    bool
	}{
		{"long market at the sizing price", long, marketOrder, 109450, 110020, 110000, true},
		{"long market at the bound", long, marketOrder, 109450, 110020, 110020, true},
		{"long market a tick past", long, marketOrder, 109450, 110020, 110021, false},
		{"long market gapped past", long, marketOrder, 109450, 110020, 110550, false},
		{"long market better", long, marketOrder, 109450, 110020, 109600, true},
		{"short market at the bound", short, marketOrder, 110550, 109980, 109980, true},
		{"short market a tick past", short, marketOrder, 110550, 109980, 109979, false},
		{"short market better", short, marketOrder, 110550, 109980, 110400, true},
		{"long stop entry at its trigger", long, stopOrder, 109450, 110020, 109900, true},
		{"long stop entry gapped to the bound", long, stopOrder, 109450, 110020, 110020, true},
		{"long stop entry gapped a tick past", long, stopOrder, 109450, 110020, 110021, false},
		{"short stop entry gapped to the bound", short, stopOrder, 110550, 109980, 109980, true},
		{"short stop entry gapped a tick past", short, stopOrder, 110550, 109980, 109979, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, act := boundedBroker()
			o := riskOpen(t, br, tc.dir, tc.typ, 110000, tc.stop)
			require.Equal(t, qty(17543), o.units, "100 over 0.00550 + 0.00020")
			require.Equal(t, px(tc.bound), o.priceBound)
			require.Equal(t, num.MustParseMoney("96.4865", usdCurrency), o.risk.planned, "to the stop from the sizing price")
			require.Equal(t, num.MustParseMoney("99.9951", usdCurrency), o.risk.atBound)

			// The whole bar trades at its open, or through the trigger from it.
			require.NoError(t, br.onBar(context.Background(), riskBar(1, tc.open,
				max(tc.open, 110000), min(tc.open, 110000), tc.open)))

			if !tc.accepted {
				require.Equal(t, stateRejected, o.state)
				assert.True(t, o.outsideBound)
				assert.Contains(t, o.history[len(o.history)-1].reason, errPriceBound.Error())
				assert.Contains(t, o.history[len(o.history)-1].reason, px(tc.open).String())
				assert.Contains(t, o.history[len(o.history)-1].reason, px(tc.bound).String())
				assert.Empty(t, act.positions)
				assert.Empty(t, br.orders["EURUSD"], "no protective order is left")
				assert.Equal(t, cents(0), reservedOf(t, br, "a"), "the reserved margin is released")
				assert.Equal(t, usd(10000), act.balance)
				return
			}
			require.Equal(t, stateFilled, o.state)
			over, err := o.risk.atFill.Cmp(o.risk.atBound)
			require.NoError(t, err)
			assert.LessOrEqual(t, over, 0, "risk at fill %s", o.risk.atFill)
		})
	}
}

// A limit entry cannot fill worse than its price, so it is sized without a
// buffer, is bound to its price and fills at any better one.
func TestBroker_Fill_ALimitEntryHasNoBuffer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dir        direction
		stop, open int64
		fill       int64
	}{
		{"long at its price", long, 109450, 110100, 110000},
		{"long improved", long, 109450, 109700, 109700},
		{"short at its price", short, 110550, 109900, 110000},
		{"short improved", short, 110550, 110300, 110300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, _ := boundedBroker()
			o := riskOpen(t, br, tc.dir, limitOrder, 110000, tc.stop)
			require.Equal(t, qty(18181), o.units, "100 over 0.00550")
			require.Equal(t, px(110000), o.priceBound)
			require.True(t, o.entryBuffer.IsZero())
			require.Equal(t, o.risk.planned, o.risk.atBound)

			require.NoError(t, br.onBar(context.Background(), riskBar(1, tc.open,
				max(tc.open, 110000), min(tc.open, 110000), tc.open)))

			require.Equal(t, stateFilled, o.state)
			assert.Equal(t, px(tc.fill), o.fillPrice)
		})
	}
}

// A stop gapped through fills at the open: the loss has no bound from the plan.
// The tighter the stop, the larger the position and the worse the same gap, until
// the 5x per-order leverage cap stops the position growing (#747). Before the cap
// a 0.01% stop was margin-capped at about 50x (454,545 units, or 322,580 with the
// 2-pip buffer) and the same 1% gap lost half the account; now it loses about 5%.
// The gap itself cannot be prevented, and 5% is not a maximum: a larger gap loses
// more.
func TestBroker_TheLeverageCapShrinksTheLossOfAOnePercentGapThroughATightStop(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name    string
		markets func() (*broker, *account)
		stop    int64
		units   int64
		limit   string
		balance string
	}{
		// Inherent: a 1% gap on a 0.5% stop loses 2%, the cap does not bind.
		{"0.5% stop", newFillBroker, 109450, 18181, "risk", "9800.009"},
		// 5 x 10,000 / 1.1 = 45,454.5 units; 45,454 x 0.011 = 499.994 lost.
		{"0.01% stop, test markets", newFillBroker, 109989, 45454, "order_leverage", "9500.006"},
		// The run's markets size the cap at 1.1 + the 2-pip buffer: 50,000 / 1.1002
		// = 45,446.3 units; 45,446 x 0.011 = 499.906 lost.
		{"0.01% stop, the run's markets", boundedBroker, 109989, 45446, "order_leverage", "9500.094"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := tc.markets()
			ctx := context.Background()
			o := riskOpen(t, br, long, marketOrder, 110000, tc.stop)
			require.Equal(t, qty(tc.units), o.units)
			require.Equal(t, tc.limit, o.risk.bindingLimit)
			require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))
			require.Equal(t, stateFilled, o.state)

			// The same 1% gap: the next bar opens at 1.08900.
			require.NoError(t, br.onBar(ctx, riskBar(2, 108900, 108900, 108900, 108900)))

			require.Empty(t, act.positions)
			assert.Equal(t, num.MustParseMoney(tc.balance, usdCurrency), act.balance)
		})
	}
}

// A margin-capped order that fills at a worse price is refused, not admitted
// over the margin.
func TestBroker_AMarginCappedOpenIsRefusedAtAHigherFill(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	aboutAnotherLimit(act)
	o := riskOpen(t, br, long, marketOrder, 110000, 109989)

	require.NoError(t, br.onBar(context.Background(), riskBar(1, 110001, 110001, 110001, 110001)))

	assert.Equal(t, stateRejected, o.state)
	assert.Empty(t, act.positions)
}

// The 1% budget is per order; the aggregate limit (#748) bounds the sum of what
// positions risk to their stops and pending opens reserve. At a 1.5% limit the
// first open takes its 1% (99.99), the second is shrunk to the 50.01 left, and
// cancelling the first gives its room back.
func TestBroker_Submit_TheAggregateRiskLimitShrinksTheNextOpen(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	require.NoError(t, act.setAggregateRiskLimit(rt(15_000)))
	ctx := context.Background()
	first := brokerOpen("a")
	second := brokerOpen("a")
	second.instrument = "GBPUSD"

	require.NoError(t, br.submit(ctx, first))
	require.NoError(t, br.submit(ctx, second))

	// 1.10000 to 1.08900 is 1100 points.
	assert.Equal(t, qty(9090), first.units)
	assert.Equal(t, "risk", first.risk.bindingLimit)
	assert.Equal(t, qty(4546), second.units, "50.01 / 0.011 = 4546.4")
	assert.Equal(t, "aggregate_risk", second.risk.bindingLimit)

	require.NoError(t, br.cancel(ctx, "a", first.id, testStart))
	again := brokerOpen("a")
	require.NoError(t, br.submit(ctx, again))
	// 150 - 50.006 = 99.994 left, a little under the 1% budget: it binds, but
	// both round down to the same 9,090 units.
	assert.Equal(t, qty(9090), again.units, "the cancelled open's room is free again")
	assert.Equal(t, "aggregate_risk", again.risk.bindingLimit)
}

// A position's live stop is what it risks: tightening the stop to break-even
// frees room, though the position is in profit. 18,181 units bought at 1.10000
// with a stop at 1.09450, marked at 1.11000.
func TestBroker_AmendingTheStopChangesWhatAPositionRisks(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	o := riskOpen(t, br, long, marketOrder, 110000, 109450)
	require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))
	require.NoError(t, br.onBar(ctx, riskBar(2, 110000, 111000, 110000, 111000)))
	require.Equal(t, stateFilled, o.state)

	before, err := br.reserved(act, nil)
	require.NoError(t, err)
	assert.Equal(t, usdText("281.8055"), before.heldRisk, "18,181 x 0.0155, from the mark")

	amend := &order{Time: testStart.AddDate(0, 0, 2), accountID: "a", instrument: "EURUSD", action: amend, stopLoss: px(110000)}
	require.NoError(t, br.submit(ctx, amend))

	after, err := br.reserved(act, nil)
	require.NoError(t, err)
	assert.Equal(t, usdText("181.81"), after.heldRisk, "18,181 x 0.01: break-even still risks the profit")
}

// A trailing stop that follows the price up cuts what the position risks to the
// distance from the mark to the trailed level. 18,181 units bought at 1.10000,
// trailing 0.00550 behind the high: a bar to 1.12000 closing at 1.11500 trails the
// stop to 1.11450, leaving 18,181 x 0.0005 at risk instead of 18,181 x 0.0205.
func TestBroker_ATrailingStopChangesWhatAPositionRisks(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(109450), trail: px(550)}
	require.NoError(t, br.submit(ctx, o))
	require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))
	require.Equal(t, stateFilled, o.state)

	require.NoError(t, br.onBar(ctx, riskBar(2, 110000, 112000, 110000, 111500)))

	r, err := br.reserved(act, nil)
	require.NoError(t, err)
	assert.Equal(t, usdText("9.0905"), r.heldRisk)
}

// A position with no stop has no known risk, so no new open is admitted beside it;
// one with a stop leaves the rest of the room.
func TestBroker_Submit_APositionWithNoStopRefusesNewOpens(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	act.positions["EURUSD"] = longAt("EURUSD", 1000, 110000, 110000)
	o := brokerOpen("a")
	o.instrument = "GBPUSD"

	err := br.submit(context.Background(), o)

	require.ErrorIs(t, err, errRiskLimit)
	assert.ErrorContains(t, err, "position on EURUSD has 0 stops")
	assert.Equal(t, stateRejected, o.state)
}

// Between sizing and the fill, a held position's mark moved away from its stop,
// so it risks more: the waiting open is rejected at the fill, not resized.
// GBPUSD: 10,000 units, stop 1.28000, marked 1.30000 (200 at risk). EURUSD is
// sized into the 100 left. GBPUSD then opens at 1.31000: 300 at risk, equity
// 10,100, and the room 303 - 300 = 3.
func TestBroker_OnFrame_AnOpenIsRejectedWhenHeldRiskGrewBeforeItFilled(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	act.positions["GBPUSD"] = &position{instrument: "GBPUSD", direction: long, units: qty(10000),
		entryPrice: px(130000), markPrice: px(130000)}
	br.orders["GBPUSD"] = []*order{{id: "t-stop", accountID: "a", instrument: "GBPUSD", direction: long, action: close,
		orderType: stopOrder, reason: reasonStopLoss, price: px(128000), state: stateSubmitted}}
	o := brokerOpen("a")
	require.NoError(t, br.submit(ctx, o))
	require.Equal(t, qty(9090), o.units, "100 / 0.011")

	bar := func(instrument string, p int64) marketdata.Bar {
		return daily(marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, 1),
			Mid: marketdata.OHLC{Open: px(p), High: px(p), Low: px(p), Close: px(p)}})
	}
	b1, b2 := bar("EURUSD", 110000), bar("GBPUSD", 131000)
	require.NoError(t, br.onFrame(ctx, frame{availableAt: b1.AvailableAt, bars: []marketdata.Bar{b1, b2}}))

	assert.Equal(t, stateRejected, o.state)
	assert.Contains(t, o.history[len(o.history)-1].reason, "aggregate risk limit")
	assert.Equal(t, qty(9090), o.units, "never resized")
	assert.NotContains(t, act.positions, "EURUSD")
}

// Two opens filling on one frame are each checked against the other's
// reservation and their own risk at the fill, never their own reservation as
// well: at a 2% limit both fill, each with 99.99 at risk.
func TestBroker_OnFrame_OpensFillingTogetherDoNotCountTheirOwnRiskTwice(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	require.NoError(t, act.setAggregateRiskLimit(rt(20_000)))
	ctx := context.Background()
	eur, gbp := brokerOpen("a"), brokerOpen("a")
	gbp.instrument = "GBPUSD"
	require.NoError(t, br.submit(ctx, eur))
	require.NoError(t, br.submit(ctx, gbp))
	require.Equal(t, qty(9090), gbp.units)

	bar := func(instrument string) marketdata.Bar {
		return daily(marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, 1),
			Mid: marketdata.OHLC{Open: eurusd1_10, High: eurusd1_10, Low: eurusd1_10, Close: eurusd1_10}})
	}
	b1, b2 := bar("EURUSD"), bar("GBPUSD")
	require.NoError(t, br.onFrame(ctx, frame{availableAt: b1.AvailableAt, bars: []marketdata.Bar{b1, b2}}))

	assert.Equal(t, stateFilled, eur.state)
	assert.Equal(t, stateFilled, gbp.state)
}

// Exits are never refused by the limit: an account far over it can tighten its
// stop and close its position. 100,000 units with a stop 0.011 away risk 1,100.
func TestBroker_AnAccountOverTheAggregateRiskLimitCanStillExit(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	act.positions["EURUSD"] = longAt("EURUSD", 100000, 110000, 110000)
	br.orders["EURUSD"] = []*order{{id: "t-stop", accountID: "a", instrument: "EURUSD", direction: long, action: close,
		orderType: stopOrder, reason: reasonStopLoss, price: px(108900), state: stateSubmitted}}
	r, err := br.reserved(act, nil)
	require.NoError(t, err)
	require.Equal(t, usd(1100), r.heldRisk)

	tighten := &order{Time: testStart, accountID: "a", instrument: "EURUSD", action: amend, stopLoss: px(109500)}
	require.NoError(t, br.submit(ctx, tighten))
	cl := &order{Time: testStart, accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, br.submit(ctx, cl))
	require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))

	assert.Equal(t, stateFilled, cl.state)
	assert.Empty(t, act.positions)
}

// With no margin available a new open is refused, and the position that used it
// can still be closed.
func TestBroker_ACloseNeedsNoMargin(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(1_000_000),
		entryPrice: eurusd1_10, markPrice: eurusd1_10} // 22,000 of margin on 10,000

	other := brokerOpen("a")
	other.instrument = "GBPUSD"
	require.ErrorIs(t, br.submit(ctx, other), errInsufficientMargin)

	cl := &order{Time: testStart, accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, br.submit(ctx, cl))
	// Margin is not consulted at the fill either; the bar stays above liquidation.
	require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))

	assert.Equal(t, stateFilled, cl.state)
	assert.Empty(t, act.positions)
}

// A close is admitted with the leverage caps unset, the account over them, and
// the pending opens' reservations impossible to add up: submit sums them only
// for an open, so none of these can stop an exit.
func TestBroker_Submit_ACloseIgnoresTheCapsAndThePendingReservations(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	act.maxOrderLeverage, act.maxGrossLeverage = nil, nil
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(150_000),
		entryPrice: eurusd1_10, markPrice: eurusd1_10} // 165,000 notional: 16.5x on 10,000
	// A pending open too large to price: its notional overflows.
	br.orders["GBPUSD"] = []*order{{accountID: "a", instrument: "GBPUSD", action: open,
		units: qty(90_000_000_000), price: eurusd1_10, state: stateSubmitted}}
	_, err := br.reserved(act, nil)
	require.Error(t, err, "an open would fail here")

	cl := &order{Time: testStart, accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, br.submit(ctx, cl))
	assert.Equal(t, stateSubmitted, cl.state)
	require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))

	assert.Equal(t, stateFilled, cl.state)
	assert.Empty(t, act.positions)
}

// spreadBar is a EURUSD bar on day d whose mid is o, h, l, c in points, with a
// 20-point spread: the bid 10 below the mid and the ask 10 above.
func spreadBar(d int, o, h, l, c int64) marketdata.Bar {
	side := func(off int64) marketdata.OHLC {
		return marketdata.OHLC{Open: px(o + off), High: px(h + off), Low: px(l + off), Close: px(c + off)}
	}
	return daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, d),
		Bid: side(-10), Mid: side(0), Ask: side(10)})
}

// heldWithExits fills an open of dir at 1.10000 on day 1 (a bar with no quotes)
// with the given stop and target, so its exits wait from day 2.
func heldWithExits(t *testing.T, dir direction, stop, target int64) (*broker, *account, *order) {
	t.Helper()
	br, act := newFillBroker()
	o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: dir, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(stop)}
	if target != 0 {
		o.takeProfit = px(target)
	}
	require.NoError(t, br.submit(context.Background(), o))
	require.NoError(t, br.onBar(context.Background(), riskBar(1, 110000, 110000, 110000, 110000)))
	require.Equal(t, stateFilled, o.state)
	return br, act, o
}

// exitOf is the filled exit the broker made for the account's position.
func exitOf(t *testing.T, br *broker) *order {
	t.Helper()
	for _, o := range br.completed {
		if o.action == close && o.state == stateFilled {
			return o
		}
	}
	require.FailNow(t, "no filled exit")
	return nil
}

// On a bar with bid and ask a resting exit triggers and fills on its exit side
// (#750): a long's on the bid and a short's on the ask. Each bar's mid stays 5
// points inside the level; its exit side passes it. A gap through the level fills
// at the exit side's open.
func TestBroker_ARestingExitTradesOnItsExitSide(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name         string
		dir          direction
		stop, target int64
		bar          marketdata.Bar
		reason       orderReason
		fill         int64
		basis        string
	}{
		{"long stop, the bid reaches it", long, 109450, 0, spreadBar(2, 110000, 110000, 109455, 109460), reasonStopLoss, 109450, basisBid},
		{"short stop, the ask reaches it", short, 110550, 0, spreadBar(2, 110000, 110545, 110000, 110540), reasonStopLoss, 110550, basisAsk},
		{"long stop, a gap through it", long, 109450, 0, spreadBar(2, 109400, 109400, 109300, 109350), reasonStopLoss, 109390, basisBid},
		{"short stop, a gap through it", short, 110550, 0, spreadBar(2, 110600, 110700, 110600, 110650), reasonStopLoss, 110610, basisAsk},
		{"long target, the bid reaches it", long, 109450, 110500, spreadBar(2, 110000, 110510, 110000, 110500), reasonTakeProfit, 110500, basisBid},
		{"short target, the ask reaches it", short, 110550, 109500, spreadBar(2, 110000, 110000, 109490, 109500), reasonTakeProfit, 109500, basisAsk},
		{"long target, a gap through it", long, 109450, 110500, spreadBar(2, 110600, 110600, 110550, 110580), reasonTakeProfit, 110590, basisBid},
		{"short target, a gap through it", short, 110550, 109500, spreadBar(2, 109400, 109450, 109300, 109350), reasonTakeProfit, 109410, basisAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act, _ := heldWithExits(t, tc.dir, tc.stop, tc.target)

			require.NoError(t, br.onBar(context.Background(), tc.bar))

			x := exitOf(t, br)
			assert.Equal(t, tc.reason, x.reason)
			assert.Equal(t, px(tc.fill), x.fillPrice)
			assert.Equal(t, tc.basis, x.priceBasis)
			assert.Empty(t, act.positions)
		})
	}
}

// The exit side can also keep an exit from triggering: a long's target that the
// mid reaches but the bid does not, or a short's that only the mid reaches, waits.
func TestBroker_ATargetTheExitSideDoesNotReachWaits(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name   string
		dir    direction
		target int64
		bar    marketdata.Bar
	}{
		{"long", long, 110500, spreadBar(2, 110000, 110505, 110000, 110500)},
		{"short", short, 109500, spreadBar(2, 110000, 110000, 109495, 109500)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := int64(109450)
			if tc.dir == short {
				stop = 110550
			}
			br, act, _ := heldWithExits(t, tc.dir, stop, tc.target)

			require.NoError(t, br.onBar(context.Background(), tc.bar))

			assert.Len(t, act.positions, 1, "the mid touched the target, the exit side did not")
		})
	}
}

// A bar with only one of bid and ask is not quoted: the exit is judged on the bar's
// own series, as before (nothing invents the missing side).
func TestBroker_ABarWithOneSideJudgesExitsOnItsOwnSeries(t *testing.T) {
	captureLogs(t)
	br, act, _ := heldWithExits(t, long, 109450, 0)
	b := spreadBar(2, 110000, 110000, 109455, 109460)
	b.Ask = marketdata.OHLC{}

	require.NoError(t, br.onBar(context.Background(), b))

	assert.Len(t, act.positions, 1, "the mid stayed above the stop")
}

// On a quoted bar an entry and a strategy close trade on their side (#761): a long
// buys at the ask and sells at the bid, a short sells at the bid and buys back at
// the ask. Each fill journals its basis and the bar's opening spread.
func TestBroker_OnAQuotedBarEntriesAndStrategyClosesTradeOnTheirSide(t *testing.T) {
	spread := px(20) // spreadBar quotes 10 points either side of the mid
	for _, tc := range []struct {
		dir                 direction
		stop                int64
		entry, exit         int64
		entryBasis, exBasis string
	}{
		{long, 109450, 110010, 110190, basisAsk, basisBid},
		{short, 110550, 109990, 110210, basisBid, basisAsk},
	} {
		t.Run(tc.dir.String(), func(t *testing.T) {
			captureLogs(t)
			br, act := newFillBroker()
			ctx := context.Background()
			o := riskOpen(t, br, tc.dir, marketOrder, 110000, tc.stop)
			require.NoError(t, br.onBar(ctx, spreadBar(1, 110000, 110100, 109900, 110000)))
			require.Equal(t, stateFilled, o.state)
			assert.Equal(t, px(tc.entry), o.fillPrice, "the side's open, not the mid's")
			assert.Equal(t, tc.entryBasis, o.priceBasis)
			assert.Equal(t, spread, o.spread)

			cl := &order{Time: testStart.AddDate(0, 0, 1), accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
			require.NoError(t, br.submit(ctx, cl))
			require.NoError(t, br.onBar(ctx, spreadBar(2, 110200, 110300, 110100, 110200)))

			require.Equal(t, stateFilled, cl.state)
			assert.Equal(t, px(tc.exit), cl.fillPrice, "the side's open, not the mid's")
			assert.Equal(t, tc.exBasis, cl.priceBasis)
			assert.Equal(t, spread, cl.spread)
			assert.Empty(t, act.positions)
		})
	}
}

// A target the bar opened beyond fills at the open, before a stop the bar reaches
// later in its range: the open is the one price known to come first. Both are
// judged on the bid. The bid opens at 110,590, past the 110,500 target, and later
// falls to 109,390, past the 109,450 stop.
func TestBroker_AnOpeningTargetFillsBeforeALaterStopOnTheExitSide(t *testing.T) {
	captureLogs(t)
	br, _, _ := heldWithExits(t, long, 109450, 110500)

	require.NoError(t, br.onBar(context.Background(), spreadBar(2, 110600, 110600, 109400, 109500)))

	x := exitOf(t, br)
	assert.Equal(t, reasonTakeProfit, x.reason)
	assert.Equal(t, px(110590), x.fillPrice)
	assert.Equal(t, basisBid, x.priceBasis)
}

// An entry and its stop on one quoted bar: the entry fills at the ask's open and
// the stop, live in the same bar's range stage, on the bid.
func TestBroker_AnEntryAndItsStopOnOneQuotedBar(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	o := riskOpen(t, br, long, marketOrder, 110000, 109450)

	require.NoError(t, br.onBar(context.Background(), spreadBar(1, 110000, 110000, 109455, 109460)))

	require.Equal(t, stateFilled, o.state)
	assert.Equal(t, basisAsk, o.priceBasis)
	assert.Equal(t, px(110010), o.fillPrice)
	x := exitOf(t, br)
	assert.Equal(t, px(109450), x.fillPrice)
	assert.Equal(t, basisBid, x.priceBasis)
	assert.Empty(t, act.positions)
}

// midBar is a EURUSD bar on day d with only a mid, given as decimal prices so
// they can sit between ticks.
func midBar(d int, o, h, l, c string) marketdata.Bar {
	p := num.MustParsePrice
	return daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, d),
		Mid: marketdata.OHLC{Open: p(o), High: p(h), Low: p(l), Close: p(c)}})
}

// A trailing stop trails from its exit side, a long's from the bid's high and a
// short's from the ask's low; a 0.00550 trail behind a mid at 1.12000 is 1.11440
// on the bid, not 1.11450. A level between ticks, from a mid between ticks, is
// rounded as its fill would be: a long's sell stop down, a short's buy stop up,
// never closer than the trail.
func TestBroker_ATrailingStopTrailsFromItsExitSide(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  direction
		stop int64
		bar  marketdata.Bar
		want string
	}{
		{"long, the bid's high", long, 109450, spreadBar(2, 110000, 112000, 110000, 111500), "1.11440"},
		{"short, the ask's low", short, 110550, spreadBar(2, 110000, 110000, 108000, 108500), "1.08560"},
		{"long, a high between ticks", long, 109450, midBar(2, "1.10000", "1.120005", "1.10000", "1.11500"), "1.11450"},
		{"short, a low between ticks", short, 110550, midBar(2, "1.10000", "1.10000", "1.080005", "1.08500"), "1.08551"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, _ := newFillBroker()
			ctx := context.Background()
			o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: tc.dir, action: open,
				orderType: marketOrder, price: eurusd1_10, stopLoss: px(tc.stop), trail: px(550)}
			require.NoError(t, br.submit(ctx, o))
			require.NoError(t, br.onBar(ctx, riskBar(1, 110000, 110000, 110000, 110000)))

			require.NoError(t, br.onBar(ctx, tc.bar))

			var stop *order
			for _, x := range br.orders["EURUSD"] {
				if x.reason == reasonStopLoss {
					stop = x
				}
			}
			require.NotNil(t, stop)
			assert.Equal(t, num.MustParsePrice(tc.want), stop.price)
		})
	}
}

// A bar's prices are observations and can sit between ticks; what an order trades
// at is rounded to a whole tick against it (#750): a buy up, a sell down. A long
// buys to open and sells to close, a short the reverse, whether the fill is a
// market order at the open or a stop the open gapped through.
func TestBroker_AFillBetweenTicksIsRoundedAgainstTheOrder(t *testing.T) {
	ctx := context.Background()
	t.Run("market opens", func(t *testing.T) {
		for _, tc := range []struct {
			dir  direction
			stop int64
			want string
		}{{long, 109450, "1.10001"}, {short, 110550, "1.10000"}} {
			captureLogs(t)
			br, _ := newFillBroker()
			o := riskOpen(t, br, tc.dir, marketOrder, 110000, tc.stop)

			require.NoError(t, br.onBar(ctx, midBar(1, "1.100005", "1.10010", "1.09990", "1.10000")))

			require.Equal(t, stateFilled, o.state, "%s", tc.dir)
			assert.Equal(t, num.MustParsePrice(tc.want), o.fillPrice, "%s", tc.dir)
		}
	})
	t.Run("strategy closes", func(t *testing.T) {
		for _, tc := range []struct {
			dir  direction
			stop int64
			want string
		}{{long, 109450, "1.10200"}, {short, 110550, "1.10201"}} {
			captureLogs(t)
			br, act, _ := heldWithExits(t, tc.dir, tc.stop, 0)
			cl := &order{Time: testStart.AddDate(0, 0, 1), accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
			require.NoError(t, br.submit(ctx, cl))

			require.NoError(t, br.onBar(ctx, midBar(2, "1.102005", "1.10300", "1.10100", "1.10200")))

			require.Equal(t, stateFilled, cl.state, "%s", tc.dir)
			assert.Equal(t, num.MustParsePrice(tc.want), cl.fillPrice, "%s", tc.dir)
			assert.Equal(t, basisMid, cl.priceBasis)
			assert.Empty(t, act.positions)
		}
	})
	t.Run("stops gapped through", func(t *testing.T) {
		for _, tc := range []struct {
			dir  direction
			stop int64
			bar  marketdata.Bar
			want string
		}{
			{long, 109450, midBar(2, "1.093995", "1.09400", "1.09300", "1.09350"), "1.09399"},
			{short, 110550, midBar(2, "1.106005", "1.10700", "1.10600", "1.10650"), "1.10601"},
		} {
			captureLogs(t)
			br, _, _ := heldWithExits(t, tc.dir, tc.stop, 0)

			require.NoError(t, br.onBar(ctx, tc.bar))

			x := exitOf(t, br)
			assert.Equal(t, num.MustParsePrice(tc.want), x.fillPrice, "%s", tc.dir)
			assert.Equal(t, basisMid, x.priceBasis, "no quotes: the bar's own series")
		}
	})
}

// A margin closeout fills at the position's mark, a bar's close that can sit
// between ticks; it is rounded as any fill is, a long's sell down.
func TestBroker_ACloseoutAtAMarkBetweenTicksIsRounded(t *testing.T) {
	captureLogs(t)
	br, act, _ := heldWithExits(t, long, 109450, 0)
	b := midBar(2, "1.10000", "1.10000", "1.098005", "1.098005")
	act.mark(b)
	pos := act.positions["EURUSD"]
	require.Equal(t, num.MustParsePrice("1.098005"), pos.markPrice, "the mark is the close as it was")

	require.NoError(t, br.closePosition(b, act, pos, reasonMarginCloseout, pos.markPrice, basisMid))

	out := br.closeouts()
	require.Len(t, out, 1)
	assert.Equal(t, num.MustParsePrice("1.09800"), out[0].fillPrice)
	assert.Equal(t, basisMid, out[0].priceBasis)
	assert.Empty(t, act.positions)
}

// capOpen is a long market open of instrument at 1.10000 with a stop one
// hundredth of a percent away, so the leverage caps, not risk, size it.
func capOpen(instrument string) *order {
	return &order{Time: testStart, accountID: "a", instrument: instrument, direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(109989)}
}

// Pending opens take gross room at their reference prices, so the next open gets
// what is left; cancelling one gives its room back. Caps here: 5x an order, 7x
// gross, on 10,000.
func TestBroker_Submit_PendingOpensShareTheGrossRoom(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	require.NoError(t, act.setLeverageCaps(rt(5_000_000), rt(7_000_000)))
	ctx := context.Background()

	first := capOpen("EURUSD")
	require.NoError(t, br.submit(ctx, first))
	assert.Equal(t, qty(45454), first.units, "5x: 49,999.4")
	assert.Equal(t, "order_leverage", first.risk.bindingLimit)

	second := capOpen("GBPUSD")
	require.NoError(t, br.submit(ctx, second))
	assert.Equal(t, qty(18182), second.units, "70,000 - 49,999.4 = 20,000.6: 18,182.4 units")
	assert.Equal(t, "gross_leverage", second.risk.bindingLimit)

	require.NoError(t, br.cancel(ctx, "a", first.id, testStart))
	again := capOpen("EURUSD")
	require.NoError(t, br.submit(ctx, again))
	assert.Equal(t, qty(45454), again.units, "the cancelled open's room is free again")
}

// Each way an open leaves the queue unfilled gives its gross room and its
// reserved risk back: cancelled, expired, or rejected at the fill. Caps here: 5x an order, 7x gross, on 10,000,
// so while the first open waits a second would get only 18,182 units.
func TestBroker_AnOpenThatLeavesTheQueueUnfilledReleasesItsRoom(t *testing.T) {
	captureLogs(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*order)
		leave func(*testing.T, *broker, *order)
		state orderState
	}{
		{"cancelled", func(*order) {}, func(t *testing.T, br *broker, o *order) {
			require.NoError(t, br.cancel(ctx, "a", o.id, testStart))
		}, stateCancelled},
		{"expired", func(o *order) {
			o.orderType, o.expires = limitOrder, testStart.AddDate(0, 0, 1)
		}, func(t *testing.T, br *broker, _ *order) {
			require.NoError(t, br.onBar(ctx, riskBar(1, 112000, 112000, 112000, 112000)))
		}, stateCancelled},
		{"rejected at the fill", func(*order) {}, func(t *testing.T, br *broker, _ *order) {
			// 45,454 x 1.10002 = 50,000.3, over the 5x cap of 50,000.
			require.NoError(t, br.onBar(ctx, riskBar(1, 110002, 110002, 110002, 110002)))
		}, stateRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := newFillBroker()
			require.NoError(t, act.setLeverageCaps(rt(5_000_000), rt(7_000_000)))
			first := capOpen("EURUSD")
			tc.setup(first)
			require.NoError(t, br.submit(ctx, first))
			require.Equal(t, qty(45454), first.units)
			held, err := br.reserved(act, nil)
			require.NoError(t, err)
			require.Equal(t, num.MustParseMoney("49999.4", usdCurrency), held.notional, "the first open holds its room")
			require.Equal(t, usdText("4.99994"), held.risk, "and its risk: 45,454 x 0.00011")

			tc.leave(t, br, first)

			require.Equal(t, tc.state, first.state)
			assert.Empty(t, act.positions)
			left, err := br.reserved(act, nil)
			require.NoError(t, err)
			assert.True(t, left.risk.IsZero(), "its risk is released")
			second := capOpen("GBPUSD")
			require.NoError(t, br.submit(ctx, second))
			assert.Equal(t, qty(45454), second.units, "not 18,182: the room is free again")
			assert.Equal(t, "order_leverage", second.risk.bindingLimit)
		})
	}
}

// Two opens that fill on one frame are each checked against the other's
// reservation and their own fill, never their own reservation as well: at 5x each
// and 10x gross both fill.
func TestBroker_OnFrame_OpensFillingTogetherDoNotCountThemselvesTwice(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	ctx := context.Background()
	eur, gbp := capOpen("EURUSD"), capOpen("GBPUSD")
	require.NoError(t, br.submit(ctx, eur))
	require.NoError(t, br.submit(ctx, gbp))
	require.Equal(t, qty(45454), gbp.units, "the room left after EURUSD's reservation")

	bar := func(instrument string) marketdata.Bar {
		return daily(marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, 1),
			Mid: marketdata.OHLC{Open: eurusd1_10, High: eurusd1_10, Low: eurusd1_10, Close: eurusd1_10}})
	}
	b1, b2 := bar("EURUSD"), bar("GBPUSD")
	require.NoError(t, br.onFrame(ctx, frame{availableAt: b1.AvailableAt, bars: []marketdata.Bar{b1, b2}}))

	assert.Equal(t, stateFilled, eur.state)
	assert.Equal(t, stateFilled, gbp.state)
	assert.Len(t, act.positions, 2)
}

// On the run's markets the caps size at the price plus the 2-pip buffer, so a
// short filling up to the buffer above its price (better for it, but more
// notional) is within them; one tick further is rejected by the cap, not resized.
func TestBroker_OnBar_AShortFillingBetterThanTheBufferAboveItsPriceIsOverTheCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		open   int64
		filled bool
	}{
		{"at the price", 110000, true},
		{"the buffer above it", 110020, true},
		{"a tick further", 110021, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, act := boundedBroker()
			o := riskOpen(t, br, short, marketOrder, 110000, 110011)
			require.Equal(t, qty(45446), o.units, "50,000 / 1.1002")
			require.Equal(t, "order_leverage", o.risk.bindingLimit)

			require.NoError(t, br.onBar(context.Background(), riskBar(1, tc.open, tc.open, tc.open, tc.open)))

			if tc.filled {
				assert.Equal(t, stateFilled, o.state)
				return
			}
			assert.Equal(t, stateRejected, o.state)
			assert.Contains(t, o.history[len(o.history)-1].reason, "leverage cap")
			assert.Empty(t, act.positions)
			assert.True(t, reservedOf(t, br, "a").IsZero(), "nothing reserved after the rejection")
		})
	}
}

// A margin closeout on a quoted bar trades at the close on its side (#761): a
// long sells at the bid's close, and journals the bid and the bar's spread.
func TestBroker_OnBar_ACloseoutOnAQuotedBarSellsAtTheBid(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	act.balance = usd(1000)
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000),
		entryPrice: eurusd1_10, markPrice: eurusd1_10}
	b := spreadBar(1, 90000, 90100, 89900, 90000) // a crash: the account is liquidated

	require.NoError(t, br.onBar(context.Background(), b))

	require.Empty(t, act.positions, "liquidated")
	out := br.closeouts()
	require.Len(t, out, 1)
	assert.Equal(t, b.Bid.Close, out[0].fillPrice, "the bid's close, not the mark")
	assert.Equal(t, basisBid, out[0].priceBasis)
	assert.Equal(t, px(20), out[0].spread)
}

// A resting entry triggers on its side too (#761): a buy limit waits for the ask
// to reach it, not the mid.
func TestBroker_OnBar_ABuyLimitWaitsForTheAsk(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := riskOpen(t, br, long, limitOrder, 109900, 109450)

	// The mid's low reaches 109,900; the ask's low (ten points above) does not.
	require.NoError(t, br.onBar(context.Background(), spreadBar(1, 110000, 110100, 109900, 110000)))
	assert.Equal(t, stateSubmitted, o.state, "only the mid reached the limit")

	require.NoError(t, br.onBar(context.Background(), spreadBar(2, 110000, 110100, 109890, 110000)))
	require.Equal(t, stateFilled, o.state)
	assert.Equal(t, px(109900), o.fillPrice)
	assert.Equal(t, basisAsk, o.priceBasis)
}

// USDCAD on a USD account through the broker (ADR-096, #771). cadBar builds the
// bars: a bid, and an ask that many points above it at the open and elsewhere.

// cadFilled submits o on day 0 and fills it on day 1's bar.
func cadFilled(t *testing.T, br *broker, o *order, day1 marketdata.Bar) {
	t.Helper()
	require.NoError(t, br.submit(context.Background(), o))
	require.NoError(t, br.onBar(context.Background(), day1))
	require.Equal(t, stateFilled, o.state, o.history)
}

// A short's stop that fills exactly at its trigger converts its loss at the bid
// estimated from the trigger and the bar's opening spread. With an MRV-like stop
// (66 pips) the price bound is the planned-loss rate, so even an opening spread
// above the 15-pip allowance stays within the risk at the bound. With a 5-pip stop
// the allowance is the rate: a 3-pip spread stays within it, and a 25-pip spread
// overruns the risk at the bound although the stop filled at its trigger, a spread
// overrun, not a gap.
func TestBroker_USDCADShortStopAtItsTriggerWithinAndAboveTheAllowance(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name       string
		stop       int64
		units      int64
		fillBid    [4]int64
		exitBid    [4]int64
		openSpread int64
		overrun    bool
		wantLoss   string
	}{
		{"MRV stop, exit spread within the allowance", 132660, 18851,
			[4]int64{131990, 132050, 131950, 132000}, [4]int64{132400, 132700, 132350, 132500}, 30, false, "-95.2286059"},
		{"MRV stop, exit spread above the allowance", 132660, 18851,
			[4]int64{131990, 132050, 131950, 132000}, [4]int64{132400, 132700, 132350, 132500}, 250, false, "-95.38682879"},
		{"tight stop, exit spread within the allowance", 132050, 50000,
			[4]int64{131960, 132000, 131950, 131980}, [4]int64{132000, 132040, 131990, 132000}, 30, false, "-34.08574458"},
		{"tight stop, exit spread above the allowance", 132050, 50000,
			[4]int64{131960, 132000, 131950, 131980}, [4]int64{131700, 132040, 131690, 131800}, 250, true, "-34.14264036"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := boundedBroker()
			o := cadOpen(short, 132000, tc.stop)
			cadFilled(t, br, o, cadBar(1, tc.fillBid, 20, 20))
			require.Equal(t, qty(tc.units), o.units)
			atBound := o.risk.atBound

			require.NoError(t, br.onBar(context.Background(), cadBar(2, tc.exitBid, tc.openSpread, 20)))

			x := exitOf(t, br)
			assert.Equal(t, px(tc.stop), x.fillPrice, "filled exactly at its trigger: no gap")
			rate := px(tc.stop - tc.openSpread)
			assert.Equal(t, rate, x.conversion.rate, "the trigger less the opening spread")
			assert.Equal(t, basisBid, x.conversion.side)
			assert.True(t, x.conversion.estimated)
			loss := num.MustParseMoney(tc.wantLoss, usdCurrency)
			dist := must1(px(tc.stop).Sub(o.fillPrice))
			assert.Equal(t, mneg(cadToUSD(o.units, dist, rate)), loss, "the reference agrees")
			assert.Equal(t, loss, act.trades[0].pnl)
			over := must1(mneg(loss).Cmp(atBound)) > 0
			assert.Equal(t, tc.overrun, over, "a loss of %s against a risk at the bound of %s", loss, atBound)
			if tc.overrun {
				assert.Equal(t, must1(mneg(loss).Sub(o.risk.planned)), x.risk.excess)
			}
		})
	}
}

// A long market open fills at the ask's open with both sides observed; a stop the
// next bar gaps through fills at the bid's open and is converted there, never at
// the bar's close.
func TestBroker_USDCADGappedStopConvertsAtTheOpenNotTheClose(t *testing.T) {
	captureLogs(t)
	br, act := boundedBroker()
	o := cadOpen(long, 132000, 131500)
	cadFilled(t, br, o, cadBar(1, [4]int64{131990, 132050, 131950, 132000}, 20, 20))
	assert.Equal(t, px(132010), o.fillPrice)
	assert.Equal(t, bidAsk{bid: px(131990), ask: px(132010)}, o.fillQuote, "both sides observed at the open")
	assert.Equal(t, bidAsk{bid: px(132000), ask: px(132020)}, act.positions["USDCAD"].markQuote, "marked at the close")

	// The bid opens 50 pips through the stop and closes 3.5 figures higher.
	require.NoError(t, br.onBar(context.Background(), cadBar(2, [4]int64{131000, 135000, 130900, 134900}, 30, 20)))

	x := exitOf(t, br)
	assert.Equal(t, px(131000), x.fillPrice)
	assert.Equal(t, conversion{quoteAmount: num.MustParseMoney("-245.9451", cadCurrency),
		amount: num.MustParseMoney("-187.74435115", usdCurrency), rate: px(131000), side: basisBid}, x.conversion)
	assert.Equal(t, num.MustParseMoney("-187.74435115", usdCurrency), act.trades[0].pnl)
}

// A resting short stop entry that triggers inside the bar fills at its trigger on
// the bid, with the ask estimated; its risk at fill is converted at its entry bid,
// and the fill is rechecked against the aggregate risk limit in USD.
func TestBroker_USDCADRestingEntryAndItsFillTimeRecheck(t *testing.T) {
	captureLogs(t)
	entry := func() *order {
		o := cadOpen(short, 131500, 132160)
		o.orderType = stopOrder
		return o
	}
	bar := cadBar(1, [4]int64{131800, 131850, 131400, 131450}, 20, 20)

	t.Run("filled", func(t *testing.T) {
		br, act := boundedBroker()
		o := entry()
		cadFilled(t, br, o, bar)
		assert.Equal(t, px(131460), o.risk.rate, "sized at its bound, 4 pips below the trigger")
		assert.Equal(t, px(131500), o.fillPrice)
		assert.Equal(t, bidAsk{bid: px(131500), ask: px(131520), estimated: basisAsk}, o.fillQuote)
		assert.Equal(t, px(131500), o.risk.fillRate)
		assert.Equal(t, px(150), *o.risk.fillAllowance)
		assert.Equal(t, cadToUSD(o.units, px(660), px(131500)), o.risk.atFill)
		assert.Contains(t, act.positions, "USDCAD")
	})
	t.Run("rejected at the fill", func(t *testing.T) {
		br, act := boundedBroker()
		o := entry()
		require.NoError(t, br.submit(context.Background(), o))
		tiny := num.MustParseRate("0.0001") // 1 USD of room
		act.maxAggregateRisk = &tiny

		require.NoError(t, br.onBar(context.Background(), bar))

		assert.Equal(t, stateRejected, o.state)
		assert.Contains(t, o.history[len(o.history)-1].reason, "risks")
		assert.Empty(t, act.positions)
	})
}

// A USDCAD bar without a valid bid and ask stops the run before anything moves:
// its fills and marks would have nothing to convert at, and the mid is never used
// instead. A EURUSD bar needs no quotes.
func TestBroker_OnFrame_AUSDCADBarWithoutValidQuotesStopsTheRun(t *testing.T) {
	captureLogs(t)
	good := cadBar(1, [4]int64{131990, 132050, 131950, 132000}, 20, 20)
	for _, tc := range []struct {
		name    string
		corrupt func(*marketdata.Bar)
	}{
		{"mid only", func(b *marketdata.Bar) { b.Bid, b.Ask = marketdata.OHLC{}, marketdata.OHLC{} }},
		{"no ask", func(b *marketdata.Bar) { b.Ask = marketdata.OHLC{} }},
		{"a zero bid low", func(b *marketdata.Bar) { b.Bid.Low = num.Price{} }},
		{"an ask below the bid", func(b *marketdata.Bar) { b.Ask.Close = px(131999) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := boundedBroker()
			o := cadOpen(long, 132000, 131500)
			require.NoError(t, br.submit(context.Background(), o))
			b := good
			tc.corrupt(&b)

			err := br.onBar(context.Background(), b)

			require.ErrorIs(t, err, errNoConversionQuote)
			assert.False(t, isRejection(err))
			assert.True(t, br.clock.IsZero(), "nothing moved")
			assert.Equal(t, stateSubmitted, o.state)
			assert.Empty(t, act.positions)
		})
	}
	t.Run("a mid-only EURUSD bar is fine", func(t *testing.T) {
		br, _ := boundedBroker()
		require.NoError(t, br.onBar(context.Background(), fillBar(1, 110000)))
	})
}

// A frame with no new USDCAD bar leaves its position's mark and quote as they were;
// the account journal lists it as stale.
func TestBroker_AFrameWithoutUSDCADKeepsItsStaleMark(t *testing.T) {
	captureLogs(t)
	br, act := boundedBroker()
	cadFilled(t, br, cadOpen(long, 132000, 131500), cadBar(1, [4]int64{131990, 132050, 131950, 132000}, 20, 20))
	pos := act.positions["USDCAD"]
	mark, q := pos.markPrice, pos.markQuote
	eur := fillBar(2, 110000)

	require.NoError(t, br.onBar(context.Background(), eur))

	assert.Equal(t, mark, pos.markPrice)
	assert.Equal(t, q, pos.markQuote)
	assert.Equal(t, []string{"USDCAD"}, staleInstruments(act, frame{availableAt: eur.AvailableAt, bars: []marketdata.Bar{eur}}))
}

// A held USDCAD position counts toward the aggregate risk in USD: from its mark to
// its stop, converted at the stop for a long and at the lower of the latest bid and
// the stop less the allowance for a short.
func TestBroker_Reserved_USDCADHeldRiskIsInUSD(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name       string
		o          *order
		fillBid    [4]int64
		dist, rate int64
	}{
		{"a long, at its stop", cadOpen(long, 132000, 131500), [4]int64{131990, 132050, 131950, 132000}, 132010 - 131500, 131500},
		{"a short, at the latest bid", cadOpen(short, 132000, 132660), [4]int64{131990, 132050, 131950, 132000}, 132660 - 132010, 132000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br, act := boundedBroker()
			cadFilled(t, br, tc.o, cadBar(1, tc.fillBid, 20, 20))
			require.Equal(t, px(132010), act.positions["USDCAD"].markPrice, "the closing mid")

			r, err := br.reserved(act, nil)

			require.NoError(t, err)
			assert.Equal(t, cadToUSD(tc.o.units, px(tc.dist), px(tc.rate)), r.heldRisk)
		})
	}
}

// A margin closeout of a USDCAD position fills at its side's close and converts
// there, with both closing quotes observed.
func TestBroker_USDCADMarginCloseoutConvertsAtTheClose(t *testing.T) {
	captureLogs(t)
	br, act := boundedBroker()
	// 2,000,000 USD of USDCAD uses 40,000 of margin against 10,000 of equity.
	act.positions["USDCAD"] = &position{instrument: "USDCAD", direction: long, units: qty(2_000_000),
		entryPrice: px(132000), markPrice: px(132000), markQuote: bidAsk{bid: px(131990), ask: px(132010)}}

	require.NoError(t, br.onBar(context.Background(), cadBar(1, [4]int64{131990, 132000, 131890, 131900}, 20, 20)))

	cl := br.closeouts()
	require.Len(t, cl, 1)
	assert.Equal(t, px(131900), cl[0].fillPrice, "the bid's close")
	assert.Equal(t, conversion{quoteAmount: num.MustParseMoney("-2000", cadCurrency),
		amount: usdOf(new(big.Rat).Quo(big.NewRat(-2000, 1), ratP(px(131900)))), rate: px(131900), side: basisBid}, cl[0].conversion)
}

// offTickBar is a bar of instrument on day d whose bid opens and closes at the
// given prices and whose ask is spread above, all off the pair's tick, as a mid
// can be and Copilot's example on #774 (r4765019369) is.
func offTickBar(instrument string, d int, bidOpen, bidClose string, spread num.Price) marketdata.Bar {
	bid := func(s string) num.Price { return num.MustParsePrice(s) }
	ask := func(s string) num.Price { return must1(bid(s).Add(spread)) }
	lo, hi := num.Min(bid(bidOpen), bid(bidClose)), num.Max(bid(bidOpen), bid(bidClose))
	b := marketdata.OHLC{Open: bid(bidOpen), High: hi, Low: lo, Close: bid(bidClose)}
	a := marketdata.OHLC{Open: ask(bidOpen), High: must1(hi.Add(spread)), Low: must1(lo.Add(spread)), Close: ask(bidClose)}
	return daily(marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, d), Bid: b, Ask: a, Mid: b})
}

// A fill at an off-tick bar open, or a closeout at an off-tick close, trades at the
// rounded price but is converted at the quote the bar observed, not estimated: a
// USDCAD long closed on the bid open 1.330005 gains at the ask open 1.330205, and
// a closeout on the bid close 1.318995 loses at that bid. USDCHF does the same at
// five decimals, and USDJPY at its 0.001 tick: a bid open of 151.0005 trades at
// 151.000 and converts at the observed ask 151.0205.
func TestBroker_USDBasePairOffTickQuotesAreObservedNotEstimated(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		key                           string
		price, stop                   int64    // the open, in points
		fillBid                       [4]int64 // its fill bar's bid
		spread                        int64    // in points
		openBid, closeBid, closeTrade string   // the off-tick bar a strategy close fills on
		gain                          string   // the ask it converts at
		coBidOpen, coBidClose, coFill string   // the off-tick bar a closeout fills on
	}{
		{"USDCAD", 132000, 131500, [4]int64{131990, 132050, 131950, 132000}, 20,
			"1.330005", "1.330105", "1.33000", "1.330205", "1.319905", "1.318995", "1.31899"},
		{"USDCHF", 90000, 89550, [4]int64{89990, 90050, 89950, 90000}, 20,
			"0.910005", "0.910105", "0.91000", "0.910205", "0.899905", "0.898995", "0.89899"},
		{"USDJPY", 15000000, 14925000, [4]int64{14999000, 15005000, 14995000, 15000000}, 2000,
			"151.0005", "151.0105", "151.000", "151.0205", "150.0005", "149.8995", "149.899"},
	} {
		t.Run(tc.key+": a strategy close at an off-tick open", func(t *testing.T) {
			br, act := boundedBroker()
			cadFilled(t, br, usdBaseOpen(tc.key, long, tc.price, tc.stop), quotedBar(tc.key, 1, tc.fillBid, tc.spread, tc.spread))
			entry := act.positions[tc.key].entryPrice
			cl := &order{Time: testStart.AddDate(0, 0, 1), accountID: "a", instrument: tc.key, action: close, orderType: marketOrder}
			require.NoError(t, br.submit(context.Background(), cl))

			require.NoError(t, br.onBar(context.Background(), offTickBar(tc.key, 2, tc.openBid, tc.closeBid, px(tc.spread))))

			require.Equal(t, stateFilled, cl.state, cl.history)
			assert.Equal(t, num.MustParsePrice(tc.closeTrade), cl.fillPrice, "the trade rounds against the sell")
			assert.Equal(t, bidAsk{bid: num.MustParsePrice(tc.openBid), ask: num.MustParsePrice(tc.gain)}, cl.fillQuote)
			assert.Equal(t, num.MustParsePrice(tc.gain), cl.conversion.rate, "the observed ask")
			assert.Equal(t, basisAsk, cl.conversion.side)
			assert.False(t, cl.conversion.estimated)
			gain := new(big.Rat).Mul(ratQ(cl.units), new(big.Rat).Sub(ratText(tc.closeTrade), ratP(entry)))
			assert.Equal(t, usdOf(gain.Quo(gain, ratText(tc.gain))), act.trades[0].pnl)
		})
		t.Run(tc.key+": a margin closeout at an off-tick close", func(t *testing.T) {
			br, act := boundedBroker()
			act.positions[tc.key] = &position{instrument: tc.key, direction: long, units: qty(2_000_000),
				entryPrice: px(tc.price), markPrice: px(tc.price), markQuote: bidAsk{bid: px(tc.price - tc.spread/2), ask: px(tc.price + tc.spread/2)}}

			require.NoError(t, br.onBar(context.Background(), offTickBar(tc.key, 1, tc.coBidOpen, tc.coBidClose, px(tc.spread))))

			cl := br.closeouts()
			require.Len(t, cl, 1)
			assert.Equal(t, num.MustParsePrice(tc.coFill), cl[0].fillPrice, "the trade rounds against the sell")
			assert.Equal(t, num.MustParsePrice(tc.coBidClose), cl[0].conversion.rate, "the observed bid")
			assert.Equal(t, basisBid, cl[0].conversion.side)
			assert.False(t, cl[0].conversion.estimated)
		})
	}
}

// listening is scripted with a record of what the strategy was told about its orders: each
// cancelled event, with the index of the frame (the strategy's calls so far) it came in.
type listening struct {
	scripted
	calls int
	heard []string
}

func (l *listening) feedback(events []feedbackEvent) {
	for _, ev := range events {
		if ev.state == stateCancelled {
			l.heard = append(l.heard, fmt.Sprintf("frame %d: %s %s %s", l.calls, ev.order.instrument, ev.order.orderType, ev.reason))
		}
	}
}

func (l *listening) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	defer func() { l.calls++ }()
	return l.scripted.onBars(ctx, bars)
}

// entryOf is an entry of the given type: a market open at 1.00000, or a buy limit or stop
// at it. The test bars are flat at 1.00000, so each fills at the open of the next bar of its
// instrument.
func entryOf(instrument string, typ orderType) *order {
	o := openLong(instrument)
	o.orderType = typ
	return o
}

// runGapRule runs the plan over the series for a strategy that also records what it heard.
func runGapRule(t *testing.T, plan map[int][]*order, series ...marketdata.Series) (*trader, *listening) {
	t.Helper()
	captureLogs(t)
	l := &listening{scripted: scripted{plan: plan}}
	tr, _ := pairTrader(usd(100000), l)
	require.NoError(t, (&backtest{}).runSeries(context.Background(), tr, series...))
	return tr, l
}

// cancelledEntries is the ids of the run's entries the rule cancelled.
func cancelledEntries(tr *trader) []string {
	var ids []string
	for _, o := range tr.broker.completed {
		if o.state == stateCancelled && o.action == open {
			ids = append(ids, o.id)
		}
	}
	return ids
}

// The rule's one test, for resting and market entries alike: an open is cancelled when it
// was decided before the gap's End and kept when decided at or after it, at the first bar
// after the gap and not before. EUR has a hole [h2,h4) and its next bar is at h6, two hours
// after the End; GBP bars (available an hour after they open) decide the resting entries.
func TestBroker_AnEntryDecidedBeforeAGapsEndIsCancelledAtTheFirstBarAfterIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		gap  marketdata.Gap
		eur  []int
	}{
		{"interior", holeBetween("EURUSD", 2, 4), []int{0, 1, 6, 7, 8}},
		{"head", holeBetween("EURUSD", 1, 4), []int{6, 7, 8}},
	} {
		for _, typ := range []orderType{limitOrder, stopOrder} {
			for _, d := range []struct {
				on        int // the GBP bar; the decision is when it is available, an hour later
				cancelled bool
			}{{1, true}, {2, true}, {3, false}, {4, false}, {5, false}} {
				t.Run(fmt.Sprintf("%s %s decided at h%d", tc.name, typ, d.on+1), func(t *testing.T) {
					eur := gapped(hSeries("EURUSD", tc.eur...), tc.gap)
					gbp := hSeries("GBPUSD", 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)

					tr, l := runGapRule(t, map[int][]*order{d.on: {entryOf("EURUSD", typ)}}, eur, gbp)

					if d.cancelled {
						require.Len(t, cancelledEntries(tr), 1)
						assert.Empty(t, tr.account.positions)
						assert.Equal(t, 1, tr.broker.gapCancelled)
						require.Len(t, l.heard, 1)
						assert.Contains(t, l.heard[0], "frame 6:", "in the frame of the first bar after the gap, not before")
						assert.Contains(t, l.heard[0], fmt.Sprintf("across a known_hole gap: %d bars missing from ", tc.gap.Bars))
					} else {
						assert.Empty(t, cancelledEntries(tr))
						assert.Contains(t, tr.account.positions, "EURUSD", "decided at or after End: kept, and filled at h6")
						assert.Empty(t, l.heard)
						assert.Equal(t, 0, tr.broker.gapCancelled)
					}
				})
			}
		}
	}
}

// A market entry cannot be decided on another instrument's bar (it has no price there), so it is
// decided on the instrument's own bars: before the gap it is cancelled, on the first bar
// after it kept.
func TestBroker_AMarketEntryDecidedOnTheBarBeforeAGapIsCancelledAndOneOnTheBarAfterIsKept(t *testing.T) {
	eur := func() marketdata.Series {
		return gapped(hSeries("EURUSD", 0, 1, 6, 7, 8), holeBetween("EURUSD", 2, 4))
	}
	tr, l := runGapRule(t, map[int][]*order{1: {openLong("EURUSD")}}, eur())
	assert.Len(t, cancelledEntries(tr), 1)
	assert.Empty(t, tr.account.positions)
	require.Len(t, l.heard, 1)
	assert.Contains(t, l.heard[0], "frame 2: EURUSD market across a known_hole gap")

	tr, l = runGapRule(t, map[int][]*order{6: {openLong("EURUSD")}}, eur())
	assert.Empty(t, cancelledEntries(tr), "decided on the first bar after the gap")
	assert.Contains(t, tr.account.positions, "EURUSD")
	assert.Empty(t, l.heard)
}

// An entry placed on another instrument's bar before an instrument's first bar is cancelled
// when a known hole ends right before that bar, and kept when there is no such hole, or when
// the hole ended before the order was decided, however long before the first bar.
func TestBroker_AnEntryBeforeAnInstrumentsFirstBarIsCancelledOnlyAfterAHoleThatEndedAfterIt(t *testing.T) {
	gbp := func() marketdata.Series { return hSeries("GBPUSD", 0, 1, 2, 3, 4, 5, 6, 7, 8, 9) }
	for _, tc := range []struct {
		name      string
		eur       marketdata.Series
		on        int
		cancelled bool
	}{
		{"a hole ends right before the first bar", gapped(hSeries("EURUSD", 6, 7), holeBetween("EURUSD", 3, 6)), 1, true},
		{"no hole", hSeries("EURUSD", 6, 7), 1, false},
		{"decided at the hole's End", gapped(hSeries("EURUSD", 6, 7), holeBetween("EURUSD", 2, 4)), 3, false},
		{"decided before the hole's End, which ended well before the first bar", gapped(hSeries("EURUSD", 6, 7), holeBetween("EURUSD", 2, 4)), 2, true},
		{"decided after a hole that ended well before the first bar", gapped(hSeries("EURUSD", 6, 7), holeBetween("EURUSD", 1, 3)), 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, _ := runGapRule(t, map[int][]*order{tc.on: {entryOf("EURUSD", limitOrder)}}, tc.eur, gbp())

			if tc.cancelled {
				assert.Len(t, cancelledEntries(tr), 1)
				assert.Empty(t, tr.account.positions)
			} else {
				assert.Empty(t, cancelledEntries(tr))
				assert.Contains(t, tr.account.positions, "EURUSD")
			}
		})
	}
}

// resting is a buy limit far below the bars, which waits.
func resting(instrument string) *order {
	o := entryOf(instrument, limitOrder)
	o.price, o.stopLoss = px(95000), px(94000)
	return o
}

// A close decided with a cancelled entry still fills: the old position goes, the opposite
// open does not come in. Another instrument's pending entry is not touched by EUR's gap.
func TestBroker_ACloseDecidedWithACancelledEntryStillFillsAndOtherInstrumentsKeepTheirs(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6), holeBetween("EURUSD", 3, 5))
	gbp := hSeries("GBPUSD", 0, 1, 2, 3, 4, 5, 6)
	tr, _ := runGapRule(t, map[int][]*order{
		0: {openLong("EURUSD")},
		2: {closeIt("EURUSD"), openShort("EURUSD")},
		3: {resting("GBPUSD")}, // decided at h4, before EUR's gap closes at h5, and never reached
	}, eur, gbp)

	assert.Len(t, tr.account.trades, 1, "the close went ahead")
	assert.NotContains(t, tr.account.positions, "EURUSD")
	assert.Len(t, cancelledEntries(tr), 1)
	assert.Len(t, tr.broker.orders["GBPUSD"], 1, "a gap in one instrument does not cancel another's entry: still waiting")
	assert.Equal(t, 1, tr.broker.gapCancelled)
}

// Several gaps closed by one bar each count: an entry decided before the first gap's End is
// cancelled (once, by it), one decided between the two Ends is cancelled by the second, and one
// decided after both is kept. (An account has one pending open per instrument, so each is its
// own run.)
func TestBroker_SeveralGapsOnOneFrameEachCancel(t *testing.T) {
	g1, g2 := holeBetween("EURUSD", 1, 2), holeBetween("EURUSD", 3, 5)
	gbp := hSeries("GBPUSD", 0, 1, 2, 3, 4, 5, 6, 7)
	for _, tc := range []struct {
		name      string
		on        int // decided at on+1
		cancelled bool
		by        string
	}{{"before both Ends", 0, true, "from " + g1.Start.UTC().Format(time.RFC3339)},
		{"between the Ends", 1, true, "from " + g2.Start.UTC().Format(time.RFC3339)},
		{"after both", 4, false, ""}} {
		t.Run(tc.name, func(t *testing.T) {
			eur := gapped(hSeries("EURUSD", 0, 6, 7), g1, g2)

			tr, l := runGapRule(t, map[int][]*order{tc.on: {entryOf("EURUSD", limitOrder)}}, eur, gbp)

			if !tc.cancelled {
				assert.Empty(t, cancelledEntries(tr))
				assert.Contains(t, tr.account.positions, "EURUSD")
				return
			}
			assert.Len(t, cancelledEntries(tr), 1)
			assert.Equal(t, 1, tr.broker.gapCancelled, "counted once")
			require.Len(t, l.heard, 1)
			assert.Contains(t, l.heard[0], tc.by)
		})
	}
}

// Weekends, scheduled closures and bars a session leaves out are not gaps: nothing is
// cancelled, and an entry decided before one fills after it as it always did.
func TestBroker_AnEntryDecidedBeforeAWeekendFillsAfterIt(t *testing.T) {
	eur := hSeries("EURUSD", 0, 1, 50, 51) // two days with no bars and no gap listed
	tr, l := runGapRule(t, map[int][]*order{1: {openLong("EURUSD")}}, eur)

	assert.Empty(t, cancelledEntries(tr))
	assert.Contains(t, tr.account.positions, "EURUSD")
	assert.Empty(t, l.heard)
	assert.Equal(t, 0, tr.broker.gapCancelled)
}

// A cancelled entry releases what it reserved, and the journal is the same on every run: two
// instruments whose gaps close on the same bar are cancelled in instrument order, whatever
// order they were sent in. The same orders with no gap keep their reservation, which shows
// the amounts released are the entries' own.
func TestBroker_CancelledEntriesReleaseTheirReservationInInstrumentOrder(t *testing.T) {
	eurBars := func(g ...marketdata.Gap) marketdata.Series { return gapped(hSeries("EURUSD", 0, 1, 6, 7), g...) }
	gbpBars := func(g ...marketdata.Gap) marketdata.Series { return gapped(hSeries("GBPUSD", 0, 1, 6, 7), g...) }
	plan := func() map[int][]*order {
		return map[int][]*order{1: {resting("GBPUSD"), resting("EURUSD")}}
	}
	cancelled := func(tr *trader) []string {
		var out []string
		for _, o := range tr.broker.completed {
			out = append(out, fmt.Sprintf("%s %s %s %s", o.instrument, o.action, o.state, o.history[len(o.history)-1].reason))
		}
		return out
	}

	ctl, _ := runGapRule(t, plan(), eurBars(), gbpBars())
	held, err := ctl.broker.reserved(ctl.account, nil)
	require.NoError(t, err)
	require.Len(t, ctl.broker.orders["EURUSD"], 1, "with no gap both entries wait")
	require.Len(t, ctl.broker.orders["GBPUSD"], 1)
	for name, m := range map[string]num.Money{"margin": held.margin, "notional": held.notional, "risk": held.risk} {
		assert.False(t, m.IsZero(), "control: %s is reserved by the waiting entries", name)
	}

	tr, l := runGapRule(t, plan(), eurBars(holeBetween("EURUSD", 2, 4)), gbpBars(holeBetween("GBPUSD", 2, 5)))

	assert.Equal(t, []string{
		"EURUSD open cancelled across a known_hole gap: 2 bars missing from 2010-01-04T12:00:00Z to 2010-01-04T14:00:00Z",
		"GBPUSD open cancelled across a known_hole gap: 3 bars missing from 2010-01-04T12:00:00Z to 2010-01-04T15:00:00Z",
	}, cancelled(tr), "instrument order, not the order the entries were sent in")
	require.Len(t, l.heard, 2)
	assert.Contains(t, strings.Join(l.heard, "\n"), "EURUSD limit")
	assert.Contains(t, strings.Join(l.heard, "\n"), "GBPUSD limit")
	res, err := tr.broker.reserved(tr.account, nil)
	require.NoError(t, err)
	for name, m := range map[string]num.Money{"margin": res.margin, "notional": res.notional, "risk": res.risk, "heldRisk": res.heldRisk} {
		assert.True(t, m.IsZero(), "%s is released with the entries", name)
	}
	tr2, l2 := runGapRule(t, plan(), eurBars(holeBetween("EURUSD", 2, 4)), gbpBars(holeBetween("GBPUSD", 2, 5)))
	assert.Equal(t, l.heard, l2.heard)
	assert.Equal(t, cancelled(tr), cancelled(tr2))
}

// afterAGap feeds the broker a frame whose bar closes a known hole of EURUSD (days 2 to 5
// are missing), as the replay delivers it: the gap is in frame.gaps.
func afterAGap(t *testing.T, br *broker, b marketdata.Bar) {
	t.Helper()
	g := marketdata.Gap{Instrument: "EURUSD", Kind: marketdata.GapKnownHole, Start: day(2), End: day(6), Bars: 4}
	require.NoError(t, br.onFrame(context.Background(), frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}, gaps: []marketdata.Gap{g}}))
}

// Exits are not changed by the rule: after a gap, a stop, a target, a trailing stop, a
// strategy's close and a margin closeout fill at the prices of the first observed bar, as
// they do after any bar, and never at a level assumed to have traded inside the gap. Each
// case is a long entered at 1.10000 on day 1, with the stop at 1.08900.
func TestBroker_ExitsAfterAGapFillAtTheObservedBarsPrices(t *testing.T) {
	enter := func(t *testing.T, tp int64, trail int64) (*broker, *account, []*order) {
		captureLogs(t)
		br, act := newFillBroker()
		o := openOrderAt("EURUSD", long, eurusd1_10)
		o.accountID = "a"
		if tp != 0 {
			o.takeProfit = px(tp)
		}
		if trail != 0 {
			o.trail = px(trail)
		}
		require.NoError(t, br.submit(context.Background(), o))
		require.NoError(t, br.onBar(context.Background(), dayBar(1, 110000, 110000, 110000, 110000)))
		require.Equal(t, stateFilled, o.state)
		return br, act, slices.Clone(br.orders["EURUSD"])
	}
	lastFill := func(br *broker) *order { return br.completed[len(br.completed)-1] }

	t.Run("a stop opened beyond fills at the open", func(t *testing.T) {
		br, act, _ := enter(t, 0, 0)
		afterAGap(t, br, dayBar(6, 108000, 108400, 107500, 108200))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(108000), lastFill(br).fillPrice)
	})
	t.Run("a stop reached inside the bar fills at its level", func(t *testing.T) {
		br, act, _ := enter(t, 0, 0)
		afterAGap(t, br, dayBar(6, 110500, 110600, 108500, 109000))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(108900), lastFill(br).fillPrice)
	})
	t.Run("a target opened beyond fills at the open", func(t *testing.T) {
		br, act, exits := enter(t, 112000, 0)
		afterAGap(t, br, dayBar(6, 112500, 112800, 112400, 112600))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(112500), exits[1].fillPrice)
	})
	t.Run("a target reached inside the bar fills at its level", func(t *testing.T) {
		br, act, exits := enter(t, 112000, 0)
		afterAGap(t, br, dayBar(6, 111000, 112500, 110900, 112200))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(112000), exits[1].fillPrice)
	})
	t.Run("a bar reaching both takes the stop", func(t *testing.T) {
		br, act, exits := enter(t, 112000, 0)
		afterAGap(t, br, dayBar(6, 110500, 112500, 108000, 110000))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(108900), br.completed[len(br.completed)-2].fillPrice)
		assert.Equal(t, stateCancelled, exits[1].state, "the target")
	})
	t.Run("a trailing stop keeps its level from before the gap", func(t *testing.T) {
		br, act, exits := enter(t, 0, 1500)
		stop := exits[0]
		require.NoError(t, br.onBar(context.Background(), dayBar(2, 110500, 112000, 110200, 111500)))
		require.Equal(t, px(110500), stop.price)
		// Inside the gap the market may have gone anywhere: the stop is not moved or judged
		// there. The bar after it opens above the level and reaches it.
		afterAGap(t, br, dayBar(6, 111000, 111500, 110000, 110800))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(110500), stop.fillPrice)
	})
	t.Run("a trailing stop opened beyond fills at the open", func(t *testing.T) {
		br, act, exits := enter(t, 0, 1500)
		require.NoError(t, br.onBar(context.Background(), dayBar(2, 110500, 112000, 110200, 111500)))
		afterAGap(t, br, dayBar(6, 110200, 110300, 109000, 109500))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(110200), exits[0].fillPrice)
	})
	t.Run("a close decided before the gap fills at the open after it", func(t *testing.T) {
		br, act, _ := enter(t, 0, 0)
		c := &order{id: br.nextID(), accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder,
			price: px(110000), state: stateSubmitted, Time: day(1), decidedAt: day(2)}
		br.orders["EURUSD"] = append(br.orders["EURUSD"], c)
		afterAGap(t, br, dayBar(6, 109500, 109800, 109300, 109600))
		assert.Empty(t, act.positions)
		assert.Equal(t, px(109500), c.fillPrice)
	})
	t.Run("a margin closeout is judged on the frame after the gap and fills at its close", func(t *testing.T) {
		gapless, gapAct := liquidationBroker(t, usd(2000))
		require.NoError(t, gapless.onFrame(context.Background(), lossFrame()))
		br, act := liquidationBroker(t, usd(2000))
		f := lossFrame()
		f.gaps = []marketdata.Gap{{Instrument: "EURUSD", Kind: marketdata.GapKnownHole, Start: day(0), End: day(1), Bars: 1}}
		require.NoError(t, br.onFrame(context.Background(), f))

		assert.Equal(t, gapAct.balance, act.balance, "the loss booked at the frame's close, gap or not")
		assert.Equal(t, len(gapAct.positions), len(act.positions))
		assert.Equal(t, lastFill(gapless).fillPrice, lastFill(br).fillPrice)
		assert.Equal(t, px(110000), lastFill(br).fillPrice)
	})
}

// frameAfterAGap is the frame of the first bar after a known hole of EURUSD (days 2 to 6 are
// missing), as the replay delivers it, with the gap attached.
func frameAfterAGap(b marketdata.Bar) frame {
	g := marketdata.Gap{Instrument: "EURUSD", Kind: marketdata.GapKnownHole, Start: day(2), End: day(6), Bars: 4}
	return frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}, gaps: []marketdata.Gap{g}}
}

// The reason names the gap's kind, its missing bars and both its endpoints.
const dayGapReason = "across a known_hole gap: 4 bars missing from 2010-01-06T00:00:00Z to 2010-01-10T00:00:00Z"

// An open with no decision time was not made by the trader (a test or a caller of the broker
// who seeded it): the rule has nothing to compare, so it is kept and fills on the reopening
// bar, while the same order stamped before the gap's End is cancelled.
func TestBroker_AnOpenWithNoDecisionTimeIsNotCancelledByAGap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decidedAt time.Time
		cancelled bool
	}{{"no decision time", time.Time{}, false}, {"decided before End", day(2), true}, {"decided at End", day(6), false}} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br, act := newFillBroker()
			o := limitUntil(t, br, 30)
			o.decidedAt = tc.decidedAt

			require.NoError(t, br.onFrame(context.Background(), frameAfterAGap(dayBar(6, 109500, 109800, 108500, 109200))))

			if tc.cancelled {
				assert.Equal(t, stateCancelled, o.state)
				assert.Equal(t, 1, br.gapCancelled)
				return
			}
			assert.Equal(t, stateFilled, o.state, "kept, and filled on the reopening bar")
			assert.Equal(t, 0, br.gapCancelled)
			assert.Contains(t, act.positions, "EURUSD")
		})
	}
}

// A gap's bounds need not be whole seconds (a range can cut one), and the reason names them as
// they are.
func TestBroker_TheGapReasonKeepsAFractionalBound(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := limitUntil(t, br, 30)
	o.decidedAt = day(2)
	f := frameAfterAGap(dayBar(6, 109500, 109800, 108500, 109200))
	f.gaps[0].Start = f.gaps[0].Start.Add(500 * time.Millisecond)

	require.NoError(t, br.onFrame(context.Background(), f))

	assert.Contains(t, o.history[len(o.history)-1].reason, " from "+f.gaps[0].Start.UTC().Format(time.RFC3339Nano)+" to ")
}

// A limit that expires on the very bar that reopens after the gap is cancelled by the gap, with
// its reason and in the count: the rule runs before expiry, so the entry does not end as merely
// "expired", which would hide that it was decided across missing observations.
func TestBroker_AnEntryThatWouldExpireOnTheReopeningBarIsCancelledByTheGap(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	o := limitUntil(t, br, 6) // expires on day 6, the reopening bar
	o.decidedAt = day(2)

	require.NoError(t, br.onFrame(context.Background(), frameAfterAGap(dayBar(6, 109500, 109800, 108500, 109200))))

	assert.Equal(t, stateCancelled, o.state)
	assert.Equal(t, dayGapReason, o.history[len(o.history)-1].reason, "not \"expired\"")
	assert.Equal(t, 1, br.gapCancelled, "and counted")
	assert.Empty(t, act.positions)
	assert.Equal(t, day(6), o.Time)
}

// cancelOf is a's cancel of the order target on instrument, made on day 1.
func cancelOf(instrument, target string) *order {
	return &order{Time: day(1), accountID: "a", instrument: instrument, action: cancelEntry, orderType: marketOrder, target: target}
}

func TestBroker_CancelTarget_WithdrawsAnEntryAndReleasesItsReservationOnce(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	ctx := context.Background()
	none := reservedOf(t, br, "a")
	o := limitUntil(t, br, 9)
	require.NotEqual(t, none, reservedOf(t, br, "a"))

	c := cancelOf("EURUSD", o.id)
	require.NoError(t, br.submit(ctx, c))

	assert.Equal(t, stateCancelled, o.state)
	assert.Equal(t, stateFilled, c.state, "applied")
	assert.NotEmpty(t, c.id)
	assert.Equal(t, none, reservedOf(t, br, "a"))
	assert.Equal(t, []*order{o}, br.completed, "the cancel itself is not an order that ended")

	again := cancelOf("EURUSD", o.id)
	require.ErrorIs(t, br.submit(ctx, again), errNoOrder)
	assert.Equal(t, stateRejected, again.state)
	assert.Empty(t, again.id)
	assert.Equal(t, []*order{o}, br.completed)
	assert.Equal(t, none, reservedOf(t, br, "a"))
}

// A cancel of anything but a waiting entry of its own account and instrument is
// refused and changes nothing.
func TestBroker_CancelTarget_OutOfScopeTargetsChangeNothing(t *testing.T) {
	captureLogs(t)
	br, act := newFillBroker()
	br.addAccount("b", usd(10000))
	ctx := context.Background()

	held := brokerOpen("a")
	require.NoError(t, br.submit(ctx, held))
	require.NoError(t, br.onBar(ctx, fillBar(1, 110000)))
	require.Equal(t, stateFilled, held.state)
	require.Len(t, br.orders["EURUSD"], 1, "its protective stop")
	stop := br.orders["EURUSD"][0]
	closing := &order{Time: day(1), accountID: "a", instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, br.submit(ctx, closing))
	other := brokerOpen("b")
	require.NoError(t, br.submit(ctx, other))

	queue := slices.Clone(br.orders["EURUSD"])
	completed := slices.Clone(br.completed)
	position := *act.positions["EURUSD"]
	balance, reserved := act.balance, reservedOf(t, br, "b")

	for name, c := range map[string]*order{
		"unknown id":         cancelOf("EURUSD", "t-99"),
		"filled entry":       cancelOf("EURUSD", held.id),
		"protective stop":    cancelOf("EURUSD", stop.id),
		"waiting close":      cancelOf("EURUSD", closing.id),
		"another account's":  cancelOf("EURUSD", other.id),
		"another instrument": cancelOf("GBPUSD", other.id),
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, br.submit(ctx, c), errNoOrder)

			assert.Equal(t, stateRejected, c.state)
			assert.Equal(t, queue, br.orders["EURUSD"])
			assert.Equal(t, completed, br.completed)
			assert.Equal(t, position, *act.positions["EURUSD"])
			assert.Equal(t, balance, act.balance)
			assert.Equal(t, reserved, reservedOf(t, br, "b"))
		})
	}
}

func TestBroker_CancelTarget_StoppedContextIsAnError(t *testing.T) {
	captureLogs(t)
	br, _ := newFillBroker()
	o := limitUntil(t, br, 9)
	ctx, stop := context.WithCancel(context.Background())
	stop()

	require.ErrorIs(t, br.cancelTarget(ctx, cancelOf("EURUSD", o.id)), context.Canceled)
	assert.Equal(t, stateSubmitted, o.state)
}
