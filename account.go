package trader

import (
	"errors"
	"fmt"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

type account struct {
	id       string
	markets  *catalog     // the run's instruments; immutable
	currency num.Currency // the currency of every amount the account holds
	balance  num.Money
	riskPct  num.Rate // fraction of the account risked per trade

	// The research policy of the run (Policy.applyTo). riskUncapped turns off the
	// per-trade planned loss limit. equityFraction, when set, is the sizing rule
	// SizingEquityFraction and its target; nil is SizingStopRisk, which needs
	// riskUncapped false. policy is the record of the policy, nil for a run with
	// none, whose orders record no target.
	riskUncapped   bool
	equityFraction *num.Rate
	policy         *RunPolicy

	// maxOrderNotional is the largest notional one order may have: an account
	// trading policy, separate from any provider constraint on the instrument.
	maxOrderNotional num.Money

	// maxOrderLeverage and maxGrossLeverage cap exposure as multiples of equity
	// (#747): an open's notional, and the gross notional of every position at its
	// mark, every pending open at its reference price and the open. They govern new
	// exposure only: closes are never refused, and nothing is liquidated for being
	// over. Nil is unset, and opens are refused. Set them with setLeverageCaps.
	maxOrderLeverage, maxGrossLeverage *num.Rate
	// leverageUncapped bypasses both caps. It exists for the engine's own tests of
	// the other limits; no run sets it.
	leverageUncapped bool

	// maxAggregateRisk limits the account's aggregate risk as a fraction of equity
	// (#748): what its positions lose at their stops from their marks, its pending
	// opens at their price bounds and the open, together. Like the caps it governs
	// new exposure only. Nil is unset, and opens are refused. Set it with
	// setAggregateRiskLimit.
	maxAggregateRisk *num.Rate
	// aggregateRiskUnlimited bypasses that limit: a research policy that disables
	// ControlAggregateRisk, and the engine's own tests of the other limits.
	aggregateRiskUnlimited bool

	positions map[string]*position
	trades    []trade // closed positions, in the order they closed

	closedOutAt time.Time // availability of the frame of the latest margin closeout; zero if none
	// closeoutPending is set while a complete closeout has positions left that
	// had no price in the frame; see enforceMargin.
	closeoutPending bool
}

// newAccount opens an account holding balance, whose currency is the
// account's currency, trading the markets of the catalog.
func newAccount(id string, balance num.Money, markets *catalog) *account {
	act := &account{
		id:        id,
		markets:   markets,
		currency:  balance.Currency(),
		balance:   balance,
		riskPct:   rateOnePercent, // default risk per trade
		positions: make(map[string]*position),
	}
	// A balance with no currency makes an account whose every money operation
	// reports num.ErrMissingCurrency; it is not a panic here.
	if limit, err := num.ParseMoney(defaultMaxOrderNotional, balance.Currency()); err == nil {
		act.maxOrderNotional = limit
	}
	// The defaults are valid, so this cannot fail; if it did, the caps would stay
	// unset and the account would refuse opens.
	_ = act.setLeverageCaps(defaultMaxOrderLeverage, defaultMaxGrossLeverage)
	_ = act.setAggregateRiskLimit(defaultMaxAggregateRisk)
	return act
}

// setLeverageCaps sets the per-order and account-wide leverage caps. Both must be
// positive, and the per-order cap no larger than the account-wide one, which would
// otherwise bind first and make it meaningless. An invalid pair changes nothing.
func (act *account) setLeverageCaps(order, gross num.Rate) error {
	if order.Sign() <= 0 || gross.Sign() <= 0 {
		return fmt.Errorf("leverage caps must be positive: order %s, gross %s", order, gross)
	}
	if order.Cmp(gross) > 0 {
		return fmt.Errorf("per-order leverage cap %s is above the account-wide cap %s", order, gross)
	}
	act.maxOrderLeverage, act.maxGrossLeverage = &order, &gross
	return nil
}

// setAggregateRiskLimit sets the aggregate risk limit, a fraction of equity. It
// must be positive; an invalid limit changes nothing.
func (act *account) setAggregateRiskLimit(limit num.Rate) error {
	if limit.Sign() <= 0 {
		return fmt.Errorf("aggregate risk limit must be positive: %s", limit)
	}
	act.maxAggregateRisk = &limit
	return nil
}

// riskRoom is how much risk an open may add under the aggregate risk limit.
type riskRoom struct {
	limited bool      // false when the limit is bypassed: room is unset
	room    num.Money // maxAggregateRisk x equity, less what is held and reserved; can be zero or negative
}

// riskRoom works out the room at equity, given what the broker reports of the
// account's other exposure (see broker.reserved). It is a rejection for the limit
// to be unset (errNoRiskLimit), for equity not to be positive or for any of that
// exposure to have no known risk (errRiskLimit).
func (act *account) riskRoom(equity num.Money, others reservation) (riskRoom, error) {
	if act.aggregateRiskUnlimited {
		return riskRoom{}, nil
	}
	if act.maxAggregateRisk == nil {
		return riskRoom{}, rejected("%w", errNoRiskLimit)
	}
	if others.unknown != "" {
		return riskRoom{}, rejected("%w: %s", errRiskLimit, others.unknown)
	}
	if sign, err := moneySign(equity); err != nil {
		return riskRoom{}, err
	} else if sign <= 0 {
		return riskRoom{}, rejected("%w: equity %s is not positive", errRiskLimit, equity)
	}
	room, err := equity.MulRate(*act.maxAggregateRisk)
	if err != nil {
		return riskRoom{}, err
	}
	if room, err = room.Sub(others.heldRisk); err != nil {
		return riskRoom{}, err
	}
	if room, err = room.Sub(others.risk); err != nil {
		return riskRoom{}, err
	}
	return riskRoom{limited: true, room: room}, nil
}

// over reports whether risk is more than the room.
func (r riskRoom) over(risk num.Money) (bool, error) {
	if !r.limited {
		return false, nil
	}
	c, err := risk.Cmp(r.room)
	return c > 0, err
}

// grossNotional is the notional of every open position at its latest mark, in
// the account currency (market.notional), whatever the direction, so nothing
// offsets.
func (act *account) grossNotional() (num.Money, error) {
	total, err := zeroMoneyOf(act.currency)
	if err != nil {
		return num.Money{}, err
	}
	for _, sym := range act.positionSymbols() {
		pos := act.positions[sym]
		n, err := act.market(sym).notional(pos.markPrice, pos.units, act.currency)
		if err != nil {
			return num.Money{}, err
		}
		if total, err = total.Add(n); err != nil {
			return num.Money{}, err
		}
	}
	return total, nil
}

// leverageRoom is how much notional an open may add under the leverage caps.
type leverageRoom struct {
	capped bool      // false when the caps are bypassed: the fields are unset
	order  num.Money // the per-order cap: maxOrderLeverage x equity
	gross  num.Money // what the account-wide cap leaves: maxGrossLeverage x equity, less what is held and reserved
}

// leverageRoom works out the room at equity, with pending the notional of the
// account's other pending opens at their reference prices. The gross room can be
// zero or negative, when the account is already at or over its cap. It is an error
// for the caps to be unset (errNoLeverageCap, a rejection) or equity not positive.
func (act *account) leverageRoom(equity, pending num.Money) (leverageRoom, error) {
	if act.leverageUncapped {
		return leverageRoom{}, nil
	}
	if act.maxOrderLeverage == nil || act.maxGrossLeverage == nil {
		return leverageRoom{}, rejected("%w", errNoLeverageCap)
	}
	if sign, err := moneySign(equity); err != nil {
		return leverageRoom{}, err
	} else if sign <= 0 {
		return leverageRoom{}, rejected("%w: equity %s is not positive", errLeverageCap, equity)
	}
	order, err := equity.MulRate(*act.maxOrderLeverage)
	if err != nil {
		return leverageRoom{}, err
	}
	gross, err := equity.MulRate(*act.maxGrossLeverage)
	if err != nil {
		return leverageRoom{}, err
	}
	held, err := act.grossNotional()
	if err != nil {
		return leverageRoom{}, err
	}
	if gross, err = gross.Sub(held); err != nil {
		return leverageRoom{}, err
	}
	if gross, err = gross.Sub(pending); err != nil {
		return leverageRoom{}, err
	}
	return leverageRoom{capped: true, order: order, gross: gross}, nil
}

// over reports which cap notional exceeds: "order_leverage", "gross_leverage" or
// "" for neither (the per-order cap is named first when both are).
func (r leverageRoom) over(notional num.Money) (string, error) {
	if !r.capped {
		return "", nil
	}
	for _, l := range []struct {
		name string
		room num.Money
	}{{"order_leverage", r.order}, {"gross_leverage", r.gross}} {
		c, err := notional.Cmp(l.room)
		if err != nil {
			return "", err
		}
		if c > 0 {
			return l.name, nil
		}
	}
	return "", nil
}

// reservation is what the broker knows of an account's exposure (see
// broker.reserved): what its submitted opens that have not filled hold (margin
// and notional, estimates at their reference prices, not the worst case; risk,
// at their price bounds), what its positions risk from their marks to their live
// stops (heldRisk), and what it cannot tell the risk of (unknown, "" for nothing).
type reservation struct {
	margin, notional, risk, heldRisk num.Money
	unknown                          string
}

// equity is what the risk budget is a fraction of: the balance plus the
// unrealized profit and loss of the open positions. It is exact; cents appear
// only when it is printed (ADR-086).
func (act *account) equity() (num.Money, error) {
	unrealized, err := act.unrealizedPnL()
	if err != nil {
		return num.Money{}, err
	}
	return act.balance.Add(unrealized)
}

// unrealizedPnL is the profit or loss of every open position at its latest
// mark. A position is marked at its fill price when it opens, so a mark always
// exists and an unmarked position is never counted as zero.
func (act *account) unrealizedPnL() (num.Money, error) {
	total, err := zeroMoneyOf(act.currency)
	if err != nil {
		return num.Money{}, err
	}
	for _, sym := range act.positionSymbols() {
		pnl, err := act.unrealizedOf(act.positions[sym])
		if err != nil {
			return num.Money{}, err
		}
		if total, err = total.Add(pnl); err != nil {
			return num.Money{}, err
		}
	}
	return total, nil
}

// usedMargin is the margin held against open positions, valued at their
// latest mark. Margin reserved by orders that are submitted but not yet filled
// is the broker's to know, since it holds the orders; it passes that to size.
func (act *account) usedMargin() (num.Money, error) {
	total, err := zeroMoneyOf(act.currency)
	if err != nil {
		return num.Money{}, err
	}
	for _, sym := range act.positionSymbols() {
		pos := act.positions[sym]
		m, err := act.markets.marginFor(pos.instrument, pos.units, pos.markPrice, act.currency)
		if err != nil {
			return num.Money{}, err
		}
		if total, err = total.Add(m); err != nil {
			return num.Money{}, err
		}
	}
	return total, nil
}

// marginAvailable is what new positions may be margined against: equity less
// the margin already in use. Sizing keeps it separate from equity: risk is
// measured against equity, the margin limit against marginAvailable. It can be
// zero or negative, which leaves no room for a new position.
func (act *account) marginAvailable() (num.Money, error) {
	equity, err := act.equity()
	if err != nil {
		return num.Money{}, err
	}
	used, err := act.usedMargin()
	if err != nil {
		return num.Money{}, err
	}
	return equity.Sub(used)
}

// errUnsupportedAction is returned for actions the account cannot size yet.
// It is a programming gap, not a trading outcome.
var errUnsupportedAction = errors.New("action not supported yet")

// size decides how many units the order trades, or rejects it. The strategy
// says what it wants; the account decides how much.
//
//   - open: sized to the smallest of the risk limit (a stop-out at the stop loses
//     about riskPct of equity; it is planned risk, not a cap), the margin limit,
//     the leverage caps and the aggregate risk limit (see sizeOpen), or rejected
//     with errInsufficientMargin, errLeverageCap, errRiskLimit or errOrderTooSmall
//     if that is below the instrument's minimum. A stopless open takes the
//     strategy's quantity or is rejected (see sizeStopless).
//   - close: units stay 0 until the fill, which closes the whole position.
//   - add, reduce and anything else: errUnsupportedAction until their size
//     rules are defined.
func (act *account) size(o *order, reserved reservation) error {
	m, ok := act.markets.lookup(o.instrument)
	if !ok {
		return fmt.Errorf("size %s: %w: %q", o.action, errUnknownInstrument, o.instrument)
	}
	// Futures orders are not enabled (ADR-105): every one is refused.
	if m.isFuture() {
		return fmt.Errorf("size %s: %w: orders for a future are not enabled: %s", o.action, errUnsupportedInstrument, m.key)
	}
	if !m.valuedIn(act.currency) {
		return fmt.Errorf("size %s: %w: %s is quoted in %s and its base is %s, the account holds %s",
			o.action, num.ErrCurrencyMismatch, m.key, m.quote, m.base, act.currency)
	}
	if o.action == open && !m.listing.Tradable() {
		return fmt.Errorf("size %s: %w: %s", o.action, errNotTradable, m.key)
	}
	if o.action == open {
		if err := m.checkOrderPrices(o); err != nil {
			return fmt.Errorf("size %s: %w", o.action, err)
		}
		if err := m.checkStopless(o); err != nil {
			return fmt.Errorf("size %s: %w", o.action, err)
		}
		// No borrow, locate or dividend is modelled (ADR-095), so a share is never
		// sold short. A trading outcome, not a strategy bug: a strategy that trades
		// both sides runs, long only.
		if o.direction == short && m.isEquity() {
			return reject(o, o.Time, "%w: %s", errShortSale, m.key)
		}
	}

	switch o.action {
	case open:
		size := act.sizeOpen
		if o.stopless() {
			size = act.sizeStopless
		}
		if err := size(o, m, reserved); err != nil {
			return err
		}
	case close:
		// whole position
	default:
		return fmt.Errorf("size %s: %w", o.action, errUnsupportedAction)
	}
	o.record(stateSized, o.Time, "")
	return nil
}

// entryBound is the buffer and price bound o is sized with in m. bounded is false
// for a market that bypasses the bound. A limit entry cannot fill worse than its
// price, so its buffer is zero whatever the market's is. A market or stop entry
// of a market with no buffer is rejected. A market with a buffer rate (ADR-099)
// buffers o by its price times the rate, rounded up to the tick.
func entryBound(o *order, m *market) (buffer, bound num.Price, bounded bool, err error) {
	if m.rules.unbounded {
		return num.Price{}, num.Price{}, false, nil
	}
	if o.orderType != limitOrder {
		switch {
		case m.rules.entryBuffer != nil:
			buffer = *m.rules.entryBuffer
		case m.rules.entryBufferRate != nil:
			if buffer, err = o.price.MulRate(*m.rules.entryBufferRate); err == nil {
				buffer, err = buffer.RoundUp(m.tick)
			}
			if err != nil {
				return num.Price{}, num.Price{}, false, fmt.Errorf("entry buffer of %s: %w", m.key, err)
			}
		default:
			return num.Price{}, num.Price{}, false, reject(o, o.Time, "%w: %s", errNoEntryBuffer, m.key)
		}
	}
	if o.direction == long {
		bound, err = o.price.Add(buffer)
	} else if buffer.Cmp(o.price) < 0 {
		bound, err = o.price.Sub(buffer)
	} else {
		err = fmt.Errorf("%w: entry buffer %s is not below the price %s", errCatalog, buffer, o.price)
	}
	if err != nil {
		return num.Price{}, num.Price{}, false, fmt.Errorf("price bound of %s: %w", m.key, err)
	}
	return buffer, bound, true, nil
}

// sizeOpen sets o.units for an opening order. Its stop is already known to be on
// the losing side of its price: order.validate checks a resting entry and
// trader.priceAtDecision a market open. These limits apply, and the smallest wins
// (the first named on a tie):
//
//	instrument  = the instrument's maximum units, when it has one
//	risk        = (equity * riskPct) / ((stopDistance + entryBuffer) * multiplier)
//	margin      = (marginAvailable / marginRate) / (price * multiplier)
//	notional    = maxOrderNotional / (price * multiplier)
//	order_leverage = (equity * maxOrderLeverage) / ((price + entryBuffer) * multiplier)
//	gross_leverage = (equity * maxGrossLeverage - held - pending) / ((price + entryBuffer) * multiplier)
//	aggregate_risk = (equity * maxAggregateRisk - heldRisk - pendingRisk) / ((stopDistance + entryBuffer) * multiplier)
//	marginAvailable = equity - usedMargin - reserved.margin
//
// The multiplier is the market's contract multiplier (ADR-105): 1 for anything
// but a future. Planned risk, the risk at the bound and every notional include it
// too.
//
// A research policy (ADR-093) can change which of these is the target and which
// apply. Under SizingStopRisk, the default, the target is the risk limit. Under
// SizingEquityFraction it is one more limit,
//
//	equity_fraction = (equity * equityFraction) / ((price + entryBuffer) * multiplier)
//
// and the others, the risk limit included, still apply to it. A disabled
// per-trade or aggregate risk control removes its limit only; the planned risk
// is still recorded.
//
// In a pair whose base is the account currency (ADR-096) the notional of a unit is
// 1, so price and price + entryBuffer are 1 in the margin, notional and leverage
// limits, and the risk and aggregate risk budgets are converted into the quote
// currency at the planned-loss rate (market.lossRate: the stop for a long, the
// lower of the price bound and the stop less the spread allowance for a short)
// before they are divided by the distance. Planned risk and the risk at the bound
// are converted back at that rate, which the sized line records.
//
// held is the notional of the open positions at their marks and pending that of
// the account's pending opens at their reference prices (reserved.notional). An
// account with no gross room left refuses the open with errLeverageCap, and one
// with its caps unset with errNoLeverageCap. heldRisk is what the positions lose
// from their marks to their live stops and pendingRisk what the pending opens
// risk at their bounds (reserved.heldRisk and reserved.risk); no risk room left,
// exposure of unknown risk or equity not positive refuses the open with
// errRiskLimit, and an unset limit with errNoRiskLimit.
//
// The entry buffer (entryBound) makes room for the fill to be worse than the
// sizing price: the sizing also sets the order's price bound, and applyFill
// rejects a fill past it, so an accepted fill risks no more than the budget to
// the stop. Planned risk stays units x stopDistance x multiplier. Margin and
// notional are judged at the sizing price.
//
// reserved is the margin the broker holds for this account's submitted opens
// that have not filled yet; without it, orders sized before they fill would
// each see the same margin available.
//
// Each is rounded to 1e-8 of a unit by one division, then the smaller is
// capped at the account's order notional and the instrument's maximum and
// rounded down to its step. The money is scaled by the rate first and divided
// by the price last, so the one rounding falls on a value of account size and
// not on a small per-unit cost (ADR-087).
//
// A rounding can go either way, so the quantity is then checked: its planned
// risk and its required margin are recomputed from the quantized size and, if
// either exceeds its budget, the size drops a step at a time. The check
// compares rounded values, so it holds up to 0.5e-8 of the account currency
// (ADR-087, "Rounding tolerance"). A margin shortfall therefore makes the
// trade smaller instead of refusing it.
//
// Only if the result is below the instrument's minimum is the order rejected:
// with errInsufficientMargin when margin was the limit, errLeverageCap when a
// leverage cap was, errRiskLimit when the aggregate risk limit was, and
// errOrderTooSmall otherwise.
func (act *account) sizeOpen(o *order, m *market, reserved reservation) error {
	buffer, bound, bounded, err := entryBound(o, m)
	if err != nil {
		return err
	}
	equity, err := act.equity()
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	if act.policy != nil { // first, so that a refusal below records it too
		target, err := act.targetUnits(o, m, equity, buffer, bound, bounded)
		switch {
		case errors.Is(err, num.ErrOverflow):
			o.risk.targetOverflow = true
		case err != nil:
			return fmt.Errorf("size open: target units: %w", err)
		default:
			o.risk.target = &target
		}
	}
	available, err := act.marginAvailable()
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	margin, err := available.Sub(reserved.margin)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	if sign, err := moneySign(margin); err != nil {
		return fmt.Errorf("size open: %w", err)
	} else if sign <= 0 {
		o.risk.bindingLimit = "margin" // it allows nothing, whatever the others would
		return reject(o, o.Time, "%w", errInsufficientMargin)
	}
	room, err := act.leverageRoom(equity, reserved.notional)
	if err != nil {
		if isRejection(err) {
			return reject(o, o.Time, "%w", err)
		}
		return fmt.Errorf("size open: %w", err)
	}
	if room.capped {
		if sign, err := moneySign(room.gross); err != nil {
			return fmt.Errorf("size open: %w", err)
		} else if sign <= 0 {
			o.risk.bindingLimit = "gross_leverage"
			return reject(o, o.Time, "%w: no gross room left, %s", errLeverageCap, room.gross)
		}
	}
	risky, err := act.riskRoom(equity, reserved)
	if err != nil {
		if isRejection(err) {
			return reject(o, o.Time, "%w", err)
		}
		return fmt.Errorf("size open: %w", err)
	}
	if risky.limited {
		if sign, err := moneySign(risky.room); err != nil {
			return fmt.Errorf("size open: %w", err)
		} else if sign <= 0 {
			o.risk.bindingLimit = "aggregate_risk"
			return reject(o, o.Time, "%w: no risk room left, %s", errRiskLimit, risky.room)
		}
	}

	dist, _, err := priceDiff(o.price, o.stopLoss)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	riskDist, err := dist.Add(buffer)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	riskBudget, err := equity.MulRate(act.riskPct)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	// The lowest bid the entry may fill at: its price bound, or its price in a
	// market that bypasses the bound.
	lowestBid := o.price
	if bounded {
		lowestBid = bound
	}
	riskRate, err := m.lossRate(act.currency, o.direction, o.stopLoss, lowestBid, num.Price{})
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	quoteBudget, err := toQuote(riskBudget, riskRate, m.quote)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	// The leverage caps are judged at the fill too, on the fill's notional, so
	// they size at the sizing price plus the entry buffer: a fill up to the
	// buffer above the price, a long's worst accepted or a short's better than
	// asked, stays within them.
	capPrice, err := o.price.Add(buffer)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	// What one unit, a contract of a future, counts for: the divisors of the
	// limits below. lossAt and notional apply the multiplier to amounts
	// themselves, so they take riskDist and o.price as they are.
	if capPrice, err = m.perContract(m.unitNotional(capPrice, act.currency)); err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	unitPrice, err := m.perContract(m.unitNotional(o.price, act.currency))
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	riskPer, err := m.perContract(riskDist)
	if err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	// A limit too large for a Money or a Quantity does not bind: another limit
	// is smaller. If none fits, the order is refused with the overflow, never
	// wrapped.
	var limits []sizeLimit
	if !m.rules.maxUnits.IsZero() {
		limits = append(limits, sizeLimit{"instrument", m.rules.maxUnits})
	}
	var fractionBudget num.Money // unset without the equity_fraction rule
	if act.equityFraction != nil {
		if fractionBudget, err = equity.MulRate(*act.equityFraction); err != nil {
			return fmt.Errorf("size open: %w", err)
		}
	}
	for _, l := range []struct {
		name   string
		budget func() (num.Money, error)
		per    num.Price
	}{
		{"equity_fraction", func() (num.Money, error) { return fractionBudget, nil }, capPrice},
		{"risk", func() (num.Money, error) { return quoteBudget, nil }, riskPer},
		{"margin", func() (num.Money, error) { return margin.DivRate(m.rules.marginRate) }, unitPrice},
		{"notional", func() (num.Money, error) { return act.maxOrderNotional, nil }, unitPrice},
		{"order_leverage", func() (num.Money, error) { return room.order, nil }, capPrice},
		{"gross_leverage", func() (num.Money, error) { return room.gross, nil }, capPrice},
		{"aggregate_risk", func() (num.Money, error) { return toQuote(risky.room, riskRate, m.quote) }, riskPer},
	} {
		if !room.capped && (l.name == "order_leverage" || l.name == "gross_leverage") ||
			!risky.limited && l.name == "aggregate_risk" ||
			act.riskUncapped && l.name == "risk" ||
			act.equityFraction == nil && l.name == "equity_fraction" {
			continue
		}
		budget, err := l.budget()
		var q num.Quantity
		if err == nil {
			q, err = budget.DivPrice(l.per)
		}
		if errors.Is(err, num.ErrOverflow) {
			continue
		}
		if err != nil {
			return fmt.Errorf("size open: %s units: %w", l.name, err)
		}
		limits = append(limits, sizeLimit{l.name, q})
	}
	if len(limits) == 0 {
		return fmt.Errorf("size open: every sizing limit exceeds the largest quantity: %w", num.ErrOverflow)
	}
	units, binding := limits[0].units, limits[0].name
	for _, l := range limits[1:] {
		if l.units.Cmp(units) < 0 {
			units, binding = l.units, l.name
		}
	}
	o.risk.bindingLimit = binding
	step := m.unitStep
	if units, err = units.RoundDown(step); err != nil {
		return fmt.Errorf("size open: %w", err)
	}
	for !units.IsZero() {
		over, err := act.overBudget(o, m, units, riskDist, riskRate, riskBudget, margin, room, risky, capPrice)
		if err != nil {
			return fmt.Errorf("size open: %w", err)
		}
		if !over && fractionBudget.IsValid() {
			allocated, err := capPrice.MulQuantity(units, act.currency)
			if err != nil {
				return fmt.Errorf("size open: %w", err)
			}
			c, err := allocated.Cmp(fractionBudget)
			if err != nil {
				return fmt.Errorf("size open: %w", err)
			}
			over = c > 0
		}
		if !over {
			break
		}
		if units, err = units.Sub(step); err != nil {
			return fmt.Errorf("size open: %w", err)
		}
	}

	least := m.minUnits()
	if units.Cmp(least) < 0 {
		switch binding {
		case "margin":
			return reject(o, o.Time, "%w: margin covers %s units, minimum %s",
				errInsufficientMargin, units, least)
		case "order_leverage", "gross_leverage":
			return reject(o, o.Time, "%w: %s allows %s units, minimum %s",
				errLeverageCap, binding, units, least)
		case "aggregate_risk":
			return reject(o, o.Time, "%w: the risk room allows %s units, minimum %s",
				errRiskLimit, units, least)
		}
		return reject(o, o.Time, "%w: %s units, minimum %s", errOrderTooSmall, units, least)
	}

	planned, err := act.lossAt(m, dist, units, riskRate)
	if err != nil {
		return fmt.Errorf("size open: planned risk: %w", err)
	}
	if bounded {
		atBound, err := act.lossAt(m, riskDist, units, riskRate)
		if err != nil {
			return fmt.Errorf("size open: risk at the bound: %w", err)
		}
		o.priceBound, o.entryBuffer, o.risk.atBound = bound, buffer, atBound
	}
	o.units, o.risk.planned, o.risk.rate = units, planned, riskRate
	return nil
}

// sizeStopless admits a stopless open (ADR-097), a long in an equity or an ETF
// (validate and checkStopless have checked both), at the quantity its strategy
// named, or rejects it; it is never resized. With no stop there is no risk to size
// from, so, as at a broker, only these apply: the instrument's minimum and maximum
// units (errOrderTooSmall, errOrderAboveMaxUnits), the margin the quantity needs at the
// sizing price against what is available less what pending opens reserve
// (errInsufficientMargin), and the order notional limit (errOrderTooLarge). The
// risk per trade, the leverage caps and the aggregate risk limit, which are
// Trader's policy for opens it sizes from a stop, do not. The entry's price bound
// still applies, and applyFill checks the margin and notional again at the fill.
//
// Its risk record says it was sized by quantity (binding limit "quantity") and has
// no planned risk or risk at the bound: they are unset, not zero.
func (act *account) sizeStopless(o *order, m *market, reserved reservation) error {
	buffer, bound, bounded, err := entryBound(o, m)
	if err != nil {
		return err
	}
	units := o.quantity
	o.risk.bindingLimit = "quantity"
	if least := m.minUnits(); units.Cmp(least) < 0 {
		return reject(o, o.Time, "%w: %s units, minimum %s", errOrderTooSmall, units, least)
	}
	if most := m.rules.maxUnits; !most.IsZero() && units.Cmp(most) > 0 {
		return reject(o, o.Time, "%w: %s units, maximum %s", errOrderAboveMaxUnits, units, most)
	}
	available, err := act.marginAvailable()
	if err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	}
	margin, err := available.Sub(reserved.margin)
	if err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	}
	need, err := act.markets.marginFor(m.key, units, o.price, act.currency)
	if err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	}
	if c, err := need.Cmp(margin); err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	} else if c > 0 {
		return reject(o, o.Time, "%w: %s units need %s of margin, %s available",
			errInsufficientMargin, units, need, margin)
	}
	notional, err := m.notional(o.price, units, act.currency)
	if err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	}
	if c, err := notional.Cmp(act.maxOrderNotional); err != nil {
		return fmt.Errorf("size stopless open: %w", err)
	} else if c > 0 {
		return reject(o, o.Time, "%w: %s is %s, the limit is %s",
			errOrderTooLarge, o.instrument, notional, act.maxOrderNotional)
	}
	if bounded {
		o.priceBound, o.entryBuffer = bound, buffer
	}
	o.units = units
	return nil
}

// lossAt is the loss of units over the distance dist in m's quote currency,
// times m's contract multiplier, converted into the account currency at rate
// (none when rate is zero).
func (act *account) lossAt(m *market, dist num.Price, units num.Quantity, rate num.Price) (num.Money, error) {
	loss, err := dist.MulQuantity(units, m.quote)
	if err != nil {
		return num.Money{}, err
	}
	if loss, err = loss.MulRate(m.multiplier); err != nil {
		return num.Money{}, err
	}
	return fromQuote(loss, rate, act.currency)
}

// market is the market of an instrument the account holds or has sized: sizing
// refuses an unknown one, so only a bug can reach here with one.
func (act *account) market(instrument string) *market {
	m, ok := act.markets.lookup(instrument)
	if !ok {
		panic(fmt.Sprintf("market %q: %v", instrument, errUnknownInstrument))
	}
	return m
}

// sizeLimit is the most units one budget allows.
type sizeLimit struct {
	name  string
	units num.Quantity
}

// overBudget reports whether units, sized for o, risk more than the risk budget
// or the aggregate risk room over riskDist (the stop distance plus any entry
// buffer, converted at riskRate), need more margin than is available, or exceed
// the order notional limit or a leverage cap. capPrice is the notional of a unit
// at the price plus the buffer, the multiplier included (market.perContract);
// riskDist is not multiplied, since lossAt does that.
func (act *account) overBudget(o *order, m *market, units num.Quantity, riskDist, riskRate num.Price, riskBudget, margin num.Money, room leverageRoom, risky riskRoom, capPrice num.Price) (bool, error) {
	risk, err := act.lossAt(m, riskDist, units, riskRate) // in the account currency, so the check is there
	if err != nil {
		return false, err
	}
	need, err := act.markets.marginFor(m.key, units, o.price, act.currency)
	if err != nil {
		return false, err
	}
	notional, err := m.notional(o.price, units, act.currency)
	if err != nil {
		return false, err
	}
	overRisk, err := risk.Cmp(riskBudget)
	if err != nil {
		return false, err
	}
	overMargin, err := need.Cmp(margin)
	if err != nil {
		return false, err
	}
	overNotional, err := notional.Cmp(act.maxOrderNotional)
	if err != nil {
		return false, err
	}
	atCap, err := capPrice.MulQuantity(units, act.currency)
	if err != nil {
		return false, err
	}
	overLeverage, err := room.over(atCap)
	if err != nil {
		return false, err
	}
	overAggregate, err := risky.over(risk)
	if err != nil {
		return false, err
	}
	return overRisk > 0 && !act.riskUncapped || overMargin > 0 || overNotional > 0 || overLeverage != "" || overAggregate, nil
}

// targetUnits is what the sizing rule asks for before any limit and before
// rounding to the unit step: the record of a run with a research policy. It
// admits nothing; sizeOpen does. It is zero when equity is not positive, and
// num.ErrOverflow when the quantity is too large to hold.
func (act *account) targetUnits(o *order, m *market, equity num.Money, buffer, bound num.Price, bounded bool) (num.Quantity, error) {
	if sign, err := moneySign(equity); err != nil || sign <= 0 {
		return num.Quantity{}, err
	}
	var budget num.Money
	var per num.Price
	if act.equityFraction != nil {
		var err error
		if budget, err = equity.MulRate(*act.equityFraction); err != nil {
			return num.Quantity{}, err
		}
		if per, err = o.price.Add(buffer); err != nil {
			return num.Quantity{}, err
		}
		per = m.unitNotional(per, act.currency)
	} else {
		dist, _, err := priceDiff(o.price, o.stopLoss)
		if err != nil {
			return num.Quantity{}, err
		}
		if per, err = dist.Add(buffer); err != nil {
			return num.Quantity{}, err
		}
		lowestBid := o.price
		if bounded {
			lowestBid = bound
		}
		rate, err := m.lossRate(act.currency, o.direction, o.stopLoss, lowestBid, num.Price{})
		if err != nil {
			return num.Quantity{}, err
		}
		if budget, err = equity.MulRate(act.riskPct); err != nil {
			return num.Quantity{}, err
		}
		if budget, err = toQuote(budget, rate, m.quote); err != nil {
			return num.Quantity{}, err
		}
	}
	per, err := m.perContract(per)
	if err != nil {
		return num.Quantity{}, err
	}
	return budget.DivPrice(per)
}

// mark values the open position in b's instrument at the bar's close, with the
// bar's closing bid and ask for a converted market (ADR-096). The broker calls it
// after the bar's fills, so a position opened at the bar's open is valued at its
// close.
func (a *account) mark(b marketdata.Bar) {
	if pos := a.positions[b.Instrument]; pos != nil {
		pos.markPrice, pos.markQuote = b.OHLC().Close, closingQuote(b)
	}
}

// side reports whether o buys when it executes: an open buys for a long, and a
// close buys back a short position. sided is false for a close with no position,
// which has no side.
func (a *account) side(o *order) (buys, sided bool) {
	if o.action != close {
		return o.direction == long, true
	}
	pos := a.positions[o.instrument]
	if pos == nil {
		return false, false
	}
	return pos.direction == short, true
}

// applyFill applies a fill at price p, at time at, to the account: it validates
// the fill, realizes any profit or loss, then updates the balance and the position
// together, so a failed fill leaves the account as it was. One position per
// instrument (netting): an open creates it, a close removes it and the order takes
// the closed size. Add and reduce wait on the size type.
//
// In a converted market (ADR-096) the fill's quote is o.fillQuote, which
// broker.fill sets: a close's profit or loss is converted at it, and an open's
// risk at the fill uses its spread.
//
// others is what the broker knows of the account's other exposure, the filling
// order's own reservation left out (see broker.reserved): an open is rechecked
// against the leverage caps with its notional at p, and against the aggregate risk
// limit with its risk from p to its stop, at current equity and marks. A fill over
// either is rejected, never resized. Closes ignore it.
//
// A fill in a market with a fee is charged it, on the units filled, and the
// order records it; a rejected or failed fill is charged nothing. Fees are no
// part of sizing, margin, leverage or any risk amount, nor of a trade's pnl.
//
// The broker only reports the execution; it never touches the balance.
func (a *account) applyFill(o *order, p num.Price, at time.Time, others reservation) error {
	pos := a.positions[o.instrument]
	switch o.action {
	case open:
		if pos != nil {
			return fmt.Errorf("%w: %s is already %s", errPositionExists, o.instrument, pos.direction)
		}
		// A broker holds the bound and cancels instead of filling past it.
		if o.pastBound(p) {
			o.outsideBound = true
			return rejected("%w: %s would fill at %s, the bound is %s",
				errPriceBound, o.instrument, p, o.priceBound)
		}
		// Sizing checked the margin when the order was submitted, but a resting
		// order fills later, after equity may have fallen. The instruction is
		// never resized: it fills as submitted or is rejected.
		m := a.market(o.instrument)
		if m.isFuture() {
			return fmt.Errorf("fill %s: %w: orders for a future are not enabled: %s", o.action, errUnsupportedInstrument, m.key)
		}
		atFill, fillRate, err := a.checkOpenFill(o, m, p, others)
		if err != nil {
			return err
		}
		// Charged only once every check has passed, so a rejected fill pays
		// nothing; a stopless open pays it too.
		fee, balance, err := a.charge(m, o.units, a.balance)
		if err != nil {
			return err
		}
		opened := &position{
			instrument: o.instrument,
			direction:  o.direction,
			units:      o.units,
			entryPrice: p,
			entryTime:  at,
			markPrice:  p,
			markQuote:  o.fillQuote,
			openOrder:  o.id,
			entryFee:   fee,
		}
		if o.stopless() {
			opened.stopless = true
		} else {
			o.risk.atFill, o.risk.fillRate = atFill, fillRate
			opened.plannedRisk = o.risk.planned
		}
		a.balance, o.fee = balance, fee
		a.positions[o.instrument] = opened
	case close:
		if pos == nil {
			return rejected("%w: %s", errNoPosition, o.instrument)
		}
		// The broker cancels a stop close with its position (complete), so this is
		// a last guard: it never closes a position it was not bound to (#881).
		if o.stopClose() && o.boundOpen != pos.openOrder {
			return rejected("%w: the position %s was bound to on %s is gone", errNoPosition, o.id, o.instrument)
		}
		pnl, conv, err := a.pnlAt(pos, p, o.fillQuote) // realized: closing at the fill
		if err != nil {
			return err
		}
		balance, err := a.balance.Add(pnl)
		if err != nil {
			return err
		}
		excess, err := excessLoss(pnl, pos.plannedRisk)
		if err != nil {
			return fmt.Errorf("excess loss of %s: %w", o.instrument, err)
		}
		fee, balance, err := a.charge(a.market(pos.instrument), pos.units, balance)
		if err != nil {
			return err
		}
		// The round trip's fees. A position held without a fill paid none to open.
		fees := fee
		if fee.IsValid() && pos.entryFee.IsValid() {
			if fees, err = pos.entryFee.Add(fee); err != nil {
				return fmt.Errorf("fees of %s: %w", o.instrument, err)
			}
		}
		o.risk.openOrder, o.risk.excess, o.conversion = pos.openOrder, excess, conv
		a.balance, o.fee = balance, fee
		o.units = pos.units
		a.trades = append(a.trades, trade{
			instrument: pos.instrument,
			direction:  pos.direction,
			units:      pos.units,
			entryPrice: pos.entryPrice,
			entryTime:  pos.entryTime,
			exitPrice:  p,
			exitTime:   at,
			openOrder:  pos.openOrder,
			reason:     o.reason,
			pnl:        pnl,
			fees:       fees,
		})
		delete(a.positions, o.instrument)
	default:
		return fmt.Errorf("fill %s: %w", o.action, errUnsupportedAction)
	}
	return nil
}

// checkOpenFill rechecks the open o of m, filling at p, against the margin, the
// order notional limit, the leverage caps, the aggregate risk limit and the risk
// at the bound (see applyFill). It returns the risk at the fill and the rate it
// was converted at, both unset for a stopless open. A fill over a limit is a
// rejection. It changes no account state; on o it records only the spread
// allowance of the fill.
func (a *account) checkOpenFill(o *order, m *market, p num.Price, others reservation) (atFill num.Money, fillRate num.Price, err error) {
	var noRisk num.Money
	var noRate num.Price
	need, err := a.markets.marginFor(o.instrument, o.units, p, a.currency)
	if err != nil {
		return noRisk, noRate, err
	}
	avail, err := a.marginAvailable()
	if err != nil {
		return noRisk, noRate, err
	}
	short, err := need.Cmp(avail)
	if err != nil {
		return noRisk, noRate, err
	}
	if short > 0 {
		return noRisk, noRate, rejected("%w: %s needs %s of margin at the fill, %s available",
			errInsufficientMargin, o.instrument, need, avail)
	}
	notional, err := m.notional(p, o.units, a.currency)
	if err != nil {
		return noRisk, noRate, err
	}
	tooLarge, err := notional.Cmp(a.maxOrderNotional)
	if err != nil {
		return noRisk, noRate, err
	}
	if tooLarge > 0 {
		return noRisk, noRate, rejected("%w: %s is %s at the fill, the limit is %s",
			errOrderTooLarge, o.instrument, notional, a.maxOrderNotional)
	}
	// A stopless open (ADR-097) is admitted on margin and notional alone, as at a
	// broker: the leverage caps and the aggregate risk limit are for opens sized
	// from a stop.
	if o.stopless() {
		return noRisk, noRate, nil
	}
	equity, err := a.equity()
	if err != nil {
		return noRisk, noRate, err
	}
	room, err := a.leverageRoom(equity, others.notional)
	if err != nil {
		return noRisk, noRate, err
	}
	if which, err := room.over(notional); err != nil {
		return noRisk, noRate, err
	} else if which != "" {
		return noRisk, noRate, rejected("%w: %s over %s at the fill: notional %s, per-order room %s, gross room %s",
			errLeverageCap, o.instrument, which, notional, room.order, room.gross)
	}
	// Recorded, and admitted on only against the aggregate limit: the price bound
	// (applyFill) is what limits the order's own risk. atFill stays unset without
	// a stop; order.validate requires one.
	if !o.stopLoss.IsZero() {
		// A converted short's planned loss is at the lower of its entry bid and
		// its stop less the allowance, raised to the spread the fill observed
		// when that is wider (ADR-096).
		var spread num.Price
		if m.converted(a.currency) {
			if spread, err = o.fillQuote.spread(); err != nil {
				return noRisk, noRate, fmt.Errorf("risk at fill of %s: %w: %w", o.instrument, errNoConversionQuote, err)
			}
		}
		if fillRate, err = m.lossRate(a.currency, o.direction, o.stopLoss, p, spread); err != nil {
			return noRisk, noRate, fmt.Errorf("risk at fill of %s: %w", o.instrument, err)
		}
		if atFill, err = m.riskToStop(o.direction, o.units, p, o.stopLoss); err != nil {
			return noRisk, noRate, fmt.Errorf("risk at fill of %s: %w", o.instrument, err)
		}
		if atFill, err = fromQuote(atFill, fillRate, a.currency); err != nil {
			return noRisk, noRate, fmt.Errorf("risk at fill of %s: %w", o.instrument, err)
		}
		o.risk.fillAllowance = m.spreadAllowance(a.currency, o.direction, spread)
	}
	risky, err := a.riskRoom(equity, others)
	if err != nil {
		return noRisk, noRate, err
	}
	if risky.limited {
		if !atFill.IsValid() {
			return noRisk, noRate, rejected("%w: %s has no stop to measure its risk", errRiskLimit, o.instrument)
		}
		if over, err := risky.over(atFill); err != nil {
			return noRisk, noRate, err
		} else if over {
			return noRisk, noRate, rejected("%w: %s risks %s at the fill, the room is %s",
				errRiskLimit, o.instrument, atFill, risky.room)
		}
	}
	// The price bound limits the entry price, not the rate a converted short's
	// risk is valued at: a wider spread the fill observed can raise its risk at
	// the fill inside the bound. The risk at the bound is the most an accepted
	// fill may risk, so such a fill is rejected, never resized (ADR-096).
	if atFill.IsValid() && o.risk.atBound.IsValid() {
		if over, err := atFill.Cmp(o.risk.atBound); err != nil {
			return noRisk, noRate, err
		} else if over > 0 {
			return noRisk, noRate, rejected("%w: %s risks %s at the fill, %s at the bound",
				errRiskOverBound, o.instrument, atFill, o.risk.atBound)
		}
	}
	return atFill, fillRate, nil
}

// charge is the fee of a fill of units of m and what balance is once it is paid.
// It changes nothing: the caller commits both. In a market with no fee the fee is
// unset and the balance as it was.
func (a *account) charge(m *market, units num.Quantity, balance num.Money) (fee, after num.Money, err error) {
	if fee, err = m.fillFee(units, a.currency); err != nil {
		return num.Money{}, num.Money{}, fmt.Errorf("fee of %s: %w", m.key, err)
	}
	if !fee.IsValid() {
		return fee, balance, nil
	}
	if after, err = balance.Sub(fee); err != nil {
		return num.Money{}, num.Money{}, fmt.Errorf("fee of %s: %w", m.key, err)
	}
	return fee, after, nil
}

// riskToStop is what units entered at entry, in direction d, lose if closed at
// stop: units times the distance from entry down to the stop for a long, up to it
// for a short. It is zero when entry is at or beyond the stop, where no such
// distance is left. It is not a maximum loss: an exit can be worse than the stop.
func riskToStop(d direction, units num.Quantity, entry, stop num.Price, currency num.Currency) (num.Money, error) {
	dist, above, err := priceDiff(entry, stop)
	if err != nil {
		return num.Money{}, err
	}
	if above != (d == long) {
		return zeroMoneyOf(currency)
	}
	return dist.MulQuantity(units, currency)
}

// excessLoss is the amount by which a realized pnl loses more than planned. It is
// unset (an invalid Money) when the loss is not more than planned, a profit
// included, and when planned is unset: nothing known to compare with.
func excessLoss(pnl, planned num.Money) (num.Money, error) {
	if !planned.IsValid() {
		return num.Money{}, nil
	}
	loss, err := pnl.Neg()
	if err != nil {
		return num.Money{}, err
	}
	more, err := loss.Cmp(planned)
	if err != nil || more <= 0 {
		return num.Money{}, err
	}
	return loss.Sub(planned)
}

// unrealizedOf is the profit or loss of pos at its latest mark, in the account
// currency: converted, in a converted market, at the bid or ask it was marked
// with (ADR-096).
func (act *account) unrealizedOf(pos *position) (num.Money, error) {
	pnl, _, err := act.pnlAt(pos, pos.markPrice, pos.markQuote)
	return pnl, err
}

// pnlAt is the profit or loss of pos valued at exit, in the account currency: in
// the quote currency, times the market's contract multiplier, then converted at q
// in a converted market, a gain at the ask and a loss at the bid
// (market.toAccount). The conversion is zero for a market that needs none. This
// is the only place profit and loss gets the multiplier.
func (act *account) pnlAt(pos *position, exit num.Price, q bidAsk) (num.Money, conversion, error) {
	m := act.market(pos.instrument)
	for _, p := range []num.Price{pos.entryPrice, exit} {
		if err := m.checkHolding(p, pos.units); err != nil {
			return num.Money{}, conversion{}, fmt.Errorf("pnl of %s: %w", pos.instrument, err)
		}
	}
	pnl, err := pos.pnlAt(exit, m.quote)
	if err != nil {
		return num.Money{}, conversion{}, err
	}
	if pnl, err = pnl.MulRate(m.multiplier); err != nil {
		return num.Money{}, conversion{}, fmt.Errorf("pnl of %s: %w", pos.instrument, err)
	}
	return m.toAccount(pnl, act.currency, q)
}

// pnlAt is the profit or loss of the position valued at exit: realized when
// exit is a fill, unrealized when it is a mark. It is exact: a whole-unit
// quantity times a price difference needs no rounding. Cents appear only when
// it is printed, floored toward a larger loss (ADR-086).
//
// It is gross: it excludes any fee, which account.applyFill charges apart, and
// any contract multiplier. A spread is in it only as far as it is in the prices.
// It is in currency, the market's quote currency; account.pnlAt applies the
// multiplier and converts it into the account's.
func (p *position) pnlAt(exit num.Price, currency num.Currency) (num.Money, error) {
	dist, above, err := priceDiff(exit, p.entryPrice)
	if err != nil {
		return num.Money{}, err
	}
	magnitude, err := dist.MulQuantity(p.units, currency)
	if err != nil {
		return num.Money{}, fmt.Errorf("pnl of %s: %w", p.instrument, err)
	}
	if above == (p.direction == long) {
		return magnitude, nil
	}
	return magnitude.Neg()
}
