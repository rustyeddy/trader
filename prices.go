package trader

import (
	"errors"
	"fmt"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// The values of a filled order's price basis (journal price_basis): the price
// series it traded on.
const (
	basisBid   = "bid"
	basisAsk   = "ask"
	basisMid   = "mid"
	basisTrade = "trade"
)

// seriesName is the name of the series b.OHLC returns: mid, then trade, then
// bid, then ask; "" for a bar with none.
func seriesName(b marketdata.Bar) string {
	for _, s := range []struct {
		name string
		ohlc marketdata.OHLC
	}{{basisMid, b.Mid}, {basisTrade, b.Trade}, {basisBid, b.Bid}, {basisAsk, b.Ask}} {
		if !s.ohlc.IsZero() {
			return s.name
		}
	}
	return ""
}

// quoted reports whether b has both a bid and an ask.
func quoted(b marketdata.Bar) bool { return !b.Bid.IsZero() && !b.Ask.IsZero() }

// seriesFor is the price series o executes against on b, and its name. A resting
// exit the broker holds (a stop, trailing or not, or a take profit) trades on its
// exit side when the bar has both quotes: a long's exit sells at the bid and a
// short's buys at the ask (#750). Everything else, and every exit on a bar
// without both quotes, uses b.OHLC. On the bar as known at its open (openOnly)
// every series is already collapsed to its open.
func seriesFor(b marketdata.Bar, o *order) (marketdata.OHLC, string) {
	if o.action != close || (o.reason != reasonStopLoss && o.reason != reasonTakeProfit) || !quoted(b) {
		return b.OHLC(), seriesName(b)
	}
	if o.direction == short {
		return b.Ask, basisAsk
	}
	return b.Bid, basisBid
}

// errNoExecutablePrice reports a price that is not a positive whole number of
// the market's ticks once rounded for execution.
var errNoExecutablePrice = errors.New("no executable price")

// executable is p as a price an order can trade at in m: a whole number of m's
// ticks, rounded against the order, a buy up and a sell down, so rounding never
// makes a fill better than the observation it came from. A price already on a
// tick is unchanged. A bar's prices are observations and may sit between ticks
// (a mid between a bid and an ask an odd number of ticks apart); only the
// prices an order executes or is sized at are rounded, here. A sell that
// rounds to zero, or a buy that overflows, has no executable price.
func (m *market) executable(p num.Price, buys bool) (num.Price, error) {
	round := p.RoundDown
	if buys {
		round = p.RoundUp
	}
	r, err := round(m.tick)
	if err != nil {
		return num.Price{}, fmt.Errorf("%w: %s %s: %v", errNoExecutablePrice, m.key, p, err)
	}
	if r.IsZero() {
		return num.Price{}, fmt.Errorf("%w: %s %s rounds to %s at the tick %s", errNoExecutablePrice, m.key, p, r, m.tick)
	}
	return r, nil
}
