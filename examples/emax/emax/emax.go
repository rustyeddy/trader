// Package emax is the EMAX strategy as an external worker writes it: the public
// Go SDK (package strategy) and the public models (marketdata, num), nothing from
// Trader's private packages.
//
// EMAX is long while the short EMA of the close is above the long one and short
// while it is below. A change of side is a close on the crossover bar and the
// opposite open on the next. Every open carries a stop a fixed fraction of the
// price away. The strategy asks only: Trader sizes, admits and fills.
//
// After a stop-out EMAX stays flat until the trend turns; it does not re-enter
// the same trend. It reads Trader's order events for one thing only: to know that
// an instrument is already flat, so that at the next crossover it sends no close
// Trader would reject (no position to close). The instrument is flat once Trader
// reports a close it made itself filled (stop loss, take profit or margin
// closeout), or EMAX's own open rejected or cancelled, or when EMAX skips an
// open because its stop cannot be placed. The opposite open still waits for the
// bar after the crossover, as after a close, and the next open EMAX sends ends
// the flat state.
//
// This is the same rule as the EMAX built into Trader (strategy.go in the root
// package), written again here because a worker cannot import it; both use the one
// EMA in package indicators. The two are kept honest by a parity test in the root package: the same series, the
// same settings and the same account must give the same orders, fills and result
// through the worker over TCP as through the built-in strategy. If you change the
// rule in either place, that test says so.
package emax

import (
	"fmt"

	"github.com/rustyeddy/trader/indicators"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/strategy"
)

// MaxPrice is the largest price Trader accepts in an order. An entry whose stop
// would be above it is skipped, as the built-in EMAX skips it.
var MaxPrice = num.MustParsePrice("10000")

// Config is the strategy's settings.
type Config struct {
	Short, Long int       // EMA windows; Short < Long
	StopPct     num.Rate  // the stop's distance from the entry, as a fraction of it: 0 < StopPct < 1
	Tick        num.Price // the instruments' price tick; the stop is a whole number of ticks
}

// Validate reports a setting EMAX cannot run with.
func (c Config) Validate() error {
	switch {
	case c.Short <= 0 || c.Long <= 0:
		return fmt.Errorf("emax: windows must be > 0 (short=%d long=%d)", c.Short, c.Long)
	case c.Short >= c.Long:
		return fmt.Errorf("emax: short window (%d) must be less than long window (%d)", c.Short, c.Long)
	case c.StopPct.Sign() <= 0 || c.StopPct.Cmp(num.MustParseRate("1")) >= 0:
		return fmt.Errorf("emax: stop must be between 0%% and 100%% of price (stop=%s)", c.StopPct)
	case c.Tick.IsZero():
		return fmt.Errorf("emax: no price tick")
	}
	return nil
}

// Strategy is EMAX on each instrument it is shown, with its own EMAs and signal
// state per instrument. It is not safe for concurrent use: a session calls OnBars
// one group at a time.
type Strategy struct {
	cfg Config
	by  map[string]*instrument
}

// New returns a Strategy with the settings, or the reason they will not do.
func New(cfg Config) (*Strategy, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Strategy{cfg: cfg, by: make(map[string]*instrument)}, nil
}

// side is the position the signal is in, or is about to take.
type side string

const (
	flat  side = ""
	long  side = "long"
	short side = "short"
)

// instrument is EMAX's state on one instrument. pos is the last entry signal
// consumed, not the position: a stop-out does not change it, so after one the
// strategy stays flat until the trend turns. pending is the side to open on the
// next bar, after a flipping close. exited is what Trader has reported about the
// position since EMAX's last open: true once it is known to hold nothing (an exit
// Trader made, or the open refused), so there is nothing to close. It is
// execution knowledge only, kept apart from the signal: it never changes pos or
// pending.
type instrument struct {
	short, long *indicators.EMA
	pos         side
	pending     side
	exited      bool
}

// OnBars is the rule for one group of bars, each handed to its instrument alone, so
// it asks for at most one order per bar, in the group's order. The events Trader
// reports are applied first, in order, then the bars: Trader fills a bar before
// it asks about it, so a stop that triggered on a bar is already known when EMAX
// decides on that bar.
func (s *Strategy) OnBars(bars []marketdata.Bar, events []strategy.Event) ([]strategy.Order, error) {
	for _, e := range events {
		s.apply(e)
	}
	var orders []strategy.Order
	for _, b := range bars {
		if o, ok := s.onBar(s.state(b.Instrument), b); ok {
			orders = append(orders, o)
		}
	}
	return orders, nil
}

// Warm learns from bars that came before the range being traded: it feeds the
// EMAs and nothing else, so no signal or position state changes and no order
// comes of it. The first bar traded then finds the EMAs seeded, as the built-in
// EMAX does after its own warm-up.
func (s *Strategy) Warm(bars []marketdata.Bar) {
	for _, b := range bars {
		st := s.state(b.Instrument)
		onBar(st.short, b)
		onBar(st.long, b)
	}
}

// state is the instrument's own state, made on its first bar.
func (s *Strategy) state(name string) *instrument {
	st := s.by[name]
	if st == nil {
		st = &instrument{short: newEMA(s.cfg.Short), long: newEMA(s.cfg.Long)}
		s.by[name] = st
	}
	return st
}

// apply learns from one event whether the instrument is now flat. Only two kinds
// say so: a close Trader made itself, filled (a stop loss, a take profit or a
// margin closeout), and EMAX's own open, refused or withdrawn. EMAX's own close,
// an accepted order, an exit Trader cancelled (the protective stop goes when a
// position closes) and an event for an instrument EMAX has not seen say nothing
// it needs.
func (s *Strategy) apply(e strategy.Event) {
	st := s.by[e.Instrument]
	if st == nil {
		return
	}
	switch e.Kind {
	case strategy.Filled:
		if e.Action == "close" && e.Cause != "strategy" {
			st.exited = true
		}
	case strategy.Rejected, strategy.Cancelled:
		if e.Action == "open" && e.Cause == "strategy" {
			st.exited = true
		}
	}
}

func (s *Strategy) onBar(st *instrument, b marketdata.Bar) (strategy.Order, bool) {
	// Feed both EMAs every bar so the long one warms up on the same data.
	sv, sok := onBar(st.short, b)
	lv, lok := onBar(st.long, b)
	if !sok || !lok {
		return strategy.Order{}, false
	}

	// Finish a flip: the close went out last bar, now open the other side.
	if st.pending != flat {
		d := st.pending
		st.pending = flat
		st.pos = d
		return s.opened(st, b, d)
	}

	var trend side
	switch {
	case sv > lv:
		trend = long
	case sv < lv:
		trend = short
	default:
		return strategy.Order{}, false // equal: no change
	}

	switch {
	case trend == st.pos:
		return strategy.Order{}, false
	case st.pos == flat:
		st.pos = trend
		return s.opened(st, b, trend)
	default:
		// In the opposite side: close now, open the new side next bar. A close takes
		// no direction: it acts on the existing position.
		st.pos = flat
		st.pending = trend
		if st.exited {
			// Trader already reported the position gone: nothing to close. The
			// open still waits for the next bar, as after a close.
			return strategy.Order{}, false
		}
		return strategy.Order{Instrument: b.Instrument, Action: "close", Price: b.OHLC().Close}, true
	}
}

// opened is open, and what EMAX then knows about the position. EMAX only opens
// when it holds nothing on the instrument: on its first signal, or the bar after
// a flipping close, which Trader has filled (or rejected, for want of a position)
// before EMAX decides on that bar. So an open that goes out starts a new position
// Trader will report on, and a skipped open leaves the instrument flat, with
// nothing for the next crossover to close.
func (s *Strategy) opened(st *instrument, b marketdata.Bar, d side) (strategy.Order, bool) {
	o, ok := s.open(b, d)
	st.exited = !ok
	return o, ok
}

// open asks to open d at the bar's close, with the stop. An entry whose stop cannot
// be placed is skipped, and not retried: the next order comes from the next
// crossover.
func (s *Strategy) open(b marketdata.Bar, d side) (strategy.Order, bool) {
	entry := b.OHLC().Close
	stop, err := s.stopFor(entry, d)
	if err != nil || stop.IsZero() || stop.Cmp(MaxPrice) > 0 {
		return strategy.Order{}, false
	}
	return strategy.Order{
		Instrument: b.Instrument,
		Action:     "open",
		Direction:  string(d),
		Price:      entry,
		StopLoss:   stop,
	}, true
}

// stopFor places the stop StopPct of the entry price away on the losing side: below
// a long, above a short. The distance rounds down to the tick but is at least one
// tick. The entry is a bar's close, which can sit between two ticks (the mid of an
// odd spread); the stop is an order price and must be a whole tick, so it is then
// rounded away from the entry, a long's down and a short's up, which only widens it.
func (s *Strategy) stopFor(entry num.Price, d side) (num.Price, error) {
	raw, err := entry.MulRate(s.cfg.StopPct)
	if err != nil {
		return num.Price{}, err
	}
	dist, err := raw.RoundDown(s.cfg.Tick)
	if err != nil {
		return num.Price{}, err
	}
	if dist.IsZero() {
		dist = s.cfg.Tick
	}
	if d == short {
		stop, err := entry.Add(dist)
		if err != nil {
			return num.Price{}, err
		}
		return stop.RoundUp(s.cfg.Tick)
	}
	stop, err := entry.Sub(dist)
	if err != nil {
		return num.Price{}, err
	}
	return stop.RoundDown(s.cfg.Tick)
}

// newEMA is an EMA of the shared indicators package. The window was checked by
// Config.Validate, so the constructor cannot refuse it.
func newEMA(window int) *indicators.EMA {
	e, err := indicators.NewEMA(window)
	if err != nil {
		panic("emax: " + err.Error())
	}
	return e
}

// onBar feeds an EMA the bar's close and returns its value, and false until it is
// seeded. A close is a price, so it is always finite and Update cannot refuse it.
func onBar(e *indicators.EMA, b marketdata.Bar) (float64, bool) {
	if err := e.Update(b.OHLC().Close.Float64()); err != nil {
		panic("emax: " + err.Error())
	}
	return e.Value(), e.Ready()
}
