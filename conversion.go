package trader

import (
	"errors"
	"fmt"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// Currency conversion (ADR-096). An account values a pair quoted in its own
// currency as it always has. A pair whose base is the account currency (USDCAD in
// a USD account) is valued from its own quotes: one unit of the quote currency is
// worth 1/price of the account currency, so a CAD amount becomes USD by dividing it
// by USDCAD. Its notional is its units, in the account currency, at any price. Each
// amount in the quote currency is converted when it arises, once, on the side that
// gives the account less: a gain is divided by the ask, a loss by the bid. The
// account never holds the quote currency.

// The values of the run settings' Conversion, per instrument.
const (
	// ConversionNone is a market quoted in the account currency: nothing to convert.
	ConversionNone = "none"
	// ConversionInverseOwnQuotes is a pair whose base is the account currency,
	// whose amounts are converted at its own quotes (ADR-096).
	ConversionInverseOwnQuotes = "inverse_own_quotes"
)

// ConversionPolicySide is the value of Settings.ConversionPolicy: an amount in a
// market's quote currency is converted when it arises at the market's own quotes,
// a gain at the ask and a loss at the bid, and a planned loss at the lowest bid on
// its path (ADR-096).
const ConversionPolicySide = "inverse_own_quotes_side"

// errNoConversionQuote reports a market whose amounts must be converted with no
// usable quote to convert them at: a bar without both a positive bid and ask, or
// an ask below the bid. It is a data error that stops the run, never a rejection:
// a rate is never defaulted, carried over from another instrument or taken from a
// later bar.
var errNoConversionQuote = errors.New("no conversion quote")

// errNoSpreadAllowance reports a short in a converted market whose stop spread
// allowance is unset: a configuration error.
var errNoSpreadAllowance = errors.New("no stop spread allowance")

// priceOne is a price of 1, the account-currency notional of one unit of a pair
// whose base is the account currency.
var priceOne = num.MustParsePrice("1")

// bidAsk is a market's bid and ask at one moment, the rates its amounts are
// converted at. estimated names the side ("bid" or "ask") that was not observed
// but derived from the fill and the bar's opening spread, "" when both were.
type bidAsk struct {
	bid, ask  num.Price
	estimated string
}

// spread is ask less bid.
func (q bidAsk) spread() (num.Price, error) { return q.ask.Sub(q.bid) }

// openingQuote and closingQuote are b's bid and ask at its open and its close. On
// a bar as known at its open (openOnly) the two are the same.
func openingQuote(b marketdata.Bar) bidAsk { return bidAsk{bid: b.Bid.Open, ask: b.Ask.Open} }
func closingQuote(b marketdata.Bar) bidAsk { return bidAsk{bid: b.Bid.Close, ask: b.Ask.Close} }

// atFill is the quote at a fill on the ask when it buys, against q, the quote of
// the bar's open it filled on (or of its close, for a closeout at the close).
// observed is the price the bar gave the fill, before it was rounded to a tick,
// and p the rounded price it traded at. A fill at that side's own quote (at the
// open, or a closeout at the close) has both sides observed, exactly as the bar
// has them, even off a tick. A fill inside the bar, at a trigger, observed only
// its own side: the other is p plus or minus q's spread, the last pair known
// before the fill, and is marked estimated.
func (q bidAsk) atFill(observed, p num.Price, buys bool) (bidAsk, error) {
	if q.bid.IsZero() || q.ask.IsZero() {
		return bidAsk{}, fmt.Errorf("%w: the fill at %s has no quote", errNoConversionQuote, p)
	}
	if buys && observed.Equal(q.ask) || !buys && observed.Equal(q.bid) {
		return q, nil
	}
	spread, err := q.spread()
	if err != nil {
		return bidAsk{}, fmt.Errorf("%w: ask %s below bid %s", errNoConversionQuote, q.ask, q.bid)
	}
	if buys {
		bid, err := p.Sub(spread)
		if err != nil || bid.IsZero() {
			return bidAsk{}, fmt.Errorf("%w: a fill at %s less the spread %s", errNoConversionQuote, p, spread)
		}
		return bidAsk{bid: bid, ask: p, estimated: basisBid}, nil
	}
	ask, err := p.Add(spread)
	if err != nil {
		return bidAsk{}, fmt.Errorf("%w: %w", errNoConversionQuote, err)
	}
	return bidAsk{bid: p, ask: ask, estimated: basisAsk}, nil
}

// checkQuotes reports errNoConversionQuote unless b has a bid and an ask whose
// prices are all positive and whose ask is not below its bid at the open and the
// close: the quotes a converted market's fills, marks and closeouts use.
func checkQuotes(b marketdata.Bar) error {
	for _, s := range []struct {
		name string
		ohlc marketdata.OHLC
	}{{basisBid, b.Bid}, {basisAsk, b.Ask}} {
		o := s.ohlc
		if o.Open.IsZero() || o.High.IsZero() || o.Low.IsZero() || o.Close.IsZero() {
			return fmt.Errorf("%w: %s bar at %s has no %s", errNoConversionQuote, b.Instrument, b.Time.UTC().Format("2006-01-02T15:04Z"), s.name)
		}
	}
	if b.Ask.Open.Cmp(b.Bid.Open) < 0 || b.Ask.Close.Cmp(b.Bid.Close) < 0 {
		return fmt.Errorf("%w: %s bar at %s has an ask below its bid", errNoConversionQuote, b.Instrument, b.Time.UTC().Format("2006-01-02T15:04Z"))
	}
	return nil
}

// converted reports whether an account in currency converts m's amounts: m is
// quoted in another currency and its base is currency.
func (m *market) converted(currency num.Currency) bool {
	return !m.quote.Equal(currency) && m.base.Equal(currency)
}

// valuedIn reports whether an account in currency can value m: m is quoted in
// currency, or converted at its own quotes.
func (m *market) valuedIn(currency num.Currency) bool {
	return m.quote.Equal(currency) || m.converted(currency)
}

// conversionOf names how an account in currency values m, for the run settings.
func (m *market) conversionOf(currency num.Currency) string {
	if m.converted(currency) {
		return ConversionInverseOwnQuotes
	}
	return ConversionNone
}

// unitNotional is the notional of one unit of m at p, in currency: p, or 1 for a
// pair whose base is currency, whose notional is its units at any price.
func (m *market) unitNotional(p num.Price, currency num.Currency) num.Price {
	if m.converted(currency) {
		return priceOne
	}
	return p
}

// lossRate is the rate a loss of a position in m, in direction d, to stop is
// converted at for an account in currency (ADR-096), or zero when m needs no
// conversion. A long's stop sells at the bid, so its rate is the stop. A short's
// stop buys at the ask, when the bid is lower by the spread, so its rate is the
// lower of bid, the lowest bid known on its path (the price bound at sizing, the
// entry fill at the fill, the latest bid as it is held), and the stop less the
// market's stop spread allowance, or less spread when that is wider (the spread a
// fill observed).
func (m *market) lossRate(currency num.Currency, d direction, stop, bid, spread num.Price) (num.Price, error) {
	if !m.converted(currency) {
		return num.Price{}, nil
	}
	if stop.IsZero() {
		return num.Price{}, fmt.Errorf("%w: a loss to no stop", errNoConversionQuote)
	}
	if d == long {
		return stop, nil
	}
	if m.rules.stopSpreadAllowance == nil {
		return num.Price{}, fmt.Errorf("%w: %s", errNoSpreadAllowance, m.key)
	}
	allowance := num.Max(*m.rules.stopSpreadAllowance, spread)
	r := bid
	if allowance.Cmp(stop) < 0 {
		atStop, err := stop.Sub(allowance)
		if err != nil {
			return num.Price{}, err
		}
		r = num.Min(r, atStop)
	} else {
		r = num.Price{} // no bid is left at the stop
	}
	if r.IsZero() {
		return num.Price{}, fmt.Errorf("%w: a short's stop %s less the allowance %s, bid %s", errNoConversionQuote, stop, allowance, bid)
	}
	return r, nil
}

// spreadAllowance is the allowance lossRate applies to a short in m with the
// observed spread, or nil when m needs no conversion or d is long.
func (m *market) spreadAllowance(currency num.Currency, d direction, spread num.Price) *num.Price {
	if !m.converted(currency) || d != short || m.rules.stopSpreadAllowance == nil {
		return nil
	}
	a := num.Max(*m.rules.stopSpreadAllowance, spread)
	return &a
}

// rateOf is p as a Rate. The division by 1 is exact: a Price has the scale of a
// Rate.
func rateOf(p num.Price) (num.Rate, error) { return p.Div(priceOne) }

// fromQuote converts amount, in a quote currency, to currency at rate r: amount
// divided by r, rounded half-even at 1e-8 (one rounding, ADR-087). A zero r is no
// conversion: amount is already in currency.
func fromQuote(amount num.Money, r num.Price, currency num.Currency) (num.Money, error) {
	if r.IsZero() {
		return amount, nil
	}
	rate, err := rateOf(r)
	if err != nil {
		return num.Money{}, err
	}
	relabelled, err := amount.Convert(currency, rateOne) // exact: times 1
	if err != nil {
		return num.Money{}, err
	}
	return relabelled.DivRate(rate)
}

// toQuote is amount, in the account currency, in the quote currency at rate r:
// amount times r, rounded half-even at 1e-8 (Money.Convert). A zero r is no
// conversion.
func toQuote(amount num.Money, r num.Price, quoteCurrency num.Currency) (num.Money, error) {
	if r.IsZero() {
		return amount, nil
	}
	rate, err := rateOf(r)
	if err != nil {
		return num.Money{}, err
	}
	return amount.Convert(quoteCurrency, rate)
}

// conversion is how one amount in a quote currency became account currency, for
// the journal: the amount before (quoteAmount) and after (amount), the rate, the
// side it is ("bid" or "ask") and whether that side was estimated. It is the zero
// value for a market that needs no conversion.
type conversion struct {
	quoteAmount num.Money
	amount      num.Money
	rate        num.Price
	side        string
	estimated   bool
}

// toAccount converts amount, in m's quote currency, to currency at q: unchanged
// when m needs no conversion; otherwise a gain (or zero) is divided by the ask
// and a loss by the bid (ADR-096).
func (m *market) toAccount(amount num.Money, currency num.Currency, q bidAsk) (num.Money, conversion, error) {
	if !m.converted(currency) {
		return amount, conversion{}, nil
	}
	sign, err := moneySign(amount)
	if err != nil {
		return num.Money{}, conversion{}, err
	}
	c := conversion{quoteAmount: amount, rate: q.ask, side: basisAsk}
	if sign < 0 {
		c.rate, c.side = q.bid, basisBid
	}
	if c.rate.IsZero() {
		return num.Money{}, conversion{}, fmt.Errorf("%w: %s has no %s to convert %s at", errNoConversionQuote, m.key, c.side, amount)
	}
	c.estimated = q.estimated == c.side
	converted, err := fromQuote(amount, c.rate, currency)
	if err != nil {
		return num.Money{}, conversion{}, fmt.Errorf("convert %s: %w", m.key, err)
	}
	c.amount = converted
	return converted, c, nil
}
