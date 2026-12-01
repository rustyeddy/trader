package trader

import (
	"testing"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An executable price is a whole tick, rounded against the order: a buy up, a
// sell down. A price already on a tick is unchanged either way.
func TestMarket_Executable_RoundsAgainstTheOrder(t *testing.T) {
	m := testMarkets().byKey["EURUSD"] // a tick of 0.00001
	p := num.MustParsePrice
	for _, tc := range []struct {
		in        string
		buy, sell string
	}{
		{"1.10000", "1.10000", "1.10000"},      // on a tick
		{"1.100005", "1.10001", "1.10000"},     // half a tick: no tie rule, the side decides
		{"1.1000001", "1.10001", "1.10000"},    // just above a tick
		{"1.1000099", "1.10001", "1.10000"},    // just below the next
		{"0.000015", "0.00002", "0.00001"},     // near the bottom
		{"0.00001", "0.00001", "0.00001"},      // the smallest price
		{"12.3456789", "12.34568", "12.34567"}, // far from 1
	} {
		t.Run(tc.in, func(t *testing.T) {
			buy, err := m.executable(p(tc.in), true)
			require.NoError(t, err)
			sell, err := m.executable(p(tc.in), false)
			require.NoError(t, err)

			assert.Equal(t, p(tc.buy), buy)
			assert.Equal(t, p(tc.sell), sell)
		})
	}
}

// A sell below one tick rounds to nothing and a buy that cannot round up
// overflows: neither is a price, and neither is ever filled at zero or wrapped.
func TestMarket_Executable_RefusesWhatIsNoPrice(t *testing.T) {
	m := testMarkets().byKey["EURUSD"]

	_, err := m.executable(num.MustParsePrice("0.000004"), false)
	require.ErrorIs(t, err, errNoExecutablePrice)
	assert.ErrorContains(t, err, "EURUSD")
	buy, err := m.executable(num.MustParsePrice("0.000004"), true)
	require.NoError(t, err)
	assert.Equal(t, num.MustParsePrice("0.00001"), buy, "a buy rounds up to one tick")

	_, err = m.executable(num.MustParsePrice("92233720368.54775807"), true)
	require.ErrorIs(t, err, errNoExecutablePrice)
	_, err = m.executable(num.Price{}, false)
	require.ErrorIs(t, err, errNoExecutablePrice, "zero is no price")
}

// seriesFor reads the bar itself: a resting exit of the broker's takes its exit
// side when the bar has both quotes; everything else, and any bar with one side
// or none, takes the bar's own series, under that series' name.
func TestSeriesFor_ReadsTheBar(t *testing.T) {
	quotedBar := spreadBar(1, 110000, 110100, 109900, 110000)
	oneSide := quotedBar
	oneSide.Ask = marketdata.OHLC{}
	tradeOnly := marketdata.Bar{Instrument: "EURUSD", Time: testStart,
		Trade: marketdata.OHLC{Open: px(110000), High: px(110100), Low: px(109900), Close: px(110000)}}
	stopOf := func(d direction) *order {
		return &order{action: close, reason: reasonStopLoss, direction: d}
	}
	for _, tc := range []struct {
		name  string
		bar   marketdata.Bar
		o     *order
		want  marketdata.OHLC
		basis string
	}{
		{"a long's stop, quoted", quotedBar, stopOf(long), quotedBar.Bid, basisBid},
		{"a short's stop, quoted", quotedBar, stopOf(short), quotedBar.Ask, basisAsk},
		{"a short's target, quoted", quotedBar, &order{action: close, reason: reasonTakeProfit, direction: short}, quotedBar.Ask, basisAsk},
		{"a strategy close, quoted", quotedBar, &order{action: close, reason: reasonStrategy}, quotedBar.Mid, basisMid},
		{"an open, quoted", quotedBar, &order{action: open, direction: long}, quotedBar.Mid, basisMid},
		{"a long's stop, one side", oneSide, stopOf(long), oneSide.Mid, basisMid},
		{"a short's stop, trade only", tradeOnly, stopOf(short), tradeOnly.Trade, basisTrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, basis := seriesFor(tc.bar, tc.o)

			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.basis, basis)
		})
	}
}
