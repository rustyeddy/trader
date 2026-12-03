package trader

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var cadCurrency = num.MustParseCurrency("CAD")

// usdcad is the default catalog's USDCAD, as a run trades it.
func usdcad(t *testing.T) *market {
	t.Helper()
	m, ok := boundedMarkets().lookup("USDCAD")
	require.True(t, ok)
	return m
}

func TestBidAsk_AtFill(t *testing.T) {
	q := bidAsk{bid: px(131990), ask: px(132010)} // a bar's opening quote, 2 pips apart
	for _, tc := range []struct {
		name string
		p    int64
		buys bool
		want bidAsk
	}{
		{"a buy at the ask's open saw both sides", 132010, true, q},
		{"a sell at the bid's open saw both sides", 131990, false, q},
		{"a buy inside the bar estimates the bid", 132660, true, bidAsk{bid: px(132640), ask: px(132660), estimated: basisBid}},
		{"a sell inside the bar estimates the ask", 131500, false, bidAsk{bid: px(131500), ask: px(131520), estimated: basisAsk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := q.atFill(px(tc.p), px(tc.p), tc.buys)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("no quote is an error, never a zero rate", func(t *testing.T) {
		_, err := bidAsk{}.atFill(px(132000), px(132000), true)
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
	t.Run("an ask below the bid is an error", func(t *testing.T) {
		_, err := bidAsk{bid: px(132010), ask: px(131990)}.atFill(px(132000), px(132000), true)
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
	t.Run("a bid that would be nothing is an error", func(t *testing.T) {
		_, err := bidAsk{bid: px(1), ask: px(50)}.atFill(px(20), px(20), true)
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
}

func TestCheckQuotes(t *testing.T) {
	good := cadBar(0, [4]int64{132000, 132100, 131900, 132050}, 20, 20)
	require.NoError(t, checkQuotes(good))
	for _, tc := range []struct {
		name    string
		corrupt func(*marketdata.Bar)
	}{
		{"no bid", func(b *marketdata.Bar) { b.Bid = marketdata.OHLC{} }},
		{"no ask", func(b *marketdata.Bar) { b.Ask = marketdata.OHLC{} }},
		{"a zero bid high", func(b *marketdata.Bar) { b.Bid.High = num.Price{} }},
		{"a zero ask close", func(b *marketdata.Bar) { b.Ask.Close = num.Price{} }},
		{"an ask below the bid at the open", func(b *marketdata.Bar) { b.Ask.Open = px(131999) }},
		{"an ask below the bid at the close", func(b *marketdata.Bar) { b.Ask.Close = px(132049) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := good
			tc.corrupt(&b)

			assert.ErrorIs(t, checkQuotes(b), errNoConversionQuote)
		})
	}
}

// An account values a pair quoted in its currency as it is, one whose base is its
// currency at the pair's own quotes, and nothing else (ADR-096).
func TestMarket_ConvertedValuedInAndUnitNotional(t *testing.T) {
	cat := boundedMarkets()
	eurgbp, err := newMarket(rawMarket{key: "EURGBP", symbol: "EURGBP", base: "EUR", quote: "GBP", settle: "GBP",
		multiplier: rateOne, tick: "0.00001", step: oneUnit, tradable: true,
		rules: tradingRules{marginRate: rateTwoPercent}}.config(t))
	require.NoError(t, err)
	for _, tc := range []struct {
		m                   *market
		converted, valuedIn bool
		conversion          string
		notional            num.Price
	}{
		{cat.byKey["EURUSD"], false, true, ConversionNone, px(110000)},
		{cat.byKey["USDCAD"], true, true, ConversionInverseOwnQuotes, priceOne},
		{eurgbp, false, false, ConversionNone, px(110000)},
	} {
		t.Run(tc.m.key, func(t *testing.T) {
			assert.Equal(t, tc.converted, tc.m.converted(usdCurrency))
			assert.Equal(t, tc.valuedIn, tc.m.valuedIn(usdCurrency))
			assert.Equal(t, tc.conversion, tc.m.conversionOf(usdCurrency))
			assert.Equal(t, tc.notional, tc.m.unitNotional(px(110000), usdCurrency))
		})
	}
	assert.False(t, cat.byKey["USDCAD"].converted(cadCurrency), "a CAD account would value it directly")
}

// USDJPY's planned-loss rates are the same rule in yen: its allowance is 0.10.
func TestMarket_LossRate_USDJPY(t *testing.T) {
	m, ok := boundedMarkets().lookup("USDJPY")
	require.True(t, ok)
	for _, tc := range []struct {
		name              string
		d                 direction
		stop, bid, spread string
		want              string
	}{
		{"a long converts at its stop", long, "149.250", "150.000", "0", "149.250"},
		{"a short at its bid when its stop is far", short, "150.750", "149.970", "0", "149.970"},
		{"a short at its stop less the allowance when that is lower", short, "150.050", "149.970", "0", "149.950"},
		{"an observed spread within the allowance changes nothing", short, "150.050", "149.970", "0.080", "149.950"},
		{"a wider observed spread raises the allowance", short, "150.050", "149.970", "0.250", "149.800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := num.MustParsePrice
			got, err := m.lossRate(usdCurrency, tc.d, p(tc.stop), p(tc.bid), p(tc.spread))

			require.NoError(t, err)
			assert.Equal(t, p(tc.want), got)
		})
	}
}

// A long's planned loss is converted at its stop; a short's at the lower of the
// lowest bid on its path and its stop less the allowance, or less a wider observed
// spread (ADR-096, owner decision on #771).
func TestMarket_LossRate(t *testing.T) {
	m := usdcad(t) // allowance 0.0015
	for _, tc := range []struct {
		name              string
		d                 direction
		stop, bid, spread int64
		want              int64
	}{
		{"a long converts at its stop", long, 131500, 132000, 0, 131500},
		{"a short at its bid when its stop is far", short, 132660, 131960, 0, 131960},
		{"a short at its stop less the allowance when that is lower", short, 132050, 131960, 0, 131900},
		{"an observed spread within the allowance changes nothing", short, 132050, 131960, 100, 131900},
		{"a wider observed spread raises the allowance", short, 132050, 131960, 250, 131800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := m.lossRate(usdCurrency, tc.d, px(tc.stop), px(tc.bid), px(tc.spread))

			require.NoError(t, err)
			assert.Equal(t, px(tc.want), got)
		})
	}
	t.Run("a market quoted in the account currency needs none", func(t *testing.T) {
		got, err := boundedMarkets().byKey["EURUSD"].lossRate(usdCurrency, short, px(111000), px(110000), num.Price{})
		require.NoError(t, err)
		assert.True(t, got.IsZero())
	})
	t.Run("a short with no allowance is a configuration error", func(t *testing.T) {
		m := usdcad(t)
		m.rules.stopSpreadAllowance = nil
		_, err := m.lossRate(usdCurrency, short, px(132050), px(131960), num.Price{})
		assert.ErrorIs(t, err, errNoSpreadAllowance)
	})
	t.Run("no stop or no bid left is an error, never a zero rate", func(t *testing.T) {
		_, err := m.lossRate(usdCurrency, long, num.Price{}, px(1), num.Price{})
		assert.ErrorIs(t, err, errNoConversionQuote)
		_, err = m.lossRate(usdCurrency, short, px(100), px(50), num.Price{})
		assert.ErrorIs(t, err, errNoConversionQuote)
		_, err = m.lossRate(usdCurrency, short, px(132050), num.Price{}, num.Price{})
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
	t.Run("the allowance a short used is reported", func(t *testing.T) {
		assert.Equal(t, px(150), *m.spreadAllowance(usdCurrency, short, px(20)))
		assert.Equal(t, px(250), *m.spreadAllowance(usdCurrency, short, px(250)))
		assert.Nil(t, m.spreadAllowance(usdCurrency, long, px(250)))
		assert.Nil(t, boundedMarkets().byKey["EURUSD"].spreadAllowance(usdCurrency, short, px(250)))
	})
}

// Each conversion is one division (or multiplication) by the rate, rounded
// half-even at 1e-8, as the exact rational reference rounds it.
func TestFromQuoteAndToQuote_AgreeWithTheExactReference(t *testing.T) {
	for _, tc := range []struct{ amount, rate string }{
		{"124.19010", "1.31500"},
		{"-245.94510", "1.31000"},
		{"241.07490", "1.33020"},
		{"0.00001", "1.37777"},
		{"1000000", "1.45903"},
		{"-0.00000003", "1.5"},
	} {
		t.Run(tc.amount+"/"+tc.rate, func(t *testing.T) {
			cad := num.MustParseMoney(tc.amount, cadCurrency)
			r := num.MustParsePrice(tc.rate)

			got, err := fromQuote(cad, r, usdCurrency)

			require.NoError(t, err)
			assert.Equal(t, usdOf(new(big.Rat).Quo(ratText(tc.amount), ratText(tc.rate))), got)
			back, err := toQuote(got, r, cadCurrency)
			require.NoError(t, err)
			assert.Equal(t, num.MustParseMoney(round8(new(big.Rat).Mul(ratM(got), ratText(tc.rate))), cadCurrency), back)
		})
	}
	t.Run("a zero rate is no conversion", func(t *testing.T) {
		got, err := fromQuote(usd(5), num.Price{}, usdCurrency)
		require.NoError(t, err)
		assert.Equal(t, usd(5), got)
		got, err = toQuote(usd(5), num.Price{}, cadCurrency)
		require.NoError(t, err)
		assert.Equal(t, usd(5), got)
	})
}

// At JPY scale (#775) a conversion is still one exact division rounded once,
// half-even at 1e-8 USD: the error against the exact quotient is at most 0.5e-8
// USD at every rate, whatever the size of the yen amount. The sweep covers every
// USDJPY rate since 2010 (75.318 to 163.995) and amounts from one tick on one
// unit to 50,000,000 units (the order notional limit) moved 165 yen; the round
// trip back to yen is one multiplication rounded at 1e-8 JPY.
func TestFromQuote_AtJPYScaleIsWithinHalfAUnitOfTheEighthDecimal(t *testing.T) {
	jpy := num.MustParseCurrency("JPY")
	half := big.NewRat(1, 200_000_000) // 0.5e-8
	units := []int64{1, 7, 999, 24_351, 333_333, 50_000_000}
	dists := []string{"0.001", "0.037", "0.750", "1.999", "12.345", "165.000"}
	checked := 0
	for r := int64(75_000); r <= 165_000; r += 997 { // rates in thousandths of a yen
		rate := num.MustParsePrice(fmt.Sprintf("%d.%03d", r/1000, r%1000))
		for _, u := range units {
			for _, d := range dists {
				for _, sign := range []string{"", "-"} {
					exactJPY := new(big.Rat).Mul(big.NewRat(u, 1), ratText(sign+d))
					amount := num.MustParseMoney(exactJPY.FloatString(3), jpy)
					got, err := fromQuote(amount, rate, usdCurrency)
					require.NoError(t, err)

					exact := new(big.Rat).Quo(exactJPY, ratP(rate))
					require.Equal(t, usdOf(exact), got, "%s / %s", amount, rate)
					diff := new(big.Rat).Sub(ratM(got), exact)
					require.LessOrEqual(t, diff.Abs(diff).Cmp(half), 0, "%s / %s is within 0.5e-8 USD", amount, rate)

					back, err := toQuote(got, rate, jpy)
					require.NoError(t, err)
					require.Equal(t, num.MustParseMoney(round8(new(big.Rat).Mul(ratM(got), ratP(rate))), jpy), back)
					checked++
				}
			}
		}
	}
	assert.Equal(t, 91*6*6*2, checked)
}

// A gain is divided by the ask and a loss by the bid, and the record says whether
// that side was estimated.
func TestMarket_ToAccount(t *testing.T) {
	m := usdcad(t)
	estimatedAsk := bidAsk{bid: px(133000), ask: px(133020), estimated: basisAsk}
	estimatedBid := bidAsk{bid: px(132630), ask: px(132660), estimated: basisBid}
	for _, tc := range []struct {
		name      string
		amount    string
		q         bidAsk
		rate      int64
		side      string
		estimated bool
	}{
		{"a gain at the estimated ask", "241.07490", estimatedAsk, 133020, basisAsk, true},
		{"a loss at the observed bid", "-124.19010", estimatedAsk, 133000, basisBid, false},
		{"a loss at the estimated bid", "-126.30170", estimatedBid, 132630, basisBid, true},
		{"a gain at the observed ask", "241.92630", estimatedBid, 132660, basisAsk, false},
		{"zero is converted as a gain", "0", estimatedBid, 132660, basisAsk, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cad := num.MustParseMoney(tc.amount, cadCurrency)

			got, c, err := m.toAccount(cad, usdCurrency, tc.q)

			require.NoError(t, err)
			want := usdOf(new(big.Rat).Quo(ratText(tc.amount), ratP(px(tc.rate))))
			assert.Equal(t, want, got)
			assert.Equal(t, conversion{quoteAmount: cad, amount: want, rate: px(tc.rate), side: tc.side, estimated: tc.estimated}, c)
		})
	}
	t.Run("a market quoted in the account currency is unchanged and unrecorded", func(t *testing.T) {
		got, c, err := boundedMarkets().byKey["EURUSD"].toAccount(usd(7), usdCurrency, bidAsk{})
		require.NoError(t, err)
		assert.Equal(t, usd(7), got)
		assert.Equal(t, conversion{}, c)
	})
	t.Run("no quote is an error", func(t *testing.T) {
		_, _, err := m.toAccount(num.MustParseMoney("-1", cadCurrency), usdCurrency, bidAsk{})
		assert.ErrorIs(t, err, errNoConversionQuote)
	})
}
