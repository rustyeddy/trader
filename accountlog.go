package trader

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// The kinds of account observation: the state before the first traded frame, and
// the state after each traded frame.
const (
	observeInitial = "initial"
	observeFrame   = "frame"
)

// accountLine is one line of the account journal (account.jsonl): the account as it
// stood when an observation was made. Money is exact, in the account's currency,
// and the line carries simulated time only, so two runs that trade the same way write
// the same lines.
//
// The first line is kind "initial", at the opening time of the first traded frame,
// before anything has traded. Every later line is kind "frame", at that frame's
// availability, after its fills, marks and margin rules have settled. A frame holds
// the instruments that have a bar at that instant, and a position whose instrument
// has none is not marked again: it keeps its previous mark, and its instrument is
// listed in Stale, so an unchanged value is told from a fresh one. Nothing is
// carried forward silently.
type accountLine struct {
	Seq        int       `json:"seq"`
	Time       time.Time `json:"time"`
	Kind       string    `json:"kind"`
	Account    string    `json:"account"`
	Balance    num.Money `json:"balance"`
	Unrealized num.Money `json:"unrealized"`
	Equity     num.Money `json:"equity"`
	Open       int       `json:"open"`            // open positions
	Stale      []string  `json:"stale,omitempty"` // open positions not marked in this frame, by instrument
	// Quotes are the bid and ask each open position of a market valued at its own
	// quotes (ADR-096) was last marked with, by instrument: what its unrealized
	// profit or loss was converted at. Absent when there is none.
	Quotes map[string]quoteLine `json:"quotes,omitempty"`
}

// quoteLine is the bid and ask a converted position was marked with.
type quoteLine struct {
	Bid num.Price `json:"bid"`
	Ask num.Price `json:"ask"`
}

// accountLog records the account after each traded frame and, from the same
// observations, tracks the run's maximum equity drawdowns. It is not a second
// accounting engine: every figure is read from the account (equity, balance,
// unrealized P&L) at the moment of the observation. The drawdowns are exactly what a
// reader gets by replaying account.jsonl (see Drawdown).
//
// The writer is optional: without one the run still has its drawdowns, and the
// engine opens no file.
type accountLog struct {
	w   io.Writer
	seq int

	initial, last num.Money // equity of the first and the latest observation

	peak     num.Money
	peakTime time.Time
	dd       Drawdown // the largest by amount
	pctDD    Drawdown // the largest by percentage of its own peak
}

// observe records the account at t. stale lists the open instruments the frame did
// not mark.
func (l *accountLog) observe(kind string, t time.Time, act *account, stale []string) error {
	unrealized, err := act.unrealizedPnL()
	if err != nil {
		return fmt.Errorf("account observation: %w", err)
	}
	equity, err := act.balance.Add(unrealized)
	if err != nil {
		return fmt.Errorf("account observation: %w", err)
	}
	l.seq++
	t = t.UTC()
	if l.w != nil {
		var quotes map[string]quoteLine
		for _, sym := range act.positionSymbols() {
			if pos := act.positions[sym]; act.market(sym).converted(act.currency) {
				if quotes == nil {
					quotes = map[string]quoteLine{}
				}
				quotes[sym] = quoteLine{Bid: pos.markQuote.bid, Ask: pos.markQuote.ask}
			}
		}
		line, err := json.Marshal(accountLine{Seq: l.seq, Time: t, Kind: kind, Account: act.id,
			Balance: act.balance, Unrealized: unrealized, Equity: equity, Open: len(act.positions), Stale: stale,
			Quotes: quotes})
		if err != nil {
			return fmt.Errorf("account journal: %w", err)
		}
		line = append(line, '\n')
		n, err := l.w.Write(line)
		if err == nil && n < len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return fmt.Errorf("account journal: %w", err)
		}
	}
	return l.track(t, equity)
}

// track applies one observation's equity to the peak and the two drawdowns.
func (l *accountLog) track(t time.Time, equity num.Money) error {
	l.last = equity
	if l.seq == 1 {
		l.initial, l.peak, l.peakTime = equity, equity, t
		zero, err := zeroMoneyOf(equity.Currency())
		if err != nil {
			return err
		}
		l.dd = Drawdown{Amount: zero, PeakEquity: equity, TroughEquity: equity, PeakTime: t, TroughTime: t}
		l.pctDD = l.dd
		return nil
	}
	if c, err := equity.Cmp(l.peak); err != nil {
		return err
	} else if c > 0 {
		l.peak, l.peakTime = equity, t
	}
	depth, err := l.peak.Sub(equity)
	if err != nil {
		return err
	}
	if sign, err := moneySign(depth); err != nil || sign == 0 {
		return err // at the peak: nothing has fallen
	}
	sign, err := moneySign(l.peak)
	if err != nil {
		return err
	}
	if sign <= 0 {
		return fmt.Errorf("account observation: drawdown from a peak equity of %s has no percentage", l.peak)
	}
	pct, err := percent(depth, l.peak)
	if err != nil {
		return err
	}
	fall := Drawdown{Amount: depth, Pct: pct, PeakEquity: l.peak, TroughEquity: equity, PeakTime: l.peakTime, TroughTime: t}
	// Only a strictly larger fall replaces the first one found, in each measure.
	c, err := depth.Cmp(l.dd.Amount)
	if err != nil {
		return err
	}
	if c > 0 {
		l.dd = fall
	}
	if pct.Cmp(l.pctDD.Pct) > 0 {
		l.pctDD = fall
	}
	return nil
}

// netReturnPct is the final equity over the initial equity, in percent, or false
// when nothing was observed.
func (l *accountLog) netReturnPct() (num.Rate, bool, error) {
	if l.seq == 0 {
		return num.Rate{}, false, nil
	}
	gain, err := l.last.Sub(l.initial)
	if err != nil {
		return num.Rate{}, false, err
	}
	pct, err := percent(gain, l.initial)
	return pct, true, err
}

// percent is part as a percentage of whole, to the eight places of a Rate: the
// part is scaled by 100 first, so the percentage is rounded once.
func percent(part, whole num.Money) (num.Rate, error) {
	hundred, err := part.MulRate(num.MustParseRate("100"))
	if err != nil {
		return num.Rate{}, err
	}
	return hundred.Div(whole)
}

// staleInstruments are the instruments of act's open positions that f has no bar for.
func staleInstruments(act *account, f frame) []string {
	var stale []string
	for _, sym := range act.positionSymbols() {
		if !slices.ContainsFunc(f.bars, func(b marketdata.Bar) bool { return b.Instrument == sym }) {
			stale = append(stale, sym)
		}
	}
	return stale
}
