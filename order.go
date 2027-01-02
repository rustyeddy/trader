package trader

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// direction is the direction of a position, not an order side (buy/sell).
type direction uint8

const (
	noDirection direction = iota
	long
	short
)

// action is what the order asks to do to the position in its instrument.
type action uint8

const (
	noAction action = iota
	open
	add
	close
	reduce
	amend // tighten the protective stop or target of an open position, or turn a fixed stop into a trailing one
	// cancelEntry withdraws a waiting open, named by target (#880).
	cancelEntry
)

type orderType uint8

const (
	noOrder orderType = iota
	marketOrder
	limitOrder
	stopOrder
)

// orderState is where an order is in its lifecycle: requested by a strategy,
// sized by the account, submitted to the broker, then filled or rejected. A
// rejection declines an order; a cancellation ends one that was already
// accepted (submitted) before it filled.
type orderState uint8

const (
	stateRequested orderState = iota
	stateSized
	stateSubmitted
	stateFilled
	stateRejected
	stateCancelled // accepted earlier, no longer active
)

// orderReason is why the order exists. A liquidation is still an ordinary
// closing order that ends filled; the reason is what tells it apart in the
// audit trail.
type orderReason uint8

const (
	reasonStrategy       orderReason = iota // the strategy asked for it
	reasonStopLoss                          // a stop-loss triggered
	reasonMarginCloseout                    // the broker liquidated the position
	reasonTakeProfit                        // a take-profit limit triggered
)

func (r orderReason) String() string {
	switch r {
	case reasonStrategy:
		return "strategy"
	case reasonStopLoss:
		return "stop loss"
	case reasonMarginCloseout:
		return "margin closeout"
	case reasonTakeProfit:
		return "take profit"
	}
	return "unknown"
}

// orderEvent is one entry in an order's history.
type orderEvent struct {
	state  orderState
	time   time.Time
	reason string // why, for rejections
}

// orderRisk is the risk record of an order. A field that was never worked out is
// left unset (an invalid Money or an empty string), which is not zero. Planned
// risk and risk at fill are what a stop-out at a price plans to lose, never a
// maximum loss: a gap, spread, slippage or a closed market can make an exit lose
// more. No amount here includes spread, commission, financing or slippage.
type orderRisk struct {
	// bindingLimit is the sizing limit that allowed the fewest units, before
	// rounding to the unit step: "instrument", "equity_fraction", "risk", "margin",
	// "notional", "order_leverage", "gross_leverage" or "aggregate_risk", the first
	// of equals in that order; "quantity" for a stopless open, which the strategy sized
	// (ADR-097). Set on a sized open, on an open refused for being below the
	// minimum size, "margin" on one refused because no margin was left at all,
	// "gross_leverage" when no gross room was and "aggregate_risk" when no risk
	// room was.
	bindingLimit string
	// target is the units the sizing rule asked for before any limit or rounding
	// to the unit step (account.targetUnits). Only an open sized in a run with a
	// research policy sets it, to zero when the rule asks for nothing; the
	// order's units are what was admitted. targetOverflow says the rule asked for
	// more than a Quantity holds, and target is then nil.
	target         *num.Quantity
	targetOverflow bool
	// planned is the planned risk of a sized open: its units times the distance
	// from the price it was sized from to its stop.
	planned num.Money
	// atBound is a sized open's risk at its price bound: its units times the
	// distance from the sizing price to the stop plus the entry buffer, the most
	// an accepted fill can have at risk to that stop. Unset without a bound.
	atBound num.Money
	// atFill is a filled open's risk at fill: its units times the distance from
	// the fill price to its stop on the losing side, zero when it filled at or
	// beyond the stop.
	atFill num.Money
	// rate is the rate a sized open's planned risk and risk at the bound were
	// converted at, and fillRate the one its risk at fill was; fillAllowance is the
	// stop spread allowance a short's fillRate used. All are zero (nil) in a market
	// that needs no conversion (ADR-096).
	rate, fillRate num.Price
	fillAllowance  *num.Price
	// openOrder is, on a filled close, the id of the open that made the position
	// it closed.
	openOrder string
	// excess is, on a filled close, the amount by which the realized loss is more
	// than that open's planned risk. It is positive, or unset when the loss is not
	// more than planned or nothing was planned.
	excess num.Money
}

// order carries a request from the strategy through sizing, the broker and
// back to the trader. A strategy fills in what it wants (instrument, action,
// direction); later stages fill in units and prices. A nil *order from a
// strategy means there is nothing to do on that bar.
type order struct {
	id         string
	accountID  string // set by the trader before the order is sized and submitted
	instrument string
	direction  direction
	action     action
	orderType  orderType
	reason     orderReason // zero is reasonStrategy

	price     num.Price
	fillPrice num.Price
	units     num.Quantity
	// fee is the fee this order's fill was charged, unset before a fill and in a
	// market with no fee.
	fee      num.Money
	stopLoss num.Price
	// quantity is the units a stopless open asks for (ADR-097): a long in an
	// equity or an ETF. Such an open is not sized from a stop: the strategy names
	// its size, as at a broker, and only the margin, the instrument's unit limits
	// and the order notional limit admit it.
	// It is zero on every other order, and units is still what sizing decides.
	quantity   num.Quantity
	takeProfit num.Price // optional target on an open; 0 means none

	// trail makes the protective stop trail the market by this price distance,
	// ratcheting toward profit and never back. 0 is a fixed stop.
	// On the broker's stop order it is the distance the stop keeps.
	trail num.Price

	// priceBound is the worst price a sized open may fill at: its sizing price
	// moved against it by entryBuffer (zero for a limit entry, whose bound is its
	// own price). Sizing sets both; a worse fill is rejected. A zero priceBound is
	// no bound, as on every order that is not a sized open of a bounded market.
	priceBound  num.Price
	entryBuffer num.Price
	// outsideBound records that the open was rejected for filling past priceBound.
	outsideBound bool

	// risk is what sizing and the fill found out about the order's risk. It is
	// kept for the journal and decides nothing.
	risk orderRisk

	// expires is the first bar time at which a waiting entry is no longer live:
	// the broker cancels it instead of executing it on that bar or any later
	// one. The zero time means good until cancelled.
	expires time.Time

	// target is the id of the waiting open a cancelEntry withdraws; empty on every
	// other order.
	target string

	// boundOpen is, on a stop close (stopClose), the id of the open that made the
	// position the broker bound it to at admission; empty on every other order. It
	// can close that position only.
	boundOpen string

	// decidedAt is when the strategy decided on the order: the availability of
	// the bar it saw, stamped by the trader. The order may not fill on a bar
	// that opened before then, whatever the instrument. Zero only on orders
	// made outside the trader, such as the broker's own exits.
	decidedAt time.Time

	// gapSignal is set by a strategy that knows its signal rested on an indicator
	// that spanned a known gap when it decided this open (EMAX). It is only recorded,
	// to be reported with the trade (exposure.go); false does not say the signal was
	// clean for a strategy that does not set it.
	gapSignal bool

	// decisionClose is the close of the instrument's bar in the frame the order
	// was decided on, on the side an open trades (closeOf), stamped by the trader
	// with decidedAt. Zero when the frame held no bar of the instrument.
	decisionClose num.Price
	// claimedPrice is the strategy's reference price when the trader replaced it
	// with a different decisionClose; zero otherwise.
	claimedPrice num.Price

	// Time is the simulated time of the step the order is on: the bar being
	// processed. The strategy sets it on a new order and record moves it, so it
	// is when the order last changed. The managed clock for live trading will
	// supply the times the same way.
	Time time.Time

	state   orderState
	history []orderEvent

	// journal, when not nil, is told of every transition record writes. It is set
	// before the order's first record, so the requested line is never lost.
	journal *journal

	// priceBasis is the price series a filled order traded on: "bid" or "ask" on
	// a quoted bar, by its side (#750, #761), else the bar's own series ("mid",
	// "trade", or a lone "bid" or "ask"). spread is that bar's opening spread when
	// it traded on a side, zero otherwise. Both are set at the fill.
	priceBasis string
	spread     num.Price

	// barQuote is the bid and ask of the bar the order fills on, at its open, or at
	// its close for a closeout there, and fillQuote the quote at the fill itself
	// (quote.atFill), which a converted market's fill is valued at (ADR-096).
	// conversion is how a filled close's profit or loss became account currency.
	// All are set by the broker at the fill.
	barQuote, fillQuote bidAsk
	conversion          conversion
}

// setBasis records that o trades on the series named basis of bar b, and b's
// opening spread when that series is one side of a quoted bar.
func (o *order) setBasis(b marketdata.Bar, basis string) {
	o.priceBasis, o.spread, o.barQuote = basis, num.Price{}, bidAsk{}
	if quoted(b) {
		o.barQuote = openingQuote(b)
		if basis == basisBid || basis == basisAsk {
			o.spread = spreadOf(b)
		}
	}
}

// record moves the order to state s at time at, appends the event to its
// history and logs the change. Every step an order takes goes through here.
func (o *order) record(s orderState, at time.Time, reason string) {
	from := o.state
	first := len(o.history) == 0
	o.state, o.Time = s, at
	o.history = append(o.history, orderEvent{state: s, time: at, reason: reason})
	if o.journal != nil {
		o.journal.record(o, o.history[len(o.history)-1])
	}

	attrs := []any{
		"order", o.id,
		"instrument", o.instrument,
		"action", o.action,
	}
	if !first {
		attrs = append(attrs, "from", from)
	}
	attrs = append(attrs, "to", s)
	if o.reason != reasonStrategy {
		attrs = append(attrs, "cause", o.reason)
	}
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	slog.Info("order state", attrs...)
}

// reject records an expected rejection on the order at time at, logs it and
// returns it. The format should wrap the sentinel that names the rejection. It is
// the one place a rejection is recorded, so every refusal looks the same in the
// history and the log, whoever made it.
func reject(o *order, at time.Time, format string, args ...any) error {
	err := rejected(format, args...)
	o.record(stateRejected, at, err.Error())
	slog.Warn("order rejected",
		"reason", err,
		"time", o.Time,
		"instrument", o.instrument,
		"action", o.action,
		"direction", o.direction)
	return err
}

// errInvalidOrder marks an order whose fields are not a legal combination.
// It is a strategy bug, not a trading outcome.
var errInvalidOrder = errors.New("invalid order")

// validate checks that the order is a legal combination of fields. It is pure:
// stateful checks (such as a reduce larger than the position) belong to the
// handler.
//
// Every request must explicitly name marketOrder, limitOrder or stopOrder;
// noOrder and unknown types are invalid. A limit order only opens. A stop order
// opens, or is a stop close (#881): a close with a trigger price and, as any
// close, no direction, stop, target, trail, quantity or expiry.
//
// An open must carry a reference price and either a stop, which Trader sizes it
// from, or a quantity and no stop (a stopless open, ADR-097), never both. A
// stopless open is long, and has no trail, since nothing would trail; sizing
// also requires its market to be an equity or an ETF. A limit or stop entry's
// price is its trigger, so here its stop must be on the losing side of it and
// any target on the winning side. A market open's price is only what the
// strategy claims: its stop and target are not judged against it, but against
// the decision close, by priceAtDecision. Prices above maxPrice are refused
// here, so the money math cannot overflow.
//
// Add and reduce use marketOrder; their size rules wait on the size type being
// defined.
func (o *order) validate() error {
	if o.direction > short {
		return fmt.Errorf("%w: unknown direction %d", errInvalidOrder, o.direction)
	}
	if o.Time.IsZero() {
		return fmt.Errorf("%w: order requires the time of the bar it was made on", errInvalidOrder)
	}
	switch o.orderType {
	case marketOrder:
	case limitOrder, stopOrder:
		switch {
		case o.action == open:
		case o.orderType == limitOrder:
			return fmt.Errorf("%w: a limit order can only open (got %s)", errInvalidOrder, o.action)
		case o.action != close:
			return fmt.Errorf("%w: a stop order can only open or close (got %s)", errInvalidOrder, o.action)
		}
		if o.price.IsZero() {
			return fmt.Errorf("%w: a %s order requires a trigger price", errInvalidOrder, o.orderType)
		}
	default:
		return fmt.Errorf("%w: unsupported order type %d", errInvalidOrder, o.orderType)
	}
	if num.Max(o.price, o.stopLoss, o.takeProfit).Cmp(maxPrice) > 0 {
		return fmt.Errorf("%w: prices must not exceed %s", errInvalidOrder, maxPrice)
	}
	if !o.takeProfit.IsZero() && o.action != open && o.action != amend {
		return fmt.Errorf("%w: take profit must be positive and only an open or an amend carries one", errInvalidOrder)
	}
	if !o.trail.IsZero() && o.action != open && o.action != amend {
		return fmt.Errorf("%w: trail must be positive and only an open or an amend carries one", errInvalidOrder)
	}
	if !o.stopLoss.IsZero() && o.action != open && o.action != amend {
		return fmt.Errorf("%w: a %s carries no stop loss", errInvalidOrder, o.action)
	}
	if !o.quantity.IsZero() && o.action != open {
		return fmt.Errorf("%w: only an open carries a quantity", errInvalidOrder)
	}
	if !o.expires.IsZero() && (o.action != open || !o.expires.After(o.Time)) {
		return fmt.Errorf("%w: expiry must be after the order's time and only an open has one", errInvalidOrder)
	}
	if o.target != "" && o.action != cancelEntry {
		return fmt.Errorf("%w: only a cancel names a target", errInvalidOrder)
	}
	switch o.action {
	case cancelEntry:
		switch {
		case o.instrument == "":
			return fmt.Errorf("%w: cancel requires an instrument", errInvalidOrder)
		case o.target == "":
			return fmt.Errorf("%w: cancel requires the target order id", errInvalidOrder)
		case o.direction != noDirection:
			return fmt.Errorf("%w: cancel takes no direction (got %s)", errInvalidOrder, o.direction)
		case !o.price.IsZero():
			return fmt.Errorf("%w: cancel takes no price", errInvalidOrder)
		}
	case noAction:
		return fmt.Errorf("%w: order requires an action", errInvalidOrder)
	case open:
		if o.instrument == "" {
			return fmt.Errorf("%w: open requires an instrument", errInvalidOrder)
		}
		if o.direction == noDirection {
			return fmt.Errorf("%w: open requires a direction", errInvalidOrder)
		}
		// The strategy decides where the stop goes and the account sizes from
		// it; or it names the quantity and sets no stop (ADR-097).
		switch {
		case o.stopLoss.IsZero() && o.quantity.IsZero():
			return fmt.Errorf("%w: open requires a stop loss set by the strategy, or a quantity and no stop", errInvalidOrder)
		case !o.stopLoss.IsZero() && !o.quantity.IsZero():
			return fmt.Errorf("%w: an open with a stop loss is sized by Trader and carries no quantity", errInvalidOrder)
		case o.stopless() && o.direction != long:
			return fmt.Errorf("%w: only a long open may be stopless", errInvalidOrder)
		case o.stopless() && !o.trail.IsZero():
			return fmt.Errorf("%w: a stopless open has no stop to trail", errInvalidOrder)
		}
		if o.price.IsZero() {
			return fmt.Errorf("%w: open requires a reference price", errInvalidOrder)
		}
		if o.orderType == marketOrder {
			break
		}
		if !o.stopless() && !o.beyond(o.stopLoss, true) {
			return fmt.Errorf("%w: %s stop %s is not beyond the entry price %s",
				errInvalidOrder, o.direction, o.stopLoss, o.price)
		}
		if !o.takeProfit.IsZero() && !o.beyond(o.takeProfit, false) {
			return fmt.Errorf("%w: %s take profit %s is not beyond the entry price %s",
				errInvalidOrder, o.direction, o.takeProfit, o.price)
		}
	case amend:
		if o.instrument == "" {
			return fmt.Errorf("%w: amend requires an instrument", errInvalidOrder)
		}
		if o.direction != noDirection {
			return fmt.Errorf("%w: amend takes no direction (got %s)", errInvalidOrder, o.direction)
		}
		if !o.price.IsZero() {
			return fmt.Errorf("%w: amend takes no price; it names the new stop, target or trail", errInvalidOrder)
		}
		if o.stopLoss.IsZero() && o.takeProfit.IsZero() && o.trail.IsZero() {
			return fmt.Errorf("%w: amend requires a new stop loss, take profit or trail", errInvalidOrder)
		}
	case add, reduce, close:
		if o.instrument == "" {
			return fmt.Errorf("%w: %s requires an instrument", errInvalidOrder, o.action)
		}
		if o.direction != noDirection {
			return fmt.Errorf("%w: %s takes no direction (got %s)", errInvalidOrder, o.action, o.direction)
		}
	default:
		return fmt.Errorf("%w: unknown action %d", errInvalidOrder, o.action)
	}
	return nil
}

// stopless reports whether o is an open with no stop, whose size the strategy
// named (ADR-097).
func (o *order) stopless() bool {
	return o.action == open && o.stopLoss.IsZero() && !o.quantity.IsZero()
}

// stopClose reports whether o is a strategy's own resting stop close (#881). The
// broker's protective stop is also a stop order that closes, but its reason is
// reasonStopLoss.
func (o *order) stopClose() bool {
	return o.action == close && o.orderType == stopOrder && o.reason == reasonStrategy
}

// pastBound reports whether p is a worse entry price than the order's bound
// allows: above it for a long, below it for a short. An order with no bound
// accepts any price.
func (o *order) pastBound(p num.Price) bool {
	if o.priceBound.IsZero() {
		return false
	}
	if o.direction == long {
		return p.Cmp(o.priceBound) > 0
	}
	return p.Cmp(o.priceBound) < 0
}

// beyond reports whether p lies past the order's entry price on its losing
// side (where a stop belongs) or, with losing false, its winning side (where a
// target belongs). For a long the losing side is below the entry.
func (o *order) beyond(p num.Price, losing bool) bool {
	if (o.direction == long) == losing {
		return p.Cmp(o.price) < 0
	}
	return p.Cmp(o.price) > 0
}

func (d direction) String() string {
	switch d {
	case long:
		return "long"
	case short:
		return "short"
	}
	return "none"
}

func (a action) String() string {
	switch a {
	case noAction:
		return "none"
	case open:
		return "open"
	case add:
		return "add"
	case close:
		return "close"
	case reduce:
		return "reduce"
	case amend:
		return "amend"
	case cancelEntry:
		return "cancel"
	}
	return "unknown"
}

func (s orderState) String() string {
	switch s {
	case stateRequested:
		return "requested"
	case stateSized:
		return "sized"
	case stateSubmitted:
		return "submitted"
	case stateFilled:
		return "filled"
	case stateRejected:
		return "rejected"
	case stateCancelled:
		return "cancelled"
	}
	return "unknown"
}

func (t orderType) String() string {
	switch t {
	case noOrder:
		return "none"
	case marketOrder:
		return "market"
	case limitOrder:
		return "limit"
	case stopOrder:
		return "stop"
	}
	return "unknown"
}
