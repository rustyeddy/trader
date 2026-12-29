package trader

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// errInsufficientMargin is an expected trading outcome, not a runtime
// failure: the order is rejected and the run continues.
var errInsufficientMargin = errors.New("insufficient margin available")

// errOrderTooLarge is an expected outcome too: at the price a resting order
// filled at, its notional is above the account's limit. The order is never
// resized: it fills as submitted or is rejected.
var errOrderTooLarge = errors.New("order notional above the account limit")

// errOrderTooSmall is also an expected outcome: the risk budget, or the
// instrument's limits, leave nothing worth trading.
var errOrderTooSmall = errors.New("order size below the minimum")

// errOrderAboveMaxUnits rejects a stopless open whose quantity is more than its
// instrument's maximum units (ADR-097). An open sized from a stop is capped at the
// maximum instead.
var errOrderAboveMaxUnits = errors.New("order size above the instrument's maximum")

// rejection marks an expected trading outcome: the order is refused and the
// run continues. Any error not wrapped in one is a failure that stops the run.
type rejection struct{ err error }

func (r rejection) Error() string { return r.err.Error() }
func (r rejection) Unwrap() error { return r.err }

// rejected makes an expected trading outcome; format should wrap the sentinel
// that names it, so callers can still test for it with errors.Is.
func rejected(format string, args ...any) error {
	return rejection{fmt.Errorf(format, args...)}
}

// isRejection reports whether err is an expected trading outcome that rejects
// the order and lets the run continue, as opposed to a failure that stops it.
func isRejection(err error) bool {
	var r rejection
	return errors.As(err, &r)
}

// errLeverageCap is an expected outcome: an open's notional would take the
// order or the account's gross exposure past its leverage cap (#747), at sizing
// once the room is below the minimum size, or at the fill.
var errLeverageCap = errors.New("leverage cap")

// errNoLeverageCap is an expected outcome: the account has no leverage caps
// set, so it admits no new exposure (ADR-093: an unset control blocks).
var errNoLeverageCap = errors.New("no leverage cap set")

// errRiskLimit is an expected outcome: an open's risk would take the account's
// aggregate risk past its limit (#748), at sizing once the room is below the
// minimum size, or at the fill; or the account holds exposure whose risk is not
// known, which is refused rather than counted as zero.
var errRiskLimit = errors.New("aggregate risk limit")

// errNoRiskLimit is an expected outcome: the account has no aggregate risk limit
// set, so it admits no new exposure (ADR-093: an unset control blocks).
var errNoRiskLimit = errors.New("no aggregate risk limit set")

// errNoEntryBuffer is an expected outcome: a market or stop entry names an
// instrument with no entry buffer set, so its entry price cannot be bounded.
var errNoEntryBuffer = errors.New("no entry buffer set")

// errShortSale is an expected outcome: an open short of an equity or an ETF,
// which the engine does not allow because it models no borrow, locate or
// dividend (ADR-095).
var errShortSale = errors.New("short sale of a share")

// errPriceBound is an expected outcome: an open would fill at a worse price than
// the bound it was sized with. It is never resized.
var errPriceBound = errors.New("fill price outside the entry bound")

// errRiskOverBound is an expected outcome: an open whose risk at the fill, valued
// with what the fill observed, is more than the risk at the bound it was sized
// for. In a market converted at its own quotes (ADR-096) a short's wider opening
// spread at the fill can do that inside the price bound. It is never resized.
var errRiskOverBound = errors.New("risk at the fill over the risk at the bound")

// errNoOrder is an expected outcome: a cancel names an order that is not
// waiting, usually because it already filled, expired or was cancelled.
var errNoOrder = errors.New("no such pending order")

// errOpenPending is an expected outcome: netting allows one position per
// instrument, so a second opening order is refused while one is still waiting
// for the account on that instrument.
var errOpenPending = errors.New("an open is already pending")

// errStopPending is an expected outcome: a position has at most one resting stop
// close (#881), so a second is refused while one is waiting.
var errStopPending = errors.New("a stop close is already resting")

// errCloseoutGuard is an expected outcome: the account was margin-closed-out on
// this bar, so a strategy open on the same observation is refused.
var errCloseoutGuard = errors.New("margin closeout on this bar")

// errLoosensStop is an expected outcome: an amend would loosen the protection
// the account sized the position from. Only tightening is allowed.
var errLoosensStop = errors.New("amend does not tighten")

// errStopWrongSide is an expected outcome: an amended stop or target is not on
// its side of the latest price, so it would trigger at once or is meaningless.
var errStopWrongSide = errors.New("amend is on the wrong side of the price")

// errNoDecisionPrice is an expected outcome: a market open names an instrument
// with no bar in the frame it was decided on, so there is no close to size from.
var errNoDecisionPrice = errors.New("no price to size from")

// errStopBeyondClose is an expected outcome: a market open's stop is not on the
// losing side of its decision close, so there is no risk distance to size from.
var errStopBeyondClose = errors.New("stop is not on the losing side of the close")

// errTargetBeyondClose is an expected outcome too: a market open's target is not
// on the winning side of its decision close.
var errTargetBeyondClose = errors.New("take profit is not on the winning side of the close")

// errNoPosition is also an expected outcome: a close arrives when there is no
// position, because its open was rejected or a stop has already closed it.
var errNoPosition = errors.New("no position to close")

// errPositionExists is a fatal error: netting allows one position per
// instrument, and add is not supported yet.
var errPositionExists = errors.New("position already exists")

var (
	errUnknownAccount    = errors.New("unknown account")
	errAccountConflict   = errors.New("order account conflicts with the trader's account")
	errUnknownInstrument = errors.New("unknown instrument")
)

type trader struct {
	broker   *broker
	account  *account
	strategy strategy

	// rejected keeps the orders refused before they reached the broker's queue,
	// in the order they were refused. They never join broker.completed, which
	// keeps the rejections that happen at the fill, so no order is in both.
	rejected []*order

	// accountLog, when not nil, observes the account around every frame.
	accountLog *accountLog

	// closed is the engine's record of the gaps the traded frames closed, in order;
	// tail the gaps after an instrument's last bar and counts the totals over the run's
	// series (exposure.go reads them after the run). All are empty for a run without gaps.
	closed []closedGap
	tail   []marketdata.Gap
	counts gapCounts

	// feedbackLog is what a strategy that wants feedback has been told.
	feedbackLog feedbackLog
}

// onBar handles one bar: onFrame with a frame of that bar alone.
func (tr *trader) onBar(ctx context.Context, b marketdata.Bar) error {
	return tr.onFrame(ctx, frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}})
}

// onFrame advances the broker (fills and marks) through the whole frame once,
// then asks the strategy once, with the whole frame, what it wants. The trader
// owns the order lifecycle from there: it stamps when each order was decided (the
// frame's availability), validates it, records it as requested, has the broker
// size and queue it, and records an expected rejection without stopping the run.
// Orders are submitted in the order the strategy returned them, after it has seen
// the whole frame, so when two compete for margin the first is sized first and the
// second sees the margin it reserved.
func (tr *trader) onFrame(ctx context.Context, f frame) error {
	if tr.accountLog != nil && tr.accountLog.seq == 0 && len(f.bars) > 0 {
		// Before anything trades: the opening of the first traded frame.
		if err := tr.accountLog.observe(observeInitial, f.bars[0].Time, tr.account, nil); err != nil {
			return err
		}
	}
	if err := tr.broker.onFrame(ctx, f); err != nil {
		if len(f.bars) == 1 {
			b := f.bars[0]
			return fmt.Errorf("broker on bar %s %s: %w", b.Instrument, b.Time.Format(time.DateOnly), err)
		}
		return fmt.Errorf("broker on frame at %s: %w", f.availableAt.Format(time.RFC3339), err)
	}

	tr.noteClosed(f)

	// The frame is accepted and executed. A gapAware strategy is now told of the gaps
	// the frame's bars close: in the closing bar's frame, before the feedback and
	// before it sees the bars, and in no earlier frame. A frame the broker refuses
	// tells it nothing. The callback comes after the broker, so it cannot influence
	// this frame's execution. A rule about pending entries (#849) is the engine's work
	// and sits in the broker, after its frame checks, using f.gaps.
	if ga, ok := tr.strategy.(gapAware); ok && len(f.told) > 0 {
		ga.onGaps(f.told)
	}

	if fb, ok := tr.strategy.(feedbacker); ok {
		fb.feedback(tr.collectEvents())
	}
	orders, err := tr.strategy.onBars(ctx, f.bars)
	if err != nil {
		return fmt.Errorf("strategy %s: %w", tr.strategy.name(), err)
	}
	for _, o := range orders {
		if o == nil {
			continue
		}
		o.decidedAt = f.availableAt
		o.decisionClose = closeOf(f.bars, o.instrument, o.direction == long) // used by opens only
		if err := tr.handleOrder(ctx, o); err != nil {
			return err
		}
	}
	if tr.accountLog != nil {
		if err := tr.accountLog.observe(observeFrame, f.availableAt, tr.account, staleInstruments(tr.account, f)); err != nil {
			return fmt.Errorf("frame at %s: %w", f.availableAt.Format(time.RFC3339), err)
		}
	}
	// The journal could not write: stop at this safe point, after the frame is
	// whole, rather than trade on without the record the run is meant to keep.
	if err := tr.broker.journal.err(); err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	return nil
}

// handleOrder submits the order to the broker, which has the account size it.
// An expected rejection has been recorded and logged by whoever rejected it
// and is not an error; anything else is returned and stops the run.
func (tr *trader) handleOrder(ctx context.Context, o *order) error {
	// The strategy knows nothing of accounts; the trader says whose order this
	// is. An account already on the order is never overwritten.
	switch o.accountID {
	case "":
		o.accountID = tr.account.id
	case tr.account.id:
	default:
		return fmt.Errorf("%w: order is for account %s, trader has %s",
			errAccountConflict, o.accountID, tr.account.id)
	}

	if err := o.validate(); err != nil {
		// A strategy bug, not a trading outcome: stop before the account.
		return fmt.Errorf("strategy order at %s %s: %w", o.instrument, o.Time.Format(time.DateOnly), err)
	}
	// So is a stopless open its market cannot take (ADR-097). It is checked
	// before the broker's guards, which would only reject it. An unknown
	// instrument is left to sizing, which refuses it as an error.
	if m, ok := tr.account.markets.lookup(o.instrument); ok {
		if err := m.checkStopless(o); err != nil {
			return fmt.Errorf("strategy order at %s %s: %w", o.instrument, o.Time.Format(time.DateOnly), err)
		}
	}

	tr.watch(o)
	o.journal = tr.broker.journal // before the first record, so the requested line is kept
	o.record(stateRequested, o.Time, "")
	err := tr.priceAtDecision(o)
	if err == nil {
		err = tr.broker.submit(ctx, o)
	}
	if err != nil {
		if !isRejection(err) {
			return fmt.Errorf("handling %s %s at %s: %w",
				o.action, o.instrument, o.Time.Format(time.DateOnly), err)
		}
		tr.rejected = append(tr.rejected, o)
	}
	return nil
}

// closeOf is the close of the instrument's bar among bars on the side an order
// that buys (or sells) trades (seriesFor): on a quoted bar the ask's close for a
// buy and the bid's for a sell, else the bar's own close. It is zero when none of
// the bars is the instrument's.
func closeOf(bars []marketdata.Bar, instrument string, buys bool) num.Price {
	for _, b := range bars {
		if b.Instrument == instrument {
			px, _ := seriesFor(b, buys)
			return px.Close
		}
	}
	return num.Price{}
}

// priceAtDecision makes a market open's reference price the close of the bar it
// was decided on, on the side the open trades (#761: a long's ask, a short's
// bid, on a quoted bar), so that the account sizes it, and reserves its margin,
// from a price Trader knows and the order can fill at; its planned risk then
// includes the spread it pays to enter. The close is an observation and may sit between ticks; the
// reference is an order price, so it is rounded to a whole tick against the
// order as a fill would be (market.executable): a long's up, a short's down. That
// only moves it away from the stop, so the stop stays on its losing side and the
// sizing sees no less than the distance to it. A close that rounds to nothing is
// rejected with errNoDecisionPrice. The strategy's own price is only what it
// asked: it stays on the requested journal line and changes neither the size nor
// whether the order is legal. The order is rejected when the frame had no bar of its
// instrument, or when its stop is not on the losing side of the close or its
// target not on the winning side.
//
// Other orders keep their price: a limit or stop entry's price is its trigger,
// which validate has checked. A market open the trader did not decide on a frame
// has no decision close: its stop and target are checked against its own price.
// One for an unknown instrument is left to sizing, which refuses it as an error.
func (tr *trader) priceAtDecision(o *order) error {
	if o.action != open || o.orderType != marketOrder {
		return nil
	}
	m, ok := tr.account.markets.lookup(o.instrument)
	if !ok {
		return nil
	}
	if !o.decidedAt.IsZero() {
		if o.decisionClose.IsZero() {
			return reject(o, o.Time, "%w: no %s bar at %s", errNoDecisionPrice, o.instrument, o.decidedAt.Format(time.RFC3339))
		}
		ref, err := m.executable(o.decisionClose, o.direction == long)
		if err != nil {
			return reject(o, o.Time, "%w: %w", errNoDecisionPrice, err)
		}
		if !o.price.Equal(ref) {
			o.claimedPrice, o.price = o.price, ref
		}
	}
	if !o.stopless() && !o.beyond(o.stopLoss, true) {
		return reject(o, o.Time, "%w: %s stop %s, close %s",
			errStopBeyondClose, o.direction, o.stopLoss, o.price)
	}
	if !o.takeProfit.IsZero() && !o.beyond(o.takeProfit, false) {
		return reject(o, o.Time, "%w: %s take profit %s, close %s",
			errTargetBeyondClose, o.direction, o.takeProfit, o.price)
	}
	return nil
}
