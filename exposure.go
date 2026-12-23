package trader

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// closedGap is a gap the replay attached to the bar that closed it: the engine's own
// record (frame.gaps), with the closing bar's opening time and the availability of its
// frame, which is when the gap became known (#843).
type closedGap struct {
	gap         marketdata.Gap
	at          time.Time
	availableAt time.Time
}

// noteClosed records the gaps the frame's bars close. It runs once the broker has
// accepted the frame, so a refused frame records nothing. Warm-up gaps are not in a
// frame the trader sees and are not recorded: no trade or position can be exposed to
// them. A run without gaps pays one length check per frame.
func (tr *trader) noteClosed(f frame) {
	for _, g := range f.gaps {
		for _, b := range f.bars {
			if b.Instrument == g.Instrument {
				tr.closed = append(tr.closed, closedGap{gap: g, at: b.Time, availableAt: f.availableAt})
				break
			}
		}
	}
}

// MissingObservations is what a run knew it did not observe, beside the observed
// results it never edits (#843, ADR-090 section 11). It is absent from a Summary when
// the run has no gap: no gap closed on a traded bar and none follows the last one.
// Warm-up gaps are not counted (they are in the run's warnings; no trade is exposed to
// them).
//
// A trade or an open position is listed only when it is affected. Being listed says
// that observations were missing in the way its flags describe, not that its result is
// wrong; not being listed does not say that its result is right, since a gap of which
// nothing is known is not listed, and a strategy's own inputs are not all known (see
// SignalKnown). An affected trade's observed result may differ on complete data.
type MissingObservations struct {
	// Gaps and MissingBars are the gaps closed by a traded bar (the first bar of an
	// instrument included) and their missing bars. TailGaps are the gaps after an
	// instrument's last traded bar, which close on nothing.
	Gaps        int `json:"gaps"`
	MissingBars int `json:"missing_bars"`
	TailGaps    int `json:"tail_gaps"`

	// TradesAffected is how many of Summary.Trades have a flag set (Trades lists them).
	// PendingAcrossGaps is how many entry orders were still waiting at the end after
	// resting across a gap. Orders cancelled or rejected while they rested are not
	// counted.
	TradesAffected    int `json:"trades_affected"`
	PendingAcrossGaps int `json:"pending_across_gaps"`

	// SignalKnown says whether the strategy reports that its signal spanned a gap
	// (EMAX does). When false, the Signal flags below are not claimed false, only unknown.
	SignalKnown bool `json:"signal_known"`

	Trades []TradeExposure    `json:"trades,omitempty"`
	Open   []PositionExposure `json:"open,omitempty"`

	// RealizedAffected is the observed realized P&L of the affected trades and
	// RealizedUnaffected that of the others; together they are Summary.Realized.
	RealizedAffected   num.Money `json:"realized_affected"`
	RealizedUnaffected num.Money `json:"realized_unaffected"`

	// DrawdownUnobserved is set when a position was open across a gap, or into a tail
	// gap. Summary.MaxDrawdown is measured on the observed frames only, with such a
	// position at its last observed mark, so it is not the drawdown of complete data:
	// it is not edited, and it may be smaller or larger than the true one.
	DrawdownUnobserved bool `json:"drawdown_unobserved"`
}

// TradeExposure is an affected closed trade. Entry, Holding, Exit and Signal are
// defined in ADR-090 section 11 ("Exposure of a trade"). MissingBars is the missing
// bars of the gaps counted in Entry and Holding.
type TradeExposure struct {
	Instrument  string    `json:"instrument"`
	Direction   string    `json:"direction"`
	EntryTime   time.Time `json:"entry_time"`
	ExitTime    time.Time `json:"exit_time"`
	Entry       bool      `json:"entry,omitempty"`
	Holding     bool      `json:"holding,omitempty"`
	Exit        bool      `json:"exit,omitempty"`
	Signal      bool      `json:"signal,omitempty"`
	MissingBars int       `json:"missing_bars"`
	PnL         num.Money `json:"pnl"` // observed, as in the trade
}

// PositionExposure is an affected position still open at the end. TailGap says that a
// gap follows the instrument's last traded bar, so the final mark is the last
// observed one and the position's later value is unknown.
type PositionExposure struct {
	Instrument  string    `json:"instrument"`
	Direction   string    `json:"direction"`
	EntryTime   time.Time `json:"entry_time"`
	Entry       bool      `json:"entry,omitempty"`
	Holding     bool      `json:"holding,omitempty"`
	Signal      bool      `json:"signal,omitempty"`
	TailGap     bool      `json:"tail_gap,omitempty"`
	MissingBars int       `json:"missing_bars"`
}

// exposed is the flags of one trade or position, from its instrument's gaps.
type exposed struct {
	entry, holding, exit bool
	bars                 int
}

// exposure is the instrument's closed gaps, in the order they closed, which is also
// the order of their availability.
func exposure(gaps []closedGap, decidedAt, entry, exit time.Time, closedTrade bool) exposed {
	var x exposed
	// Entry: gaps that became known after the decision, closed on or before the entry
	// bar. A gap known at the decision is not entry exposure.
	lo := len(gaps) // a decision time of zero is no decision of the trader's: no entry exposure
	if !decidedAt.IsZero() {
		lo = sort.Search(len(gaps), func(i int) bool { return gaps[i].availableAt.After(decidedAt) })
	}
	hi := sort.Search(len(gaps), func(i int) bool { return gaps[i].at.After(entry) })
	for i := lo; i < hi; i++ {
		x.entry = true
		x.bars += gaps[i].gap.Bars
	}
	// Holding: closed after the entry bar, up to and including the exit bar. An open
	// position's range runs to the end of the run.
	end := len(gaps)
	if closedTrade {
		end = sort.Search(len(gaps), func(i int) bool { return gaps[i].at.After(exit) })
	}
	for i := hi; i < end; i++ {
		x.holding = true
		x.bars += gaps[i].gap.Bars
		if closedTrade && gaps[i].at.Equal(exit) {
			x.exit = true
		}
	}
	return x
}

// missing builds the run's report of what it did not observe, or nil when there is no
// gap (the summary is then as before). It only reads: no fill, size or money changes.
func (tr *trader) missing(realized num.Money) (*MissingObservations, error) {
	if len(tr.closed) == 0 && len(tr.tail) == 0 {
		return nil, nil
	}
	act := tr.account
	byInstrument := make(map[string][]closedGap)
	m := &MissingObservations{TailGaps: len(tr.tail)}
	for _, c := range tr.closed {
		byInstrument[c.gap.Instrument] = append(byInstrument[c.gap.Instrument], c)
		m.Gaps++
		m.MissingBars += c.gap.Bars
	}
	tails := make(map[string]bool)
	for _, g := range tr.tail {
		tails[g.Instrument] = true
	}
	_, m.SignalKnown = tr.strategy.(*emaxEach)

	opens := make(map[string]*order) // the filled opens, by id
	for _, o := range tr.broker.completed {
		if o.action == open && o.accountID == act.id && o.state == stateFilled {
			opens[o.id] = o
		}
	}
	zero, err := zeroMoneyOf(act.currency)
	if err != nil {
		return nil, err
	}
	m.RealizedAffected, m.RealizedUnaffected = zero, zero
	for _, t := range act.trades {
		o := opens[t.openOrder]
		var decided time.Time
		var signal bool
		if o != nil {
			decided, signal = o.decidedAt, o.gapSignal && m.SignalKnown
		}
		x := exposure(byInstrument[t.instrument], decided, t.entryTime, t.exitTime, true)
		if !x.entry && !x.holding && !signal {
			if m.RealizedUnaffected, err = m.RealizedUnaffected.Add(t.pnl); err != nil {
				return nil, err
			}
			continue
		}
		if m.RealizedAffected, err = m.RealizedAffected.Add(t.pnl); err != nil {
			return nil, err
		}
		m.TradesAffected++
		m.DrawdownUnobserved = m.DrawdownUnobserved || x.holding
		m.Trades = append(m.Trades, TradeExposure{Instrument: t.instrument, Direction: t.direction.String(),
			EntryTime: t.entryTime, ExitTime: t.exitTime, Entry: x.entry, Holding: x.holding, Exit: x.exit,
			Signal: signal, MissingBars: x.bars, PnL: t.pnl})
	}
	for _, sym := range act.positionSymbols() {
		p := act.positions[sym]
		o := opens[p.openOrder]
		var decided time.Time
		var signal bool
		if o != nil {
			decided, signal = o.decidedAt, o.gapSignal && m.SignalKnown
		}
		x := exposure(byInstrument[p.instrument], decided, p.entryTime, time.Time{}, false)
		tail := tails[p.instrument]
		if !x.entry && !x.holding && !signal && !tail {
			continue
		}
		m.DrawdownUnobserved = m.DrawdownUnobserved || x.holding || tail
		m.Open = append(m.Open, PositionExposure{Instrument: p.instrument, Direction: p.direction.String(),
			EntryTime: p.entryTime, Entry: x.entry, Holding: x.holding, Signal: signal, TailGap: tail, MissingBars: x.bars})
	}
	for _, orders := range tr.broker.orders {
		for _, o := range orders {
			if o.accountID != act.id || o.action != open || o.decidedAt.IsZero() {
				continue
			}
			gaps := byInstrument[o.instrument]
			if i := sort.Search(len(gaps), func(i int) bool { return gaps[i].availableAt.After(o.decidedAt) }); i < len(gaps) {
				m.PendingAcrossGaps++
			}
		}
	}
	return m, nil
}

// write adds the report's lines to the summary text: three, and only for a run that has
// a MissingObservations.
func (m *MissingObservations) write(b *strings.Builder, trades int, strategy string) error {
	affected, err := floorCents(m.RealizedAffected)
	if err != nil {
		return err
	}
	unaffected, err := floorCents(m.RealizedUnaffected)
	if err != nil {
		return err
	}
	var entry, holding, exit, signal int
	for _, t := range m.Trades {
		entry, holding, exit, signal = entry+b2i(t.Entry), holding+b2i(t.Holding), exit+b2i(t.Exit), signal+b2i(t.Signal)
	}
	fmt.Fprintf(b, "  missing: %d gaps, %d bars; %d gaps after the last bar; trades affected %d of %d (entry %d, holding %d, exit %d, signal %d); open affected %d; entries pending across a gap %d\n",
		m.Gaps, m.MissingBars, m.TailGaps, m.TradesAffected, trades, entry, holding, exit, signal, len(m.Open), m.PendingAcrossGaps)
	if !m.SignalKnown {
		fmt.Fprintf(b, "  signal: not known for strategy %s; no trade is reported as clean on it\n", strategy)
	}
	fmt.Fprintf(b, "  realized: affected %s, not affected %s (observed; not checked against complete data)\n",
		formatCents(affected), formatCents(unaffected))
	b.WriteString("  unobserved: stops, targets, margin and equity inside missing bars were not observed")
	if m.DrawdownUnobserved {
		b.WriteString("; max drawdown covers observed frames only and can differ from the true one")
	}
	b.WriteString("\n")
	return nil
}

func b2i(v bool) int {
	if v {
		return 1
	}
	return 0
}
