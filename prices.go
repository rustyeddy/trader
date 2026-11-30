package trader

import (
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// The values of a filled order's price basis (journal price_basis): the price
// series it traded on.
const (
	basisBid   = "bid"
	basisAsk   = "ask"
	basisMid   = "mid"
	basisTrade = "trade"
)

// barKey names one bar of one instrument.
type barKey struct {
	instrument string
	time       time.Time
}

// barPrices is what the engine keeps of a bar beside the single series it trades
// (#750): the name of that series in the data (basis), and the bar's bid and ask,
// when it had both, rounded outward to whole ticks. The bar itself carries only
// the tick-rounded series, so strategies, sizing, marks and entries see what they
// always did; the quotes are read only for the broker's resting exits.
type barPrices struct {
	basis    string
	bid, ask marketdata.OHLC // both zero when the bar was not quoted
}

// quoted reports whether the bar had both a bid and an ask.
func (p barPrices) quoted() bool { return !p.bid.IsZero() && !p.ask.IsZero() }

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

// atOpen collapses s to its opening price, as openOnly does a bar.
func atOpen(s marketdata.OHLC) marketdata.OHLC {
	o := s.Open
	return marketdata.OHLC{Open: o, High: o, Low: o, Close: o}
}

// pricesOf is what the broker knows of b's prices (see barPrices): from the run's
// table when it has the bar, else what the bar itself shows, its quotes included
// when it has both.
func (br *broker) pricesOf(b marketdata.Bar) barPrices {
	if p, ok := br.prices[barKey{b.Instrument, b.Time}]; ok {
		return p
	}
	p := barPrices{basis: seriesName(b)}
	if !b.Bid.IsZero() && !b.Ask.IsZero() {
		p.bid, p.ask = b.Bid, b.Ask
	}
	return p
}

// seriesFor is the price series o executes against on b, and its name. A resting
// exit the broker holds (a stop, trailing or not, or a take profit) trades on its
// exit side when the bar was quoted: a long's exit sells at the bid and a short's
// buys at the ask (#750). Everything else, and every exit on a bar without both
// quotes, uses the bar's own series. open says b is the bar as known at its open
// (openOnly), so the exit side is collapsed to its open too.
func (br *broker) seriesFor(b marketdata.Bar, o *order, open bool) (marketdata.OHLC, string) {
	p := br.pricesOf(b)
	if o.action != close || (o.reason != reasonStopLoss && o.reason != reasonTakeProfit) || !p.quoted() {
		return b.OHLC(), p.basis
	}
	side, name := p.bid, basisBid
	if o.direction == short {
		side, name = p.ask, basisAsk
	}
	if open {
		side = atOpen(side)
	}
	return side, name
}
