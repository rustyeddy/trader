package trader

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// seriesBars returns an iterator over a series' bars in order. If ctx is
// cancelled the iterator yields ctx.Err() once and stops, even after the last
// bar, so a consumer that reads ahead (frames) still learns of it before
// publishing what it holds. No goroutine is involved, so breaking out of the loop
// early leaks nothing.
func seriesBars(ctx context.Context, s marketdata.Series) iter.Seq2[marketdata.Bar, error] {
	return func(yield func(marketdata.Bar, error) bool) {
		for _, b := range s.Bars {
			if err := ctx.Err(); err != nil {
				yield(marketdata.Bar{}, err)
				return
			}
			if !yield(b, nil) {
				return
			}
		}
		if err := ctx.Err(); err != nil {
			yield(marketdata.Bar{}, err)
		}
	}
}

// mergedBars delivers the bars of several series as one sequence, each bar once
// it is available: by availableAt, then by instrument name, so the order does not
// depend on the order of series. A bar that opened first can arrive later when
// its interval is longer. The series are marketdata.Series values a reader has
// already loaded; the engine opens no file and knows no provider. backtest.runSeries
// validates them (marketdata.Series.Validate) before calling this; mergedBars does
// not repeat that and checks only what the merge itself relies on, listed below.
//
// A missing bar is simply not delivered: nothing is synthesized or carried
// forward, and an empty series contributes nothing (all empty: no bars). A run has
// one interval, so series of different intervals are refused. Series must be of
// different instruments, each bar must be of its series' instrument, and
// availability must increase strictly within a series; anything else is reported
// as the sequence's only item. A bar's availableAt is used as stored, never
// recomputed from its opening time or the interval.
func mergedBars(ctx context.Context, series ...marketdata.Series) iter.Seq2[marketdata.Bar, error] {
	merged, err := mergeSeries(series)
	if err != nil {
		return func(yield func(marketdata.Bar, error) bool) { yield(marketdata.Bar{}, err) }
	}
	return seriesBars(ctx, marketdata.Series{Bars: merged})
}

func mergeSeries(series []marketdata.Series) ([]marketdata.Bar, error) {
	seen := make(map[string]bool, len(series))
	var merged []marketdata.Bar
	for _, md := range series {
		if seen[md.Instrument] {
			return nil, fmt.Errorf("merge bars: instrument %q given twice", md.Instrument)
		}
		seen[md.Instrument] = true
		if md.Interval != series[0].Interval {
			return nil, fmt.Errorf("merge bars: %s is %q but %s is %q; a run has one interval",
				md.Instrument, md.Interval, series[0].Instrument, series[0].Interval)
		}

		for i, b := range md.Bars {
			if b.Instrument != md.Instrument {
				return nil, fmt.Errorf("merge bars: a %q bar at %s is in the %q series", b.Instrument, b.Time.Format(barTimeLayout), md.Instrument)
			}
			if b.AvailableAt.IsZero() {
				return nil, fmt.Errorf("merge bars: %s bar at %s has no availability", b.Instrument, b.Time.Format(barTimeLayout))
			}
			if i > 0 && !b.AvailableAt.After(md.Bars[i-1].AvailableAt) {
				return nil, fmt.Errorf("merge bars: %s bar at %s is not available after the one before it", b.Instrument, b.Time.Format(barTimeLayout))
			}
		}
		merged = append(merged, md.Bars...)
	}
	slices.SortFunc(merged, func(a, b marketdata.Bar) int {
		return cmp.Or(a.AvailableAt.Compare(b.AvailableAt), cmp.Compare(a.Instrument, b.Instrument))
	})
	return merged, nil
}

// frame is the bars that became available at one moment, one per instrument, in
// instrument order. It holds only fresh bars: an instrument with no bar at that
// moment is absent, never represented by an older value.
//
// gaps are the known missing observations that the frame's bars close (see
// gapRevealer): the engine's own record, the same for every strategy. told is the part
// of it a gapAware strategy is told of: the gaps it can place, because it was given an
// earlier bar of the instrument.
type frame struct {
	availableAt time.Time
	bars        []marketdata.Bar
	gaps        []marketdata.Gap
	told        []marketdata.Gap
}

// frames groups the sequence from mergedBars by availableAt. In a replay a frame
// is complete when the next bar is later, so it is delivered then, or when the
// sequence ends. On an error the frame still being built is dropped, since it
// may be incomplete.
func frames(bars iter.Seq2[marketdata.Bar, error]) iter.Seq2[frame, error] {
	return func(yield func(frame, error) bool) {
		var pending frame
		for b, err := range bars {
			if err != nil {
				yield(frame{}, err)
				return
			}
			if len(pending.bars) > 0 && !b.AvailableAt.Equal(pending.availableAt) {
				if !yield(pending, nil) {
					return
				}
				pending = frame{}
			}
			pending.availableAt = b.AvailableAt
			pending.bars = append(pending.bars, b)
		}
		if len(pending.bars) > 0 {
			yield(pending, nil)
		}
	}
}

// gapRevealer attaches each series' gaps to the bar that closes them as the bars are
// replayed, in delivery order (#843). Every selected bar of a series is passed to it,
// the warm-up bars too, whatever strategy runs: the engine's record of which gap a bar
// closes does not depend on the strategy. A gap is closed by the first bar for its
// instrument with Time >= the gap's End, the instrument's first bar included, so a gap
// before the first bar is attached to it like any other (the entry rule, #849, uses
// it). That bar is not always at End: a weekend, or a change of class, can end a gap
// before the bar. A gap that no later bar closes is attached to nothing: it is for
// reports. Which gaps a strategy is told of is a separate filter (attach). Gaps are read
// from Series.Gaps here and nowhere else in the engine.
type gapRevealer struct {
	cursors map[string]*gapCursor
	warmup  int // gaps a warm-up bar closed, counted by attach
}

// gapCursor is one instrument's gaps, in order, and how many have been closed or
// passed.
type gapCursor struct {
	gaps []marketdata.Gap
	next int
	last time.Time // the opening time of the latest bar passed
}

// newGapRevealer is nil when no series has gaps, so a run without them pays one nil
// check per bar.
func newGapRevealer(series []marketdata.Series) *gapRevealer {
	var r *gapRevealer
	for _, s := range series {
		if len(s.Gaps) == 0 {
			continue
		}
		if r == nil {
			r = &gapRevealer{cursors: make(map[string]*gapCursor)}
		}
		r.cursors[s.Instrument] = &gapCursor{gaps: s.Gaps}
	}
	return r
}

// closing returns the gaps the bar closes, each once, and the opening time of the
// instrument's selected bar before it (zero for its first bar, whose gaps are the ones
// before it). Call it once for every selected bar, in the order they are replayed.
func (r *gapRevealer) closing(b marketdata.Bar) ([]marketdata.Gap, time.Time) {
	if r == nil {
		return nil, time.Time{}
	}
	c := r.cursors[b.Instrument]
	if c == nil {
		return nil, time.Time{}
	}
	prev := c.last
	c.last = b.Time
	start := c.next
	for c.next < len(c.gaps) && !c.gaps[c.next].End.After(b.Time) {
		c.next++
	}
	if c.next == start {
		return nil, time.Time{}
	}
	return c.gaps[start:c.next:c.next], prev
}

// gapCounts is how many gaps the run's series list, their missing bars, and how many of
// those gaps a warm-up bar closed.
type gapCounts struct{ gaps, bars, warmup int }

// counts returns the totals over every gap of the run's series, each counted once. It
// is read after the replay, which is what fills warmup.
func (r *gapRevealer) counts() gapCounts {
	if r == nil {
		return gapCounts{}
	}
	c := gapCounts{warmup: r.warmup}
	for _, cur := range r.cursors {
		c.gaps += len(cur.gaps)
		for _, g := range cur.gaps {
			c.bars += g.Bars
		}
	}
	return c
}

// unclosed returns the gaps no bar closed: those after the last selected bar of an
// instrument that had one, in instrument order, then time. A gap after the last bar is
// attached to nothing, and this is the one place it is read, so the report of a run can
// say that it ended inside one.
func (r *gapRevealer) unclosed() []marketdata.Gap {
	if r == nil {
		return nil
	}
	var out []marketdata.Gap
	for _, name := range slices.Sorted(maps.Keys(r.cursors)) {
		c := r.cursors[name]
		if c.last.IsZero() {
			continue
		}
		out = append(out, c.gaps[c.next:]...)
	}
	return out
}

// attach sets the frame's gaps from its live bars and returns the gaps of its warm-up
// bars (those that opened before tradeFrom, when it is not zero) that a strategy given
// warm-up bars is told: they are not part of the frame the trader processes. warmed says
// the strategy is given warm-up bars. A gap of a live bar goes to f.gaps whatever the
// strategy, and to f.told when the strategy was given an earlier bar of the instrument:
// any live one, or a warm-up one if it is warmed. A gap before the instrument's first bar
// follows no bar, so it is never told. Without gaps in the run it does nothing.
func (r *gapRevealer) attach(f *frame, tradeFrom time.Time, warmed bool) (warmTold []marketdata.Gap) {
	if r == nil {
		return nil
	}
	isWarm := func(at time.Time) bool { return !tradeFrom.IsZero() && at.Before(tradeFrom) }
	for _, b := range f.bars {
		gaps, prev := r.closing(b)
		if len(gaps) == 0 {
			continue
		}
		follows := !prev.IsZero() // a bar came before the gap
		if isWarm(b.Time) {
			r.warmup += len(gaps)
			if follows {
				warmTold = append(warmTold, gaps...)
			}
			continue
		}
		f.gaps = append(f.gaps, gaps...)
		if follows && (warmed || !isWarm(prev)) {
			f.told = append(f.told, gaps...)
		}
	}
	return warmTold
}
