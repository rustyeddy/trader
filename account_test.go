package trader

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccount_MarginAvailable_NoPositionsIsTheBalance(t *testing.T) {
	tests := []struct {
		name    string
		balance money
		want    money
	}{
		{"positive", usd(10000), usd(10000)},
		{"zero", cents(0), cents(0)},
		{"negative", mneg(usd(50)), mneg(usd(50))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, must1(newAccount("a", tt.balance, testMarkets()).marginAvailable()))
		})
	}
}

// eurusd1_10 is the price 1.10000: the default 1% stop is 1100 points away.
var eurusd1_10 = px(110000)

// openOrderAt is an open order with the stop a strategy would give it: 1% of
// the price away on the losing side, at least one point.
// fillOn applies a fill at the price and time already on the order.
func fillOn(a *account, o *order) error { return a.applyFill(o, o.fillPrice, o.Time, noOthers()) }

func openOrderAt(sym string, d direction, p num.Price) *order {
	pts := points(p)
	dist := max(pts/100, 1)  // 1% of the price, in points
	stop := max(pts-dist, 0) // a Price is never negative
	if d == short {
		stop = pts + dist
	}
	return &order{Time: testStart, instrument: sym, direction: d, action: open, orderType: marketOrder, price: p, stopLoss: px(stop)}
}

func TestAccount_Size_Open(t *testing.T) {
	captureLogs(t)

	// units = floor(balance * riskPct * 100_000 / (1_000_000 * stopDistance))
	//       = floor(balance / 1.1)   for a 1% risk and a 1% stop at 1.10000.
	tests := []struct {
		name      string
		balance   money
		riskPct   rate
		wantUnits int64
	}{
		{"10000 at 1% risk rounds down, not to nearest", usd(10000), rateOnePercent, 9090}, // 9090.9
		{"1000", usd(1000), rateOnePercent, 909},                                           // 909.09
		{"exact division is not lost to rounding", usd(11), rateOnePercent, 10},            // 11/1.1
		{"2% risk doubles the budget", usd(10000), rateTwoPercent, 18181},                  // 18181.8
		{"the budget is exact to the cent", cents(1100), rateOnePercent, 10},               // $11.00
	}
	for _, tt := range tests {
		for _, d := range []direction{long, short} {
			t.Run(fmt.Sprintf("%s/%s", tt.name, d), func(t *testing.T) {
				act := newAccount("a", tt.balance, testMarkets())
				act.riskPct = tt.riskPct
				o := openOrderAt("EURUSD", d, eurusd1_10)

				require.NoError(t, act.size(o, reserving(cents(0))))

				assert.Equal(t, qty(tt.wantUnits), o.units)
				assert.Equal(t, stateSized, o.state)
				require.Len(t, o.history, 1)
				assert.Equal(t, stateSized, o.history[0].state)
			})
		}
	}
}

func TestAccount_Size_Open_NeverChangesTheStrategysStop(t *testing.T) {
	captureLogs(t)
	l := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(l, reserving(cents(0))))
	assert.Equal(t, px(108900), l.stopLoss)

	s := openOrderAt("EURUSD", short, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(s, reserving(cents(0))))
	assert.Equal(t, px(111100), s.stopLoss)
}

func TestAccount_Size_Open_UsesAStrategyStop(t *testing.T) {
	captureLogs(t)

	// A 2% stop (2200 points) halves the units compared with the default 1%.
	l := openOrderAt("EURUSD", long, eurusd1_10)
	l.stopLoss = px(107800)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(l, reserving(cents(0))))
	assert.Equal(t, qty(4545), l.units) // 4545.45
	assert.Equal(t, px(107800), l.stopLoss, "the strategy's stop is kept")

	s := openOrderAt("EURUSD", short, eurusd1_10)
	s.stopLoss = px(112200)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(s, reserving(cents(0))))
	assert.Equal(t, qty(4545), s.units)
	assert.Equal(t, px(112200), s.stopLoss)
}

func TestAccount_Size_Open_WithoutMarginIsRejected(t *testing.T) {
	captureLogs(t)
	for _, bal := range []money{cents(0), mneg(usd(10))} {
		o := openOrderAt("EURUSD", long, eurusd1_10)
		err := newAccount("a", bal, testMarkets()).size(o, reserving(cents(0)))

		require.ErrorIs(t, err, errInsufficientMargin)
		assert.True(t, isRejection(err))
		assert.Zero(t, o.units)
		assert.Equal(t, stateRejected, o.state)
		require.Len(t, o.history, 1)
		assert.Contains(t, o.history[0].reason, "insufficient margin")
	}
}

func requiredMargin(units int64, p price, mr rate) *big.Rat {
	r := new(big.Rat).SetInt64(units)
	r.Mul(r, big.NewRat(pts(p), 100_000))
	return r.Mul(r, ratOfText(mr.String()))
}

// ratOfText is the exact value of a canonical decimal text.
func ratOfText(text string) *big.Rat {
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		panic("not a decimal: " + text)
	}
	return r
}

// ratOf is the exact value of m.
func ratOf(m money) *big.Rat {
	text, _, _ := strings.Cut(m.String(), " ")
	return ratOfText(text)
}
func TestAccount_Size_Open_MarginShortfallReducesUnitsInsteadOfRejecting(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	inst := testInstrument("TESTMR")
	inst.marginRate = rt(2_000_000) // 200%: every unit needs twice its value
	cat = withMarket(t, cat, inst)

	// The risk budget alone would allow 9090 units, but 9090 units at 1.10
	// need 19998 of margin against 10000 available. The margin covers 4545.
	o := openOrderAt("TESTMR", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))

	assert.Equal(t, qty(4545), o.units, "floor(10000 / (1.10 * 2))")
	assert.Equal(t, stateSized, o.state)
	assert.LessOrEqual(t, requiredMargin(whole(o.units), eurusd1_10, inst.marginRate).Cmp(ratOf(usd(10000))), 0)
	assert.Positive(t, requiredMargin(whole(o.units)+1, eurusd1_10, inst.marginRate).Cmp(ratOf(usd(10000))),
		"one more unit would not be covered: the size is the largest the margin allows")
}

func TestAccount_Size_Open_MarginLimitsAGenerousRiskBudget(t *testing.T) {
	captureLogs(t)
	// 100% risk would size 909090 units; at 50:1 the margin covers 454545.
	a := newAccount("a", usd(10000), testMarkets())
	aboutAnotherLimit(a)
	a.riskPct = rt(1_000_000)
	o := openOrderAt("EURUSD", long, eurusd1_10)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(454545), o.units)
	mr := rateTwoPercent
	assert.LessOrEqual(t, requiredMargin(454545, eurusd1_10, mr).Cmp(ratOf(usd(10000))), 0)
	assert.Positive(t, requiredMargin(454546, eurusd1_10, mr).Cmp(ratOf(usd(10000))))
}

func TestAccount_Size_Open_RiskLimitWinsWhenItIsSmaller(t *testing.T) {
	captureLogs(t)
	// The default 1% risk (9090 units) is far below what 50:1 margin allows
	// (454545), so margin plays no part.
	o := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(o, reserving(cents(0))))
	assert.Equal(t, qty(9090), o.units)
}

func TestAccount_Size_Open_MarginUnitsRoundDown(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	// Cap the size at 1000 units and risk 100%, so only the cap and the margin
	// can limit the order.
	inst := testInstrument("TESTCEIL")
	inst.maxUnits = qty(1000)
	cat = withMarket(t, cat, inst)
	newAcct := func() *account {
		a := newAccount("a", usd(22), cat)
		aboutAnotherLimit(a)
		a.riskPct = rt(1_000_000)
		return a
	}

	// 1000 units at 1.10000 need exactly $22 of margin: all 1000 fit.
	o := openOrderAt("TESTCEIL", long, px(110000))
	require.NoError(t, newAcct().size(o, reserving(cents(0))))
	assert.Equal(t, qty(1000), o.units)

	// At 1.10001 the margin covers 999.99 units, and 1000 would need $22.0002,
	// more than the $22 available. The size is 999 (rounded down), not 1000 and not
	// a rejection.
	o = openOrderAt("TESTCEIL", long, px(110001))
	require.NoError(t, newAcct().size(o, reserving(cents(0))))
	assert.Equal(t, qty(999), o.units)
	assert.LessOrEqual(t, requiredMargin(999, px(110001), inst.marginRate).Cmp(ratOf(usd(22))), 0)
	assert.Positive(t, requiredMargin(1000, px(110001), inst.marginRate).Cmp(ratOf(usd(22))))
	assert.Equal(t, "22.0002", requiredMargin(1000, px(110001), inst.marginRate).FloatString(4), "exact, not rounded up to the cent")
}

func TestAccount_Size_Open_MarginBelowTheMinimumIsAnInsufficientMarginRejection(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	inst := testInstrument("TESTMINM")
	inst.minUnits = qty(500_000)
	cat = withMarket(t, cat, inst)

	// Margin covers 454545 units, less than the 500000 minimum, and the risk
	// budget (100%) is not what limits the order.
	a := newAccount("a", usd(10000), cat)
	aboutAnotherLimit(a)
	a.riskPct = rt(1_000_000)
	o := openOrderAt("TESTMINM", long, eurusd1_10)
	err := a.size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errInsufficientMargin)
	assert.NotErrorIs(t, err, errOrderTooSmall)
	assert.True(t, isRejection(err))
	assert.Contains(t, err.Error(), "margin covers 454545 units, minimum 500000")
	assert.Zero(t, o.units)
	assert.Equal(t, stateRejected, o.state)
}

func TestAccount_Size_Open_MarginLimitThenUnitStep(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	inst := testInstrument("TESTSTEPM")
	inst.marginRate = rt(2_000_000)
	inst.unitStep = qty(100)
	cat = withMarket(t, cat, inst)

	o := openOrderAt("TESTSTEPM", long, eurusd1_10) // margin covers 4545
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))
	assert.Equal(t, qty(4500), o.units, "rounded down to the step after the margin limit")
}

func TestAccount_Size_Open_RespectsInstrumentLimits(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)

	step := testInstrument("TESTSTEP")
	step.unitStep = qty(100)
	cat = withMarket(t, cat, step)
	o := openOrderAt("TESTSTEP", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))
	assert.Equal(t, qty(9000), o.units, "9090 rounded down to the 100 step")

	capped := testInstrument("TESTMAX")
	capped.maxUnits = qty(5000)
	cat = withMarket(t, cat, capped)
	o = openOrderAt("TESTMAX", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))
	assert.Equal(t, qty(5000), o.units, "capped at the maximum")

	both := testInstrument("TESTBOTH")
	both.maxUnits = qty(5000)
	both.unitStep = qty(300)
	cat = withMarket(t, cat, both)
	o = openOrderAt("TESTBOTH", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))
	assert.Equal(t, qty(4800), o.units, "the cap is also rounded down to the step")
}

func TestAccount_Size_Open_BelowTheMinimumIsRejected(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)

	t.Run("budget buys less than one unit", func(t *testing.T) {
		o := openOrderAt("EURUSD", long, eurusd1_10)
		err := newAccount("a", usd(1), cat).size(o, reserving(cents(0))) // 1/1.1 = 0.9 units

		require.ErrorIs(t, err, errOrderTooSmall)
		assert.True(t, isRejection(err))
		assert.Zero(t, o.units)
		assert.Equal(t, stateRejected, o.state)
		assert.Contains(t, o.history[0].reason, "0 units, minimum 1")
	})
	t.Run("below the instrument minimum", func(t *testing.T) {
		inst := testInstrument("TESTMIN")
		inst.minUnits = qty(10000)
		cat = withMarket(t, cat, inst)

		o := openOrderAt("TESTMIN", long, eurusd1_10)
		err := newAccount("a", usd(10000), cat).size(o, reserving(cents(0))) // 9090 < 10000

		require.ErrorIs(t, err, errOrderTooSmall)
		assert.Contains(t, err.Error(), "9090 units, minimum 10000")
	})
	t.Run("zero risk budget", func(t *testing.T) {
		a := newAccount("a", usd(10000), cat)
		a.riskPct = rt(0)
		require.ErrorIs(t, a.size(openOrderAt("EURUSD", long, eurusd1_10), reserving(cents(0))), errOrderTooSmall)
	})
}

func TestAccount_Size_Open_RiskIsBoundedAndTight(t *testing.T) {
	captureLogs(t)
	balances := []money{cents(1), usd(1), usd(11), usd(100), usd(999), usd(10000), usd(123456), usd(10_000_000_000)}
	prices := []price{px(10), px(50000), px(110000), px(250000), px(12_345_678)}
	// 1% and 2% keep risk the limit; 50% and 100% make margin the limit.
	risks := []rate{rateOnePercent, rateTwoPercent, num.Half, rateOne}
	// The budgets are each one half-even rounding at 1e-8 of the account
	// currency (ADR-087), so a size is safe within that tolerance.
	tolerance := big.NewRat(5, 1_000_000_000)

	for _, bal := range balances {
		for _, p := range prices {
			for _, d := range []direction{long, short} {
				for _, rk := range risks {
					o := openOrderAt("EURUSD", d, p)
					act := newAccount("a", bal, testMarkets())
					aboutAnotherLimit(act)
					act.riskPct = rk
					err := act.size(o, reserving(cents(0)))
					msg := fmt.Sprintf("bal %s price %s %s risk %s", bal, p, d, rk)

					if err != nil {
						// Only a rejection is acceptable here: the order is below the
						// minimum, or the margin cannot cover even the minimum, or every
						// limit is too many units for a Quantity (a price of a few points).
						require.True(t, errors.Is(err, errOrderTooSmall) || errors.Is(err, errInsufficientMargin) || errors.Is(err, num.ErrOverflow), "%s: %v", msg, err)
						continue
					}

					// Everything below is exact rational arithmetic, independent of num.
					dist := big.NewRat(abs64(pts(p)-pts(o.stopLoss)), 100_000)
					budget := new(big.Rat).Mul(ratOf(bal), ratOfText(rk.String()))
					perUnitMargin := requiredMargin(1, p, rateTwoPercent)
					perUnitNotional := big.NewRat(pts(p), 100_000)
					units := whole(o.units)
					loss := func(n int64) *big.Rat { return new(big.Rat).Mul(big.NewRat(n, 1), dist) }
					margin := func(n int64) *big.Rat { return new(big.Rat).Mul(big.NewRat(n, 1), perUnitMargin) }
					notional := func(n int64) *big.Rat { return new(big.Rat).Mul(big.NewRat(n, 1), perUnitNotional) }
					within := func(v, limit *big.Rat) bool { return v.Cmp(new(big.Rat).Add(limit, tolerance)) <= 0 }
					notionalLimit := ratOfText(defaultMaxOrderNotional)

					assert.True(t, within(loss(units), budget), "risk exceeded: "+msg)
					assert.True(t, within(margin(units), ratOf(bal)), "margin exceeded: "+msg)
					assert.True(t, within(notional(units), notionalLimit), "notional exceeded: "+msg)

					// The size is the largest allowed, up to that tolerance: one more
					// unit would break the risk budget, the margin or the notional
					// limit by more than the tolerance.
					riskBroken := !within(loss(units+1), budget)
					marginBroken := !within(margin(units+1), ratOf(bal))
					notionalBroken := !within(notional(units+1), notionalLimit)
					assert.True(t, riskBroken || marginBroken || notionalBroken, "not the largest size: "+msg)
				}
			}
		}
	}
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
func TestAccount_Size_CloseIsTheWholePositionAndNeedsNoMargin(t *testing.T) {
	captureLogs(t)
	o := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}

	require.NoError(t, newAccount("a", cents(0), testMarkets()).size(o, reserving(cents(0))))

	assert.True(t, o.units.IsZero())
	assert.True(t, o.stopLoss.IsZero())
	assert.Equal(t, stateSized, o.state)
	assert.Len(t, o.history, 1)
}

func TestAccount_Size_AddReduceAndNoActionAreUnsupported(t *testing.T) {
	captureLogs(t)
	for _, a := range []action{add, reduce, noAction, action(99)} {
		o := &order{Time: testStart, instrument: "EURUSD", action: a}
		require.ErrorIs(t, newAccount("a", usd(1000), testMarkets()).size(o, reserving(cents(0))), errUnsupportedAction, a.String())
		assert.Equal(t, stateRequested, o.state)
		assert.Empty(t, o.history, "an unsupported action changes nothing")
	}
}

func TestMoneyMath_StaysExactAndChecked(t *testing.T) {
	// A move from zero to the largest price on 5,000,000 units is $50 billion:
	// inside num's range, and exact.
	p := &position{direction: long, units: qty(5_000_000), entryPrice: px(0)}
	got, err := p.pnlAt(maxPrice, usdCurrency)
	require.NoError(t, err)
	assert.Equal(t, usd(50_000_000_000), got)

	p.entryPrice = maxPrice
	got, err = p.pnlAt(px(0), usdCurrency)
	require.NoError(t, err)
	assert.Equal(t, mneg(usd(50_000_000_000)), got)

	// A thousand times the units is $50 trillion: past the range, an error and
	// never a wrapped or saturated amount.
	p.units = qty(5_000_000_000)
	_, err = p.pnlAt(px(0), usdCurrency)
	require.ErrorIs(t, err, num.ErrOverflow)

	_, err = testMarkets().marginFor("EURUSD", qty(5_000_000_000), maxPrice, usdCurrency)
	require.ErrorIs(t, err, num.ErrOverflow)
}
func TestAccount_Size_Open_CapsUnitsAtTheOrderNotional(t *testing.T) {
	// A price of 1.00000 and a 1-point stop: the $1B account's risk budget alone
	// is 1e12 units, more than a Quantity holds, so that limit does not bind and
	// the $50 million default notional limit decides: 50,000,000 units.
	o := openOrderAt("EURUSD", long, px(100000))
	o.stopLoss = px(99999)
	a := newAccount("a", usd(1_000_000_000), testMarkets())

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(50_000_000), o.units)

	// The limit is the account's policy: configurable, and in its currency.
	a.maxOrderNotional = usd(1000)
	o = openOrderAt("EURUSD", long, px(100000))
	o.stopLoss = px(99999)
	require.NoError(t, a.size(o, reserving(cents(0))))
	assert.Equal(t, qty(1000), o.units)
}

func TestAccount_Size_Open_EverySizingLimitOverflowingIsAnErrorNotAWrap(t *testing.T) {
	// At a price of one point every limit is above the largest quantity.
	a := newAccount("a", usd(1_000_000_000), testMarkets())
	a.maxOrderNotional = usd(1_000_000_000)
	o := openOrderAt("EURUSD", long, px(2))
	o.stopLoss = px(1)

	err := a.size(o, reserving(cents(0)))

	require.ErrorIs(t, err, num.ErrOverflow)
	assert.False(t, isRejection(err))
}

func TestAccount_Size_RejectsAnInstrumentQuotedInAnotherCurrency(t *testing.T) {
	cat := testMarkets()
	inst := testInstrument("TESTEUR")
	inst.quote = num.MustParseCurrency("EUR")
	cat = withMarket(t, cat, inst)
	o := openOrderAt("TESTEUR", long, eurusd1_10)

	err := newAccount("a", usd(10000), cat).size(o, reserving(cents(0)))

	require.ErrorIs(t, err, num.ErrCurrencyMismatch)
	assert.False(t, isRejection(err), "a configuration error, not a trading outcome")
	assert.True(t, o.units.IsZero())
}

// Rounding tolerance, pinned (ADR-087): the budgets are rounded half-even at
// 1e-8 of the account currency, so a size can exceed an exact budget by at most
// that. 9.99999 x 0.000001 = 0.00000999999 rounds up to 0.00001000, and a one
// unit order at a 0.00001 stop then plans a loss of 0.00001, just over the
// exact budget.
func TestAccount_Size_Open_RiskToleranceIsPinned(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", num.MustParseMoney("9.99999", usdCurrency), testMarkets())
	a.riskPct = num.MustParseRate("0.000001")
	o := openOrderAt("EURUSD", long, px(100))
	o.stopLoss = px(99)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(1), o.units)
	exact := new(big.Rat).Mul(ratOfText("9.99999"), ratOfText("0.000001"))
	plan := big.NewRat(1, 100_000) // one unit, one point of stop
	over := new(big.Rat).Sub(plan, exact)
	assert.Positive(t, over.Sign(), "the plan exceeds the exact budget")
	assert.LessOrEqual(t, over.Cmp(big.NewRat(5, 1_000_000_000)), 0, "by at most 0.5e-8")
}

// Rates have six decimals, so a per-unit cost is not exact at 1e-8:
// 0.04999 x 0.0004 = 0.000019996 would round to 0.00002 and size 50,000 units.
// Scaling the money first and dividing by the price last keeps the one
// rounding on a value of account size, and the exact 50,010 units results.
func TestAccount_Size_Open_PerUnitCostIsNotRoundedFirst(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	inst := testInstrument("TESTRATE")
	inst.marginRate = rt(400) // 0.04%
	cat = withMarket(t, cat, inst)
	a := newAccount("a", usd(1), cat)
	aboutAnotherLimit(a)
	a.riskPct = rateOne // only the margin can limit the order
	o := openOrderAt("TESTRATE", long, px(4999))
	o.stopLoss = px(4998)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(50010), o.units)
	assert.LessOrEqual(t, requiredMargin(50010, px(4999), inst.marginRate).Cmp(ratOf(usd(1))), 0)
	assert.Positive(t, requiredMargin(50011, px(4999), inst.marginRate).Cmp(ratOf(usd(1))))
}
func TestAccount_Size_UnknownInstrumentIsAnErrorNotARejection(t *testing.T) {
	captureLogs(t)
	o := &order{Time: testStart, instrument: "NOPE", direction: long, action: open}

	err := newAccount("a", usd(1000), testMarkets()).size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errUnknownInstrument)
	assert.NotErrorIs(t, err, errInsufficientMargin)
	assert.Zero(t, o.units)
	assert.Equal(t, stateRequested, o.state)
	assert.Empty(t, o.history, "a bad instrument is a setup error, not a recorded rejection")
}

func TestNewAccount_PositionsMapIsReady(t *testing.T) {
	a := newAccount("a", usd(100), testMarkets())
	require.NotNil(t, a.positions)
	assert.NotPanics(t, func() { a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(1)} })
}

func TestNewAccount_DefaultRiskIsOnePercent(t *testing.T) {
	assert.Equal(t, rateOnePercent, newAccount("a", usd(100), testMarkets()).riskPct)
}

// Risk is measured against equity and the margin limit against the margin
// available. They are separate questions: equity moves with unrealized P/L,
// the margin available is equity less the margin in use.
func TestAccount_MarginAvailableIsEquityLessUsedMargin(t *testing.T) {
	a := newAccount("a", usd(12345), testMarkets())
	// 10000 units marked at 1.11000 need 10000 * 1.11 * 2% = $222 of margin and
	// are $100 in profit.
	a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000), entryPrice: px(110000), markPrice: px(111000)}

	eq := must1(a.equity())
	used := must1(a.usedMargin())
	avail := must1(a.marginAvailable())

	assert.Equal(t, usd(12345+100), eq)
	assert.Equal(t, usd(222), used)
	assert.Equal(t, usd(12345+100-222), avail)
}

func TestAccount_UsedMargin(t *testing.T) {
	cat := testMarkets()
	cat = withMarket(t, cat, testInstrument("GBPUSD"))
	t.Run("none", func(t *testing.T) {
		assert.True(t, must1(newAccount("a", usd(1), cat).usedMargin()).IsZero())
	})
	t.Run("sums every position at its mark, long or short", func(t *testing.T) {
		a := newAccount("a", usd(1), cat)
		a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000), markPrice: px(111000)} // $222
		a.positions["GBPUSD"] = &position{instrument: "GBPUSD", direction: short, units: qty(5000), markPrice: px(150000)} // $150
		used := must1(a.usedMargin())
		assert.Equal(t, usd(372), used)
	})
	t.Run("is exact, not rounded to the cent", func(t *testing.T) {
		a := newAccount("a", usd(1), cat)
		a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(1), markPrice: px(110000)} // 2.2 cents
		used := must1(a.usedMargin())
		assert.Equal(t, num.MustParseMoney("0.022", usdCurrency), used)
		assert.Equal(t, cents(2), presentFloor(used))
	})
	t.Run("an unknown instrument is a bug, not a zero", func(t *testing.T) {
		a := newAccount("a", usd(1), cat)
		a.positions["XXXYYY"] = &position{instrument: "XXXYYY", units: qty(1), markPrice: px(1)}
		assert.Panics(t, func() { must1(a.usedMargin()) })
	})
}

func TestAccount_Size_Open_UsedMarginReducesTheMarginLimit(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	cat = withMarket(t, cat, testInstrument("TESTUM"))
	newAcct := func() *account {
		a := newAccount("a", usd(10000), cat)
		aboutAnotherLimit(a)
		a.riskPct = rt(1_000_000) // only the margin can limit the order
		return a
	}

	free := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAcct().size(free, reserving(cents(0))))
	assert.Equal(t, qty(454545), free.units, "floor($10000 / (1.10 * 2%))")

	// 100000 units at 1.00 hold $2000 of margin, leaving $8000.
	a := newAcct()
	a.positions["TESTUM"] = &position{instrument: "TESTUM", direction: long, units: qty(100000), entryPrice: px(100000), markPrice: px(100000)}
	held := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, a.size(held, reserving(cents(0))))
	assert.Equal(t, qty(363636), held.units, "floor($8000 / (1.10 * 2%))")

	// Margin the broker reserves for submitted opens that have not filled
	// counts the same way.
	reserved := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAcct().size(reserved, reserving(usd(2000))))
	assert.Equal(t, qty(363636), reserved.units)

	// Reserving all of it leaves nothing.
	none := openOrderAt("EURUSD", long, eurusd1_10)
	require.ErrorIs(t, newAcct().size(none, reserving(usd(10000))), errInsufficientMargin)
}

func TestAccount_Size_Open_AllMarginInUseRejects(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	cat = withMarket(t, cat, testInstrument("TESTUM"))
	// 500000 units at 1.00 need $10000: all of the equity.
	a := newAccount("a", usd(10000), cat)
	a.positions["TESTUM"] = &position{instrument: "TESTUM", direction: long, units: qty(500000), entryPrice: px(100000), markPrice: px(100000)}
	o := openOrderAt("EURUSD", long, eurusd1_10)

	err := a.size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errInsufficientMargin)
	assert.Equal(t, stateRejected, o.state)
	assert.Zero(t, o.units)
}

func TestAccount_EquityWithoutPositionsIsTheBalance(t *testing.T) {
	assert.Equal(t, usd(12345), must1(newAccount("a", usd(12345), testMarkets()).equity()))
}

func TestPosition_UnrealizedPnL(t *testing.T) {
	tests := []struct {
		name string
		dir  direction
		mark price
		want money
	}{
		{"long up", long, px(111000), usd(100)},
		{"long down", long, px(109000), mneg(usd(100))},
		{"short up", short, px(111000), mneg(usd(100))},
		{"short down", short, px(109000), usd(100)},
		{"marked at entry", long, px(110000), cents(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &position{direction: tt.dir, units: qty(10000), entryPrice: px(110000), markPrice: tt.mark}

			got := must1(p.pnlAt(p.markPrice, usdCurrency))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAccount_UnrealizedPnL_SumsEveryPosition(t *testing.T) {
	a := newAccount("a", usd(1000), testMarkets())
	require.True(t, must1(a.unrealizedPnL()).IsZero(), "no positions")

	a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000), entryPrice: px(110000), markPrice: px(111000)} // +100
	a.positions["GBPUSD"] = &position{instrument: "GBPUSD", direction: short, units: qty(5000), entryPrice: px(150000), markPrice: px(151000)} // -50
	a.positions["AUDUSD"] = &position{instrument: "AUDUSD", direction: long, units: qty(1000), entryPrice: px(70000), markPrice: px(69000)}    // -10

	assert.Equal(t, usd(40), must1(a.unrealizedPnL()))
}

func TestAccount_Size_Open_RiskIsMeasuredAgainstEquity(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	cat = withMarket(t, cat, testInstrument("GBPUSD"))
	// $1000 balance buys floor(1000/1.1)=909 units; another position's
	// unrealized +$100 lifts equity to $1100 and the size to floor(1100/1.1)=1000.
	a := newAccount("a", usd(1000), cat)
	aboutAnotherLimit(a)
	a.positions["GBPUSD"] = &position{instrument: "GBPUSD", direction: long, units: qty(10000), entryPrice: px(150000), markPrice: px(151000)}
	o := openOrderAt("EURUSD", long, eurusd1_10)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(1000), o.units)
}

func TestAccount_Size_Open_UnrealizedLossShrinksTheRiskBudget(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	cat = withMarket(t, cat, testInstrument("GBPUSD"))
	a := newAccount("a", usd(1000), cat)
	aboutAnotherLimit(a)
	a.positions["GBPUSD"] = &position{instrument: "GBPUSD", direction: long, units: qty(10000), entryPrice: px(150000), markPrice: px(149000)}
	o := openOrderAt("EURUSD", long, eurusd1_10)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(818), o.units, "floor(900 / 1.1)")
}

// futuresMarkets is ESH2024, ESM2024 and MESH2024 at 10% margin (ADR-105).
func futuresMarkets(t *testing.T) *catalog {
	t.Helper()
	c, err := newCatalog(
		rawFuture("ESH2024", "ES", 2024, time.March).config(t),
		rawFuture("ESM2024", "ES", 2024, time.June).config(t),
		rawFuture("MESH2024", "MES", 2024, time.March).config(t),
	)
	require.NoError(t, err)
	return c
}

// hold puts a position in act's account directly, marked at its entry: orders for
// a future are refused, so nothing else can.
func hold(act *account, key string, d direction, units num.Quantity, entry string) *position {
	p := num.MustParsePrice(entry)
	pos := &position{instrument: key, direction: d, units: units, entryPrice: p, markPrice: p}
	act.positions[key] = pos
	return pos
}

// closingAt is a daily bar of key closing at price.
func closingAt(key, price string) marketdata.Bar {
	p := num.MustParsePrice(price)
	return daily(marketdata.Bar{Instrument: key, Time: testStart.AddDate(0, 0, 1),
		Mid: marketdata.OHLC{Open: p, High: p, Low: p, Close: p}})
}

func dollars(s string) money { return num.MustParseMoney(s, usdCurrency) }

func TestAccount_FuturesPnL_AppliesTheMultiplierOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		key         string
		dir         direction
		units       int64
		entry, exit string
		pnl         string
	}{
		{"ES long gain", "ESH2024", long, 1, "5000", "5001", "50"},
		{"ES short gain", "ESH2024", short, 1, "5000", "4999", "50"},
		{"ES long loss", "ESH2024", long, 1, "5000", "4990", "-500"},
		{"ES short loss", "ESH2024", short, 1, "5000", "5010", "-500"},
		{"MES long gain", "MESH2024", long, 1, "5000", "5001", "5"},
		{"MES short gain", "MESH2024", short, 1, "5000", "4999", "5"},
		{"MES long loss", "MESH2024", long, 1, "5000", "4990", "-50"},
		{"MES short loss", "MESH2024", short, 1, "5000", "5010", "-50"},
		{"several ES contracts", "ESH2024", long, 3, "5000", "5001", "150"},
		{"a mark off tick", "ESH2024", long, 1, "5000", "5000.10", "5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := newAccount("a", usd(100000), futuresMarkets(t))
			hold(act, tc.key, tc.dir, qty(tc.units), tc.entry)
			want := dollars(tc.pnl)
			after := must1(usd(100000).Add(want))

			act.mark(closingAt(tc.key, tc.exit))

			assert.Equal(t, usd(100000), act.balance, "a mark moves no cash")
			assert.Equal(t, want, must1(act.unrealizedPnL()))
			assert.Equal(t, after, must1(act.equity()))

			require.NoError(t, fillOn(act, &order{instrument: tc.key, action: close, fillPrice: num.MustParsePrice(tc.exit)}))

			assert.Equal(t, after, act.balance)
			require.Len(t, act.trades, 1)
			assert.Equal(t, want, act.trades[0].pnl)
			assert.Empty(t, act.positions)
			assert.Equal(t, act.balance, must1(act.equity()))
		})
	}
}

func TestAccount_FuturesNotionalAndMargin(t *testing.T) {
	act := newAccount("a", usd(100000), futuresMarkets(t))
	hold(act, "ESH2024", long, qty(1), "5000")

	assert.Equal(t, usd(250000), must1(act.grossNotional()))
	assert.Equal(t, usd(25000), must1(act.usedMargin()))
}

// ADR-105's closeout example: 18 MES long at 5000 on $100,000.
func TestAccount_FuturesCloseoutLevel(t *testing.T) {
	for _, tc := range []struct {
		close, equity, used string
		status              marginStatus
	}{
		{"4093.75", "18437.50", "36843.75", marginWarning},
		{"4093.50", "18415.00", "36841.50", marginLiquidate},
	} {
		t.Run(tc.close, func(t *testing.T) {
			act := newAccount("a", usd(100000), futuresMarkets(t))
			hold(act, "MESH2024", long, qty(18), "5000")
			act.mark(closingAt("MESH2024", tc.close))

			assert.Equal(t, dollars(tc.equity), must1(act.equity()))
			assert.Equal(t, dollars(tc.used), must1(act.usedMargin()))
			status, err := defaultMarginPolicy(act)
			require.NoError(t, err)
			assert.Equal(t, tc.status, status)
		})
	}
}

func TestAccount_FuturesContractMonthsAreSeparatePositions(t *testing.T) {
	act := newAccount("a", usd(100000), futuresMarkets(t))
	march := hold(act, "ESH2024", long, qty(1), "5000")
	hold(act, "ESM2024", short, qty(2), "5050")
	micro := hold(act, "MESH2024", long, qty(3), "5000")
	act.mark(closingAt("ESH2024", "5010"))
	act.mark(closingAt("ESM2024", "5060"))
	act.mark(closingAt("MESH2024", "5010"))

	assert.Equal(t, dollars("-350"), must1(act.unrealizedPnL()))
	assert.Equal(t, usd(99650), must1(act.equity()))
	assert.Equal(t, usd(831650), must1(act.grossNotional()), "no netting")
	assert.Equal(t, usd(83165), must1(act.usedMargin()))

	marchBefore, microBefore := *march, *micro

	require.NoError(t, fillOn(act, &order{instrument: "ESM2024", action: close, fillPrice: num.MustParsePrice("5060")}))

	assert.Equal(t, usd(99000), act.balance)
	require.Len(t, act.positions, 2)
	require.Contains(t, act.positions, "ESH2024")
	require.Contains(t, act.positions, "MESH2024")
	assert.Equal(t, marchBefore, *act.positions["ESH2024"])
	assert.Equal(t, microBefore, *act.positions["MESH2024"])
	assert.Equal(t, usd(99650), must1(act.equity()))
}

func TestAccount_FuturesInvalidHoldingIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*position)
		atTheMark bool // usedMargin and grossNotional, which value at the mark, refuse it too
	}{
		{"one and a half contracts", func(p *position) { p.units = num.MustParseQuantity("1.5") }, true},
		{"no contracts", func(p *position) { p.units = num.Quantity{} }, true},
		{"a zero mark", func(p *position) { p.markPrice = num.Price{} }, true},
		{"a zero entry price", func(p *position) { p.entryPrice = num.Price{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := newAccount("a", usd(100000), futuresMarkets(t))
			tc.mutate(hold(act, "ESH2024", long, qty(1), "5000"))

			_, err := act.unrealizedPnL()
			require.ErrorIs(t, err, errInvalidHolding)
			if !tc.atTheMark {
				return
			}
			_, err = act.usedMargin()
			require.ErrorIs(t, err, errInvalidHolding)
			_, err = act.grossNotional()
			require.ErrorIs(t, err, errInvalidHolding)
		})
	}
}

func TestAccount_ApplyFill_AFutureCloseAtAZeroPriceChangesNothing(t *testing.T) {
	act := newAccount("a", usd(100000), futuresMarkets(t))
	before := *hold(act, "ESH2024", long, qty(1), "5000")

	err := fillOn(act, &order{instrument: "ESH2024", action: close})

	require.ErrorIs(t, err, errInvalidHolding)
	assert.Equal(t, usd(100000), act.balance)
	require.Len(t, act.positions, 1)
	require.Contains(t, act.positions, "ESH2024")
	assert.Equal(t, before, *act.positions["ESH2024"])
	assert.Empty(t, act.trades)
}

func TestAccount_OrdersForAFutureAreRefused(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", futuresMarkets(t))
	act := br.addAccount("a", usd(100000))
	price, stop := num.MustParsePrice("5000"), num.MustParsePrice("4990")
	opening := func() *order {
		return &order{Time: testStart, accountID: "a", instrument: "ESH2024", direction: long, action: open,
			orderType: marketOrder, price: price, stopLoss: stop}
	}

	for _, o := range []*order{opening(), {Time: testStart, instrument: "ESH2024", action: close}} {
		err := act.size(o, noOthers())
		require.ErrorIs(t, err, errUnsupportedInstrument, o.action.String())
		assert.False(t, isRejection(err))
	}

	filled := opening()
	filled.units = qty(1)
	err := act.applyFill(filled, price, testStart, noOthers())
	require.ErrorIs(t, err, errUnsupportedInstrument)
	assert.False(t, isRejection(err))
	assert.Empty(t, act.positions)

	require.ErrorIs(t, br.submit(context.Background(), opening()), errUnsupportedInstrument)
	assert.Empty(t, br.orders["ESH2024"])
	assert.Equal(t, usd(100000), act.balance)
}

// chargedFutures is ESH2024 at 2.50 and MESH2024 at 0.62 per contract per side.
func chargedFutures(t *testing.T) *catalog {
	t.Helper()
	c, err := futuresCatalog(feesPerSide("2.50", "0.62"), contracts(t, "ESH2024", "MESH2024")...)
	require.NoError(t, err)
	return c
}

func TestAccount_ApplyFill_AFutureCloseIsChargedPerContract(t *testing.T) {
	for _, tc := range []struct {
		key   string
		units int64
		fee   string
	}{
		{"ESH2024", 3, "7.50"},
		{"MESH2024", 18, "11.16"},
	} {
		for _, d := range []direction{long, short} {
			t.Run(fmt.Sprintf("%s/%s", tc.key, d), func(t *testing.T) {
				act := newAccount("a", usd(100000), chargedFutures(t))
				hold(act, tc.key, d, qty(tc.units), "5000")
				o := &order{instrument: tc.key, action: close, fillPrice: num.MustParsePrice("5000")}

				require.NoError(t, fillOn(act, o))

				assert.Equal(t, dollars(tc.fee), o.fee)
				require.Len(t, act.trades, 1)
				assert.Equal(t, dollars(tc.fee), act.trades[0].fees)
				assert.Equal(t, msub(usd(100000), dollars(tc.fee)), act.balance)
			})
		}
	}
}

// ADR-105's example: one winning point on one contract, both sides charged.
func TestAccount_ApplyFill_AFutureTradeIsGrossWithItsFeesApart(t *testing.T) {
	for _, tc := range []struct {
		key             string
		d               direction
		exit            string
		gross, fee, net string
	}{
		{"ESH2024", long, "5001", "50", "2.50", "45"},
		{"ESH2024", short, "4999", "50", "2.50", "45"},
		{"MESH2024", long, "5001", "5", "0.62", "3.76"},
		{"MESH2024", short, "4999", "5", "0.62", "3.76"},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.key, tc.d), func(t *testing.T) {
			bare := newAccount("a", usd(100000), chargedFutures(t))
			hold(bare, tc.key, tc.d, qty(1), "5000")
			require.NoError(t, fillOn(bare, &order{instrument: tc.key, action: close, fillPrice: num.MustParsePrice(tc.exit)}))
			assert.Equal(t, dollars(tc.gross), bare.trades[0].pnl)
			assert.Equal(t, dollars(tc.fee), bare.trades[0].fees, "a held position paid no entry fee")
			assert.Equal(t, msub(madd(usd(100000), dollars(tc.gross)), dollars(tc.fee)), bare.balance)

			act := newAccount("a", usd(100000), chargedFutures(t))
			hold(act, tc.key, tc.d, qty(1), "5000").entryFee = dollars(tc.fee)
			require.NoError(t, fillOn(act, &order{instrument: tc.key, action: close, fillPrice: num.MustParsePrice(tc.exit)}))
			assert.Equal(t, dollars(tc.net), msub(act.trades[0].pnl, act.trades[0].fees))
		})
	}
}

func TestAccount_ApplyFill_AZeroFeeIsKnownAndChangesNoAmount(t *testing.T) {
	act := newAccount("a", usd(100000), futuresMarkets(t))
	hold(act, "ESH2024", long, qty(1), "5000")

	require.NoError(t, fillOn(act, &order{instrument: "ESH2024", action: close, fillPrice: num.MustParsePrice("5001")}))

	assert.Equal(t, dollars("0"), act.trades[0].fees)
	assert.Equal(t, usd(100050), act.balance)
}

// ADR-105's closeout example, charged: the forced exit pays its fee.
func TestBroker_EnforceMargin_AForcedFutureExitIsCharged(t *testing.T) {
	captureLogs(t)
	br := newBroker("t", chargedFutures(t))
	act := br.addAccount("a", usd(100000))
	hold(act, "MESH2024", long, qty(18), "5000")
	b := closingAt("MESH2024", "4093.50")
	act.mark(b)

	require.NoError(t, br.enforceMargin(context.Background(), frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}}, act))

	assert.Empty(t, act.positions)
	require.Len(t, act.trades, 1)
	assert.Equal(t, dollars("11.16"), act.trades[0].fees)
	assert.Equal(t, dollars("18403.84"), act.balance)
}

// feeMarkets is testMarkets with a fee per unit per side on EURUSD: orders for a
// future are refused, so a currency pair exercises entry fills.
func feeMarkets(fee string) *catalog {
	c := testMarkets()
	f := num.MustParsePrice(fee)
	c.byKey["EURUSD"].rules.fee = &f
	return c
}

// feeOpen is a EURUSD long of units at 1.10000, ready to fill.
func feeOpen(units int64) *order {
	o := openOrderAt("EURUSD", long, eurusd1_10)
	o.units, o.fillPrice = qty(units), eurusd1_10
	return o
}

func feeClose(p num.Price) *order {
	return &order{Time: testStart, instrument: "EURUSD", action: close, fillPrice: p}
}

func TestAccount_ApplyFill_AnOpenAndItsCloseAreEachChargedOnce(t *testing.T) {
	for name, stopless := range map[string]bool{"with a stop": false, "stopless": true} {
		t.Run(name, func(t *testing.T) {
			act := newAccount("a", usd(10000), feeMarkets("0.001"))
			o := feeOpen(10000)
			if stopless {
				o.stopLoss, o.quantity = num.Price{}, qty(10000)
			}

			require.NoError(t, fillOn(act, o))

			assert.Equal(t, usd(10), o.fee)
			assert.Equal(t, usd(10), act.positions["EURUSD"].entryFee)
			assert.Equal(t, usd(9990), act.balance)

			c := feeClose(px(111000))
			require.NoError(t, fillOn(act, c))

			assert.Equal(t, usd(10), c.fee)
			assert.Equal(t, usd(100), act.trades[0].pnl, "gross")
			assert.Equal(t, usd(20), act.trades[0].fees)
			assert.Equal(t, usd(10080), act.balance)
		})
	}
}

// stopExitWithFees opens a EURUSD long through a broker, in a market with a fee,
// and stops it out, journaling to j when it is not nil.
func stopExitWithFees(t *testing.T, j *journal) *account {
	t.Helper()
	captureLogs(t)
	br := newBroker("t", feeMarkets("0.001"))
	act := br.addAccount("a", usd(10000))
	o := openOrderAt("EURUSD", long, eurusd1_10)
	o.accountID, o.journal = "a", j
	require.NoError(t, br.submit(context.Background(), o))
	require.NoError(t, br.onBar(context.Background(), fillBar(1, 110000)))
	require.NoError(t, br.onBar(context.Background(), daily(marketdata.Bar{Instrument: "EURUSD", Time: testStart.AddDate(0, 0, 2),
		Mid: marketdata.OHLC{Open: px(109500), High: px(109500), Low: px(108000), Close: px(108500)}})))
	return act
}

func TestBroker_AStopExitIsCharged(t *testing.T) {
	act := stopExitWithFees(t, nil)

	require.Len(t, act.trades, 1)
	assert.Equal(t, reasonStopLoss, act.trades[0].reason)
	assert.Equal(t, usdText("-99.99"), act.trades[0].pnl)
	assert.Equal(t, usdText("18.18"), act.trades[0].fees, "9,090 units, both sides")
	assert.Equal(t, usdText("9881.83"), act.balance)
}

func TestAccount_ApplyFill_ARefusedFillIsNotCharged(t *testing.T) {
	outside := feeOpen(10000)
	outside.priceBound, outside.fillPrice = eurusd1_10, px(110001)
	for name, tc := range map[string]struct {
		balance money
		o       *order
		want    error
	}{
		"insufficient margin":    {usd(100), feeOpen(10000), errInsufficientMargin},
		"past the price bound":   {usd(10000), outside, errPriceBound},
		"a close of no position": {usd(10000), feeClose(eurusd1_10), errNoPosition},
	} {
		t.Run(name, func(t *testing.T) {
			act := newAccount("a", tc.balance, feeMarkets("0.001"))

			require.ErrorIs(t, fillOn(act, tc.o), tc.want)

			assert.Equal(t, tc.balance, act.balance)
			assert.Equal(t, money{}, tc.o.fee)
			assert.Empty(t, act.positions)
		})
	}
}

func TestAccount_Size_AFeeChangesNoSize(t *testing.T) {
	captureLogs(t)
	without := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(without, noOthers()))
	with := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), feeMarkets("0.001")).size(with, noOthers()))

	assert.Equal(t, without.units, with.units)
	assert.Equal(t, without.risk, with.risk)
}

// bufferedFutures is ESH2024 and MESH2024 with a 1.00-point entry buffer: the
// example of ADR-105, not an approved value.
func bufferedFutures(t *testing.T) *catalog {
	t.Helper()
	es := rawFuture("ESH2024", "ES", 2024, time.March)
	mes := rawFuture("MESH2024", "MES", 2024, time.March)
	buffer := num.MustParsePrice("1")
	es.rules.entryBuffer, mes.rules.entryBuffer = &buffer, &buffer
	c, err := newCatalog(es.config(t), mes.config(t))
	require.NoError(t, err)
	return c
}

// futuresOpen is a market open of key at 5000.
func futuresOpen(key string, d direction, stop string) *order {
	return &order{Time: testStart, accountID: "a", instrument: key, direction: d, action: open,
		orderType: marketOrder, price: num.MustParsePrice("5000"), stopLoss: num.MustParsePrice(stop)}
}

// sizeFuture sizes o with sizeOpen itself: act.size refuses a future.
func sizeFuture(act *account, o *order, reserved reservation) error {
	return act.sizeOpen(o, act.market(o.instrument), reserved)
}

// ADR-105's sizing and admission table.
func TestAccount_SizeOpen_FuturesApplyTheMultiplier(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		equity                   int64
		key                      string
		contracts                int64 // 0: rejected
		planned, atBound, margin int64
	}{
		{100000, "ESH2024", 1, 500, 550, 25000},
		{100000, "MESH2024", 18, 900, 990, 45000},
		{10000, "ESH2024", 0, 0, 0, 0},
		{10000, "MESH2024", 1, 50, 55, 2500},
	} {
		for d, stop := range map[direction]string{long: "4990", short: "5010"} {
			t.Run(fmt.Sprintf("%d/%s/%s", tc.equity, tc.key, d), func(t *testing.T) {
				act := newAccount("a", usd(tc.equity), bufferedFutures(t))
				o := futuresOpen(tc.key, d, stop)

				err := sizeFuture(act, o, noOthers())

				if tc.contracts == 0 {
					require.ErrorIs(t, err, errOrderTooSmall)
					assert.True(t, isRejection(err))
					assert.Equal(t, stateRejected, o.state)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, qty(tc.contracts), o.units)
				assert.Equal(t, usd(tc.planned), o.risk.planned)
				assert.Equal(t, usd(tc.atBound), o.risk.atBound)
				assert.Equal(t, usd(tc.margin), must1(act.markets.marginFor(tc.key, o.units, o.price, usdCurrency)))
			})
		}
	}
}

func TestAccount_TargetUnits_FuturesApplyTheMultiplier(t *testing.T) {
	act := newAccount("a", usd(100000), bufferedFutures(t))
	o := futuresOpen("ESH2024", long, "4990")
	target := func() num.Quantity {
		q, err := act.targetUnits(o, act.market(o.instrument), usd(100000),
			num.MustParsePrice("1"), num.MustParsePrice("5001"), true)
		require.NoError(t, err)
		return q
	}

	assert.Equal(t, num.MustParseQuantity("1.81818182"), target(), "1000 / (11 x 50)")

	fraction := num.MustParseRate("3")
	act.equityFraction = &fraction
	assert.Equal(t, num.MustParseQuantity("1.19976005"), target(), "300000 / (5001 x 50)")
}

func TestAccount_SizeOpen_EachFuturesLimitAppliesTheMultiplier(t *testing.T) {
	captureLogs(t)
	risk := noOthers()
	risk.risk = usd(2500)
	for _, tc := range []struct {
		name      string
		key, stop string
		setup     func(*account)
		reserved  reservation
		contracts int64
		wantErr   error
		binding   string
	}{
		{"order leverage, ES", "ESH2024", "4999", nil, noOthers(), 1, nil, "order_leverage"},
		{"order leverage, MES", "MESH2024", "4999", nil, noOthers(), 19, nil, "order_leverage"},
		{"gross leverage", "ESH2024", "4990", nil, pendingNotional(usd(800000)), 0, errLeverageCap, "gross_leverage"},
		{"order notional", "ESH2024", "4990", func(a *account) { a.maxOrderNotional = usd(100000) },
			noOthers(), 0, errOrderTooSmall, "notional"},
		{"margin", "ESH2024", "4990", nil, reserving(usd(80000)), 0, errInsufficientMargin, "margin"},
		{"aggregate risk, ES", "ESH2024", "4990", nil, risk, 0, errRiskLimit, "aggregate_risk"},
		{"aggregate risk, MES", "MESH2024", "4990", nil, risk, 9, nil, "aggregate_risk"},
		{"equity fraction, ES", "ESH2024", "4990", equityFractionOfThree, noOthers(), 1, nil, "equity_fraction"},
		{"equity fraction, MES", "MESH2024", "4990", equityFractionOfThree, noOthers(), 11, nil, "equity_fraction"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := newAccount("a", usd(100000), bufferedFutures(t))
			if tc.setup != nil {
				tc.setup(act)
			}
			o := futuresOpen(tc.key, long, tc.stop)

			err := sizeFuture(act, o, tc.reserved)

			assert.Equal(t, tc.binding, o.risk.bindingLimit)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.True(t, o.units.IsZero())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, qty(tc.contracts), o.units)
		})
	}
}

func equityFractionOfThree(a *account) {
	fraction := num.MustParseRate("3")
	a.equityFraction, a.riskUncapped = &fraction, true
}

func TestAccount_SizeOpen_AFutureWithNoBuffer(t *testing.T) {
	captureLogs(t)
	for _, typ := range []orderType{marketOrder, stopOrder} {
		o := futuresOpen("ESH2024", long, "4990")
		o.orderType = typ

		err := sizeFuture(newAccount("a", usd(100000), futuresMarkets(t)), o, noOthers())

		require.ErrorIs(t, err, errNoEntryBuffer, typ.String())
		assert.True(t, isRejection(err))
		assert.True(t, o.units.IsZero())
	}

	o := futuresOpen("ESH2024", long, "4990")
	o.orderType = limitOrder

	require.NoError(t, sizeFuture(newAccount("a", usd(100000), futuresMarkets(t)), o, noOthers()))

	assert.Equal(t, qty(2), o.units)
	assert.Equal(t, o.price, o.priceBound)
}

// sizedES is an account on $100,000 and its order for one ES at 5000.
func sizedES(t *testing.T, d direction, stop string) (*account, *order) {
	t.Helper()
	act := newAccount("a", usd(100000), bufferedFutures(t))
	o := futuresOpen("ESH2024", d, stop)
	require.NoError(t, sizeFuture(act, o, noOthers()))
	require.Equal(t, qty(1), o.units)
	return act, o
}

// The fill rechecks are tested below applyFill's guard, which refuses a future.
func TestAccount_CheckOpenFill_FuturesApplyTheMultiplier(t *testing.T) {
	captureLogs(t)
	atRisk := func(n int64) reservation {
		r := noOthers()
		r.risk = usd(n)
		return r
	}
	for _, tc := range []struct {
		name    string
		setup   func(*account)
		others  reservation
		wantErr error
	}{
		{"at the bound", nil, noOthers(), nil},
		{"margin", func(a *account) { a.balance = usd(25000); aboutAnotherLimit(a) }, noOthers(), errInsufficientMargin},
		{"order notional", func(a *account) { a.maxOrderNotional = usd(250000) }, noOthers(), errOrderTooLarge},
		{"exactly at the gross cap", nil, pendingNotional(usd(749950)), nil},
		{"over the gross cap", nil, pendingNotional(usd(749951)), errLeverageCap},
		{"exactly at the aggregate limit", nil, atRisk(2450), nil},
		{"over the aggregate limit", nil, atRisk(2451), errRiskLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act, o := sizedES(t, long, "4990")
			if tc.setup != nil {
				tc.setup(act)
			}

			atFill, rate, err := act.checkOpenFill(o, act.market(o.instrument), num.MustParsePrice("5001"), tc.others)

			assert.Empty(t, act.positions)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.True(t, isRejection(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, usd(550), atFill)
			assert.True(t, rate.IsZero(), "no conversion")
		})
	}

	t.Run("a short at the bound", func(t *testing.T) {
		act, o := sizedES(t, short, "5010")

		atFill, _, err := act.checkOpenFill(o, act.market(o.instrument), num.MustParsePrice("4999"), noOthers())

		require.NoError(t, err)
		assert.Equal(t, usd(550), atFill)
	})

	t.Run("past the bound", func(t *testing.T) {
		act, o := sizedES(t, long, "4990")

		err := act.applyFill(o, num.MustParsePrice("5001.25"), testStart, noOthers())

		require.ErrorIs(t, err, errPriceBound)
		assert.Empty(t, act.positions)
	})
}

func TestAccount_ApplyFill_AFutureExcessLossAppliesTheMultiplier(t *testing.T) {
	for _, tc := range []struct {
		exit   string
		excess money // unset for none
	}{
		{"4990", money{}},
		{"4988", usd(100)},
	} {
		t.Run(tc.exit, func(t *testing.T) {
			act := newAccount("a", usd(100000), futuresMarkets(t))
			hold(act, "ESH2024", long, qty(1), "5000").plannedRisk = usd(500)
			o := &order{instrument: "ESH2024", action: close, fillPrice: num.MustParsePrice(tc.exit)}

			require.NoError(t, fillOn(act, o))

			assert.Equal(t, tc.excess, o.risk.excess)
		})
	}
}

func TestAccount_Mark_ValuesThePositionAtTheBarClose(t *testing.T) {
	act := newAccount("a", usd(1000), testMarkets())
	pos := &position{instrument: "EURUSD", direction: long, units: qty(1), entryPrice: px(110000), markPrice: px(110000)}
	act.positions["EURUSD"] = pos

	act.mark(fillBar(1, 111500)) // closes at 111600
	assert.Equal(t, px(111600), pos.markPrice)

	other := fillBar(2, 90000)
	other.Instrument = "GBPUSD"
	act.mark(other)
	assert.Equal(t, px(111600), pos.markPrice, "another instrument's bar does not move the mark")

	act.mark(marketdata.Bar{Instrument: "AUDUSD"}) // no position: nothing to value
}

func TestAccount_ApplyFill_OpenIsMarkedAtTheFillPrice(t *testing.T) {
	act := newAccount("a", usd(1000), testMarkets())
	aboutAnotherLimit(act) // an open with no stop

	require.NoError(t, fillOn(act, &order{instrument: "EURUSD", direction: short, action: open, units: qty(5), fillPrice: px(110000)}))

	assert.Equal(t, px(110000), act.positions["EURUSD"].markPrice)
	assert.True(t, must1(act.unrealizedPnL()).IsZero(), "no profit or loss the moment it opens")
}

func TestPosition_RealizedPnL(t *testing.T) {
	// pnl = units * (exit - entry), sign flipped for shorts: exact, with no
	// rounding at all. A price point is 0.00001, so 1 unit moving 1 point is
	// $0.00001. Cents appear only when it is printed (ADR-086).
	tests := []struct {
		name  string
		dir   direction
		units int64
		exit  price
		want  string
		cents int64 // as printed: floored toward negative infinity
	}{
		{"long win", long, 10000, px(111000), "100", 10000},
		{"long loss", long, 10000, px(109000), "-100", -10000},
		{"short win", short, 10000, px(109000), "100", 10000},
		{"short loss", short, 10000, px(111000), "-100", -10000},
		{"flat", long, 10000, px(110000), "0", 0},
		{"pennies are kept", long, 15, px(111000), "0.15", 15},
		{"penny loss", long, 15, px(109000), "-0.15", -15},
		{"a win under a cent is kept exactly", long, 1, px(110001), "0.00001", 0},
		{"a loss under a cent is kept exactly and prints away from zero", long, 1, px(109999), "-0.00001", -1},
		{"a short win under a cent", short, 1, px(109999), "0.00001", 0},
		{"a short loss under a cent", short, 1, px(110001), "-0.00001", -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &position{instrument: "EURUSD", direction: tt.dir, units: qty(tt.units), entryPrice: px(110000)}

			got, err := p.pnlAt(tt.exit, usdCurrency)

			require.NoError(t, err)
			assert.Equal(t, num.MustParseMoney(tt.want, usdCurrency), got)
			assert.Equal(t, cents(tt.cents), presentFloor(got))
		})
	}
}
func TestAccount_ApplyFill_CloseRealizesPnLIntoTheBalanceAndRemovesThePosition(t *testing.T) {
	tests := []struct {
		name string
		dir  direction
		exit price
		want money
	}{
		{"long win", long, px(111000), usd(10100)},
		{"long loss", long, px(109000), usd(9900)},
		{"short win", short, px(109000), usd(10100)},
		{"short loss", short, px(111000), usd(9900)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			act := newAccount("a", usd(10000), testMarkets())
			act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: tt.dir, units: qty(10000), entryPrice: px(110000)}
			cl := &order{instrument: "EURUSD", action: close, fillPrice: tt.exit}

			require.NoError(t, fillOn(act, cl))

			assert.Equal(t, tt.want, act.balance)
			assert.Equal(t, qty(10000), cl.units, "the order records what was closed")
			assert.Empty(t, act.positions)
		})
	}
}

func TestAccount_ApplyFill_AStopCloseOnlyClosesThePositionItWasBoundTo(t *testing.T) {
	act := newAccount("a", usd(10000), testMarkets())
	act.positions["EURUSD"] = &position{instrument: "EURUSD", direction: long, units: qty(10000), entryPrice: px(110000), openOrder: "sim-4"}
	cl := &order{id: "sim-3", instrument: "EURUSD", action: close, orderType: stopOrder, boundOpen: "sim-1", fillPrice: px(109000)}

	err := fillOn(act, cl)

	require.ErrorIs(t, err, errNoPosition)
	assert.True(t, isRejection(err))
	assert.Equal(t, usd(10000), act.balance)
	assert.Len(t, act.positions, 1)
}

func TestAccount_ApplyFill_OpenAndRejectedCloseLeaveTheBalanceAlone(t *testing.T) {
	act := newAccount("a", usd(10000), testMarkets())
	aboutAnotherLimit(act) // an open with no stop

	require.NoError(t, fillOn(act, &order{instrument: "EURUSD", direction: long, action: open, units: qty(5), fillPrice: px(110000)}))
	require.ErrorIs(t, fillOn(act, &order{instrument: "GBPUSD", action: close, fillPrice: px(110000)}), errNoPosition)

	assert.Equal(t, usd(10000), act.balance)
}

// A fill is all or nothing: whatever the reason it fails, the balance, the
// positions and the order's units are exactly as they were.
func TestAccount_ApplyFill_FailureChangesNothing(t *testing.T) {
	existing := func() *position {
		return &position{instrument: "EURUSD", direction: long, units: qty(10), entryPrice: px(110000), markPrice: px(110000)}
	}
	tests := []struct {
		name    string
		balance money
		pos     *position // existing EURUSD position, nil for none
		o       *order
		wantErr error
	}{
		{"open over a position", usd(10), existing(),
			&order{instrument: "EURUSD", direction: short, action: open, units: qty(5), fillPrice: px(111000)}, errPositionExists},
		{"close with no position", usd(10), nil,
			&order{instrument: "EURUSD", action: close, fillPrice: px(111000)}, errNoPosition},
		{"unsupported action", usd(10), existing(),
			&order{instrument: "EURUSD", action: reduce, fillPrice: px(111000)}, errUnsupportedAction},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAccount("a", tt.balance, testMarkets())
			var before position
			if tt.pos != nil {
				a.positions["EURUSD"] = tt.pos
				before = *tt.pos
			}
			unitsBefore := tt.o.units

			require.ErrorIs(t, fillOn(a, tt.o), tt.wantErr)

			assert.Equal(t, tt.balance, a.balance)
			assert.Equal(t, unitsBefore, tt.o.units)
			if tt.pos == nil {
				assert.Empty(t, a.positions)
				return
			}
			require.Contains(t, a.positions, "EURUSD")
			assert.Same(t, tt.pos, a.positions["EURUSD"])
			assert.Equal(t, before, *a.positions["EURUSD"])
		})
	}
}

func TestAccount_ApplyFill_OpenChecksMarginAtTheFillPrice(t *testing.T) {
	// 10000 units at 1.10000: margin 10000 * 1.1 * 2% = $220.
	fill := func() *order {
		return &order{instrument: "EURUSD", direction: long, action: open, units: qty(10000), fillPrice: px(110000)}
	}
	t.Run("exactly enough margin fills", func(t *testing.T) {
		a := newAccount("a", usd(220), testMarkets())
		aboutAnotherLimit(a)
		require.NoError(t, fillOn(a, fill()))
		assert.Contains(t, a.positions, "EURUSD")
	})
	t.Run("one cent short is rejected and changes nothing", func(t *testing.T) {
		a := newAccount("a", msub(usd(220), cents(1)), testMarkets())
		aboutAnotherLimit(a)
		err := fillOn(a, fill())
		require.ErrorIs(t, err, errInsufficientMargin)
		assert.True(t, isRejection(err))
		assert.Empty(t, a.positions)
		assert.Equal(t, msub(usd(220), cents(1)), a.balance)
	})
	t.Run("a higher fill price needs more margin", func(t *testing.T) {
		a := newAccount("a", usd(220), testMarkets())
		aboutAnotherLimit(a)
		o := fill()
		o.fillPrice = px(111000) // $222.00
		require.ErrorIs(t, fillOn(a, o), errInsufficientMargin)
	})
}

func TestApplyFill_CloseRecordsTheTrade(t *testing.T) {
	entered, exited := testStart, testStart.AddDate(0, 0, 7)
	for name, tc := range map[string]struct {
		direction direction
		exit      price
		reason    orderReason
		pnl       string // exact
		printed   int64  // floored to cents
	}{
		"long profit":    {long, px(110364), reasonStrategy, "32.76364", 3276},
		"long loss":      {long, px(109999), reasonStopLoss, "-0.09001", -10},
		"short profit":   {short, px(109999), reasonStrategy, "0.09001", 9},
		"short loss":     {short, px(110001), reasonStopLoss, "-0.09001", -10},
		"margin closing": {long, px(110000), reasonMarginCloseout, "0", 0}, // break-even is still a trade
	} {
		t.Run(name, func(t *testing.T) {
			units := qty(9001)
			a := newAccount("a", usd(1000), testMarkets())
			a.positions["EURUSD"] = &position{instrument: "EURUSD", direction: tc.direction, units: units,
				entryPrice: px(110000), entryTime: entered, markPrice: px(110000)}
			o := &order{instrument: "EURUSD", action: close, reason: tc.reason, fillPrice: tc.exit, Time: exited}

			require.NoError(t, fillOn(a, o))

			pnl := num.MustParseMoney(tc.pnl, usdCurrency)
			assert.Equal(t, []trade{{instrument: "EURUSD", direction: tc.direction, units: units,
				entryPrice: px(110000), entryTime: entered, exitPrice: tc.exit, exitTime: exited,
				reason: tc.reason, pnl: pnl}}, a.trades)
			assert.Equal(t, cents(tc.printed), presentFloor(pnl))
			assert.Equal(t, madd(usd(1000), pnl), a.balance)
		})
	}
}
func TestApplyFill_OpenRecordsItsEntryTimeAndNoTrade(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())
	aboutAnotherLimit(a) // an open with no stop
	o := &order{instrument: "EURUSD", action: open, direction: long, units: qty(100), fillPrice: px(110000), Time: testStart}

	require.NoError(t, fillOn(a, o))

	assert.Equal(t, testStart, a.positions["EURUSD"].entryTime)
	assert.Empty(t, a.trades, "an open position is not a trade yet")
}

func TestApplyFill_FailedCloseRecordsNoTrade(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())
	require.ErrorIs(t, fillOn(a, &order{instrument: "EURUSD", action: close, fillPrice: px(110000)}), errNoPosition)
	assert.Empty(t, a.trades)
}

// The notional limit is also checked at the price a resting order fills at: a
// gap can make an order that fit at its reference price too large. It is
// rejected, never resized.
func TestAccount_ApplyFill_OpenChecksTheNotionalLimitAtTheFillPrice(t *testing.T) {
	fill := func(p price) *order {
		return &order{instrument: "EURUSD", direction: long, action: open, units: qty(50_000_000), fillPrice: p}
	}

	t.Run("at the limit fills", func(t *testing.T) {
		a := newAccount("a", usd(2_000_000), testMarkets())
		aboutAnotherLimit(a)
		require.NoError(t, fillOn(a, fill(px(100000)))) // 50,000,000 x 1.00000 = $50M
		assert.Contains(t, a.positions, "EURUSD")
	})
	t.Run("a gap above it is rejected and changes nothing", func(t *testing.T) {
		a := newAccount("a", usd(2_000_000), testMarkets()) // the $1.1M margin at 1.10 is covered
		aboutAnotherLimit(a)
		o := fill(px(110000)) // 50,000,000 x 1.10000 = $55M

		err := fillOn(a, o)

		require.ErrorIs(t, err, errOrderTooLarge)
		assert.True(t, isRejection(err))
		assert.Empty(t, a.positions)
		assert.Equal(t, qty(50_000_000), o.units, "never resized")
	})
}

func TestNewAccount_BalanceWithNoCurrencyIsAnErrorNotAPanic(t *testing.T) {
	var a *account
	require.NotPanics(t, func() { a = newAccount("a", num.Money{}, testMarkets()) })

	_, err := a.equity()
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	_, err = a.unrealizedPnL()
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	_, err = a.usedMargin()
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	_, err = a.marginAvailable()
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	_, err = newResult("s", 0, &trader{broker: newBroker("t", testMarkets()), account: a})
	require.ErrorIs(t, err, num.ErrMissingCurrency)

	br := newBroker("t", testMarkets())
	act := br.addAccount("a", num.Money{})
	_, err = br.reserved(act, nil)
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	o := openOrderAt("EURUSD", long, eurusd1_10)
	o.accountID = "a"
	err = br.submit(context.Background(), o)
	require.ErrorIs(t, err, num.ErrMissingCurrency)
	assert.False(t, isRejection(err))
}

// When every computed limit is more units than a Quantity holds, a representable
// instrument maximum still sizes the order.
func TestAccount_Size_Open_InstrumentMaximumSizesWhenEveryOtherLimitOverflows(t *testing.T) {
	cat := testMarkets()
	captureLogs(t)
	inst := testInstrument("TESTMAXU")
	inst.maxUnits = qty(100_000)
	cat = withMarket(t, cat, inst)
	a := newAccount("a", usd(1_000_000_000), cat)
	o := openOrderAt("TESTMAXU", long, px(2))
	o.stopLoss = px(1)

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(100_000), o.units)
}

// The #743 boundary table: on 10,000 at 1.10000, a stop from 2% to 0.2% away is
// sized by the risk limit and plans to lose at most 100 at the stop price. From
// 0.2% the 5x per-order leverage cap (50,000 of notional, 45,454 units) binds
// instead of the margin's 50x, and the plan is smaller (#747): at 0.2% the two
// are equal and risk is named first.
func TestAccount_Size_Open_PlannedLossAcrossStopDistances(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name         string
		stop         int64 // points below 1.10000
		units        int64
		plannedCents int64 // units x distance, rounded down
		limit        string
	}{
		{"2%", 2200, 4545, 9999, "risk"},
		{"1%", 1100, 9090, 9999, "risk"},
		{"0.5%", 550, 18181, 9999, "risk"},
		{"0.2%", 220, 45454, 9999, "risk"},
		{"0.1%, the leverage cap binds", 110, 45454, 4999, "order_leverage"},
		{"0.01%", 11, 45454, 499, "order_leverage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := openOrderAt("EURUSD", long, eurusd1_10)
			o.stopLoss = px(110000 - tc.stop)

			require.NoError(t, newAccount("a", usd(10000), testMarkets()).size(o, reserving(cents(0))))

			assert.Equal(t, qty(tc.units), o.units)
			assert.Equal(t, tc.limit, o.risk.bindingLimit)
			planned := tc.units * tc.stop // thousandths of a cent: a point on one unit
			assert.Equal(t, tc.plannedCents, planned/1000)
			assert.LessOrEqual(t, planned, int64(100*100_000), "at most 1% of equity")
			assert.LessOrEqual(t, tc.units*110000*2/100, int64(10000*100_000), "margin within equity")
		})
	}
}

// usdText is an exact amount of USD from its decimal text.
func usdText(s string) num.Money { return num.MustParseMoney(s, usdCurrency) }

func TestAccount_Size_Open_RecordsTheBindingLimitAndPlannedRisk(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name     string
		balance  money
		dir      direction
		stop     int64
		maxUnits int64 // 0: no instrument maximum
		notional string
		pending  string // notional of the account's other pending opens
		uncapped bool   // no leverage caps, so the margin can bind
		limit    string
		units    int64
		planned  string
	}{
		{name: "risk", balance: usd(10000), dir: long, stop: 109450, limit: "risk", units: 18181, planned: "99.9955"},
		{name: "risk, short", balance: usd(10000), dir: short, stop: 110550, limit: "risk", units: 18181, planned: "99.9955"},
		{name: "margin", balance: usd(10000), dir: long, stop: 109989, uncapped: true, limit: "margin", units: 454545, planned: "49.99995"},
		// 5 x 10,000 / 1.1 is 45,454.5 units.
		{name: "order leverage", balance: usd(10000), dir: long, stop: 109989, limit: "order_leverage", units: 45454, planned: "4.99994"},
		{name: "order leverage, short", balance: usd(10000), dir: short, stop: 110011, limit: "order_leverage", units: 45454, planned: "4.99994"},
		// 10 x 10,000 less 80,000 pending leaves 20,000: 18,181.8 units.
		{name: "gross leverage", balance: usd(10000), dir: long, stop: 109989, pending: "80000", limit: "gross_leverage", units: 18181, planned: "1.99991"},
		{name: "notional", balance: usd(10000), dir: long, stop: 108900, notional: "5500", limit: "notional", units: 5000, planned: "55"},
		{name: "instrument", balance: usd(10000), dir: long, stop: 108900, maxUnits: 100, limit: "instrument", units: 100, planned: "1.1"},
		// 110 / 0.011 is exactly 10,000 units: equal to the instrument maximum.
		{name: "a tie names the instrument first", balance: usd(11000), dir: long, stop: 108900, maxUnits: 10000, limit: "instrument", units: 10000, planned: "110"},
		// 110 / 0.011 and 11,000 / 1.1 are both 10,000 units.
		{name: "a tie names risk before notional", balance: usd(11000), dir: long, stop: 108900, notional: "11000", limit: "risk", units: 10000, planned: "110"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testInstrument("EURUSD")
			if tc.maxUnits != 0 {
				m.maxUnits = qty(tc.maxUnits)
			}
			a := newAccount("a", tc.balance, withMarket(t, testMarkets(), m))
			a.leverageUncapped = tc.uncapped
			if tc.notional != "" {
				a.maxOrderNotional = usdText(tc.notional)
			}
			r := reserving(cents(0))
			if tc.pending != "" {
				r.notional = usdText(tc.pending)
			}
			o := openOrderAt("EURUSD", tc.dir, eurusd1_10)
			o.stopLoss = px(tc.stop)

			require.NoError(t, a.size(o, r))

			assert.Equal(t, qty(tc.units), o.units)
			assert.Equal(t, orderRisk{bindingLimit: tc.limit, planned: usdText(tc.planned)}, o.risk,
				"planned risk is of the rounded units, and nothing else is known yet")
		})
	}
}

func TestAccount_Size_RecordsNoPlannedRiskWithoutASize(t *testing.T) {
	captureLogs(t)
	t.Run("below the minimum names the limit", func(t *testing.T) {
		a := newAccount("a", num.MustParseMoney("0.001", usdCurrency), testMarkets())
		o := openOrderAt("EURUSD", long, eurusd1_10)

		require.ErrorIs(t, a.size(o, reserving(cents(0))), errOrderTooSmall)

		assert.Equal(t, orderRisk{bindingLimit: "risk"}, o.risk)
	})
	t.Run("no margin left names margin", func(t *testing.T) {
		a := newAccount("a", usd(100), testMarkets())
		o := openOrderAt("EURUSD", long, eurusd1_10)

		require.ErrorIs(t, a.size(o, reserving(usd(100))), errInsufficientMargin)

		assert.Equal(t, orderRisk{bindingLimit: "margin"}, o.risk)
	})
	t.Run("a close", func(t *testing.T) {
		a := newAccount("a", usd(100), testMarkets())
		o := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}

		require.NoError(t, a.size(o, reserving(cents(0))))

		assert.Equal(t, orderRisk{}, o.risk)
	})
}

func TestRiskToStop(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dir         direction
		entry, stop int64
		want        string
	}{
		{"long above its stop", long, 110000, 109450, "55"},
		{"long at its stop", long, 109450, 109450, "0"},
		{"long beyond its stop", long, 109400, 109450, "0"},
		{"short below its stop", short, 110000, 110550, "55"},
		{"short at its stop", short, 110550, 110550, "0"},
		{"short beyond its stop", short, 110600, 110550, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := riskToStop(tc.dir, qty(10000), px(tc.entry), px(tc.stop), usdCurrency)

			require.NoError(t, err)
			assert.Equal(t, usdText(tc.want), got, "known, even when zero")
		})
	}
	t.Run("an amount too large is an error", func(t *testing.T) {
		_, err := riskToStop(long, qty(90_000_000_000), maxPrice, px(0), usdCurrency)
		assert.ErrorIs(t, err, num.ErrOverflow)
	})
	t.Run("no currency is an error", func(t *testing.T) {
		for _, entry := range []int64{110000, 109000} { // with distance left, and with none
			_, err := riskToStop(long, qty(1), px(entry), px(109450), num.Currency{})
			assert.ErrorIs(t, err, num.ErrMissingCurrency)
		}
	})
}

func TestExcessLoss(t *testing.T) {
	planned := usdText("100")
	for _, tc := range []struct {
		name         string
		pnl, planned money
		want         money
	}{
		{"a profit", usdText("250"), planned, money{}},
		{"flat", usdText("0"), planned, money{}},
		{"less than planned", usdText("-99.99999999"), planned, money{}},
		{"exactly as planned", usdText("-100"), planned, money{}},
		{"the smallest amount more", usdText("-100.00000001"), planned, usdText("0.00000001")},
		{"twice as planned", usdText("-200"), planned, usdText("100")},
		{"planned nothing, lost something", usdText("-1"), usdText("0"), usdText("1")},
		{"nothing planned is not zero planned", usdText("-1"), money{}, money{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := excessLoss(tc.pnl, tc.planned)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("another currency is an error", func(t *testing.T) {
		_, err := excessLoss(usdText("-1"), num.MustParseMoney("1", num.MustParseCurrency("EUR")))
		assert.ErrorIs(t, err, num.ErrCurrencyMismatch)
	})
	t.Run("a pnl with no currency is an error", func(t *testing.T) {
		_, err := excessLoss(money{}, planned)
		assert.ErrorIs(t, err, num.ErrMissingCurrency)
	})
}

func TestAccount_ApplyFill_RecordsRiskAndExcessLoss(t *testing.T) {
	captureLogs(t)
	opening := func() *order {
		o := openOrderAt("EURUSD", long, eurusd1_10)
		o.id, o.units, o.stopLoss = "t-1", qty(10000), px(109450)
		o.risk.planned = usdText("55")
		return o
	}
	closing := func() *order { return &order{instrument: "EURUSD", action: close} }

	t.Run("the open's risk at fill, and the close's excess against the plan", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		o, c := opening(), closing()
		require.NoError(t, a.applyFill(o, px(110100), testStart, noOthers()))
		assert.Equal(t, usdText("65"), o.risk.atFill)
		assert.Equal(t, "t-1", a.positions["EURUSD"].openOrder)
		assert.Equal(t, usdText("55"), a.positions["EURUSD"].plannedRisk)

		require.NoError(t, a.applyFill(c, px(109450), testStart.Add(time.Hour), noOthers()))

		assert.Equal(t, orderRisk{openOrder: "t-1", excess: usdText("10")}, c.risk)
		assert.Equal(t, usdText("9935"), a.balance, "the loss itself is unchanged")
	})
	t.Run("an open without a stop or a plan records neither, and its close no excess", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		aboutAnotherLimit(a) // with the aggregate limit, an open with no stop is refused
		o := &order{id: "t-2", instrument: "EURUSD", action: open, direction: long, units: qty(10000)}
		c := closing()
		require.NoError(t, a.applyFill(o, px(110000), testStart, noOthers()))
		require.NoError(t, a.applyFill(c, px(100000), testStart, noOthers()))

		assert.Equal(t, orderRisk{}, o.risk)
		assert.Equal(t, orderRisk{openOrder: "t-2"}, c.risk)
	})
	t.Run("a refused open records no risk at fill", func(t *testing.T) {
		a := newAccount("a", usd(1), testMarkets())
		o := opening()

		require.ErrorIs(t, a.applyFill(o, px(110000), testStart, noOthers()), errInsufficientMargin)

		assert.Equal(t, money{}, o.risk.atFill)
	})
	t.Run("a risk at fill that cannot be worked out changes nothing", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		o := opening()
		o.stopLoss = num.MustParsePrice("90000000000") // a long's stop above the fill leaves no distance
		o.direction = short                            // for a short it is an enormous one

		require.ErrorIs(t, a.applyFill(o, px(110000), testStart, noOthers()), num.ErrOverflow)

		assert.Empty(t, a.positions)
	})
	t.Run("an excess that cannot be worked out changes nothing", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		require.NoError(t, a.applyFill(opening(), px(110000), testStart, noOthers()))
		a.positions["EURUSD"].plannedRisk = num.MustParseMoney("1", num.MustParseCurrency("EUR"))
		c := closing()

		require.ErrorIs(t, a.applyFill(c, px(109000), testStart, noOthers()), num.ErrCurrencyMismatch)

		assert.Contains(t, a.positions, "EURUSD")
		assert.Equal(t, usd(10000), a.balance)
		assert.Empty(t, a.trades)
		assert.Equal(t, orderRisk{}, c.risk)
	})
}

// A market or stop entry of a market with no buffer is refused before sizing; a
// limit entry needs none.
func TestAccount_Size_AnUnsetEntryBufferRefusesMarketAndStopEntries(t *testing.T) {
	captureLogs(t)
	unset := func() *catalog {
		c := boundedMarkets()
		c.byKey["GBPUSD"].rules.entryBuffer = nil
		return c
	}
	for _, typ := range []orderType{marketOrder, stopOrder} {
		act := newAccount("a", usd(10000), unset())
		o := openOrderAt("GBPUSD", long, eurusd1_10)
		o.orderType = typ

		err := act.size(o, reserving(cents(0)))

		require.ErrorIs(t, err, errNoEntryBuffer, typ.String())
		assert.True(t, isRejection(err))
		assert.Equal(t, stateRejected, o.state)
		assert.True(t, o.units.IsZero())
		assert.Empty(t, o.risk.bindingLimit, "refused before sizing")
	}
	act := newAccount("a", usd(10000), unset())
	o := openOrderAt("GBPUSD", long, eurusd1_10)
	o.orderType = limitOrder

	require.NoError(t, act.size(o, reserving(cents(0))))
	assert.Equal(t, o.price, o.priceBound)
}

// Zero is a setting, not an unset buffer: sized on the stop distance and bound
// to the sizing price.
func TestAccount_Size_AnExplicitZeroBufferAllowsNoAdverseMove(t *testing.T) {
	captureLogs(t)
	tm := testInstrument("ZERO")
	zero := num.Price{}
	tm.bounded, tm.buffer = true, &zero
	act := newAccount("a", usd(10000), withMarket(t, boundedMarkets(), tm))
	o := &order{Time: testStart, instrument: "ZERO", direction: long, action: open, orderType: marketOrder,
		price: px(110000), stopLoss: px(109450)}

	require.NoError(t, act.size(o, reserving(cents(0))))

	assert.Equal(t, qty(18181), o.units)
	assert.Equal(t, px(110000), o.priceBound)
	assert.False(t, o.pastBound(px(110000)))
	assert.True(t, o.pastBound(px(110001)))
}

// The buffer may be wider than the stop distance: the size follows their sum.
func TestAccount_Size_AStopCloserThanTheBuffer(t *testing.T) {
	captureLogs(t)
	act := newAccount("a", usd(10000), boundedMarkets())
	aboutAnotherLimit(act)
	o := &order{Time: testStart, instrument: "EURUSD", direction: long, action: open, orderType: marketOrder,
		price: px(110000), stopLoss: px(109995)}

	require.NoError(t, act.size(o, reserving(cents(0))))

	assert.Equal(t, qty(400000), o.units, "100 over 0.00005 + 0.00020")
	assert.Equal(t, num.MustParseMoney("20", usdCurrency), o.risk.planned)
	assert.Equal(t, num.MustParseMoney("100", usdCurrency), o.risk.atBound)
}

func TestEntryBound(t *testing.T) {
	m := boundedMarkets().byKey["EURUSD"]
	at := func(d direction, price num.Price) *order {
		return &order{Time: testStart, direction: d, orderType: marketOrder, price: price}
	}

	_, bound, bounded, err := entryBound(at(long, px(110000)), m)
	require.NoError(t, err)
	assert.True(t, bounded)
	assert.Equal(t, px(110020), bound)
	_, bound, _, err = entryBound(at(short, px(110000)), m)
	require.NoError(t, err)
	assert.Equal(t, px(109980), bound)

	// A short priced at or below the buffer has no bound to give: it is an
	// error, never an unbounded order.
	for _, price := range []num.Price{px(20), px(10)} {
		_, _, _, err = entryBound(at(short, price), m)
		require.ErrorIs(t, err, errCatalog, price.String())
		assert.False(t, isRejection(err))
	}

	_, _, bounded, err = entryBound(at(long, px(110000)), testMarkets().byKey["EURUSD"])
	require.NoError(t, err)
	assert.False(t, bounded)
}

// held is a position on instrument, marked at its entry so it adds nothing to
// equity.
func held(instrument string, units int64, at num.Price) *position {
	return &position{instrument: instrument, direction: long, units: qty(units), entryPrice: at, markPrice: at, entryTime: testStart}
}

// Every account starts with the owner's caps (#747): 5x an order, 10x gross.
func TestNewAccount_StartsWithTheLeverageCaps(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())

	require.NotNil(t, a.maxOrderLeverage)
	require.NotNil(t, a.maxGrossLeverage)
	assert.Equal(t, rt(5_000_000), *a.maxOrderLeverage)
	assert.Equal(t, rt(10_000_000), *a.maxGrossLeverage)
	assert.False(t, a.leverageUncapped)
}

func TestAccount_SetLeverageCaps(t *testing.T) {
	for _, tc := range []struct {
		name         string
		order, gross num.Rate
		ok           bool
	}{
		{"order below gross", rt(2_000_000), rt(3_000_000), true},
		{"equal", rt(4_000_000), rt(4_000_000), true},
		{"a fraction of equity", rt(500_000), rt(500_000), true},
		{"zero order", num.Rate{}, rt(3_000_000), false},
		{"zero gross", rt(1_000_000), num.Rate{}, false},
		{"negative", rt(-1_000_000), rt(3_000_000), false},
		{"order above gross", rt(3_000_000), rt(2_000_000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), testMarkets())

			err := a.setLeverageCaps(tc.order, tc.gross)

			if !tc.ok {
				require.Error(t, err)
				assert.Equal(t, rt(5_000_000), *a.maxOrderLeverage, "an invalid pair changes nothing")
				assert.Equal(t, rt(10_000_000), *a.maxGrossLeverage)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.order, *a.maxOrderLeverage)
			assert.Equal(t, tc.gross, *a.maxGrossLeverage)
		})
	}
}

// ADR-093: an unset required control blocks new exposure. A close needs no cap.
func TestAccount_Size_UnsetLeverageCapsRefuseOpensButNotCloses(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), testMarkets())
	a.maxOrderLeverage, a.maxGrossLeverage = nil, nil
	o := openOrderAt("EURUSD", long, eurusd1_10)

	err := a.size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errNoLeverageCap)
	assert.True(t, isRejection(err))
	assert.Equal(t, stateRejected, o.state)
	assert.True(t, o.units.IsZero())

	a.positions["EURUSD"] = held("EURUSD", 10000, eurusd1_10)
	c := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, a.size(c, reserving(cents(0))))
	require.NoError(t, a.applyFill(c, eurusd1_10, testStart, noOthers()), "a close fills with the caps unset")
	assert.Empty(t, a.positions)
}

// At 11,000 and 1.10000 the 5x cap is 55,000 of notional: exactly 50,000 units.
// One more unit is over it.
func TestAccount_Size_TheOrderLeverageCapIsExact(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(11000), testMarkets())
	o := openOrderAt("EURUSD", long, eurusd1_10)
	o.stopLoss = px(109989) // a risk limit far above the cap

	require.NoError(t, a.size(o, reserving(cents(0))))

	assert.Equal(t, qty(50000), o.units)
	assert.Equal(t, "order_leverage", o.risk.bindingLimit)
	room, err := a.leverageRoom(usd(11000), cents(0))
	require.NoError(t, err)
	for units, want := range map[int64]bool{50000: false, 50001: true} {
		over, err := a.overBudget(o, a.markets.byKey["EURUSD"], qty(units), px(11), num.Price{}, usd(1_000_000), usd(1_000_000), room, riskRoom{}, eurusd1_10)
		require.NoError(t, err)
		assert.Equal(t, want, over, "%d units", units)
	}
}

// The gross room is what is left of 10x equity after the positions at their marks
// and the pending opens at their prices. None left refuses the open; a room below
// the minimum size refuses it as a leverage rejection.
func TestAccount_Size_TheGrossRoomCountsPositionsAndPendingOpens(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name    string
		held    int64  // GBPUSD units held at 2.00000
		pending string // notional of other pending opens
		units   int64  // 0: refused
		limit   string
	}{
		{"nothing held", 0, "0", 45454, "order_leverage"},
		// 100,000 - 30,000 - 50,000 = 20,000: 18,181.8 units.
		{"held and pending", 15000, "50000", 18181, "gross_leverage"},
		{"exactly used up", 25000, "50000", 0, "gross_leverage"},
		{"over the cap", 40000, "50000", 0, "gross_leverage"},
		// 100,000 - 99,999.5 leaves 0.5: no whole unit at 1.1.
		{"below the minimum", 25000, "49999.5", 0, "gross_leverage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), testMarkets())
			if tc.held != 0 {
				a.positions["GBPUSD"] = held("GBPUSD", tc.held, px(200000))
			}
			r := pendingNotional(usdText(tc.pending))
			o := openOrderAt("EURUSD", long, eurusd1_10)
			o.stopLoss = px(109989)

			err := a.size(o, r)

			assert.Equal(t, tc.limit, o.risk.bindingLimit)
			if tc.units == 0 {
				require.ErrorIs(t, err, errLeverageCap)
				assert.True(t, isRejection(err))
				assert.Equal(t, stateRejected, o.state)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, qty(tc.units), o.units)
		})
	}
}

func TestAccount_LeverageRoom(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())
	a.positions["GBPUSD"] = held("GBPUSD", 10000, px(200000)) // 20,000 held

	room, err := a.leverageRoom(usd(10000), usd(30000))
	require.NoError(t, err)
	assert.Equal(t, leverageRoom{capped: true, order: usd(50000), gross: usd(50000)}, room)

	_, err = a.leverageRoom(usd(0), cents(0))
	require.ErrorIs(t, err, errLeverageCap, "no equity, no room")
	assert.True(t, isRejection(err))
	_, err = a.leverageRoom(usd(-1), cents(0))
	require.ErrorIs(t, err, errLeverageCap)

	a.leverageUncapped = true
	room, err = a.leverageRoom(usd(10000), cents(0))
	require.NoError(t, err)
	assert.False(t, room.capped)
	which, err := room.over(usd(1_000_000_000))
	require.NoError(t, err)
	assert.Empty(t, which, "bypassed caps are never over")

	a.leverageUncapped, a.maxOrderLeverage = false, nil
	_, err = a.leverageRoom(usd(10000), cents(0))
	require.ErrorIs(t, err, errNoLeverageCap)
}

// The caps are checked again at the fill, on the fill's notional, and an open
// over either is rejected, never resized; the account is left as it was.
func TestAccount_ApplyFill_OpenChecksTheLeverageCapsAtTheFillPrice(t *testing.T) {
	// About the caps: the 1.089 stop puts these fills over the aggregate risk limit.
	newAccount := func(id string, balance money, markets *catalog) *account {
		a := newAccount(id, balance, markets)
		a.aggregateRiskUnlimited = true
		return a
	}
	open := func(units int64) *order {
		return &order{Time: testStart, instrument: "EURUSD", action: open, direction: long, orderType: marketOrder,
			price: eurusd1_10, stopLoss: px(108900), units: qty(units)}
	}
	t.Run("within the per-order cap fills", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		require.NoError(t, a.applyFill(open(45454), eurusd1_10, testStart, noOthers()))
		assert.Contains(t, a.positions, "EURUSD")
	})
	t.Run("a fill that takes it over the per-order cap is rejected", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		err := a.applyFill(open(45454), px(110002), testStart, noOthers()) // 50,000.3
		require.ErrorIs(t, err, errLeverageCap)
		assert.ErrorContains(t, err, "order_leverage")
		assert.True(t, isRejection(err))
		assert.Empty(t, a.positions)
		assert.Equal(t, usd(10000), a.balance)
	})
	t.Run("other pending opens count against the gross cap", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		require.NoError(t, a.applyFill(open(36000), eurusd1_10, testStart, pendingNotional(usd(60000))), "39,600 of 40,000")
		b := newAccount("b", usd(10000), testMarkets())
		err := b.applyFill(open(36000), eurusd1_10, testStart, pendingNotional(usd(61000)))
		require.ErrorIs(t, err, errLeverageCap)
		assert.ErrorContains(t, err, "gross_leverage")
		assert.Empty(t, b.positions)
	})
	t.Run("positions count at their marks", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		a.positions["GBPUSD"] = held("GBPUSD", 30000, px(200000)) // 60,000
		err := a.applyFill(open(36400), eurusd1_10, testStart, noOthers())
		require.ErrorIs(t, err, errLeverageCap, "40,040 over the 40,000 left")
	})
	t.Run("uncapped fills", func(t *testing.T) {
		a := newAccount("a", usd(10000), testMarkets())
		a.leverageUncapped = true
		require.NoError(t, a.applyFill(open(100000), eurusd1_10, testStart, noOthers()))
	})
}

// The caps govern new exposure only: an account over its gross cap, here after
// the price of its position rose, can still close it.
func TestAccount_ApplyFill_ACloseFillsWhileOverTheGrossCap(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), testMarkets())
	a.positions["EURUSD"] = held("EURUSD", 90000, eurusd1_10)
	a.positions["EURUSD"].markPrice = px(120000) // 108,000 of notional, equity 19,000: under 10x

	a.positions["GBPUSD"] = held("GBPUSD", 60000, px(200000)) // 120,000 more: 228,000 > 190,000
	room, err := a.leverageRoom(must1(a.equity()), cents(0))
	require.NoError(t, err)
	require.Equal(t, -1, must1(room.gross.Cmp(usd(0))), "over the cap")

	c := &order{Time: testStart, instrument: "GBPUSD", action: close, orderType: marketOrder}
	require.NoError(t, a.size(c, reserving(cents(0))))
	require.NoError(t, a.applyFill(c, px(200000), testStart, noOthers()))
	assert.NotContains(t, a.positions, "GBPUSD")
}

// Every account starts with the owner's aggregate risk limit (#748): 3% of equity.
func TestNewAccount_StartsWithTheAggregateRiskLimit(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())

	require.NotNil(t, a.maxAggregateRisk)
	assert.Equal(t, rt(30_000), *a.maxAggregateRisk)
	assert.False(t, a.aggregateRiskUnlimited)
}

func TestAccount_SetAggregateRiskLimit(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())

	require.NoError(t, a.setAggregateRiskLimit(rt(15_000)))
	assert.Equal(t, rt(15_000), *a.maxAggregateRisk)

	for _, bad := range []num.Rate{{}, rt(-10_000)} {
		require.Error(t, a.setAggregateRiskLimit(bad))
		assert.Equal(t, rt(15_000), *a.maxAggregateRisk, "an invalid limit changes nothing")
	}
}

// The room is the limit's share of equity less what positions risk to their
// stops and pending opens reserve; it is refused, not zero, when the limit is
// unset, equity is not positive or some exposure has no known risk.
func TestAccount_RiskRoom(t *testing.T) {
	a := newAccount("a", usd(10000), testMarkets())
	others := reserving(cents(0))
	others.heldRisk, others.risk = usd(120), usd(80)

	room, err := a.riskRoom(usd(10000), others)
	require.NoError(t, err)
	assert.Equal(t, riskRoom{limited: true, room: usd(100)}, room, "300 less 120 held and 80 pending")
	for risk, want := range map[int64]bool{100: false, 101: true} {
		over, err := room.over(usd(risk))
		require.NoError(t, err)
		assert.Equal(t, want, over, "%d", risk)
	}

	room, err = a.riskRoom(usd(5000), others)
	require.NoError(t, err)
	assert.Equal(t, usd(-50), room.room, "over the limit: no room, never liquidated")

	for _, equity := range []money{usd(0), usd(-1)} {
		_, err = a.riskRoom(equity, others)
		require.ErrorIs(t, err, errRiskLimit, "no equity, no room")
		assert.True(t, isRejection(err))
	}

	unknown := others
	unknown.unknown = "position on EURUSD has 0 stops"
	_, err = a.riskRoom(usd(10000), unknown)
	require.ErrorIs(t, err, errRiskLimit, "unknown risk is refused, not counted as zero")
	assert.ErrorContains(t, err, "0 stops")
	assert.True(t, isRejection(err))

	a.maxAggregateRisk = nil
	_, err = a.riskRoom(usd(10000), others)
	require.ErrorIs(t, err, errNoRiskLimit)
	assert.True(t, isRejection(err))

	a.aggregateRiskUnlimited = true
	room, err = a.riskRoom(usd(10000), unknown)
	require.NoError(t, err)
	assert.False(t, room.limited)
	over, err := room.over(usd(1_000_000))
	require.NoError(t, err)
	assert.False(t, over, "a bypassed limit is never over")
}

// Sizing stops exactly at the room: 250 of the 300 is held, so a GBPUSD open with
// a stop 0.01000 away may risk 50, at its price bound, 5,000 units; 5,001 is one
// too many. The open's own 1% budget (100) does not bind.
func TestAccount_Size_TheAggregateRiskLimitBindsExactly(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), testMarkets())
	others := reserving(cents(0))
	others.heldRisk = usd(250)
	o := openOrderAt("GBPUSD", long, px(130000))
	o.stopLoss = px(129000)

	require.NoError(t, a.size(o, others))

	assert.Equal(t, qty(5000), o.units)
	assert.Equal(t, "aggregate_risk", o.risk.bindingLimit)
	assert.Equal(t, usd(50), o.risk.planned)
	room, err := a.riskRoom(usd(10000), others)
	require.NoError(t, err)
	for units, want := range map[int64]bool{5000: false, 5001: true} {
		over, err := a.overBudget(o, a.markets.byKey["GBPUSD"], qty(units), px(1000), num.Price{}, usd(100), usd(1_000_000),
			leverageRoom{}, room, px(130000))
		require.NoError(t, err)
		assert.Equal(t, want, over, "%d units", units)
	}
}

// An open is refused when there is no room, or the room allows less than the
// minimum; a close is sized as always, however far over the limit.
func TestAccount_Size_TheAggregateRiskLimitRefusesOpensButNotCloses(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name      string
		heldRisk  string
		minUnits  int64
		limit     string
		reasonHas string
	}{
		{"no room", "300", 1, "aggregate_risk", "no risk room left"},
		{"over the limit", "400", 1, "aggregate_risk", "no risk room left"},
		{"below the minimum", "299.99", 10, "aggregate_risk", "allows 0 units, minimum 10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), testMarkets())
			a.markets.byKey["GBPUSD"].rules.minUnits = qty(tc.minUnits)
			others := reserving(cents(0))
			others.heldRisk = usdText(tc.heldRisk)
			o := openOrderAt("GBPUSD", long, px(130000))

			err := a.size(o, others)

			require.ErrorIs(t, err, errRiskLimit)
			assert.ErrorContains(t, err, tc.reasonHas)
			assert.True(t, isRejection(err))
			assert.Equal(t, tc.limit, o.risk.bindingLimit)
			assert.Equal(t, stateRejected, o.state)

			c := &order{Time: testStart, instrument: "GBPUSD", action: close, orderType: marketOrder}
			require.NoError(t, a.size(c, others))
		})
	}
}

// ADR-093: an unset limit blocks new exposure. A close needs none.
func TestAccount_Size_AnUnsetAggregateRiskLimitRefusesOpensButNotCloses(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), testMarkets())
	a.maxAggregateRisk = nil

	o := openOrderAt("EURUSD", long, eurusd1_10)
	err := a.size(o, reserving(cents(0)))
	require.ErrorIs(t, err, errNoRiskLimit)
	assert.True(t, isRejection(err))

	c := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}
	require.NoError(t, a.size(c, reserving(cents(0))))
	a.positions["EURUSD"] = held("EURUSD", 1000, eurusd1_10)
	require.NoError(t, a.applyFill(c, eurusd1_10, testStart, noOthers()), "a close fills with the limit unset")
}

// The limit is checked again at the fill, at current equity and with the order's
// risk from the fill to its stop, and an open over it is rejected, never resized.
// Here 200 of the 300 is held: 9,090 units with a stop 0.011 away risk 99.99 at
// 1.10000, and 100.08 a point worse at 1.10001.
func TestAccount_ApplyFill_OpenChecksTheAggregateRiskLimitAtTheFill(t *testing.T) {
	captureLogs(t)
	open := func() *order {
		return &order{Time: testStart, instrument: "EURUSD", action: open, direction: long, orderType: marketOrder,
			price: eurusd1_10, stopLoss: px(108900), units: qty(9090)}
	}
	others := reserving(cents(0))
	others.heldRisk = usd(200)

	a := newAccount("a", usd(10000), testMarkets())
	o := open()
	require.NoError(t, a.applyFill(o, eurusd1_10, testStart, others))
	assert.Equal(t, usdText("99.99"), o.risk.atFill)

	b := newAccount("b", usd(10000), testMarkets())
	err := b.applyFill(open(), px(110001), testStart, others)
	require.ErrorIs(t, err, errRiskLimit)
	assert.ErrorContains(t, err, "risks 100.0809 USD at the fill, the room is 100 USD")
	assert.True(t, isRejection(err))
	assert.Empty(t, b.positions)
	assert.Equal(t, usd(10000), b.balance)

	c := newAccount("c", usd(10000), testMarkets())
	pending := others
	pending.risk = usd(1)
	require.ErrorIs(t, c.applyFill(open(), eurusd1_10, testStart, pending), errRiskLimit, "other pending opens count")

	d := newAccount("d", usd(10000), testMarkets())
	d.balance = usd(9000) // equity fell after sizing: the room is 270 - 200 = 70
	require.ErrorIs(t, d.applyFill(open(), eurusd1_10, testStart, others), errRiskLimit)

	e := newAccount("e", usd(10000), testMarkets())
	noStop := open()
	noStop.stopLoss = num.Price{}
	require.ErrorIs(t, e.applyFill(noStop, eurusd1_10, testStart, others), errRiskLimit, "no stop, no known risk")
}

// An open buys for a long and sells for a short; a close buys back a short and
// sells a long, by its position, and has no side without one.
func TestAccount_Side(t *testing.T) {
	a := &account{positions: map[string]*position{
		"EURUSD": {instrument: "EURUSD", direction: long},
		"GBPUSD": {instrument: "GBPUSD", direction: short},
	}}
	for _, tc := range []struct {
		name        string
		o           *order
		buys, sided bool
	}{
		{"open long", &order{action: open, direction: long, instrument: "USDJPY"}, true, true},
		{"open short", &order{action: open, direction: short, instrument: "USDJPY"}, false, true},
		{"close a long", &order{action: close, instrument: "EURUSD"}, false, true},
		{"close a short", &order{action: close, instrument: "GBPUSD"}, true, true},
		{"close nothing", &order{action: close, instrument: "USDJPY"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buys, sided := a.side(tc.o)
			assert.Equal(t, tc.buys, buys)
			assert.Equal(t, tc.sided, sided)
		})
	}
}

// USDCAD in a USD account (ADR-096). The default catalog's USDCAD sizes with a
// 4-pip entry buffer; its planned loss is converted at the stop for a long and at
// the lower of the price bound and the stop less the 15-pip allowance for a short.

// cadOpen is a USDCAD market open sized from price with the given stop.
func cadOpen(d direction, price, stop int64) *order { return usdBaseOpen("USDCAD", d, price, stop) }

// usdBaseOpen is cadOpen for any instrument, prices in points of 1e-5.
func usdBaseOpen(key string, d direction, price, stop int64) *order {
	return &order{Time: testStart, accountID: "a", instrument: key, direction: d, action: open,
		orderType: marketOrder, price: px(price), stopLoss: px(stop)}
}

// The risk budget is converted into the quote currency at the planned-loss rate
// and divided by the stop distance plus the buffer; the rounded size is then
// checked in USD. The units, planned risk and risk at the bound agree with an
// exact rational reference, for USDCAD, USDCHF and USDJPY (a 0.001 tick and a
// 0.01 pip, so its 3-pip buffer is 0.03 and its 10-pip allowance 0.10). Prices
// are in points of 1e-5.
func TestAccount_Size_USDBasePairsConvertTheRiskBudgetAtThePlannedLossRate(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name              string
		key               string
		buffer            int64
		d                 direction
		price, stop, rate int64
		binding           string
		units             int64 // 0: the risk limit's reference size
	}{
		{"a long converts at its stop", "USDCAD", 40, long, 132000, 131500, 131500, "risk", 0},
		{"a long at another price", "USDCAD", 40, long, 116000, 115420, 115420, "risk", 0},
		{"a short with an MRV stop converts at its bound", "USDCAD", 40, short, 132000, 132660, 131960, "risk", 0},
		{"a short with a wide stop", "USDCAD", 40, short, 147000, 148470, 146960, "risk", 0},
		// 5 pips: the stop less the allowance, 1.31900, is below the bound. The 5x
		// per-order cap on 10,000 USD of equity allows 50,000 units, whose notional is
		// their units.
		{"a short with a tight stop converts at its stop less the allowance", "USDCAD", 40, short, 132000, 132050, 131900, "order_leverage", 50_000},
		// USDCHF: 4-pip buffer, 15-pip allowance.
		{"a USDCHF long converts at its stop", "USDCHF", 40, long, 90000, 89550, 89550, "risk", 0},
		{"a USDCHF short with an MRV stop converts at its bound", "USDCHF", 40, short, 90000, 90450, 89960, "risk", 0},
		{"a USDCHF short with a tight stop converts at its stop less the allowance", "USDCHF", 40, short, 90000, 90050, 89900, "order_leverage", 50_000},
		// USDJPY: 150.000 is 15000000 points; a pip is 1000.
		{"a USDJPY long converts at its stop", "USDJPY", 3000, long, 15000000, 14925000, 14925000, "risk", 0},
		{"a USDJPY long at 80 yen", "USDJPY", 3000, long, 8000000, 7960000, 7960000, "risk", 0},
		{"a USDJPY long at 160 yen", "USDJPY", 3000, long, 16012300, 15932200, 15932200, "risk", 0},
		{"a USDJPY short with an MRV stop converts at its bound", "USDJPY", 3000, short, 15000000, 15075000, 14997000, "risk", 0},
		{"a USDJPY short at 76 yen", "USDJPY", 3000, short, 7612300, 7650400, 7609300, "risk", 0},
		{"a USDJPY short with a tight stop converts at its stop less the allowance", "USDJPY", 3000, short, 15000000, 15005000, 14995000, "order_leverage", 50_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), boundedMarkets())
			o := usdBaseOpen(tc.key, tc.d, tc.price, tc.stop)
			buffer := px(tc.buffer)
			require.Equal(t, buffer, *a.market(tc.key).rules.entryBuffer)

			require.NoError(t, a.size(o, noOthers()))

			rate := px(tc.rate)
			dist, _, err := priceDiff(o.price, o.stopLoss)
			require.NoError(t, err)
			riskDist := must1(dist.Add(buffer))
			want := tc.units
			if want == 0 { // floor(100 x rate / riskDist), then down while over 100 in USD
				exact := new(big.Rat).Quo(new(big.Rat).Mul(big.NewRat(100, 1), ratP(rate)), ratP(riskDist))
				want = new(big.Int).Quo(exact.Num(), exact.Denom()).Int64()
				for must1(cadToUSD(qty(want), riskDist, rate).Cmp(usd(100))) > 0 {
					want--
				}
			}
			assert.Equal(t, qty(want), o.units)
			assert.Equal(t, tc.binding, o.risk.bindingLimit)
			assert.Equal(t, rate, o.risk.rate)
			assert.Equal(t, cadToUSD(o.units, dist, rate), o.risk.planned)
			assert.Equal(t, cadToUSD(o.units, riskDist, rate), o.risk.atBound)
			c, err := o.risk.atBound.Cmp(usd(100))
			require.NoError(t, err)
			assert.LessOrEqual(t, c, 0, "the risk at the bound is within 1%% of equity")
		})
	}
	t.Run("the worked long: 24,351 units risk 99.99650190 USD at the bound", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		o := cadOpen(long, 132000, 131500)
		require.NoError(t, a.size(o, noOthers()))
		assert.Equal(t, qty(24351), o.units)
		assert.Equal(t, num.MustParseMoney("99.9965019", usdCurrency), o.risk.atBound)
		assert.Equal(t, num.MustParseMoney("92.58935361", usdCurrency), o.risk.planned)
	})
	t.Run("the worked USDJPY long: 19,134 units risk 99.99678392 USD at the bound and lose 97.43276382 at the stop", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		o := usdBaseOpen("USDJPY", long, 15000000, 14925000) // 150.000, stop 149.250
		require.NoError(t, a.size(o, noOthers()))
		assert.Equal(t, qty(19134), o.units, "100 x 149.25 / 0.78 = 19,134.6")
		assert.Equal(t, num.MustParseMoney("99.99678392", usdCurrency), o.risk.atBound, "14,924.52 JPY / 149.25")
		assert.Equal(t, num.MustParseMoney("96.15075377", usdCurrency), o.risk.planned)

		a.positions["USDJPY"] = &position{instrument: "USDJPY", direction: long, units: o.units,
			entryPrice: px(15001000), markPrice: px(15001000), plannedRisk: o.risk.planned}
		cl := &order{accountID: "a", instrument: "USDJPY", action: close, orderType: stopOrder, reason: reasonStopLoss,
			fillQuote: bidAsk{bid: px(14925000), ask: px(14926800), estimated: basisAsk}}
		require.NoError(t, a.applyFill(cl, px(14925000), testStart, noOthers()))
		assert.Equal(t, num.MustParseMoney("-14541.84", num.MustParseCurrency("JPY")), cl.conversion.quoteAmount)
		assert.Equal(t, num.MustParseMoney("-97.43276382", usdCurrency), a.trades[0].pnl)
	})
	t.Run("a short with no allowance is refused as a configuration error", func(t *testing.T) {
		cat := boundedMarkets()
		cat.byKey["USDCAD"].rules.stopSpreadAllowance = nil
		err := newAccount("a", usd(10000), cat).size(cadOpen(short, 132000, 132660), noOthers())
		require.ErrorIs(t, err, errNoSpreadAllowance)
		assert.False(t, isRejection(err))
	})
}

// A USDCAD position's notional is its units in USD at any price, so its margin,
// the order notional limit and the leverage caps count units.
func TestAccount_USDCADExposureIsItsUnitsInUSD(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), boundedMarkets())
	a.positions["USDCAD"] = &position{instrument: "USDCAD", direction: long, units: qty(20000),
		entryPrice: px(132000), markPrice: px(140000), markQuote: bidAsk{bid: px(139990), ask: px(140010)}}

	assert.Equal(t, usd(20000), must1(a.grossNotional()))
	assert.Equal(t, usd(400), must1(a.usedMargin()), "2% of 20,000 USD")
	assert.Equal(t, usd(400), must1(a.markets.marginFor("USDCAD", qty(20000), px(90000), usdCurrency)), "at any price")

	t.Run("margin", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		o := cadOpen(long, 132000, 131500)
		require.NoError(t, a.size(o, reserving(usd(9900)))) // 100 USD of margin left, 5,000 units at 2%
		assert.Equal(t, qty(5000), o.units)
		assert.Equal(t, "margin", o.risk.bindingLimit)
	})
	t.Run("notional", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		a.maxOrderNotional = usd(3000)
		o := cadOpen(long, 132000, 131500)
		require.NoError(t, a.size(o, noOthers()))
		assert.Equal(t, qty(3000), o.units)
		assert.Equal(t, "notional", o.risk.bindingLimit)
	})
	t.Run("gross leverage", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		a.positions["USDCAD"] = &position{instrument: "USDCAD", direction: long, units: qty(99000),
			entryPrice: px(132000), markPrice: px(132000), markQuote: bidAsk{bid: px(131990), ask: px(132010)}}
		room := must1(a.leverageRoom(must1(a.equity()), usd(0)))
		assert.Equal(t, usd(1000), room.gross, "10x of 10,000 less 99,000 held")
	})
}

// A USDCAD position's unrealized profit or loss is in CAD at its mark, converted at
// the bid or ask it was marked with: a gain at the ask, a loss at the bid.
func TestAccount_UnrealizedOf_USDCADConvertsAtTheMarkQuote(t *testing.T) {
	a := newAccount("a", usd(10000), boundedMarkets())
	q := bidAsk{bid: px(131790), ask: px(131810)}
	long1 := &position{instrument: "USDCAD", direction: long, units: qty(24351), entryPrice: px(132010), markPrice: px(131800), markQuote: q}
	short1 := &position{instrument: "USDCAD", direction: short, units: qty(24351), entryPrice: px(132010), markPrice: px(131800), markQuote: q}

	loss := must1(a.unrealizedOf(long1))
	gain := must1(a.unrealizedOf(short1))

	assert.Equal(t, mneg(cadToUSD(qty(24351), px(210), px(131790))), loss, "at the bid")
	assert.Equal(t, num.MustParseMoney("-38.80195766", usdCurrency), loss)
	assert.Equal(t, cadToUSD(qty(24351), px(210), px(131810)), gain, "at the ask")
	a.positions["USDCAD"] = long1
	assert.Equal(t, loss, must1(a.unrealizedPnL()))
	assert.Equal(t, madd(usd(10000), loss), must1(a.equity()))
	t.Run("a position with no quote is an error, never valued at zero", func(t *testing.T) {
		long1.markQuote = bidAsk{}
		_, err := a.unrealizedPnL()
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
}

// A USD-base pair's close books its profit or loss in its quote currency at the
// fill, converted at the fill's quote: a gain at the ask and a loss at the bid,
// the side recorded and whether it was estimated from the fill and the bar's
// opening spread. The balance and the trade are in USD. USDCHF and USDJPY book as
// USDCAD does; USDJPY's amounts are in yen, about a hundred times larger in
// number, and its rates are 75 to 165.
func TestAccount_ApplyFill_AUSDBasePairCloseConvertsAtTheFillsQuote(t *testing.T) {
	captureLogs(t)
	q := func(bid, ask int64, estimated string) bidAsk {
		return bidAsk{bid: px(bid), ask: px(ask), estimated: estimated}
	}
	for _, tc := range []struct {
		name        string
		key         string
		d           direction
		entry, exit int64
		q           bidAsk
		rate        int64
		side        string
		estimated   bool
	}{
		{"a long's gain inside the bar, at the estimated ask", "USDCAD", long, 132010, 133000,
			q(133000, 133020, basisAsk), 133020, basisAsk, true},
		{"a long's loss at its stop, at the observed bid", "USDCAD", long, 132010, 131500,
			q(131500, 131520, basisAsk), 131500, basisBid, false},
		{"a long's loss at the open, both sides observed", "USDCAD", long, 132010, 131000,
			q(131000, 131150, ""), 131000, basisBid, false},
		{"a short's gain inside the bar, at the observed ask", "USDCAD", short, 131990, 131000,
			q(130980, 131000, basisBid), 131000, basisAsk, false},
		{"a short's loss at its stop, at the estimated bid", "USDCAD", short, 131990, 132660,
			q(132630, 132660, basisBid), 132630, basisBid, true},
		{"a short's gain at the open, both sides observed", "USDCAD", short, 131990, 131000,
			q(130970, 131000, ""), 131000, basisAsk, false},
		{"a USDCHF long's gain inside the bar, at the estimated ask", "USDCHF", long, 90010, 90900,
			q(90900, 90920, basisAsk), 90920, basisAsk, true},
		{"a USDCHF long's loss at its stop", "USDCHF", long, 90010, 89550,
			q(89550, 89570, basisAsk), 89550, basisBid, false},
		{"a USDCHF short's loss at its stop, at the estimated bid", "USDCHF", short, 89990, 90450,
			q(90420, 90450, basisBid), 90420, basisBid, true},
		{"a USDCHF short's gain at the open", "USDCHF", short, 89990, 89100,
			q(89080, 89100, ""), 89100, basisAsk, false},
		{"a USDJPY long's gain inside the bar, at the estimated ask", "USDJPY", long, 15001500, 15100000,
			q(15100000, 15101800, basisAsk), 15101800, basisAsk, true},
		{"a USDJPY long's loss at its stop", "USDJPY", long, 15001500, 14925000,
			q(14925000, 14926800, basisAsk), 14925000, basisBid, false},
		{"a USDJPY long's gapped loss at the open", "USDJPY", long, 15001500, 14850000,
			q(14850000, 14860000, ""), 14850000, basisBid, false},
		{"a USDJPY short's loss at its stop, at the estimated bid", "USDJPY", short, 14998500, 15075000,
			q(15073200, 15075000, basisBid), 15073200, basisBid, true},
		{"a USDJPY short's gain at the open", "USDJPY", short, 14998500, 14900000,
			q(14898200, 14900000, ""), 14900000, basisAsk, false},
		{"a USDJPY long's gain at 76 yen", "USDJPY", long, 7612300, 7700100,
			q(7700100, 7701200, basisAsk), 7701200, basisAsk, true},
		{"a USDJPY short's loss at 160 yen", "USDJPY", short, 15998500, 16070900,
			q(16068100, 16070900, basisBid), 16068100, basisBid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), boundedMarkets())
			a.positions[tc.key] = &position{instrument: tc.key, direction: tc.d, units: qty(24351),
				entryPrice: px(tc.entry), markPrice: px(tc.entry), markQuote: tc.q, plannedRisk: usd(100)}
			o := &order{accountID: "a", instrument: tc.key, action: close, orderType: marketOrder, fillQuote: tc.q}

			require.NoError(t, a.applyFill(o, px(tc.exit), testStart, noOthers()))

			dist, up, err := priceDiff(px(tc.exit), px(tc.entry))
			require.NoError(t, err)
			quoted := must1(dist.MulQuantity(qty(24351), a.market(tc.key).quote))
			want := cadToUSD(qty(24351), dist, px(tc.rate))
			if up != (tc.d == long) {
				quoted, want = mneg(quoted), mneg(want)
			}
			assert.Equal(t, conversion{quoteAmount: quoted, amount: want, rate: px(tc.rate), side: tc.side, estimated: tc.estimated}, o.conversion)
			assert.Equal(t, madd(usd(10000), want), a.balance)
			require.Len(t, a.trades, 1)
			assert.Equal(t, want, a.trades[0].pnl)
		})
	}
	t.Run("the worked gapped long loses 187.74435115 USD", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		a.positions["USDCAD"] = &position{instrument: "USDCAD", direction: long, units: qty(24351),
			entryPrice: px(132010), markPrice: px(132010), plannedRisk: num.MustParseMoney("92.58935361", usdCurrency)}
		o := &order{accountID: "a", instrument: "USDCAD", action: close, orderType: stopOrder, reason: reasonStopLoss,
			fillQuote: bidAsk{bid: px(131000), ask: px(131150)}}
		require.NoError(t, a.applyFill(o, px(131000), testStart, noOthers()))
		assert.Equal(t, num.MustParseMoney("-187.74435115", usdCurrency), a.trades[0].pnl)
		assert.Equal(t, num.MustParseMoney("95.15499754", usdCurrency), o.risk.excess)
	})
	t.Run("a close with no quote is an error and changes nothing", func(t *testing.T) {
		a := newAccount("a", usd(10000), boundedMarkets())
		a.positions["USDCAD"] = &position{instrument: "USDCAD", direction: long, units: qty(1000), entryPrice: px(132010), markPrice: px(132010)}
		o := &order{accountID: "a", instrument: "USDCAD", action: close, orderType: marketOrder}
		err := a.applyFill(o, px(131000), testStart, noOthers())
		require.ErrorIs(t, err, errNoConversionQuote)
		assert.False(t, isRejection(err))
		assert.Contains(t, a.positions, "USDCAD")
		assert.Equal(t, usd(10000), a.balance)
	})
}

// A USDCAD open's risk at fill is converted at the planned-loss rate from the fill:
// a long's stop, or for a short the lower of its entry bid and its stop less the
// allowance, raised to the spread the fill observed when that is wider.
func TestAccount_ApplyFill_USDCADOpenRiskAtFill(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name               string
		d                  direction
		fill, stop, spread int64
		rate, allowance    int64 // allowance 0: none recorded
	}{
		{"a long at its stop", long, 132010, 131500, 20, 131500, 0},
		{"a short with a far stop at its entry bid", short, 131990, 132660, 20, 131990, 150},
		{"a short with a tight stop at its stop less the allowance", short, 131990, 132050, 20, 131900, 150},
		{"a short whose fill saw a wider spread", short, 131990, 132050, 250, 131800, 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), boundedMarkets())
			o := cadOpen(tc.d, tc.fill, tc.stop)
			o.units = qty(10000)
			q := bidAsk{bid: px(tc.fill), ask: px(tc.fill + tc.spread)}
			if tc.d == long {
				q = bidAsk{bid: px(tc.fill - tc.spread), ask: px(tc.fill)}
			}
			o.fillQuote = q

			require.NoError(t, a.applyFill(o, px(tc.fill), testStart, noOthers()))

			dist, _, err := priceDiff(px(tc.fill), px(tc.stop))
			require.NoError(t, err)
			assert.Equal(t, px(tc.rate), o.risk.fillRate)
			assert.Equal(t, cadToUSD(qty(10000), dist, px(tc.rate)), o.risk.atFill)
			if tc.allowance == 0 {
				assert.Nil(t, o.risk.fillAllowance)
			} else {
				assert.Equal(t, px(tc.allowance), *o.risk.fillAllowance)
			}
			assert.Equal(t, q, a.positions["USDCAD"].markQuote, "marked with its fill's quote")
		})
	}
}

// EURGBP is neither quoted in USD nor based in it: a USD account cannot value it.
func TestAccount_Size_RefusesACrossOfTwoOtherCurrencies(t *testing.T) {
	cfg := rawMarket{key: "EURGBP", symbol: "EURGBP", base: "EUR", quote: "GBP", settle: "GBP",
		multiplier: rateOne, tick: "0.00001", step: oneUnit, tradable: true,
		rules: tradingRules{marginRate: rateTwoPercent, minUnits: oneUnit, unbounded: true}}.config(t)
	cat, err := newCatalog(cfg)
	require.NoError(t, err, "the catalog holds it")
	o := openOrderAt("EURGBP", long, px(86000))

	err = newAccount("a", usd(10000), cat).size(o, noOthers())

	require.ErrorIs(t, err, num.ErrCurrencyMismatch)
	assert.False(t, isRejection(err))
	assert.True(t, o.units.IsZero())
}

// Rusty's example on #774 (r4772677393): 44,000 units of a short sized at the bid
// 1.32040, bound 1.32000 and stop 1.32300 risk exactly the USD 100 budget at the
// bound (132 CAD / 1.32000). Filled at the bound with a 40-pip opening spread its
// risk at the fill is 132 CAD / 1.31900 = 100.07581501 USD: inside the price bound,
// with room under the 3% aggregate limit, but over the risk at the bound, so it is
// rejected. With the 15-pip allowance's spread it is admitted at exactly 100.
func TestAccount_ApplyFill_AWiderEntrySpreadCannotRiskMoreThanTheBound(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name     string
		ask      int64
		admitted bool
		atFill   string
	}{
		{"a 40-pip spread is over the bound's risk", 132400, false, "100.07581501"},
		{"a 15-pip spread is within it", 132150, true, "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), boundedMarkets())
			o := cadOpen(short, 132040, 132300)
			require.NoError(t, a.size(o, noOthers()))
			require.Equal(t, qty(44000), o.units)
			require.Equal(t, px(132000), o.priceBound)
			require.Equal(t, usd(100), o.risk.atBound)
			room := must1(a.riskRoom(must1(a.equity()), noOthers()))
			require.Equal(t, usd(300), room.room, "the aggregate check has room")
			o.fillQuote = bidAsk{bid: px(132000), ask: px(tc.ask)}

			err := a.applyFill(o, px(132000), testStart, noOthers())

			want := num.MustParseMoney(tc.atFill, usdCurrency)
			assert.Equal(t, want, cadToUSD(qty(44000), px(300), must1(a.market("USDCAD").lossRate(usdCurrency, short, px(132300), px(132000), must1(o.fillQuote.spread())))))
			if tc.admitted {
				require.NoError(t, err)
				assert.Equal(t, want, o.risk.atFill)
				assert.Contains(t, a.positions, "USDCAD")
				return
			}
			require.ErrorIs(t, err, errRiskOverBound)
			assert.True(t, isRejection(err))
			assert.Contains(t, err.Error(), "100.07581501")
			assert.Empty(t, a.positions)
		})
	}
}

// The same ceiling for USDCHF and USDJPY (#775): a short sized at the bid less the
// buffer, filled at its bound, is rejected when the spread its fill observed
// lowers the rate below the bound and so raises its risk at the fill above its
// risk at the bound, and admitted when the spread is the allowance. USDJPY is in
// yen: a 0.03 buffer, a 0.10 allowance and a 0.40 spread.
func TestAccount_ApplyFill_TheRiskAtTheBoundIsACeilingForUSDCHFAndUSDJPY(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name                  string
		key                   string
		bid, bound, stop, ask int64
		admitted              bool
	}{
		{"USDCHF with a 40-pip spread", "USDCHF", 90040, 90000, 90300, 90400, false},
		{"USDCHF with the 15-pip allowance's spread", "USDCHF", 90040, 90000, 90300, 90150, true},
		{"USDJPY with a 40-pip spread", "USDJPY", 15004000, 15001000, 15030000, 15041000, false},
		{"USDJPY with the 10-pip allowance's spread", "USDJPY", 15004000, 15001000, 15030000, 15011000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccount("a", usd(10000), boundedMarkets())
			o := usdBaseOpen(tc.key, short, tc.bid, tc.stop)
			require.NoError(t, a.size(o, noOthers()))
			require.Equal(t, px(tc.bound), o.priceBound)
			require.Equal(t, px(tc.bound), o.risk.rate, "sized at the bound")
			dist := must1(px(tc.stop).Sub(px(tc.bound)))
			require.Equal(t, cadToUSD(o.units, dist, px(tc.bound)), o.risk.atBound)
			o.fillQuote = bidAsk{bid: px(tc.bound), ask: px(tc.ask)}

			err := a.applyFill(o, px(tc.bound), testStart, noOthers())

			rate := num.Min(px(tc.bound), must1(px(tc.stop).Sub(num.Max(*a.market(tc.key).rules.stopSpreadAllowance, must1(px(tc.ask).Sub(px(tc.bound)))))))
			atFill := cadToUSD(o.units, dist, rate)
			if tc.admitted {
				require.NoError(t, err)
				assert.Equal(t, o.risk.atBound, o.risk.atFill)
				assert.Equal(t, atFill, o.risk.atFill)
				assert.Contains(t, a.positions, tc.key)
				return
			}
			require.Greater(t, must1(atFill.Cmp(o.risk.atBound)), 0, "the reference risks more than the bound")
			require.ErrorIs(t, err, errRiskOverBound)
			assert.True(t, isRejection(err))
			assert.Empty(t, a.positions)
		})
	}
}

// spyOpen is a market open of SPY at 500 with a stop 1% away on its losing side.
func spyOpen(d direction) *order {
	stop := num.MustParsePrice("495")
	if d == short {
		stop = num.MustParsePrice("505")
	}
	return &order{Time: testStart, accountID: "a", instrument: "SPY", direction: d, action: open,
		orderType: marketOrder, price: num.MustParsePrice("500"), stopLoss: stop}
}

// A share is never sold short (ADR-095): the open is a recorded rejection, a
// trading outcome, not a strategy bug, so a strategy that trades both sides runs.
func TestAccount_Size_RefusesAShortSaleOfAShare(t *testing.T) {
	act := newAccount("a", usd(10000), must1(stooqCatalog()))
	o := spyOpen(short)

	err := act.size(o, noOthers())

	require.ErrorIs(t, err, errShortSale)
	assert.True(t, isRejection(err))
	assert.Equal(t, stateRejected, o.state)
	assert.True(t, o.units.IsZero())
}

// SPY's entry buffer is 2% of the sizing price (ADR-099): at 500 the bound is 510,
// and 1% of 10,000 over the 5 stop distance plus the 10 buffer is 6 whole shares.
func TestAccount_Size_AnEntryBufferRateBoundsTheEntryByItsPrice(t *testing.T) {
	act := newAccount("a", usd(10000), must1(stooqCatalog()))
	o := spyOpen(long)

	require.NoError(t, act.size(o, noOthers()))

	assert.Equal(t, num.MustParsePrice("10"), o.entryBuffer)
	assert.Equal(t, num.MustParsePrice("510"), o.priceBound)
	assert.Equal(t, qty(6), o.units)
	assert.Equal(t, "risk", o.risk.bindingLimit)
	assert.Equal(t, usd(30), o.risk.planned)
	assert.Equal(t, usd(90), o.risk.atBound)
}

// The buffer of a price off the rate's grid is rounded up to the tick, so it only
// widens the bound; a limit entry has none, as in any market.
func TestEntryBound_ARateIsRoundedUpToTheTickAndALimitHasNone(t *testing.T) {
	m := goodRaw("EURUSD")
	rate := num.MustParseRate("0.0001")
	m.rules.entryBufferRate, m.rules.unbounded = &rate, false
	c := must1(newCatalog(m.config(t)))
	o := &order{direction: long, orderType: marketOrder, price: num.MustParsePrice("1.23456")}

	buffer, bound, bounded, err := entryBound(o, c.byKey["EURUSD"])

	require.NoError(t, err)
	assert.True(t, bounded)
	assert.Equal(t, num.MustParsePrice("0.00013"), buffer, "0.000123456 rounds up to 0.00013")
	assert.Equal(t, num.MustParsePrice("1.23469"), bound)

	o.orderType = limitOrder
	buffer, _, _, err = entryBound(o, c.byKey["EURUSD"])
	require.NoError(t, err)
	assert.True(t, buffer.IsZero())
}

// An account in another currency cannot value SPY, which settles in USD.
func TestAccount_Size_SPYInAnAccountOfAnotherCurrencyIsRefused(t *testing.T) {
	act := newAccount("a", num.MustParseMoney("10000", num.MustParseCurrency("EUR")), must1(stooqCatalog()))

	err := act.size(spyOpen(long), noOthers())

	require.ErrorIs(t, err, num.ErrCurrencyMismatch)
	assert.False(t, isRejection(err), "a configuration error stops the run")
}
