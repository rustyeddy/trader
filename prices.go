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

// seriesFor is the price series an order that buys (or sells) trades on in b,
// and its name. On a bar with both quotes every order trades on its side: a buy
// at the ask, a sell at the bid (#750 for resting exits, #761 for everything
// else). A bar without both quotes trades everything on b.OHLC: nothing is
// invented. On the bar as known at its open (openOnly) every series is already
// collapsed to its open.
func seriesFor(b marketdata.Bar, buys bool) (marketdata.OHLC, string) {
	switch {
	case !quoted(b):
		return b.OHLC(), seriesName(b)
	case buys:
		return b.Ask, basisAsk
	}
	return b.Bid, basisBid
}

// spreadOf is the spread of b's opening quotes, ask less bid, or zero for a bar
// without both quotes. It is journaled with each fill on a quoted bar, so a reader
// can estimate the half-spread the fill paid.
func spreadOf(b marketdata.Bar) num.Price {
	if !quoted(b) {
		return num.Price{}
	}
	s, err := b.Ask.Open.Sub(b.Bid.Open)
	if err != nil { // an ask below the bid is not a valid bar (Bar.Validate)
		return num.Price{}
	}
	return s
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
