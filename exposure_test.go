package trader

import (
	"bytes"
	"context"
	"encoding/json"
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

// A gap that closes on the bar a trade enters on, decided before the gap was known, is
// entry exposure; the trade then closes after the gap with nothing else.
func TestExposure_AGapClosedOnTheEntryBarIsEntryExposure(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 2, 5, 6, 7), holeBetween("EURUSD", 3, 5))
	// decided on the bar at hour 2 (known at 3), filled at the open of the bar at 5, which
	// closes the gap; closed on the bar at 6 and filled at 7.
	_, m := runExposure(t, map[int][]*order{2: {openLong("EURUSD")}, 6: {closeIt("EURUSD")}}, eur)

	entry, holding, exit := flags(t, m)
	assert.True(t, entry)
	assert.False(t, holding)
	assert.False(t, exit)
	assert.Equal(t, 2, m.Trades[0].MissingBars)
	assert.Equal(t, 1, m.TradesAffected)
	assert.False(t, m.DrawdownUnobserved, "the position was not open across the gap")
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
	assert.Equal(t, 0, m.Gaps)
	assert.Equal(t, 1, m.TailGaps)
	require.Len(t, m.Open, 1)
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

// A gap that closes on the bar a position is opened and closed on, decided before the
// gap was known: entry exposure only. The position was not open across the gap.
func TestExposure_OpenedAndClosedOnOneBar(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 5, 6), holeBetween("EURUSD", 2, 5))
	// The bar at 5 trades through the stop at 0.99000 the entry fills just above.
	eur.Bars[2].Mid.Low = px(98000)
	_, m := runExposure(t, map[int][]*order{1: {openLong("EURUSD")}}, eur)

	entry, holding, exit := flags(t, m)
	assert.True(t, entry)
	assert.False(t, holding)
	assert.False(t, exit)
}

// An entry order that rested across a gap and was still waiting at the end is counted.
func TestExposure_PendingAcrossAGap(t *testing.T) {
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4))
	limit := openLong("EURUSD")
	limit.orderType, limit.price, limit.stopLoss = limitOrder, px(95000), px(94000)
	_, m := runExposure(t, map[int][]*order{0: {limit}}, eur)

	require.NotNil(t, m)
	assert.Equal(t, 1, m.PendingAcrossGaps)

	late := openLong("EURUSD")
	late.orderType, late.price, late.stopLoss = limitOrder, px(95000), px(94000)
	_, m = runExposure(t, map[int][]*order{4: {late}}, gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)))
	assert.Equal(t, 0, m.PendingAcrossGaps, "decided after the gap was known")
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

// A gap closed in the warm-up is not counted, and exposes no trade.
func TestExposure_AWarmupGapIsNotCounted(t *testing.T) {
	captureLogs(t)
	eur := gapped(hSeries("EURUSD", 0, 1, 4, 5, 6, 7), holeBetween("EURUSD", 2, 4))
	res, err := RunSeries(context.Background(), "x", hour(5), eur)
	require.NoError(t, err)
	assert.Nil(t, res.Summary().Missing)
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
	eur := withHole(wave("EURUSD", 1, upThenDown...), 4, 6)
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
	assert.Contains(t, out.String(), "  missing: 1 gaps, 2 bars;")
	assert.Contains(t, out.String(), "  realized: affected ")
	assert.Contains(t, out.String(), "  unobserved: stops, targets, margin and equity inside missing bars were not observed")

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
		[4]int64{110200, 110300, 110100, 110250}), 1, 3)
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
	assert.True(t, m.Open[0].Entry, "the engine's own exposure is known for any strategy")
	var out bytes.Buffer
	require.NoError(t, res.Write(&out))
	assert.Contains(t, out.String(), "signal: not known for strategy remote")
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
