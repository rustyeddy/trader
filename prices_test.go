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

// USDJPY's tick is 0.001 (#775): a price is rounded against the order to three
// decimals, and an off-tick quote of 151.0005 trades at 151.001 for a buy and
// 151.000 for a sell.
func TestMarket_Executable_RoundsToTheJPYTick(t *testing.T) {
	m := boundedMarkets().byKey["USDJPY"]
	p := num.MustParsePrice
	for _, tc := range []struct {
		in        string
		buy, sell string
	}{
		{"151.000", "151.000", "151.000"},  // on a tick
		{"151.0005", "151.001", "151.000"}, // half a tick
		{"151.00001", "151.001", "151.000"},
		{"151.00999", "151.010", "151.009"},
		{"75.3185", "75.319", "75.318"}, // a 2011 low, off the tick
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
	_, err := m.executable(p("0.0004"), false)
	assert.ErrorIs(t, err, errNoExecutablePrice, "below one tick a sell has no price")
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

// seriesFor reads the bar itself: on a bar with both quotes a buy trades on the
// ask and a sell on the bid (#761); a bar with one side or none trades on its own
// series, under that series' name, whichever way the order goes.
func TestSeriesFor_ReadsTheBar(t *testing.T) {
	quotedBar := spreadBar(1, 110000, 110100, 109900, 110000)
	oneSide := quotedBar
	oneSide.Ask = marketdata.OHLC{}
	tradeOnly := marketdata.Bar{Instrument: "EURUSD", Time: testStart,
		Trade: marketdata.OHLC{Open: px(110000), High: px(110100), Low: px(109900), Close: px(110000)}}
	for _, tc := range []struct {
		name  string
		bar   marketdata.Bar
		buys  bool
		want  marketdata.OHLC
		basis string
	}{
		{"a buy, quoted", quotedBar, true, quotedBar.Ask, basisAsk},
		{"a sell, quoted", quotedBar, false, quotedBar.Bid, basisBid},
		{"a buy, one side", oneSide, true, oneSide.Mid, basisMid},
		{"a sell, one side", oneSide, false, oneSide.Mid, basisMid},
		{"a buy, trade only", tradeOnly, true, tradeOnly.Trade, basisTrade},
		{"a sell, trade only", tradeOnly, false, tradeOnly.Trade, basisTrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, basis := seriesFor(tc.bar, tc.buys)

			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.basis, basis)
		})
	}
}

// spreadOf is the opening ask less the opening bid, and zero without both quotes.
func TestSpreadOf(t *testing.T) {
	quotedBar := spreadBar(1, 110000, 110100, 109900, 110000)
	want, err := quotedBar.Ask.Open.Sub(quotedBar.Bid.Open)
	require.NoError(t, err)
	require.False(t, want.IsZero(), "the fixture has a spread")
	assert.Equal(t, want, spreadOf(quotedBar))

	oneSide := quotedBar
	oneSide.Bid = marketdata.OHLC{}
	assert.True(t, spreadOf(oneSide).IsZero())
	assert.True(t, spreadOf(dayBar(1, 110000, 110100, 109900, 110000)).IsZero(), "mid only")
}
