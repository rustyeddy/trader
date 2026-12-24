package trader

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// closedGap is a gap the replay attached to the bar of a traded frame that closed it:
// the engine's own record (frame.gaps), with that bar's opening time (#843).
type closedGap struct {
	gap marketdata.Gap
	at  time.Time // the opening time of the closing bar
}

// noteClosed records the gaps the frame's bars close. It runs once the broker has
// accepted the frame, so a refused frame records nothing. Gaps closed by a warm-up bar are
// not in a frame the trader sees and are only counted (gapCounts): no order is decided
// before them. A run without gaps pays one length check per frame.
func (tr *trader) noteClosed(f frame) {
	for _, g := range f.gaps {
		for _, b := range f.bars {
			if b.Instrument == g.Instrument {
				tr.closed = append(tr.closed, closedGap{gap: g, at: b.Time})
				break
			}
		}
	}
}

// MissingObservations is what a run knew it did not observe, beside the observed
// results it never edits (#843, ADR-090 section 11). It is in a Summary when any series
// of the run lists a gap, one in the warm-up included, so it agrees with the run's
// warnings, and absent otherwise: a run with no gap anywhere has the summary, text and
// run.json it always had.
//
// A trade or position is listed (Trades, Open) only when a flag is set. Being listed
// says that observations were missing in the way its flags describe, not that its result
// is wrong; not being listed says only that no gap of its instrument fell where the flags
// look, not that its result is right. An affected trade's observed result may differ on
// complete data. All times are the opening times of bars.
type MissingObservations struct {
	// Gaps and MissingBars count every gap the run's series list, the warm-up's and the
	// tails' too, and their missing bars. WarmupGaps (a warm-up bar closed it) and
	// TailGaps (it follows its instrument's last bar, so no bar closes it) are subsets
	// of Gaps.
	Gaps        int `json:"gaps"`
	MissingBars int `json:"missing_bars"`
	WarmupGaps  int `json:"warmup_gaps"`
	TailGaps    int `json:"tail_gaps"`

	// Rule names the rule applied to entries waiting across these gaps (GapRule), and
	// EntriesCancelled is how many entries it cancelled in the run. A run that lists a
	// gap always has the rule applied; one with no gap has no MissingObservations and
	// the rule had nothing to do.
	Rule             string `json:"rule"`
	EntriesCancelled int    `json:"entries_cancelled"`

	// TradesAffected and OpenAffected are how many closed trades and open positions
	// have a flag set. Trades and Open list them, and a copy that was cut short (the
	// strategy protocol's result message) has fewer rows than these counts.
	TradesAffected int `json:"trades_affected"`
	OpenAffected   int `json:"open_affected"`

	// PendingAcrossGaps is how many entry orders were still waiting at the end that
	// were decided before the End of a gap of their instrument. Under the gap rule
	// (GapRule) a gap closed by a bar cancels such an entry in the frame of that bar, so
	// only a gap after the instrument's last bar, which no frame closes, can leave one
	// waiting. Orders cancelled or rejected while they waited are not counted here;
	// EntriesCancelled counts the ones the rule cancelled.
	PendingAcrossGaps int `json:"pending_across_gaps"`

	// SignalKnown says whether the strategy reports that its signal spanned a gap (the
	// built-in EMAX does). When false the Signal flags are unknown, not false.
	SignalKnown bool `json:"signal_known"`

	Trades []TradeExposure    `json:"trades,omitempty"`
	Open   []PositionExposure `json:"open,omitempty"`

	// RealizedAffected is the observed realized P&L of the listed trades and
	// RealizedUnaffected that of the others; together they are Summary.Realized, exactly.
	RealizedAffected   num.Money `json:"realized_affected"`
	RealizedUnaffected num.Money `json:"realized_unaffected"`

	// DrawdownUnobserved is set when a position was open across a gap, or into a gap
	// after its instrument's last bar. Summary.MaxDrawdown, which is never edited, is
	// computed from the recorded account values, in which such a position may be valued
	// at its last observed close, and what the account lost during missing bars is
	// unknown. It is not set for entry or signal exposure alone, or for a gap of an
	// instrument not held. False does not say the figure equals one from complete data.
	DrawdownUnobserved bool `json:"drawdown_unobserved"`
}

// TradeExposure is an affected closed trade. A gap is of the trade's instrument. Its
// closing bar is the first bar of the instrument, at or after the gap's End, that was
// traded.
//
//   - Entry: the open was decided before the gap's End (the order waited through it)
//     and the closing bar is at or before the entry bar. The gap rule (GapRule) cancels
//     such an entry in the frame that closes the gap, so a run under the rule has no
//     Entry flag; it stays as a check that no entry crossed a gap.
//   - Holding: the closing bar is after the entry bar and at or before the exit bar:
//     the position was open across the gap.
//   - Exit: the closing bar is the exit bar and after the entry bar: the trade closed
//     on the first bar after the gap; an intrabar stop or target or a closeout at the
//     bar's close can be later than its open, and none is shown to have been reached
//     inside the gap. It implies Holding.
//   - Signal: EMAX only; an EMA spanned a gap when it chose the side or when it sent the
//     order. Omitted (false) when the strategy cannot say (see SignalKnown).
//
// A trade opened and closed on the closing bar has only Entry for that gap. MissingBars is the
// missing bars of the gaps counted in Entry and Holding. EntryTime and ExitTime are the
// bars' opening times and PnL is the trade's observed realized P&L.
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
	PnL         num.Money `json:"pnl"`
}

// PositionExposure is an affected position still open at the end: Entry, Holding and
// Signal are as for TradeExposure, with Holding counting every gap closed after the
// entry bar. TailGap says that a gap follows the instrument's last bar, so the
// position's final mark is the last observed close and what it did after is unknown.
// MissingBars counts the gaps of Entry and Holding, not the tail's.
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

// waited is the index of the first gap an order decided at decidedAt waited through:
// the first whose End is after it. A decision at or after a gap's End is not before it.
func waited(gaps []closedGap, decidedAt time.Time) int {
	return sort.Search(len(gaps), func(i int) bool { return gaps[i].gap.End.After(decidedAt) })
}

// exposure classifies the instrument's gaps, in the order they closed (which is the
// order of their End), against a trade or position. exit is the exit bar and closed says
// the trade is closed.
func exposure(gaps []closedGap, decidedAt, entry, exit time.Time, closed bool) exposed {
	var x exposed
	// Entry: the order waited through the gap, and the gap closed on or before the entry
	// bar. A zero decision time is no decision of the trader's: no entry exposure.
	lo := len(gaps)
	if !decidedAt.IsZero() {
		lo = waited(gaps, decidedAt)
	}
	hi := sort.Search(len(gaps), func(i int) bool { return gaps[i].at.After(entry) })
	for i := lo; i < hi; i++ {
		x.entry = true
		x.bars += gaps[i].gap.Bars
	}
	// Holding: closed after the entry bar, up to and including the exit bar. An open
	// position's range runs to the end of the run.
	end := len(gaps)
	if closed {
		end = sort.Search(len(gaps), func(i int) bool { return gaps[i].at.After(exit) })
	}
	for i := hi; i < end; i++ {
		x.holding = true
		x.bars += gaps[i].gap.Bars
		if closed && gaps[i].at.Equal(exit) {
			x.exit = true
		}
	}
	return x
}

// missing builds the run's report of what it did not observe, or nil when no series of
// the run lists a gap (the summary is then as before). It only reads: no fill, size or
// money changes.
func (tr *trader) missing() (*MissingObservations, error) {
	if tr.counts.gaps == 0 {
		return nil, nil
	}
	act := tr.account
	byInstrument := make(map[string][]closedGap)
	for _, c := range tr.closed {
		byInstrument[c.gap.Instrument] = append(byInstrument[c.gap.Instrument], c)
	}
	tails := make(map[string][]marketdata.Gap)
	for _, g := range tr.tail {
		tails[g.Instrument] = append(tails[g.Instrument], g)
	}
	m := &MissingObservations{Gaps: tr.counts.gaps, MissingBars: tr.counts.bars,
		WarmupGaps: tr.counts.warmup, TailGaps: len(tr.tail),
		Rule: GapRule, EntriesCancelled: tr.broker.gapCancelled}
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
	// decision is when the open was decided and whether its signal spanned a gap.
	decision := func(id string) (time.Time, bool) {
		if o := opens[id]; o != nil {
			return o.decidedAt, o.gapSignal && m.SignalKnown
		}
		return time.Time{}, false
	}
	for _, t := range act.trades {
		decided, signal := decision(t.openOrder)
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
		decided, signal := decision(p.openOrder)
		x := exposure(byInstrument[p.instrument], decided, p.entryTime, time.Time{}, false)
		tail := len(tails[p.instrument]) > 0
		if !x.entry && !x.holding && !signal && !tail {
			continue
		}
		m.OpenAffected++
		m.DrawdownUnobserved = m.DrawdownUnobserved || x.holding || tail
		m.Open = append(m.Open, PositionExposure{Instrument: p.instrument, Direction: p.direction.String(),
			EntryTime: p.entryTime, Entry: x.entry, Holding: x.holding, Signal: signal, TailGap: tail, MissingBars: x.bars})
	}
	for _, orders := range tr.broker.orders {
		for _, o := range orders {
			if o.accountID != act.id || o.action != open || o.decidedAt.IsZero() {
				continue
			}
			through := waited(byInstrument[o.instrument], o.decidedAt) < len(byInstrument[o.instrument])
			for _, g := range tails[o.instrument] {
				through = through || g.End.After(o.decidedAt)
			}
			if through {
				m.PendingAcrossGaps++
			}
		}
	}
	return m, nil
}

// write adds the report's lines to the summary text, for a run that has a
// MissingObservations. Counts that are zero are left out where nothing is lost.
func (m *MissingObservations) write(b *strings.Builder, trades int) error {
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
	fmt.Fprintf(b, "  missing: gaps: %d; missing bars: %d", m.Gaps, m.MissingBars)
	if m.WarmupGaps > 0 {
		fmt.Fprintf(b, "; closed in the warm-up: %d", m.WarmupGaps)
	}
	if m.TailGaps > 0 {
		fmt.Fprintf(b, "; after the last bar: %d", m.TailGaps)
	}
	b.WriteString("\n")
	var parts []string
	for _, p := range []struct {
		name  string
		count int
		note  string
	}{{"entry", entry, ""}, {"holding", holding, ""}, {"exit", exit, " (on the first bar after the gap)"}, {"signal", signal, ""}} {
		if p.count > 0 {
			parts = append(parts, fmt.Sprintf("%s %d%s", p.name, p.count, p.note))
		}
	}
	if !m.SignalKnown {
		parts = append(parts, "signal unknown")
	}
	if len(parts) == 0 {
		fmt.Fprintf(b, "  trades with known exposure: none of %d\n", trades)
	} else {
		fmt.Fprintf(b, "  trades with known exposure: %d of %d (%s)\n", m.TradesAffected, trades, strings.Join(parts, ", "))
	}
	if m.EntriesCancelled > 0 {
		fmt.Fprintf(b, "  entries cancelled across gaps (rule %s): %d\n", m.Rule, m.EntriesCancelled)
	}
	var rest []string
	if m.OpenAffected > 0 {
		rest = append(rest, fmt.Sprintf("open positions with known exposure: %d", m.OpenAffected))
	}
	if m.PendingAcrossGaps > 0 {
		rest = append(rest, fmt.Sprintf("entries still waiting that waited through a gap: %d", m.PendingAcrossGaps))
	}
	if len(rest) > 0 {
		fmt.Fprintf(b, "  %s\n", strings.Join(rest, "; "))
	}
	fmt.Fprintf(b, "  realized (observed, each amount floored to cents on its own): with known exposure %s; no known exposure %s\n",
		formatCents(affected), formatCents(unaffected))
	if m.DrawdownUnobserved {
		b.WriteString("  max drawdown uses recorded account values; positions may be valued at their last observed close, and losses during missing bars are unknown\n")
	}
	return nil
}

func b2i(v bool) int {
	if v {
		return 1
	}
	return 0
}
