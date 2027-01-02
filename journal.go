package trader

import (
	"encoding/json"
	"io"
	"time"

	"github.com/rustyeddy/trader/num"
)

// journal records every transition of every order of a run, one JSON line each, in
// the order the transitions happen. It is not a second record of the run: order
// history is still the authority, and the journal only copies what order.record
// writes into it, at the moment it writes it, so the final frame's transitions are
// in it too, whether or not any strategy was ever told of them.
//
// A line carries simulated time only, never the wall clock, so two runs that trade
// the same way write the same lines. Prices and sizes are decimal strings, and
// amounts of money are an amount and a currency, as in the account journal.
//
// The engine opens no file: the journal writes to an io.Writer its caller gives it.
// order.record has no way to return an error and must not change what the engine
// does, so a journal that cannot write keeps the first error (err), stops writing
// and lets the run go on; the run asks for the error at safe points and ends with
// it.
type journal struct {
	w        io.Writer
	seq      int
	ordinals map[*order]int
	failed   error
}

func newJournal(w io.Writer) *journal {
	return &journal{w: w, ordinals: make(map[*order]int)}
}

// journalLine is one line of the journal. Everything but seq, time, order and
// state is left out when it has no value, so a line says only what is new: the
// first line of an order (requested) says what was asked, the others what the
// transition changed, and the fill also says what the order is.
type journalLine struct {
	Seq   int       `json:"seq"`
	Time  time.Time `json:"time"`         // the simulated step the transition happened on
	Order int       `json:"order"`        // 1, 2, ... in the order the journal first saw each order
	ID    string    `json:"id,omitempty"` // the broker's id; empty until the order is queued, and for ever for a refusal
	State string    `json:"state"`

	// What was asked, on the requested line.
	Instrument string    `json:"instrument,omitempty"`
	Action     string    `json:"action,omitempty"`
	Direction  string    `json:"direction,omitempty"`
	Type       string    `json:"type,omitempty"`
	Cause      string    `json:"cause,omitempty"` // strategy, stop loss, take profit, margin closeout
	Price      num.Price `json:"price,omitzero"`
	StopLoss   num.Price `json:"stop_loss,omitzero"`
	TakeProfit num.Price `json:"take_profit,omitzero"`
	Trail      num.Price `json:"trail,omitzero"`
	Expires    time.Time `json:"expires,omitzero"`
	// Target is the id of the entry a cancel withdraws, on its requested and
	// filled lines.
	Target string `json:"target,omitempty"`

	// What happened; on the requested line, the units a stopless open asked for
	// (ADR-097), which has no stop_loss.
	Units     num.Quantity `json:"units,omitzero"`
	FillPrice num.Price    `json:"fill_price,omitzero"`
	// PriceBasis is the series a fill traded on: bid, ask, mid or trade (#750).
	// Absent on a fill journaled before it was recorded.
	PriceBasis string `json:"price_basis,omitempty"`
	// Spread is the opening spread (ask less bid) of the bar a fill traded on by
	// its side, bid or ask (#761); half of it estimates what the fill paid. Absent
	// for a fill on a bar without both quotes, and before it was recorded.
	Spread num.Price `json:"spread,omitzero"`
	Reason string    `json:"reason,omitempty"` // why, for a rejection, a cancellation or an amendment

	// The risk record (see orderRisk). An amount is absent when it was not worked
	// out, never because it is zero. Planned risk is not a maximum loss.
	BindingLimit string     `json:"binding_limit,omitempty"` // sized, or rejected by sizing or after it; "quantity" for a stopless open
	PlannedRisk  *num.Money `json:"planned_risk,omitempty"`  // an open's sized line
	EntryBuffer  *num.Price `json:"entry_buffer,omitempty"`  // a bounded open's sized line
	PriceBound   num.Price  `json:"price_bound,omitzero"`    // the sized line, and a rejection for passing it
	RiskAtBound  *num.Money `json:"risk_at_bound,omitempty"` // a bounded open's sized line
	RiskAtFill   *num.Money `json:"risk_at_fill,omitempty"`  // an open's filled line
	OpenOrder    string     `json:"open_order,omitempty"`    // a close's filled line: the id of the open it closed
	ExcessLoss   *num.Money `json:"excess_loss,omitempty"`   // a close's filled line, only when it lost more than planned
	Fee          *num.Money `json:"fee,omitempty"`           // a filled line in a market with a fee: what this fill paid

	// TargetUnits is what the sizing rule asked for before any limit or rounding,
	// on the sized or rejected line of an open in a run with a research policy;
	// units is what was admitted. A calculated zero is written; it is absent when
	// no sizing rule was applied, and when TargetOverflow says the rule asked for
	// more than a quantity holds.
	TargetUnits    *num.Quantity `json:"target_units,omitempty"`
	TargetOverflow bool          `json:"target_overflow,omitempty"`

	// Conversion (ADR-096), only for a market valued at its own quotes in another
	// currency than the account's. RiskRate is the rate the sized line's planned
	// risk and risk at the bound, or the filled line's risk at fill, were converted
	// at; SpreadAllowance the stop spread allowance a short's risk at fill used. A
	// close's filled line has its profit or loss in the quote currency (PnLQuote)
	// and in the account's (PnL), the rate and side it was converted at, and
	// whether that side was estimated from the fill and the bar's opening spread.
	RiskRate            num.Price  `json:"risk_rate,omitzero"`
	SpreadAllowance     *num.Price `json:"spread_allowance,omitempty"`
	PnLQuote            *num.Money `json:"pnl_quote,omitempty"`
	PnL                 *num.Money `json:"pnl,omitempty"`
	ConversionRate      num.Price  `json:"conversion_rate,omitzero"`
	ConversionSide      string     `json:"conversion_side,omitempty"`
	ConversionEstimated bool       `json:"conversion_estimated,omitempty"`
}

// record writes the transition e, which order.record has just applied to o.
func (j *journal) record(o *order, e orderEvent) {
	if j.failed != nil {
		return
	}
	n, seen := j.ordinals[o]
	if !seen {
		n = len(j.ordinals) + 1
		j.ordinals[o] = n
	}
	j.seq++
	l := journalLine{Seq: j.seq, Time: e.time.UTC(), Order: n, ID: o.id, State: stateName(e.state), Reason: e.reason}
	if !seen || e.state == stateFilled {
		// What the order is, on its first line and again on the fill, so a fill line
		// can be read alone: which instrument, what it did and why (a protective
		// stop's fill says "stop loss").
		l.Instrument, l.Action, l.Cause = o.instrument, o.action.String(), o.reason.String()
		l.Target = o.target
		if o.direction != noDirection {
			l.Direction = o.direction.String()
		}
	}
	if !seen {
		l.Units = o.quantity // a stopless open's own size (ADR-097); absent otherwise
		l.Type = o.orderType.String()
		l.Price, l.StopLoss, l.TakeProfit, l.Trail, l.Expires = o.price, o.stopLoss, o.takeProfit, o.trail, o.expires
	}
	switch e.state {
	case stateSized, stateSubmitted, stateFilled, stateRejected, stateCancelled:
		l.Units = o.units
	}
	if e.state == stateSized && !o.claimedPrice.IsZero() {
		l.Price = o.price // the decision close it was sized from, not the price asked
	}
	switch e.state {
	case stateSized:
		l.BindingLimit, l.PlannedRisk, l.RiskRate = o.risk.bindingLimit, knownMoney(o.risk.planned), o.risk.rate
		l.TargetUnits, l.TargetOverflow = o.risk.target, o.risk.targetOverflow
		if !o.priceBound.IsZero() {
			buffer := o.entryBuffer // zero is a setting, so it is written
			l.EntryBuffer, l.PriceBound, l.RiskAtBound = &buffer, o.priceBound, knownMoney(o.risk.atBound)
		}
	case stateRejected:
		l.BindingLimit = o.risk.bindingLimit
		l.TargetUnits, l.TargetOverflow = o.risk.target, o.risk.targetOverflow
		if o.outsideBound {
			l.PriceBound = o.priceBound
		}
	case stateFilled:
		l.FillPrice, l.PriceBasis, l.Spread = o.fillPrice, o.priceBasis, o.spread
		l.RiskAtFill = knownMoney(o.risk.atFill)
		l.Fee = knownMoney(o.fee)
		l.OpenOrder, l.ExcessLoss = o.risk.openOrder, knownMoney(o.risk.excess)
		if o.action == open {
			l.RiskRate, l.SpreadAllowance = o.risk.fillRate, o.risk.fillAllowance
		}
		if c := o.conversion; !c.rate.IsZero() {
			l.PnLQuote, l.PnL = knownMoney(c.quoteAmount), knownMoney(c.amount)
			l.ConversionRate, l.ConversionSide, l.ConversionEstimated = c.rate, c.side, c.estimated
		}
	}
	line, err := json.Marshal(l)
	if err == nil {
		line = append(line, '\n')
		var n int
		n, err = j.w.Write(line)
		if err == nil && n < len(line) {
			err = io.ErrShortWrite // a writer may write less and say nothing: a cut line is a failure
		}
	}
	if err != nil {
		j.failed = err
	}
}

// knownMoney is m for a journal line, or nil when m is unset. A zero amount is
// known and is written.
func knownMoney(m num.Money) *num.Money {
	if !m.IsValid() {
		return nil
	}
	return &m
}

// err is the first error the journal met, or nil.
func (j *journal) err() error {
	if j == nil {
		return nil
	}
	return j.failed
}

// stateName is the word for a state in the journal. They are the journal's
// vocabulary, fixed whatever the engine calls its states.
func stateName(s orderState) string {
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
