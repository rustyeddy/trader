// Package strategy carries a run between Trader, a long-lived server, and a
// strategy running in another process on this machine. It is the transport only:
// it knows nothing of orders, accounts or the engine, and it must not import the
// trader package.
//
// The strategy is the client. It connects to Trader's strategy address, asks for
// one backtest, trades it and receives the result (Run); Trader accepts one such
// connection at a time (ServeRuns). Every message is JSON, preceded by its length
// as four big-endian bytes, and a field the protocol does not define is an error.
//
// The client opens with the run it wants, the only thing it chooses (the account,
// sizing and risk are Trader's):
//
//	{"run":{"instruments":["EURUSD"],"interval":"h1",
//	        "from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}
//
// It may also ask for a research policy (ADR-093): "policy", one the owner has
// named in Trader's configuration, "overrides" (see PolicyOverrides), or both.
// Trader resolves them over the account's defaults, refuses what it does not know
// or the owner has not authorized before it makes a run, and records what was in
// effect in the summary's settings. A server without these fields refuses them.
// A field that is left out inherits; one supplied as null or "" is refused.
//
//	{"run":{"instruments":["EURUSD"],"interval":"h1",
//	        "from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z",
//	        "policy":"cash_equity","overrides":{"equity_fraction":"0.5"}}}
//
// and Trader answers with the RunID once the run exists, or with why it will not
// start one:
//
//	{"accepted":{"run_id":"run_01KB5Q3V7T2N4XG9YB6HFA1V7Z"}}
//	{"error":"interval \"m1\" is not supported"}
//
// The run may name the source whose canonical bars it trades (see
// RunRequest.Source); without one it is "oanda", as it always was:
//
//	{"run":{"source":"stooq","instruments":["SPY"],"interval":"d1",
//	        "from":"2024-01-01T00:00:00Z","to":"2025-01-01T00:00:00Z"}}
//
// Trader refuses a source it cannot backtest before it makes a run, with an error
// that names the source and the ones it can, so the client gets no RunID. Servers
// before #790 refuse "source" as a field they do not define, so a request that
// names one is never silently run on OANDA's bars. A request without it means
// what it always did on any server.
//
// Some sources' runs are research-only (ADR-099): a Stooq run trades adjusted
// trade prices, with no quotes and no costs, so its result is not evidence of
// executable performance. Trader runs one only if the request accepts that (see
// RunRequest.ResearchOnly), as `trader backtest --research-only` does:
//
//	{"run":{"source":"stooq","research_only":true,"instruments":["SPY"],
//	        "interval":"d1","from":"2024-01-01T00:00:00Z","to":"2025-01-01T00:00:00Z"}}
//
// The composed SPY series (ADR-100; the only composed series with a market), Stooq's history before a verified cutover and
// Alpaca's SIP bars from it, is the source "composite", research-only in the same
// way; "stooq" stays selectable alone:
//
//	{"run":{"source":"composite","research_only":true,"instruments":["SPY"],
//	        "interval":"d1","from":"2011-03-01T00:00:00Z","to":"2026-09-01T00:00:00Z"}}
//
// A run's bars, and its warm-up, are of the regular session: a quote bar that
// opens in the weekly close, Friday 17:00 to Sunday 17:00 New York, is never sent.
//
// A run loads its bars strictly, and a request has no way to allow missing data:
// a range that spans a session the data lacks is refused before a run is made.
// Stooq's missing 2011-02-17 session, which the composed SPY series carries, is
// on the reviewed list of known provider holes: a run across it is made, and its
// run.json records the gap as a warning.
//
// Without it Trader refuses such a run before it makes one. With it the run's
// run.json, and the result's summary, carry
// "evidence":{"class":"research-only","reasons":[...]} from Trader's own
// description of the source, not from the request. Accepting changes nothing
// else: the account, sizing, risk and fills are Trader's, as for any run. On a run
// that is not research-only, such as an OANDA one, it changes nothing at all and
// the run records no evidence class: a request can neither make a run
// research-only nor make a research-only run anything else. A server that does
// not define "research_only" (one before #790's field) refuses it as a field it
// does not define, so a request that sends it never runs without the field being
// understood, and on such a server a Stooq run is refused either way. A request
// without it means what it always did on any server.
//
// Then, for every group of bars, Trader sends
//
//	{"bars":[...],"events":[...]}
//
// (marketdata.Bar as encoding/json writes it; the events are what the trader did
// since the last group, see Event, and may be empty) and the strategy answers
//
//	{"orders":[{"instrument":"EURUSD","action":"open","direction":"long",
//	            "price":"1.10000","stop_loss":"1.09000"}]}
//
// Before the first group Trader sends the bars that precede the range it trades,
// each group marked "warmup":true, with no events. They are for the strategy to
// prefill its indicators from; it answers {"orders":[]}, and an answer with an
// order is an error, since nothing is traded on them. A strategy that does not use
// history ignores them (see WithWarmup).
//
// The orders list must be present, but may be empty; an answer without it, or
// with null, is an error. Each order is a request (see Order): the trader decides
// the size, whether to admit it, and everything that follows. A field the protocol
// does not define, such as an id, is an error, not ignored.
//
// A long open of an equity or an ETF may instead name its own size and carry no
// stop (ADR-097), as an order at a broker does; Trader admits it on margin alone:
//
//	{"orders":[{"instrument":"SPY","action":"open","direction":"long",
//	            "price":"500.00","units":"20"}]}
//
// Servers before #784 refuse "units" as a field they do not define, and the run
// fails on that answer with none of its orders processed.
//
// An open may ask for a trailing stop, and an amend tightens the protective stop
// of a position the strategy holds (see Order):
//
//	{"orders":[{"instrument":"EURUSD","action":"open","direction":"long",
//	            "price":"1.10000","stop_loss":"1.09000","trail":"0.00800"}]}
//	{"orders":[{"instrument":"EURUSD","action":"amend","stop_loss":"1.09500"}]}
//
// A close may rest as a stop on the position the strategy holds (see Order, Stop
// close):
//
//	{"orders":[{"instrument":"EURUSD","action":"close","type":"stop",
//	            "price":"1.09500","ref":"exit"}]}
//
// Servers before #881 refuse it ("a stop order can only open"), and the run
// fails on that answer with none of its orders processed.
//
// A limit or stop open may say when it stops waiting, and a cancel withdraws one
// that has not filled, naming the ID of its Accepted event (see Order):
//
//	{"orders":[{"instrument":"EURUSD","action":"open","direction":"long","type":"limit",
//	            "price":"1.09500","stop_loss":"1.09000",
//	            "expires":"2024-01-05T00:00:00Z","ref":"entry"}]}
//	{"orders":[{"instrument":"EURUSD","action":"cancel","target":"sim-1","ref":"pull"}]}
//
// Without "expires" an entry waits until it is filled or cancelled. A server that
// does not support these refuses "expires" and "target" as fields it does not
// define, and the run fails on that answer with none of its orders processed.
//
// Trader v0.6.0 and earlier do not support trail or amend: they refuse "trail"
// as a field they do not define and "amend" as an unsupported action, and the run
// fails on that answer with none of its orders processed, so such a request is
// never silently dropped. A server that contains #776 (any release after v0.6.0)
// supports both. A request without them means what it always did on any server.
//
// A strategy that computes its own indicators may ask to be told of known missing
// observations, with "gaps" in the run request (see RunRequest.Gaps; the Go SDK sets
// it for WithGaps):
//
//	{"run":{"instruments":["EURUSD"],"interval":"h1","from":"2007-01-08T00:00:00Z",
//	        "to":"2007-01-10T00:00:00Z","gaps":true}}
//
// A bars message, a warm-up one included, then also carries the gaps that its own
// bars close, if there are any (see Gap):
//
//	{"bars":[...],"events":[...],"gaps":[{"instrument":"EURUSD","kind":"known_hole",
//	        "start":"2007-01-08T23:00:00Z","end":"2007-01-09T21:00:00Z","bars":22}]}
//
// A gap comes once, with the first bar of its instrument that opens at or after its
// end, and never earlier: until that bar a missing bar cannot be told from a late one.
// It belongs before the message's events and bars: a strategy notes the gap, then
// learns what the trader did, then feeds its indicators the bars. A gap is sent only
// if it follows a bar of its instrument that was sent, a warm-up bar included, so one
// before an instrument's first bar, or after its last, is never sent. Neither is a
// weekend, a holiday or another scheduled closure: those are not missing observations.
// The bars around a gap are the ones always sent; none is made up to fill it.
//
// Being told changes nothing Trader does. Its rule that no entry is made across
// missing observations (ADR-090) applies to every run: an open decided before a gap's
// end is a Cancelled event, with a Reason that names the gap, whether or not the
// strategy asked for gaps. That event and the gap come in the same message, except
// that the rule also covers a gap before an instrument's first bar, which is not sent:
// then the Reason is all the strategy sees of it.
//
// Without "gaps" in the request no message has the field, and every message is what it
// always was. A server before #850 refuses "gaps" as a field it does not define, before
// it makes a run, so a strategy that asked is never left to believe it would be told.
//
// The run ends with a last message from Trader, after which it closes the
// connection (see Result):
//
//	{"result":{"run_id":"run_...","status":"completed","summary":{...}}}
//
// The summary is Trader's, passed through as JSON. Its "settings" object says what
// the engine sized and admitted the run's orders under (read-only, never part of a
// request): source (the run's resolved source, "oanda" when the request named
// none), risk_per_trade, max_order_notional, margin_policy ("default" or
// "custom"), margin_closeout_level (absent for a custom margin trigger) and
// instruments, a list of instrument, margin_rate, min_units, unit_step and max_units
// (absent when unlimited). The starting balance is the summary's initial_balance.
// A run on trade-price data (stooq, composite) also has "data": per instrument, the
// dataset it traded, as run.json records it: the snapshot fingerprint and date, the
// published version, the adjustment and calendar, the bars and warm-up bars, and,
// for the composed series, its "composition" (the cutover, each input's source,
// feed, snapshot and version, and the rebase rule and factor), so the run can be
// replayed on the same data from the summary alone. An OANDA run's summary has no
// "data". A failed or cancelled run's result has no summary; its run.json, on
// Trader's side, has the same settings, and the data once its bars loaded.
//
// Both sides are loopback-only: nothing here is authenticated or encrypted.
package strategy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// barsMessage is what Trader sends the strategy after the run is accepted: a
// group of bars, or, as the last message, the result. A result message has no
// bars, no events and no gaps.
type barsMessage struct {
	Bars   []marketdata.Bar `json:"bars"`
	Events []Event          `json:"events"`
	// Gaps are the known missing observations that Bars close, for a strategy that
	// asked for them (RunRequest.Gaps). Absent when there are none, so a message to a
	// strategy that did not ask is what it always was.
	Gaps []Gap `json:"gaps,omitempty"`
	// Warmup marks bars from before the range being traded: the strategy learns from
	// them (fills its indicators) and answers with no orders.
	Warmup bool    `json:"warmup,omitempty"`
	Result *Result `json:"result,omitempty"`
}

// resultMessage is the last message of a run.
type resultMessage struct {
	Result Result `json:"result"`
}

// runMessage is the first message of a run.
type runMessage struct {
	Run RunRequest `json:"run"`
}

// startMessage is Trader's answer to the run request: the run exists, or it will
// not.
type startMessage struct {
	Accepted *acceptedRun `json:"accepted,omitempty"`
	Error    string       `json:"error,omitempty"`
}

// acceptedRun says the run exists. Trader sends it as soon as the run's journal does,
// before any bars, so a run that later fails or is cancelled still has its RunID.
type acceptedRun struct {
	RunID string `json:"run_id"`
}

// RunRequest is the backtest a strategy asks for: the source, the instruments, the
// interval (the lower-case token, h1 or d1) and the range [From, To) to trade, and
// whether it accepts a research-only result and wants to be told of gaps.
// Trader loads the bars, with the month before From as warm-up, exactly as for
// `trader backtest --source`. Nothing else is chosen by the strategy.
type RunRequest struct {
	// Source is the provider whose canonical bars the run trades, as Trader names
	// it ("oanda", "stooq", "composite"). Empty means "oanda", and is left off the wire, so a
	// request without a source is the request it always was. Which sources can be
	// backtested is Trader's to say: it refuses another before the run exists.
	Source string `json:"source,omitempty"`
	// ResearchOnly accepts that the run's result may be research-only: not evidence
	// of executable performance (ADR-099). Which runs are is Trader's to say, from
	// the source: it refuses one that the request does not accept, before the run
	// exists. Accepting only acknowledges the evidence class, which run.json then
	// records; it changes no sizing, risk or fill, and on a run that is not
	// research-only it changes nothing. False is left off the wire, so a request
	// that does not accept is the request it always was.
	ResearchOnly bool      `json:"research_only,omitempty"`
	Instruments  []string  `json:"instruments"`
	Interval     string    `json:"interval"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	// Gaps asks to be sent the known missing observations between the run's bars (see
	// Gap). It changes only what the strategy is told, not what Trader does. Run sets
	// it from WithGaps, which receives them, and refuses a request that sets it alone.
	// False is left off the wire, so a request that does not ask is the request it
	// always was; a server that does not define the field refuses one that does.
	Gaps bool `json:"gaps,omitempty"`
	// Policy names one of the owner's research policies, and Overrides changes
	// settings for this run alone, on top of the account's defaults and Policy.
	// Trader refuses an unknown name, an invalid value or a change the owner has
	// not authorized before the run exists. Both are left off the wire when unset.
	Policy    string           `json:"policy,omitempty"`
	Overrides *PolicyOverrides `json:"overrides,omitempty"`
}

// PolicyOverrides are the research policy settings a run may ask to change. They
// are a request: Trader validates and authorizes them and does the sizing. An
// omitted field inherits; zero is invalid, not "disabled". Sizing is
// "stop_risk" or "equity_fraction", and Disable names "per_trade_risk" or
// "aggregate_risk". The fields are trader.PolicySettings'.
type PolicyOverrides struct {
	Sizing           string    `json:"sizing,omitempty"`
	RiskPerTrade     *num.Rate `json:"risk_per_trade,omitempty"`
	EquityFraction   *num.Rate `json:"equity_fraction,omitempty"`
	MaxAggregateRisk *num.Rate `json:"max_aggregate_risk,omitempty"`
	MaxOrderNotional *string   `json:"max_order_notional,omitempty"`
	MaxOrderLeverage *num.Rate `json:"max_order_leverage,omitempty"`
	MaxGrossLeverage *num.Rate `json:"max_gross_leverage,omitempty"`
	Disable          []string  `json:"disable,omitempty"`
}

// Validate reports a request that cannot describe a run, so Trader can refuse it
// before it makes one. Whether the instruments exist and have data is Trader's to
// find out when it loads them.
func (r RunRequest) Validate() error {
	if len(r.Instruments) == 0 {
		return errors.New("no instruments")
	}
	for _, in := range r.Instruments {
		if in == "" {
			return errors.New("an instrument is empty")
		}
	}
	if r.Interval == "" {
		return errors.New("no interval")
	}
	if r.From.IsZero() || r.To.IsZero() {
		return errors.New("from and to are required")
	}
	if !r.From.Before(r.To) {
		return fmt.Errorf("from %s is not before to %s", r.From.Format(time.RFC3339), r.To.Format(time.RFC3339))
	}
	return nil
}

// Run statuses, as Trader records them in the run's run.json.
const (
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Result is how a run ended. The summary is Trader's own backtest summary as JSON,
// left undecoded so this package does not depend on the engine; Error says why a
// failed or cancelled run ended, and Summary is empty then.
type Result struct {
	RunID   string          `json:"run_id"`
	Status  string          `json:"status"`
	Error   string          `json:"error,omitempty"`
	Summary json.RawMessage `json:"summary,omitempty"`
}

type ordersMessage struct {
	Orders []Order `json:"orders"`
}

// Order is what a worker may ask for. It is a request on the wire, not the
// trader's order: the trader maps it onto its own order, sizes it, applies the
// account's risk rules and the broker executes it. A worker cannot name an
// order's id, account, state or fill; such a field is refused. The one id it
// sends back is the Target of a cancel. It names the units only of a stopless
// open (see Units).
//
// # Stopless open
//
// An open normally carries a StopLoss, and Trader sizes it from the stop under its
// risk policy. A long open of an equity or an ETF may instead carry Units and no
// StopLoss (ADR-097): Trader
// does not size it, and admits it, as a broker would, only if the account's
// margin covers it at the sizing price, it is within the instrument's minimum and
// maximum units and the order notional limit, and its fill is within the price
// bound; then it fills exactly Units. The risk per trade, the leverage caps and
// the aggregate risk limit do not apply to it. Nothing protects the position but
// the margin closeout: there is no stop order, and an amend has no stop to move.
// Units must be a whole number of the instrument's unit step, or the order is
// invalid and fails the run. An open with both StopLoss and Units, a stopless
// short, a stopless open with a Trail, and a stopless open of any other market,
// such as a currency pair, are invalid too. A refusal is a Rejected event with the
// Reason, as for any open; a stopless open is never resized.
//
// Prices are decimal strings. Action and Direction use the trader's own words.
// Prices and trails are in the instrument's price units. A protective level
// (StopLoss, TakeProfit), a Trail and the trigger Price of a limit or stop order,
// a stop close's included, must be a whole number of the instrument's ticks: an off-tick one is an invalid
// order, refused rather than rounded, and like any invalid order it fails the
// run. The Price of a market open is the exception: it is only a reference, which
// Trader replaces with the decision close rounded to a tick (see Price), so it
// may be off-tick.
//
// # Amend
//
// An amend changes the protective exits of the position the strategy holds in
// Instrument, which the broker keeps and executes. It carries a new StopLoss, a
// new Trail, or both, and no Direction, Price, TakeProfit or Type other than
// market: it names the stop, it does not trade. A worker cannot set or move a
// target with an amend; an amend with TakeProfit is an invalid order and fails the
// run. The trader only ever tightens the stop, because it sized the position from
// it:
//
//   - StopLoss moves the stop toward the market: a long's only up, a short's only
//     down. It must also be on the losing side of the position's latest mark (the
//     close of the instrument's last bar, on the bar's own series), or it would
//     already have triggered.
//   - Trail makes the stop trail, or a trailing stop trail closer: it must be
//     shorter than the stop's present trail. A fixed stop given a trail keeps its
//     level and starts to trail. A zero or omitted Trail leaves the stop's trail
//     as it is: an amend cannot turn trailing off.
//
// All of an amend's changes are checked before any is made: a refused amend
// changes nothing. An amend decided on a group is in force from the next group's
// bars. The group it was decided on has already been executed, so its range can
// never trigger the new level; a stop that group hit has already closed the
// position, reported with that group, and an amend of it is refused. If the next
// bar opens past the new stop, the stop fills at that bar's open on its exit
// side, as any gapped stop does. An amend in the same answer as the open it is
// about, or before that open has filled, finds no position and is refused.
//
// The outcome comes as events with the next group, labelled with the amend's Ref:
// Accepted then Filled when it is applied (for an amend Filled means applied:
// nothing was executed, and the event has no Units or Price), or Rejected, with
// the Reason, when it is refused: there is no position (it never filled, or a
// stop, target, close or closeout has ended it), the stop or trail would not
// tighten, or the level is on the wrong side of the mark. Filled says the
// requested StopLoss and Trail were applied when the amend was processed, on the
// group it was decided on; after Rejected the stop is as it was. By the time the
// event arrives with the next group, a trailing stop may have tightened the stop
// further, or the stop may have filled (reported in the same events). A trailing
// stop's moves have no event of their own; they only go toward profit, so the
// last applied level is the least the stop can be. The exit is reported as a
// Filled event with Cause "stop loss" or "take profit".
//
// # Stop close
//
// A close with Type "stop" rests at the broker and closes the position when the
// market reaches Price, for an exit signal that is a price level:
//
//	{"instrument":"EURUSD","action":"close","type":"stop","price":"1.09500"}
//
// It carries Instrument, Price and optionally Ref: no Direction, Units, StopLoss,
// TakeProfit, Trail or Expires. Price must be a whole number of ticks. A stop
// close that breaks these rules is invalid and fails the run. A limit close is
// not supported.
//
// Trader binds it to the position held when the order is processed, which gives
// it that position's direction: a long's is a sell stop, triggered when the bar's
// low reaches Price, and a short's a buy stop, triggered by the high, each on the
// exit side of a quoted bar. It is Rejected, with the Reason, when there is no
// position (also in the same answer as the open, or before that open fills), or
// when a stop close already rests on it: a position has one, which a second
// neither replaces nor moves, and a Cancel cannot withdraw it (a Cancel is for
// entries).
//
// Like any order of the strategy's it never fills on the bar it was decided on.
// From the next bar, each bar's own prices decide: it fills at the bar's open
// when the bar opens past Price, or else at Price when the bar reaches it, and
// otherwise stays resting. Where the market was when it was decided is not
// remembered: even with the market already past Price then, it does not fill if
// the next bar opens back on the safe side and never reaches Price.
// It closes all that is left of its position. Within a bar the
// exits keep their precedence: a market close fills at the open first; then the
// protective stop, then the stop close, then the take profit. So a bar that
// opens past only one of the two stops fills that one, but a bar whose range
// reaches both after its open fills the protective stop, even when the stop close
// is the nearer level.
//
// It lasts only as long as its position. When anything else closes the position
// (the protective stop, the take profit, a close, a margin closeout) it is
// Cancelled with Reason "position closed", in the same group as that exit and not
// necessarily after it, and it never applies to a later position. Its events are
// Accepted (no Units), then Filled (Cause "strategy", with the Units closed and
// the Price) or Cancelled. It does not change the protective stop, sizing or the
// account's aggregate risk, which count the protective stop alone.
//
// # Expiry
//
// A limit or stop open may carry Expires, an absolute UTC time (a zero offset):
// the first bar time at which it is no longer live. The first bar of its
// instrument that opens at or after Expires cancels it before it can fill, even
// if that bar trades through the price, as when Expires falls in a closure and
// the bar after it gaps through. The event is Cancelled with Reason "expired"
// and that bar's time. Nothing happens between bars: until that bar arrives the
// entry still waits, and a cancel can withdraw it. Expires must be after the time
// of the bar the order was decided on (for an instrument with no bar in the
// group, after the time the group became available). An earlier one, a non-UTC
// one, or one on a market open or any other action is an invalid order and fails
// the run.
//
// # Cancel
//
// A cancel withdraws a waiting entry. It carries Instrument, Target, the ID from
// the entry's Accepted event, and optionally Ref, its own label: no Direction,
// Price, StopLoss, TakeProfit, Units, Trail, Expires or Type other than market.
// It is processed with the group it is decided on, after that group's bars have
// filled, expired and closed out whatever they did, and in the order of the
// answer's list, so an open listed after a cancel on the same instrument takes
// its place. The outcome comes as events with the next group:
//
//   - When the target is a waiting open of this run on Instrument: the entry's
//     Cancelled event (its own ID and Ref, Reason "cancelled by request"), then
//     the cancel's Accepted and Filled (for a cancel Filled means applied:
//     nothing was executed), both with the cancel's ID and Ref and with Target.
//     The entry never fills, and what it reserved is released.
//   - Otherwise a Rejected event with the cancel's Ref and Target, no ID, and
//     the Reason: the entry filled, expired or was already cancelled (by the
//     strategy, a gap or a margin closeout), the ID is unknown or of another
//     instrument, or it is not an entry, such as a protective stop. Nothing
//     changes, exposure and protection included, and the run goes on.
//
// The run's journal records the same: the entry's "cancelled" line, and the
// cancel's own lines, whose "requested" and "filled" lines carry "target".
type Order struct {
	Instrument string `json:"instrument"`
	Action     string `json:"action"`              // Action is "open", "add", "close", "reduce", "amend" or "cancel".
	Direction  string `json:"direction,omitempty"` // Direction is "long" or "short", for an open only.
	Type       string `json:"type,omitempty"`      // Type is "market" (the default when empty), "limit" or "stop".
	// Price is the trigger of a limit or stop order, or the reference price of a
	// market order. An open requires it, and so does a stop close (see Stop close). Trader sizes a market open from the close
	// of the instrument's bar in the group being answered, not from this price,
	// which is recorded as asked; a market open is rejected if the group has no bar
	// of the instrument, or its stop is not on the losing side of that close or its
	// target not on the winning side. A limit or stop order's stop and target are
	// checked against its trigger, and a wrong side there stops the run.
	//
	// An open is bound to a worst fill price: that sizing price moved by the
	// instrument's entry buffer for a market or stop order, or the price itself for
	// a limit order. A worse fill is Rejected, and so is a market or stop order of
	// an instrument that has no buffer set.
	Price num.Price `json:"price,omitzero"`
	// StopLoss is where the protective stop goes. An open requires it unless it
	// names Units instead (see Stopless open).
	StopLoss num.Price `json:"stop_loss,omitzero"`
	// Units is the size of a stopless open, a long of an equity or an ETF with no
	// StopLoss (see Stopless open). Any other order carries none.
	Units      num.Quantity `json:"units,omitzero"`
	TakeProfit num.Price    `json:"take_profit,omitzero"`
	// Trail, on an open or an amend, makes the protective stop trail the market by
	// this price distance. After each bar's executions a long's stop rises to the
	// bar's high less the trail and a short's falls to its low plus the trail, both
	// on the series the stop trades on (a long's on the bid, a short's on the ask,
	// on a quoted bar), rounded to a tick away from the market, and never back. A
	// bar's executions use the level from before the bar, so a bar cannot both move
	// a stop and hit the moved level. An open's stop starts at StopLoss and trails
	// from the bar the open fills on. On an open, zero (the default) is a fixed
	// stop; on an amend, zero leaves the trail as it is. Trader sizes from
	// StopLoss alone; the trail never changes the size. A stop from an ATR, a
	// Chandelier or any other indicator is the strategy's to work out and send as
	// an amend's StopLoss.
	//
	// The simulator knows a bar's range, not its path, so a limit or stop entry
	// that fills inside a bar trails from that whole bar's high (a long) or low (a
	// short), even if the extreme came before the fill. That is an approximation:
	// it can start the trail tighter than a real broker would. A market entry fills
	// at the bar's open, before any of its range.
	Trail num.Price `json:"trail,omitzero"`
	// Expires, on a limit or stop open, is when it stops waiting (see Expiry).
	// Zero means good until cancelled.
	Expires time.Time `json:"expires,omitzero"`
	// Target, on a cancel, is the ID of the entry to withdraw (see Cancel).
	Target string `json:"target,omitempty"`
	// Ref is the worker's own label for the order. The trader echoes it on the
	// order's events so the worker can tell which request an event is about. It
	// means nothing to the trader.
	Ref string `json:"ref,omitempty"`
}

// Event kinds.
const (
	Accepted  = "accepted"  // the trader sized the order and queued it with the broker
	Filled    = "filled"    // the broker executed it, or applied an amend or a cancel
	Rejected  = "rejected"  // the trader or broker refused it; Reason says why
	Cancelled = "cancelled" // it was accepted, then withdrawn before it filled
)

// Event is something the trader did, reported to the worker with the next group
// of bars. It is a read-only fact: the worker cannot change it, and it carries no
// account or position state. Each event is delivered once, in the order it
// happened, and never before the trader knew it: an order the worker requests in
// one answer is first reported with the group after it.
type Event struct {
	// Time is when it happened: the opening time of the bar it happened on.
	Time time.Time `json:"time"`
	// Kind is one of Accepted, Filled, Rejected, Cancelled.
	Kind string `json:"kind"`
	// ID is the order's id, assigned by the trader. It is empty for an order
	// refused before it was queued, which never gets one.
	ID string `json:"id,omitempty"`
	// Ref is the Ref the worker gave the order; empty for an order the trader's
	// broker made itself, such as a protective stop.
	Ref        string `json:"ref,omitempty"`
	Instrument string `json:"instrument"`
	Action     string `json:"action"`
	Direction  string `json:"direction,omitempty"`
	// Units is the size the trader chose, for Accepted and Filled; an amend or a
	// cancel has none.
	Units num.Quantity `json:"units,omitzero"`
	// Price is the fill price, for Filled; an amend or a cancel has none.
	Price num.Price `json:"price,omitzero"`
	// Cause is why the order exists: "strategy" for a worker's order, or
	// "stop loss", "take profit" or "margin closeout" for one the broker made. A
	// Filled event with cause "stop loss" is a protective-stop exit.
	Cause string `json:"cause"`
	// Reason says why, for Rejected and Cancelled.
	Reason string `json:"reason,omitempty"`
	// Target, on the events of a cancel, is the ID of the entry it names.
	Target string `json:"target,omitempty"`
}

// Gap is a run of expected bars of one instrument that Trader has no observation for,
// from Start up to but not including End. It is a read-only fact that comes with the
// first bar after it, to a strategy that asked (WithGaps). No bar stands in for the
// missing ones, and what the market did meanwhile is unknown.
type Gap struct {
	Instrument string `json:"instrument"`
	// Kind says why the bars are missing: "known_hole" (the provider does not have
	// them; the gap is on a reviewed list) or "unexplained" (nothing explains them).
	// Trader fails a client's run with an unexplained gap between two bars of its range,
	// but not one with it in the warm-up or between the warm-up's last bar and the range's
	// first, so a client can be told of one there. More kinds may follow. Kind is a
	// classification made afterwards, not something that could be known at the time: do
	// not decide a trade by it. Start, End and Bars follow from the calendar and the bars already sent.
	Kind string `json:"kind"`
	// Start is when the first missing bar would have opened, and End when the bar after
	// the last missing one would. The bar the gap comes with opens at End or later: a
	// weekend can lie between.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Bars is how many bars are missing.
	Bars int `json:"bars"`
}

// requireLoopback refuses an address that is not on this machine's loopback
// interface. A host name other than localhost is refused too, since it may
// resolve anywhere.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("address %q is not loopback", addr)
	}
	return nil
}
