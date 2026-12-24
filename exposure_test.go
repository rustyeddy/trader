package trader

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	remotestrat "github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scripted places the orders of its plan on the bar that opens at the given hour. The
// bars are flat at 1.00000, so a market open fills at 1.00000 on the next bar.
type scripted struct{ plan map[int][]*order }

func (s *scripted) name() string { return "scripted" }
func (s *scripted) init() error  { return nil }
func (s *scripted) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	h := int(bars[0].Time.Sub(hour(0)) / time.Hour)
	out := s.plan[h]
	for _, o := range out {
		o.Time = bars[0].Time
	}
	delete(s.plan, h)
	return out, nil
}

func openLong(instrument string) *order {
	return &order{instrument: instrument, direction: long, action: open, orderType: marketOrder,
		price: px(100000), stopLoss: px(99000)}
}

func closeIt(instrument string) *order {
	return &order{instrument: instrument, action: close, orderType: marketOrder, price: px(100000)}
}

// runExposure runs the plan over the series and returns the trader and what it reports.
func runExposure(t *testing.T, plan map[int][]*order, series ...marketdata.Series) (*trader, *MissingObservations) {
	t.Helper()
	captureLogs(t)
	tr, _ := pairTrader(usd(100000), &scripted{plan: plan})
	require.NoError(t, (&backtest{}).runSeries(context.Background(), tr, series...))
	res, err := newResult("x", 0, tr)
	require.NoError(t, err)
	return tr, res.missing
}

// flags is the flags of the one affected trade a run reports.
func flags(t *testing.T, m *MissingObservations) (entry, holding, exit bool) {
	t.Helper()
	require.NotNil(t, m)
	require.Len(t, m.Trades, 1)
	x := m.Trades[0]
	return x.Entry, x.Holding, x.Exit
}

// The entry flag is the owner's test: the order was decided before the gap's End and the gap
// closed on or before the entry bar. The entry rule (#849) cancels such an entry, so the
// engine no longer produces one; the flag is kept as a check, and tested on the record.
func TestExposure_EntryIsDecidedBeforeTheGapsEndAndClosedOnOrBeforeTheEntryBar(t *testing.T) {
	gapAt := func(startH, endH, closeH int) closedGap {
		return closedGap{gap: holeBetween("EURUSD", startH, endH), at: hour(closeH)}
	}
	gaps := []closedGap{gapAt(2, 4, 6)} // a hole [h2,h4), closed by the bar at h6
	for _, tc := range []struct {
		name    string
		decided time.Time
		entry   time.Time
		want    bool
	}{
		{"decided before End", hour(3), hour(6), true},
		{"decided one minute before End", hour(4).Add(-time.Minute), hour(6), true},
		{"decided exactly at End", hour(4), hour(6), false},
		{"decided after End", hour(5), hour(6), false},
		{"closed after the entry bar", hour(3), hour(5), false},
		{"entry on the closing bar", hour(3), hour(6), true},
		{"no decision time", time.Time{}, hour(6), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := exposure(gaps, tc.decided, tc.entry, hour(9), true)
			assert.Equal(t, tc.want, x.entry)
		})
	}
}

// A gap the strategy had been told of when it decided is not entry exposure, and a gap
// closed on or before the entry bar is not holding.
func TestExposure_AGapKnownAtTheDecisionIsNotEntryExposure(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6, 7), holeBetween("EURUSD", 3, 5))
	// decided on the bar at 5, in the frame that tells of the gap; filled on the bar at 6.
	_, m := runExposure(t, map[int][]*order{5: {openLong("EURUSD")}, 6: {closeIt("EURUSD")}}, eur)

	require.NotNil(t, m)
	assert.Equal(t, 1, m.Gaps)
	assert.Empty(t, m.Trades)
	assert.Equal(t, 0, m.TradesAffected)
}

// A position open across a gap is holding exposure; closing on the bar after the gap's
// closing bar is not exit exposure.
func TestExposure_AGapInsideAPositionIsHoldingExposure(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6, 7), holeBetween("EURUSD", 3, 5))
	// opened at 1 (decided 0), closed at 7 (decided on the bar at 6).
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 6: {closeIt("EURUSD")}}, eur)

	entry, holding, exit := flags(t, m)
	assert.False(t, entry)
	assert.True(t, holding)
	assert.False(t, exit, "the exit is on a later bar than the one that closed the gap")
	assert.True(t, m.DrawdownUnobserved)
}

// An exit that fills at the open of the bar that closes the gap is exit exposure, and
// holding too.
func TestExposure_AnExitOnTheClosingBarIsExitAndHoldingExposure(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6), holeBetween("EURUSD", 3, 5))
	// decided on the bar at 2, whose next bar is the one at 5.
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 2: {closeIt("EURUSD")}}, eur)

	entry, holding, exit := flags(t, m)
	assert.False(t, entry)
	assert.True(t, holding)
	assert.True(t, exit)
}

// A gap that closes after the trade's exit bar is no exposure of that trade.
func TestExposure_AGapAfterTheExitBarIsNoExposure(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 3, 6, 7), holeBetween("EURUSD", 4, 6))
	// opened at 1, closed at 3 (decided on the bar at 2); the gap closes at 6.
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 2: {closeIt("EURUSD")}}, eur)

	require.NotNil(t, m)
	assert.Empty(t, m.Trades)
	assert.Equal(t, 1, m.Gaps)
	assert.False(t, m.DrawdownUnobserved)
}

// One bar before the exit bar: a gap that closes on the bar before the exit bar is holding,
// not exit.
func TestExposure_AGapOneBarBeforeTheExitBarIsHoldingNotExit(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5, 6), holeBetween("EURUSD", 2, 4))
	// opened at 1, closed at 5 (decided on the bar at 4); the gap closes at 4.
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 4: {closeIt("EURUSD")}}, eur)

	entry, holding, exit := flags(t, m)
	assert.False(t, entry)
	assert.True(t, holding)
	assert.False(t, exit)
}

// Several gaps on one trade add their missing bars; each is counted once.
func TestExposure_SeveralGapsOnOneTrade(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5, 8, 9),
		holeBetween("EURUSD", 2, 4), holeBetween("EURUSD", 6, 8))
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 8: {closeIt("EURUSD")}}, eur)

	require.NotNil(t, m)
	require.Len(t, m.Trades, 1)
	assert.Equal(t, 4, m.Trades[0].MissingBars)
	assert.Equal(t, 2, m.Gaps)
	assert.Equal(t, 4, m.MissingBars)
	assert.True(t, m.Trades[0].Holding)
}

// A gap of another instrument exposes nothing, and a closure or weekend has no gap:
// without one a run reports nothing.
func TestExposure_OnlyTheInstrumentsOwnGapsCount(t *testing.T) {
	eur := hSeries("EURUSD", 0, 1, 2, 3, 4, 5)
	gbp := gapped(hSeries("GBPUSD", 0, 1, 4, 5), holeBetween("GBPUSD", 2, 4))
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 4: {closeIt("EURUSD")}}, eur, gbp)

	require.NotNil(t, m)
	assert.Equal(t, 1, m.Gaps)
	assert.Empty(t, m.Trades, "J's gap while I is held does not expose I")
	assert.Equal(t, 0, m.TradesAffected)
	assert.False(t, m.DrawdownUnobserved)

	_, none := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 4: {closeIt("EURUSD")}}, hSeries("EURUSD", 0, 1, 2, 3, 4, 5))
	assert.Nil(t, none, "no gap: nothing is reported")
}

// A position open at the end is exposed to gaps closed since its entry, and to a tail
// gap, which closes on nothing and leaves the mark at the last observed close.
func TestExposure_AnOpenPositionAndATailGap(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 3),
		holeBetween("EURUSD", 4, 8)) // after the last bar
	tr, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}}, eur)

	require.NotNil(t, m)
	assert.Equal(t, 1, m.Gaps, "a tail gap is a gap of the run")
	assert.Equal(t, 4, m.MissingBars)
	assert.Equal(t, 1, m.TailGaps)
	assert.Equal(t, 0, m.WarmupGaps)
	require.Len(t, m.Open, 1)
	assert.Equal(t, 1, m.OpenAffected)
	assert.True(t, m.Open[0].TailGap)
	assert.False(t, m.Open[0].Holding)
	assert.True(t, m.DrawdownUnobserved)
	assert.Len(t, tr.account.positions, 1)

	// A tail gap with no open position leaves the trades alone.
	_, m = runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 1: {closeIt("EURUSD")}}, eur)
	require.NotNil(t, m)
	assert.Equal(t, 1, m.TailGaps)
	assert.Empty(t, m.Open)
	assert.False(t, m.DrawdownUnobserved)
}

func TestExposure_AnOpenPositionAcrossAGapIsHolding(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4))
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}}, eur)

	require.NotNil(t, m)
	require.Len(t, m.Open, 1)
	assert.True(t, m.Open[0].Holding)
	assert.False(t, m.Open[0].TailGap)
	assert.Equal(t, 2, m.Open[0].MissingBars)
	assert.True(t, m.DrawdownUnobserved)
}

// A reversal across a gap: the close fills on the closing bar (exit exposure of the first
// trade) and the open decided on that bar, after the gap is known, is not entry exposure.
func TestExposure_AReversalAcrossAGap(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6, 7), holeBetween("EURUSD", 3, 5))
	_, m := runExposure(t, map[int][]*order{
		0: {openLong("EURUSD")}, 2: {closeIt("EURUSD")}, 5: {openLong("EURUSD")}, 6: {closeIt("EURUSD")}}, eur)

	require.NotNil(t, m)
	require.Len(t, m.Trades, 1)
	assert.True(t, m.Trades[0].Exit)
	assert.True(t, m.Trades[0].Holding)
	assert.Equal(t, 1, m.TradesAffected)
}

// An entry decided before a gap is cancelled by the rule, so no trade or position is
// exposed to the gap by waiting, and the report counts the cancellation.
func TestExposure_AnEntryDecidedBeforeTheGapIsCancelledAndCounted(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 5, 6), holeBetween("EURUSD", 2, 5))
	_, m := runExposure(t, map[int][]*order{1: {openLong("EURUSD")}}, eur)

	require.NotNil(t, m)
	assert.Equal(t, GapRule, m.Rule)
	assert.Equal(t, 1, m.EntriesCancelled)
	assert.Empty(t, m.Trades)
	assert.Empty(t, m.Open)
	assert.Equal(t, 0, m.TradesAffected)
}

// An entry still waiting at the end counts when it was decided before the End of a gap
// after its instrument's last bar (no frame closes it, so the rule never cancelled it).
func TestExposure_AnEntryStillWaitingBeforeATailGapCounts(t *testing.T) {
	eur := func() marketdata.Series {
		return gapped(hSeries("EURUSD", 0, 1), holeBetween("EURUSD", 2, 4)) // a tail gap
	}
	gbp := hSeries("GBPUSD", 0, 1, 2, 3, 4, 5)
	resting := func() *order {
		o := restingLong("EURUSD")
		o.price, o.stopLoss = px(95000), px(94000) // never reached
		return o
	}
	for at, want := range map[int]int{0: 1, 2: 1, 3: 0, 4: 0} { // decided at h1, h3, h4, h5
		_, m := runExposure(t, map[int][]*order{at: {resting()}}, eur(), gbp)
		require.NotNil(t, m)
		assert.Equal(t, want, m.PendingAcrossGaps, "decided on the bar at h%d", at)
		assert.Equal(t, 1, m.TailGaps)
		assert.Equal(t, 0, m.EntriesCancelled)
	}
}

// An unexplained gap the run allowed is exposure like a known hole.
func TestExposure_AnAllowedUnexplainedGapIsExposureToo(t *testing.T) {
	g := holeBetween("EURUSD", 2, 4)
	g.Kind = marketdata.GapUnexplained
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5), g)
	_, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 1: {closeIt("EURUSD")}}, eur)

	_, holding, exit := flags(t, m)
	assert.True(t, holding)
	assert.True(t, exit)
}

// A gap closed in the warm-up is in the report, counted as the warm-up's, and exposes no
// trade by waiting or holding; a signal marked by it is reported.
func TestExposure_AWarmupGapIsReportedAndItsSignalToo(t *testing.T) {
	captureLogs(t)
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5, 6, 7), holeBetween("EURUSD", 2, 4))
	res, err := RunSeries(context.Background(), "x", hour(5), eur)
	require.NoError(t, err)
	m := res.Summary().Missing
	require.NotNil(t, m, "the run lists a gap")
	assert.Equal(t, 1, m.Gaps)
	assert.Equal(t, 2, m.MissingBars)
	assert.Equal(t, 1, m.WarmupGaps)
	assert.Equal(t, 0, m.TailGaps)
	assert.Empty(t, m.Trades)

	// The first trade of upThenDown without h1: its EMAs span the hole when EMAX decides,
	// whether or not any live bar closes a gap (no tail gap is needed to report it).
	res, err = RunSeries(context.Background(), "x", hour(4), withHole(wave("EURUSD", 1, upThenDown...), 1, 2))
	require.NoError(t, err)
	m = res.Summary().Missing
	require.NotNil(t, m)
	assert.Equal(t, 1, m.WarmupGaps)
	require.NotEmpty(t, m.Trades)
	assert.True(t, m.Trades[0].Signal, "a warm-up hole marked the signal")
	assert.False(t, m.Trades[0].Entry)
	assert.False(t, m.Trades[0].Holding)
}

// The observed numbers are never edited: a run's summary with the gap listed is the
// summary of the run without it, apart from the new object, and the object's own
// P&L split adds up to the realized.
func TestExposure_NeverEditsTheObservedNumbersAndSplitsRealized(t *testing.T) {
	captureLogs(t)
	run := func(gaps bool) Summary {
		eur := withHole(wave("EURUSD", 1, upThenDown...), 4, 6)
		if !gaps {
			eur.Gaps = nil
		}
		res, err := RunSeries(context.Background(), "x", time.Time{}, eur)
		require.NoError(t, err)
		return res.Summary()
	}
	plain, with := run(false), run(true)

	require.NotNil(t, with.Missing)
	assert.Nil(t, plain.Missing)
	m := with.Missing
	with.Missing = nil
	assert.Equal(t, plain, with)
	sum, err := m.RealizedAffected.Add(m.RealizedUnaffected)
	require.NoError(t, err)
	eq, err := sum.Cmp(with.Realized)
	require.NoError(t, err)
	assert.Equal(t, 0, eq)
}

// The summary round-trips as JSON and prints its lines; without a gap neither has them.
func TestExposure_JSONAndText(t *testing.T) {
	captureLogs(t)
	eur := withHole(wave("EURUSD", 1, upThenDown...), 6, 8)
	res, err := RunSeries(context.Background(), "x", time.Time{}, eur)
	require.NoError(t, err)

	b, err := json.Marshal(res.Summary())
	require.NoError(t, err)
	var back Summary
	require.NoError(t, json.Unmarshal(b, &back))
	require.NotNil(t, back.Missing)
	assert.Equal(t, res.Summary().Missing, back.Missing)
	assert.Contains(t, string(b), `"missing":{"gaps":`)

	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), "  missing: gaps: 1; missing bars: 2\n")
	assert.Contains(t, out.String(), "  trades with known exposure: 1 of 1 (holding 1)\n")
	assert.Contains(t, out.String(), "  open positions with known exposure: 1\n")
	assert.Contains(t, out.String(), "no known exposure $0.00\n")
	assert.Contains(t, out.String(), "  max drawdown uses recorded account values; positions may be valued at their last observed close, and losses during missing bars are unknown\n")

	plain := wave("EURUSD", 1, upThenDown...)
	res, err = RunSeries(context.Background(), "x", time.Time{}, plain)
	require.NoError(t, err)
	b, err = json.Marshal(res.Summary())
	require.NoError(t, err)
	assert.NotContains(t, string(b), "missing")
	out.Reset()
	require.NoError(t, res.Write(&out))
	assert.NotContains(t, out.String(), "missing")
}

// EMAX marks an entry when an EMA it used spanned a gap at the decision, and the trade
// carries it: a hole just before the crossover is signal exposure with no gap inside the
// trade; a hole that closes after the decision is holding exposure with no signal.
func TestExposure_EMAXCarriesTheSignalFlagToTheTrade(t *testing.T) {
	captureLogs(t)
	run := func(from, to int) *MissingObservations {
		res, err := RunSeries(context.Background(), "x", hour(0), withHole(wave("EURUSD", 1, upThenDown...), from, to))
		require.NoError(t, err)
		return res.Summary().Missing
	}

	before := run(3, 5)
	require.NotNil(t, before)
	assert.True(t, before.SignalKnown)
	require.NotEmpty(t, before.Trades)
	assert.True(t, before.Trades[0].Signal, "the EMAs spanned the hole when EMAX entered")
	assert.False(t, before.Trades[0].Holding)
	assert.False(t, before.Trades[0].Entry)

	inside := run(6, 8)
	require.NotNil(t, inside)
	require.NotEmpty(t, inside.Trades)
	assert.False(t, inside.Trades[0].Signal)
	assert.True(t, inside.Trades[0].Holding)
}

// A remote strategy is not claimed clean on its signal: the report says the signal is not
// known, and no trade is marked on it.
func TestExposure_ARemoteRunDoesNotClaimTheSignal(t *testing.T) {
	captureLogs(t)
	bars := withHole(stopBars([4]int64{110000, 110100, 109900, 110000}, [4]int64{110000, 110100, 109900, 110050},
		[4]int64{110050, 110200, 110000, 110100}, [4]int64{110000, 110300, 110000, 110200},
		[4]int64{110200, 110300, 110100, 110250}), 2, 4)
	w := startWorker(t, stopScript(map[int][]remotestrat.Order{1: {{Instrument: "EURUSD", Action: "open",
		Direction: "long", Price: px(110000), StopLoss: px(109000)}}}))
	res, err := RunSeriesWith(context.Background(), RunOptions{Remote: w.client()}, "r", time.Time{}, bars)
	w.finish()
	require.NoError(t, err)

	m := res.Summary().Missing
	require.NotNil(t, m)
	assert.False(t, m.SignalKnown)
	assert.Equal(t, 1, m.Gaps)
	for _, x := range m.Trades {
		assert.False(t, x.Signal)
	}
	require.Len(t, m.Open, 1)
	assert.True(t, m.Open[0].Holding, "the engine's own exposure is known for any strategy")
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), "signal unknown")
	assert.NotContains(t, out.String(), "signal 0")
}

// A closing frame the broker refuses records nothing: the run fails and no gap of it is
// kept. A gap before an instrument's first traded bar is recorded, like any other.
func TestExposure_ARefusedFrameRecordsNoGapAndAHeadGapIsRecorded(t *testing.T) {
	captureLogs(t)
	eur := gapped(hSeries("EURUSD", 0, 1, 6), holeBetween("EURUSD", 2, 6))
	eur.Bars[2].AvailableAt = hour(9)
	gbp := hSeries("GBPUSD", 0, 1, 6)
	gbp.Bars[2].AvailableAt = hour(9)
	gbp.Bars[2].Time = hour(6).Add(time.Minute) // a frame with mixed opening times
	tr, _ := pairTrader(usd(1000), &scripted{})
	require.Error(t, (&backtest{}).runSeries(context.Background(), tr, eur, gbp))
	assert.Empty(t, tr.closed)

	head := gapped(hSeries("EURUSD", 3, 4), holeBetween("EURUSD", 0, 3))
	tr, m := runExposure(t, nil, head)
	require.NotNil(t, m)
	assert.Equal(t, 1, m.Gaps, "the gap before the first bar is in the record")
	assert.Equal(t, hour(3), tr.closed[0].at)
}

func openShort(instrument string) *order {
	return &order{instrument: instrument, direction: short, action: open, orderType: marketOrder,
		price: px(100000), stopLoss: px(101000)}
}

// restingLong is a buy limit at the bars' price, which fills at the open of the next bar of
// its instrument.
func restingLong(instrument string) *order {
	o := openLong(instrument)
	o.orderType = limitOrder
	return o
}

// A reversal sent as a group across a gap: the close goes ahead and fills on the closing
// bar (exit and holding on the old trade), the opposite open, decided before the gap's End,
// is cancelled (#849): no new position.
func TestExposure_AnOppositeSideReversalAcrossAGapCancelsTheOpen(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6), holeBetween("EURUSD", 3, 5))
	tr, m := runExposure(t, map[int][]*order{0: {openLong("EURUSD")}, 2: {closeIt("EURUSD"), openShort("EURUSD")}}, eur)

	require.NotNil(t, m)
	require.Len(t, m.Trades, 1)
	assert.Equal(t, "long", m.Trades[0].Direction)
	assert.True(t, m.Trades[0].Exit)
	assert.True(t, m.Trades[0].Holding)
	assert.Empty(t, m.Open)
	assert.Equal(t, 1, m.EntriesCancelled)
	assert.Empty(t, tr.account.positions)
}

// The report's text for one gap, for several, and for a run without exposure or a strategy
// that cannot say its signal.
func TestExposure_TextForOneAndManyGaps(t *testing.T) {
	write := func(m *MissingObservations, trades int) string {
		var b strings.Builder
		require.NoError(t, m.write(&b, trades))
		return b.String()
	}
	zero := usd(0)
	one := &MissingObservations{Gaps: 1, MissingBars: 2, SignalKnown: true, RealizedAffected: zero, RealizedUnaffected: zero}
	assert.Equal(t, "  missing: gaps: 1; missing bars: 2\n"+
		"  trades with known exposure: none of 3\n"+
		"  realized (observed, each amount floored to cents on its own): with known exposure $0.00; no known exposure $0.00\n",
		write(one, 3))

	many := &MissingObservations{Gaps: 5, MissingBars: 9, WarmupGaps: 1, TailGaps: 2, TradesAffected: 2, OpenAffected: 1,
		Rule: GapRule, EntriesCancelled: 2, PendingAcrossGaps: 3, SignalKnown: true, DrawdownUnobserved: true,
		Trades:           []TradeExposure{{Entry: true, Holding: true, Exit: true}, {Holding: true, Signal: true}},
		RealizedAffected: usd(-5), RealizedUnaffected: usd(7)}
	assert.Equal(t, "  missing: gaps: 5; missing bars: 9; closed in the warm-up: 1; after the last bar: 2\n"+
		"  trades with known exposure: 2 of 14 (entry 1, holding 2, exit 1 (on the first bar after the gap), signal 1)\n"+
		"  entries cancelled across gaps (rule entries-not-across-gaps-v1): 2\n"+
		"  open positions with known exposure: 1; entries still waiting that waited through a gap: 3\n"+
		"  realized (observed, each amount floored to cents on its own): with known exposure -$5.00; no known exposure $7.00\n"+
		"  max drawdown uses recorded account values; positions may be valued at their last observed close, and losses during missing bars are unknown\n",
		write(many, 14))

	unknown := &MissingObservations{Gaps: 1, MissingBars: 1, RealizedAffected: zero, RealizedUnaffected: zero}
	assert.Contains(t, write(unknown, 0), "trades with known exposure: 0 of 0 (signal unknown)\n")
}

// An allowed unexplained gap cancels an entry decided before its End, as a known hole does,
// with its own kind in the reason; the run counts it.
func TestExposure_AnAllowedUnexplainedGapCancelsAnEntryDecidedBeforeItsEnd(t *testing.T) {
	g := holeBetween("EURUSD", 2, 4)
	g.Kind = marketdata.GapUnexplained
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5), g)
	tr, m := runExposure(t, map[int][]*order{1: {openLong("EURUSD")}}, eur)

	assert.Empty(t, tr.account.positions, "the entry did not fill across the gap")
	assert.Equal(t, 1, m.EntriesCancelled)
	var reasons []string
	for _, o := range tr.broker.completed {
		reasons = append(reasons, o.history[len(o.history)-1].reason)
	}
	assert.Equal(t, []string{fmt.Sprintf("across a unexplained gap: 2 bars missing from %s to %s",
		g.Start.UTC().Format(time.RFC3339), g.End.UTC().Format(time.RFC3339))}, reasons)
}

// A run that lists a gap prints the rule and the count of entries it cancelled, zero too; a
// run that lists none prints no such line.
func TestExposure_TextNamesTheRuleWithAZeroCount(t *testing.T) {
	var b strings.Builder
	m := &MissingObservations{Gaps: 1, MissingBars: 2, Rule: GapRule, SignalKnown: true, RealizedAffected: usd(0), RealizedUnaffected: usd(0)}
	require.NoError(t, m.write(&b, 3))
	assert.Contains(t, b.String(), "  entries cancelled across gaps (rule entries-not-across-gaps-v1): 0\n")

	captureLogs(t)
	res, err := RunSeries(context.Background(), "x", time.Time{}, hSeries("EURUSD", 0, 1, 2, 3))
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.NotContains(t, out.String(), "entries cancelled")
	assert.Nil(t, res.Summary().Missing)
}

// A remote strategy with a limit waiting across an allowed unexplained gap sees exactly one
// Cancelled event for it, with its ref and the reason that names both endpoints of the gap, in
// the group of the first bar after the gap and before it decides from that group (the
// worker's answer to that group is the first thing it could do about it).
func TestExposure_ARemoteStrategySeesOneCancelledWithItsRefForAnEntryAcrossAnUnexplainedGap(t *testing.T) {
	captureLogs(t)
	bars := withHole(stopBars([4]int64{110000, 110100, 109900, 110000}, [4]int64{110000, 110100, 109900, 110050},
		[4]int64{110050, 110200, 110000, 110100}, [4]int64{110000, 110300, 110000, 110200},
		[4]int64{110200, 110300, 110100, 110250}), 2, 4)
	bars.Gaps[0].Kind = marketdata.GapUnexplained
	g := bars.Gaps[0]
	w := startWorker(t, stopScript(map[int][]remotestrat.Order{1: {{Instrument: "EURUSD", Action: "open",
		Direction: "long", Type: "limit", Price: px(109000), StopLoss: px(108000), Ref: "resting-1"}}}))

	res, err := RunSeriesWith(context.Background(), RunOptions{Remote: w.client()}, "r", time.Time{}, bars)
	w.finish()
	require.NoError(t, err)

	var seen []remotestrat.Event
	group := -1
	for i, evs := range w.events {
		for _, ev := range evs {
			if ev.Kind == remotestrat.Cancelled {
				seen = append(seen, ev)
				group = i
			}
		}
	}
	require.Len(t, seen, 1, "exactly one Cancelled")
	assert.Equal(t, 2, group, "delivered with the first group after the gap (the third), before the worker decides on it")
	assert.Equal(t, "resting-1", seen[0].Ref)
	assert.Equal(t, fmt.Sprintf("across a unexplained gap: 2 bars missing from %s to %s",
		g.Start.UTC().Format(time.RFC3339), g.End.UTC().Format(time.RFC3339)), seen[0].Reason)
	assert.Equal(t, 1, res.Summary().Missing.EntriesCancelled)
	assert.Equal(t, 0, res.Summary().Trades)
}
