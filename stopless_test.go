package trader

import (
	"bytes"
	"context"
	"testing"

	instr "github.com/rustyeddy/trader/instrument"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	remotestrat "github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stopless opens (ADR-097): a long of an equity or an ETF may name its own
// quantity and carry no stop, and is admitted on margin alone.

// spyPrice is 500.00.
var spyPrice = num.MustParsePrice("500")

// withEquity is testMarkets with SPY, a cash equity (a margin rate of 1, ADR-095)
// with a 0.01 tick. The catalog does not value equities yet (#736), so the test
// builds it as a pair and then makes its instrument an equity.
func withEquity(t *testing.T, kind instr.Kind) *catalog {
	t.Helper()
	spy := testInstrument("SPY")
	spy.marginRate, spy.tick = rateOne, "0.01"
	cat := withMarket(t, testMarkets(), spy)
	var ins instr.Instrument
	var err error
	if kind == instr.KindETF {
		ins, err = instr.NewETF("ARCX", "SPY")
	} else {
		ins, err = instr.NewEquity("ARCX", "SPY")
	}
	require.NoError(t, err)
	cat.byKey["SPY"].instrument = ins
	return cat
}

// stoplessOpen is a market long of units of SPY with no stop.
func stoplessOpen(units int64) *order {
	return &order{Time: testStart, accountID: "a", instrument: "SPY", direction: long, action: open,
		orderType: marketOrder, price: spyPrice, quantity: qty(units)}
}

func TestOrder_Validate_Stopless(t *testing.T) {
	open := func(change func(*order)) order {
		o := order{Time: testStart, instrument: "SPY", direction: long, action: open, orderType: marketOrder, price: spyPrice, quantity: qty(20)}
		change(&o)
		return o
	}
	for _, tc := range []struct {
		name string
		in   order
		want string // "" is valid
	}{
		{"a long with a quantity and no stop", open(func(*order) {}), ""},
		{"a limit entry", open(func(o *order) { o.orderType = limitOrder }), ""},
		{"with a target", open(func(o *order) { o.takeProfit = num.MustParsePrice("600") }), ""},
		{"a short", open(func(o *order) { o.direction = short }), "only a long open may be stopless"},
		{"a trail", open(func(o *order) { o.trail = num.MustParsePrice("10") }), "no stop to trail"},
		{"a stop and a quantity", open(func(o *order) { o.stopLoss = num.MustParsePrice("450") }), "carries no quantity"},
		{"neither a stop nor a quantity", open(func(o *order) { o.quantity = num.Quantity{} }), "requires a stop loss"},
		{"a quantity on a close", order{Time: testStart, instrument: "SPY", action: close, orderType: marketOrder, quantity: qty(20)},
			"only an open carries a quantity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.validate()
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errInvalidOrder)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestAccount_Size_Stopless_TakesTheQuantityAsAsked(t *testing.T) {
	captureLogs(t)
	for _, kind := range []instr.Kind{instr.KindEquity, instr.KindETF} {
		t.Run(kind.String(), func(t *testing.T) {
			// $10,000 buys 20 shares at $500 in cash: the 1% risk budget, which would
			// allow nothing without a stop to measure it, plays no part.
			o := stoplessOpen(20)
			act := newAccount("a", usd(10000), withEquity(t, kind))

			require.NoError(t, act.size(o, noOthers()))

			assert.Equal(t, qty(20), o.units)
			assert.Equal(t, stateSized, o.state)
			assert.Equal(t, "quantity", o.risk.bindingLimit)
			assert.False(t, o.risk.planned.IsValid(), "no planned risk without a stop: unset, not zero")
			assert.False(t, o.risk.atBound.IsValid())
			assert.Zero(t, o.stopLoss, "the account never invents a stop")
		})
	}
}

func TestAccount_Size_Stopless_IsRejectedNeverResized(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name   string
		units  int64
		setup  func(*testing.T, *account)
		target error
	}{
		{"more than the margin covers", 21, nil, errInsufficientMargin},       // $10,500 in a $10,000 cash account
		{"margin that pending opens reserve", 20, nil, errInsufficientMargin}, // $1 reserved leaves $9,999
		{"below the minimum", 0, func(t *testing.T, a *account) { a.markets.byKey["SPY"].rules.minUnits = qty(5) }, errOrderTooSmall},
		{"above the instrument's maximum", 20, func(t *testing.T, a *account) { a.markets.byKey["SPY"].rules.maxUnits = qty(10) }, errOrderAboveMaxUnits},
		{"above the order notional limit", 20, func(t *testing.T, a *account) { a.maxOrderNotional = usd(5000) }, errOrderTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := tc.units
			if units == 0 {
				units = 4
			}
			o := stoplessOpen(units)
			act := newAccount("a", usd(10000), withEquity(t, instr.KindEquity))
			reserved := noOthers()
			if tc.name == "margin that pending opens reserve" {
				reserved = reserving(usd(1))
			}
			if tc.setup != nil {
				tc.setup(t, act)
			}

			err := act.size(o, reserved)

			require.ErrorIs(t, err, tc.target)
			assert.True(t, isRejection(err), "a trading outcome, not a strategy bug")
			assert.Equal(t, stateRejected, o.state)
			assert.Zero(t, o.units, "a stopless open is never resized")
			assert.Equal(t, "quantity", o.risk.bindingLimit)
		})
	}
}

func TestAccount_Size_Stopless_SkipsTheLeverageAndAggregateRiskLimits(t *testing.T) {
	captureLogs(t)
	// A margin rate of 10% lets $10,000 hold $100,000 of SPY. 101 shares, $50,500,
	// needs $5,050 of margin but is over the 5x per-order leverage cap ($50,000).
	// Without a stop the aggregate risk limit has nothing to measure. As at a
	// broker, neither applies: margin is the limit.
	cat := withEquity(t, instr.KindEquity)
	cat.byKey["SPY"].rules.marginRate = num.MustParseRate("0.1")
	act := newAccount("a", usd(10000), cat)
	o := stoplessOpen(101)

	require.NoError(t, act.size(o, noOthers()))
	assert.Equal(t, qty(101), o.units)

	o.fillPrice = spyPrice
	require.NoError(t, fillOn(act, o), "the fill is checked on margin and notional only")
	pos := act.positions["SPY"]
	require.NotNil(t, pos)
	assert.True(t, pos.stopless)
	assert.False(t, pos.plannedRisk.IsValid())
	assert.False(t, o.risk.atFill.IsValid(), "no risk at fill without a stop")
}

func TestAccount_Size_Stopless_FillIsRecheckedOnMargin(t *testing.T) {
	captureLogs(t)
	act := newAccount("a", usd(10000), withEquity(t, instr.KindEquity))
	o := stoplessOpen(20)
	require.NoError(t, act.size(o, noOthers()))

	o.fillPrice = num.MustParsePrice("501") // $10,020: more cash than the account holds
	err := fillOn(act, o)

	require.ErrorIs(t, err, errInsufficientMargin)
	assert.Empty(t, act.positions)
}

func TestAccount_Size_Stopless_OnlyAnEquityOrAnETF(t *testing.T) {
	captureLogs(t)
	o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, quantity: qty(1000)}
	require.NoError(t, o.validate(), "the order alone does not say what its market is")

	err := newAccount("a", usd(10000), testMarkets()).size(o, noOthers())

	require.ErrorIs(t, err, errInvalidOrder)
	assert.False(t, isRejection(err), "a strategy bug, which stops the run")
	assert.Contains(t, err.Error(), "only an equity or an ETF")
}

func TestMarket_CheckStopless(t *testing.T) {
	cat := withEquity(t, instr.KindEquity)
	offStep := stoplessOpen(0)
	offStep.quantity = num.MustParseQuantity("1.5")

	require.NoError(t, cat.byKey["SPY"].checkStopless(stoplessOpen(20)))
	require.NoError(t, cat.byKey["EURUSD"].checkStopless(openOrderAt("EURUSD", long, eurusd1_10)), "an open with a stop passes")
	err := cat.byKey["SPY"].checkStopless(offStep)
	require.ErrorIs(t, err, errInvalidOrder)
	assert.Contains(t, err.Error(), "unit step")
	err = cat.byKey["EURUSD"].checkStopless(stoplessEURUSD())
	require.ErrorIs(t, err, errInvalidOrder)
	assert.Contains(t, err.Error(), "only an equity or an ETF")
}

func TestBroker_Reserved_AStoplessOpenAndPositionAreNotUnknown(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", withEquity(t, instr.KindEquity))
	act := br.addAccount("a", usd(10000))
	pending := stoplessOpen(4)
	pending.units, pending.state = qty(4), stateSubmitted
	br.orders["SPY"] = []*order{pending}
	act.positions["SPY"] = &position{instrument: "SPY", direction: long, units: qty(10), entryPrice: spyPrice,
		entryTime: testStart, markPrice: spyPrice, stopless: true}

	got, err := br.reserved(act, nil)

	require.NoError(t, err)
	assert.Empty(t, got.unknown, "no stop is not an unknown risk here")
	assert.Equal(t, cents(0), got.risk)
	assert.Equal(t, cents(0), got.heldRisk)
	assert.Equal(t, usd(2000), got.margin, "the pending open still reserves its margin")
	assert.Equal(t, usd(2000), got.notional)
}

func TestBroker_Stopless_FillsWithNoStopOrder(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", withEquity(t, instr.KindEquity))
	act := br.addAccount("a", usd(10000))
	ctx := context.Background()
	o := stoplessOpen(19)
	require.NoError(t, br.submit(ctx, o))

	bar := func(d int, open string) marketdata.Bar {
		p := num.MustParsePrice(open)
		return daily(marketdata.Bar{Instrument: "SPY", Time: testStart.AddDate(0, 0, d),
			Mid: marketdata.OHLC{Open: p, High: p, Low: num.MustParsePrice("100"), Close: p}})
	}
	require.NoError(t, br.onBar(ctx, bar(0, "500")))
	require.NoError(t, br.onBar(ctx, bar(1, "510")))

	assert.Equal(t, stateFilled, o.state)
	assert.Equal(t, qty(19), o.units)
	assert.Empty(t, br.orders["SPY"], "no protective stop waits: nothing but the margin closeout protects it")
	require.NotNil(t, act.positions["SPY"])
	assert.True(t, act.positions["SPY"].stopless)
}

func TestToOrder_MapsAStoplessOpensUnits(t *testing.T) {
	o, err := toOrder(remotestrat.Order{Instrument: "SPY", Action: "open", Direction: "long", Price: spyPrice, Units: qty(20)}, testStart)
	require.NoError(t, err)
	assert.Equal(t, qty(20), o.quantity)
	assert.Zero(t, o.units, "sizing sets the units")

	_, err = toOrder(remotestrat.Order{Instrument: "SPY", Action: "open", Direction: "short", Price: spyPrice, Units: qty(20)}, testStart)
	require.ErrorIs(t, err, errInvalidOrder)

	_, err = toOrder(remotestrat.Order{Instrument: "SPY", Action: "close", Units: qty(20)}, testStart)
	require.ErrorIs(t, err, errInvalidOrder)
}

func TestJournal_AStoplessOpenRecordsItsQuantity(t *testing.T) {
	captureLogs(t)
	var buf bytes.Buffer
	act := newAccount("a", usd(10000), withEquity(t, instr.KindEquity))
	o := stoplessOpen(20)
	o.journal = newJournal(&buf)
	o.record(stateRequested, o.Time, "")
	require.NoError(t, act.size(o, noOthers()))

	lines := readJournal(t, &buf)
	require.Len(t, lines, 2)
	assert.Equal(t, "20", lines[0].str("units"), "the requested line has the strategy's quantity")
	assert.Nil(t, lines[0]["stop_loss"])
	assert.Equal(t, "quantity", lines[1].str("binding_limit"))
	assert.Nil(t, lines[1]["planned_risk"], "absent: not worked out, not zero")
}

// A stopless open its market cannot take is a strategy bug that stops the run,
// even when one of the broker's guards would have rejected it first: here an open
// already pending on the instrument (errOpenPending), or a closeout.
func TestTrader_HandleOrder_StoplessMarketIsCheckedBeforeTheBrokersGuards(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		guard func(*trader)
		order func() *order
		want  string
	}{
		{"a pair, with an open pending", pendingEURUSD, stoplessEURUSD, "only an equity or an ETF"},
		{"a pair, after a closeout", closedOut, stoplessEURUSD, "only an equity or an ETF"},
		{"an off-step quantity, with an open pending", pendingSPY, func() *order {
			o := stoplessOpen(0)
			o.accountID, o.quantity = "", num.MustParseQuantity("1.5")
			return o
		}, "unit step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			br := newBroker("t", withEquity(t, instr.KindEquity))
			tr := &trader{broker: br, account: br.addAccount("a", usd(10000))}
			tc.guard(tr)
			o := tc.order()

			err := tr.handleOrder(ctx, o)

			require.ErrorIs(t, err, errInvalidOrder)
			assert.False(t, isRejection(err))
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, o.history, "refused before it was requested: nothing reached the account or broker")
		})
	}
}

func stoplessEURUSD() *order {
	return &order{Time: testStart, instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, quantity: qty(1000)}
}

func pendingEURUSD(tr *trader) {
	tr.broker.orders["EURUSD"] = []*order{{accountID: "a", instrument: "EURUSD", action: open, state: stateSubmitted}}
}

func pendingSPY(tr *trader) {
	tr.broker.orders["SPY"] = []*order{{accountID: "a", instrument: "SPY", action: open, state: stateSubmitted}}
}

func closedOut(tr *trader) { tr.account.closeoutPending = true }
