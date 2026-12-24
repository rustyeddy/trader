package trader

import (
	"context"
	"fmt"

	"github.com/rustyeddy/trader/indicators"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// strategy decides what to trade. It is called once per availability instant with
// every bar that became available then (the bars are fresh and in instrument
// order; an instrument with no bar at that instant is absent) and returns the
// orders it wants, in the order they should be submitted, or none, or an error,
// which stops the run before any order is used. It sees the
// whole group before any of its orders is submitted. A single-instrument run is
// the same call with a one-bar group. bars is only valid for the call.
type strategy interface {
	name() string
	init() error
	onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error)
}

// warmer is implemented by a strategy that can prefill its indicators. The bars
// it is given came before the first one the strategy trades: it learns from them
// (feeds its indicators) but takes no position and returns no order, so a run that
// starts at a date does not start its indicators cold. A strategy that does not
// implement it is simply not warmed. An error (a worker that cannot be reached, or
// answers a warm-up with an order) stops the run.
type warmer interface {
	warm(ctx context.Context, bars []marketdata.Bar) error
}

// gapAware is implemented by a strategy that wants to be told of known missing
// observations (#843). It is told of a gap in the frame of the first bar delivered
// after it (the closing bar): after the broker has processed that frame, and before the
// feedback and before the strategy sees the frame's bars, and never earlier. A frame the
// broker refuses tells it nothing. Nothing learns of a gap before it could be observed:
// a gap's Start, End and Bars follow from the bars already seen and the calendar, and
// the closing bar exists when the strategy is told, but its values are given only in
// onBars. Kind is a classification made afterwards from a reviewed list, not something
// known at replay time. A strategy is told only of a gap that follows a bar it was given:
// none before the first bar of an instrument it was given (the engine keeps those, for
// its own rules), and none after the last.
// During the warm-up the gaps of the warm-up bars are told before those bars are given
// to warm. A strategy that does not implement it is not told; the engine's own record
// of the gaps does not depend on it, and its entries are cancelled across a gap by the
// broker (GapRule) all the same. A remote strategy implements it and passes the gaps to
// its worker, if the worker asked for them.
//
// The gaps are borrowed: read-only, and valid only for the call. onGaps only updates
// the strategy's own state (as EMAX notes the gap on its indicators). It returns no
// order, and an order the strategy returned earlier is the engine's from then on, not to
// be changed. Orders come from onBars.
type gapAware interface {
	onGaps(gaps []marketdata.Gap)
}

// eachBar adapts a decision made one bar at a time: it asks decide about every bar
// of the group in order and returns the orders it gave, in that order. A decision
// that is only a bar-by-bar rule cannot fail, so the error is always nil.
func eachBar(ctx context.Context, bars []marketdata.Bar, decide func(context.Context, marketdata.Bar) *order) ([]*order, error) {
	var orders []*order
	for _, b := range bars {
		if o := decide(ctx, b); o != nil {
			orders = append(orders, o)
		}
	}
	return orders, nil
}

var (
	_ feedbacker = (*emax)(nil)
	_ feedbacker = (*emaxEach)(nil)
	_ gapAware   = (*emax)(nil)
	_ gapAware   = (*emaxEach)(nil)
)

// emax is the EMA crossover strategy: long while the short EMA is above the long
// one, short while it is below.
type emax struct {
	id    string
	short int
	long  int

	// stopPct is how far from the entry price the stop is placed, as a
	// fraction of that price. Every open order carries the stop it produces.
	stopPct num.Rate
	tick    num.Price // the instrument's price tick, from its Spec

	// signal state, not the actual position: the last entry signal consumed
	pos     direction // side it is in (noDirection: flat)
	pending direction // side to open on the next bar, after a flipping close
	// pendingSpan is whether an EMA spanned a gap when the crossover chose pending, kept
	// because the mark can expire by the bar the order is sent on. It is only recorded,
	// for the report.
	pendingSpan bool

	// exited is execution knowledge, kept apart from the signal: true once the
	// trader has reported that the position EMAX last opened is gone (an exit the
	// broker made, or the open refused), so there is nothing to close. It never
	// changes pos or pending, and the next open EMAX sends clears it.
	exited bool

	emaShort *indicators.EMA
	emaLong  *indicators.EMA
}

func (e *emax) name() string {
	return e.id
}

// warm feeds both EMAs with the bar and nothing else: no signal state changes and
// no order comes of it. The first bar after the warm-up then finds the EMAs seeded,
// so EMAX sees the trend as it already stands, as it does at the first bar of any
// run once its EMAs are ready.
func (e *emax) warm(_ context.Context, bars []marketdata.Bar) error {
	for _, b := range bars {
		emaOnBar(e.emaShort, b)
		emaOnBar(e.emaLong, b)
	}
	return nil
}

// onGaps tells both EMAs that observations are missing before the bar this frame
// delivers, which is the next one they are fed, in the warm-up or in the run. The EMAs
// keep running: the gap changes no value and no crossover, only what they report in
// Gaps. EMAX trades one instrument, so every gap told to it is its own.
//
// It also drops the second half of a flip that a gap falls inside (#849). The crossover
// chose the opposite side on the last bar before the gap and the close went out; the
// open would be sent on this frame's bar, after the gap, on a signal from before it. The
// engine's rule cancels entries that wait across a gap but does not see this one, which
// is not yet sent. EMAX treats the signal as used, as after a rejected open: it sends no
// open and stays flat until its next crossover, which can be the bar that closes the gap: a
// signal decided on that bar is a new one. A gap on the crossover bar itself is told
// before that bar, when nothing is pending, and changes nothing.
func (e *emax) onGaps(gaps []marketdata.Gap) {
	if len(gaps) == 0 {
		return
	}
	e.emaShort.NoteGap()
	e.emaLong.NoteGap()
	if e.pending != noDirection {
		e.pos, e.pending, e.exited = e.pending, noDirection, true
	}
}

// onBars is onBar for each bar of the group.
func (e *emax) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, e.onBar)
}

func (e *emax) init() error {
	if e.short <= 0 || e.long <= 0 {
		return fmt.Errorf("emax: windows must be > 0 (short=%d long=%d)", e.short, e.long)
	}
	if e.short >= e.long {
		return fmt.Errorf("emax: short window (%d) must be less than long window (%d)", e.short, e.long)
	}
	if e.stopPct.Sign() <= 0 || e.stopPct.Cmp(rateOne) >= 0 {
		return fmt.Errorf("emax: stop must be between 0%% and 100%% of price (stopPct=%s)", e.stopPct)
	}
	if e.tick.IsZero() {
		return fmt.Errorf("emax: no price tick")
	}
	var err error
	if e.emaShort, err = indicators.NewEMA(e.short); err != nil {
		return fmt.Errorf("emax: short window: %w", err)
	}
	if e.emaLong, err = indicators.NewEMA(e.long); err != nil {
		return fmt.Errorf("emax: long window: %w", err)
	}
	return nil
}

// onBar returns the order the strategy wants for this bar, or nil when there
// is nothing to do.
//
// The strategy signals long when the short EMA is above the long EMA and
// short when it is below. A flip is a close on the crossover bar followed by
// the opposite open on the next bar: an onBar returns one order, and there is
// no atomic reverse. An open that is rejected is not retried; the next order
// comes only from the next crossover. An entry whose stop falls outside the
// supported price range is skipped, with the same no-retry behavior; EMAX is
// then flat, so the next crossover sends no close.
//
// The signal state is the last entry signal consumed, not the position. A
// broker stop-out does not change it, so after one the strategy stays flat
// until the trend turns, and does not re-enter the same trend. When the trader
// has reported the position gone (see feedback), the crossover sends no close,
// since there is nothing to close; the opposite open still waits for the next
// bar, as after a close (#756; rule 11 in emax-validation.org).
func (e *emax) onBar(ctx context.Context, b marketdata.Bar) *order {
	// Feed both EMAs every bar so the long one warms up on the same data.
	s, sok := emaOnBar(e.emaShort, b)
	l, lok := emaOnBar(e.emaLong, b)
	if !sok || !lok {
		return nil
	}

	// Finish a flip: the close went out last bar, now open the other side.
	if e.pending != noDirection {
		d := e.pending
		e.pending = noDirection
		e.pos = d
		return e.opened(b, d, e.pendingSpan)
	}

	var trend direction
	switch {
	case s > l:
		trend = long
	case s < l:
		trend = short
	default:
		return nil // equal: no change
	}

	switch {
	case trend == e.pos:
		return nil
	case e.pos == noDirection:
		e.pos = trend
		return e.opened(b, trend, false)
	default:
		// in the opposite side: close now, open the new side next bar
		e.pos = noDirection
		e.pending = trend
		e.pendingSpan = e.spansGap()
		if e.exited {
			// The trader already reported the position gone: nothing to close.
			return nil
		}
		// close takes no direction: it acts on the existing position
		return &order{
			instrument: b.Instrument,
			price:      b.OHLC().Close,
			action:     close,
			orderType:  marketOrder,
			Time:       b.Time,
		}
	}
}

// feedback learns from the trader's events whether the position is gone. Only
// two kinds say so: an exit the broker made (stop loss, take profit, margin
// closeout) that filled, and EMAX's own open rejected or cancelled. EMAX's own
// close, a submitted order and anything else say nothing it needs.
func (e *emax) feedback(events []feedbackEvent) {
	for _, ev := range events {
		e.apply(ev)
	}
}

func (e *emax) apply(ev feedbackEvent) {
	o := ev.order
	switch ev.state {
	case stateFilled:
		if o.action == close && o.reason != reasonStrategy {
			e.exited = true
		}
	case stateRejected, stateCancelled:
		if o.action == open && o.reason == reasonStrategy {
			e.exited = true
		}
	}
}

// opened is openOrder, and what EMAX then knows about the position. EMAX only
// opens when it holds nothing on the instrument: on its first signal, or the bar
// after a flipping close, which the broker has filled (or rejected, for want of
// a position) before EMAX decides on that bar. So an open that goes out starts a
// new position the trader will report on, and a skipped open leaves the
// instrument flat, with nothing for the next crossover to close.
func (e *emax) opened(b marketdata.Bar, d direction, chosenSpan bool) *order {
	o := e.openOrder(b, d)
	if o != nil {
		// The signal spanned a gap if an EMA did when it chose the side (the crossover,
		// earlier than this bar for a flip) or does when the order is sent.
		o.gapSignal = o.gapSignal || chosenSpan
	}
	e.exited = o == nil
	return o
}

func (e *emax) openOrder(b marketdata.Bar, d direction) *order {
	stop, err := e.stopFor(b.OHLC().Close, d)
	if err != nil || stop.IsZero() || stop.Cmp(maxPrice) > 0 {
		return nil // skip the entry; clamping would change the configured risk
	}
	return &order{
		instrument: b.Instrument,
		price:      b.OHLC().Close,
		stopLoss:   stop,
		action:     open,
		orderType:  marketOrder,
		direction:  d,
		Time:       b.Time,
		// The signal rests on the EMAs as they stand at this decision.
		gapSignal: e.spansGap(),
	}
}

// spansGap is whether either EMA is marked as lying within the reach of a gap now.
func (e *emax) spansGap() bool {
	return e.emaShort.Gaps().Spans || e.emaLong.Gaps().Spans
}

// stopFor places the stop stopPct of the entry price away on the losing side:
// below a long, above a short. The distance rounds down to the price tick but
// is at least one tick. The entry is a bar's close, which can sit between two
// ticks (a mid of an odd spread); the stop is an order price, so it is then
// rounded to a whole tick away from the entry, a long's down and a short's up,
// which only widens it. A stop that would fall below zero is an error, and the
// entry is skipped.
//
// The product is rounded half-even at 1e-8 before the floor, so a product just
// below a tick boundary can land on it; the stop can be at most one tick wider
// than the exact floor (ADR-087). The distance is not a safety quantity: sizing
// uses the actual distance to the stop.
func (e *emax) stopFor(entry num.Price, d direction) (num.Price, error) {
	raw, err := entry.MulRate(e.stopPct)
	if err != nil {
		return num.Price{}, err
	}
	dist, err := raw.RoundDown(e.tick)
	if err != nil {
		return num.Price{}, err
	}
	if dist.IsZero() {
		dist = e.tick
	}
	if d == short {
		stop, err := entry.Add(dist)
		if err != nil {
			return num.Price{}, err
		}
		return stop.RoundUp(e.tick)
	}
	stop, err := entry.Sub(dist)
	if err != nil {
		return num.Price{}, err
	}
	return stop.RoundDown(e.tick)
}

// emaOnBar feeds an EMA the bar's close and returns its value, and false until it
// is seeded. A close is a price, so it is always finite and Update cannot refuse it.
func emaOnBar(e *indicators.EMA, b marketdata.Bar) (float64, bool) {
	if err := e.Update(b.OHLC().Close.Float64()); err != nil {
		panic("emax: " + err.Error())
	}
	return e.Value(), e.Ready()
}

// emaxEach trades EMAX on each of several instruments through one trader,
// with separate EMA and signal state per instrument: one emax for each, built
// from the same settings. A bar is handed to its instrument's emax alone, so
// it returns at most one order, and a frame may produce one per instrument.
// Bars of instruments it was not given are not traded.
type emaxEach struct {
	id          string
	instruments []string
	short, long int
	stopPct     num.Rate
	markets     *catalog // supplies each instrument's tick

	byInstrument map[string]*emax
}

func (s *emaxEach) name() string {
	return s.id
}

func (s *emaxEach) init() error {
	if len(s.instruments) == 0 {
		return fmt.Errorf("emax each: no instruments")
	}
	s.byInstrument = make(map[string]*emax, len(s.instruments))
	for _, inst := range s.instruments {
		if _, dup := s.byInstrument[inst]; dup {
			return fmt.Errorf("emax each: instrument %q given twice", inst)
		}
		m, ok := s.markets.lookup(inst)
		if !ok {
			return fmt.Errorf("emax each: %w: %q", errUnknownInstrument, inst)
		}
		e := &emax{id: s.id + "/" + inst, short: s.short, long: s.long, stopPct: s.stopPct, tick: m.tick}
		if err := e.init(); err != nil {
			return fmt.Errorf("emax each %s: %w", inst, err)
		}
		s.byInstrument[inst] = e
	}
	return nil
}

// warm hands each bar to its instrument's emax; bars of instruments it was not
// given are ignored.
func (s *emaxEach) warm(ctx context.Context, bars []marketdata.Bar) error {
	for _, b := range bars {
		if e, ok := s.byInstrument[b.Instrument]; ok {
			if err := e.warm(ctx, []marketdata.Bar{b}); err != nil {
				return err
			}
		}
	}
	return nil
}

// onBars hands each bar to its instrument's emax; the group's orders come back in
// the group's instrument order.
func (s *emaxEach) onBars(ctx context.Context, bars []marketdata.Bar) ([]*order, error) {
	return eachBar(ctx, bars, s.onBar)
}

// onGaps hands each gap to its instrument's emax; gaps of instruments it was not
// given are ignored.
func (s *emaxEach) onGaps(gaps []marketdata.Gap) {
	for i, g := range gaps {
		if e, ok := s.byInstrument[g.Instrument]; ok {
			e.onGaps(gaps[i : i+1])
		}
	}
}

// feedback hands each event to its instrument's emax; events of instruments it
// was not given are ignored.
func (s *emaxEach) feedback(events []feedbackEvent) {
	for _, ev := range events {
		if e, ok := s.byInstrument[ev.order.instrument]; ok {
			e.apply(ev)
		}
	}
}

func (s *emaxEach) onBar(ctx context.Context, b marketdata.Bar) *order {
	e, ok := s.byInstrument[b.Instrument]
	if !ok {
		return nil
	}
	return e.onBar(ctx, b)
}
