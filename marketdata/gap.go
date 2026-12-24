package marketdata

import (
	"fmt"
	"time"
)

// GapKind says whether the market calendar explains a gap in a series.
type GapKind string

// The gap kinds. A weekend gap is none of them: every week has one, so it is not
// reported.
const (
	// GapKnownClosure: the gap lies inside a year-end holiday window. It is a
	// scheduled closure, not a missing observation, so it is never in Series.Gaps.
	GapKnownClosure GapKind = "closure"
	// GapKnownHole: the provider does not have these bars and never will; the run is
	// on the reviewed list of known provider holes (ADR-090 section 7).
	GapKnownHole GapKind = "known_hole"
	// GapUnexplained: bars are missing that neither the calendar nor the list of
	// known provider holes explains. A load fails on one between its bars unless the
	// request allows missing data, and only then does its Series list it. A backtest
	// also lists one it finds between its warm-up and its range, strict or not.
	GapUnexplained GapKind = "unexplained"
)

// Gap is a run of expected bars that no observation exists for, [Start, End), UTC.
// It is context that travels beside bars (Series.Gaps), never a bar: nothing is
// synthesized, carried forward or shifted to fill it.
//
// Between two bars of a series a gap runs from the opening time of its first missing
// bar to when the bar after its last missing one would open. A gap at an end of the
// requested range, before the first bar or after the last, is cut at the request:
// its Start or End is then the request's From or To, which need not be a bar's
// opening time, and a gap that straddles From or To is a gap of the range only for
// the part inside it. Bars is exact either way: it counts the missing bars that open
// inside [Start, End), so a cut gap counts none of those opening outside the range.
type Gap struct {
	// Instrument is the series' instrument. It is set when the gap is attached to a
	// Series, and Series.Validate requires it to match.
	Instrument string
	Kind       GapKind
	// Start is when the first missing bar opens, or the request's From when the gap
	// is cut there; End is when the bar after the last missing one would open, or the
	// request's To when it is cut there. Between bars End is not always the opening
	// time of a stored bar: a weekend (FX) or a non-session day (equity) can lie
	// between the last missing bar and the next stored one, and a change of class (a
	// holiday, then a hole) splits a gap where the class changes.
	Start, End time.Time
	// Bars counts the missing bars that open inside [Start, End).
	Bars int
}

// String describes the gap without its instrument.
func (g Gap) String() string {
	return fmt.Sprintf("%s %s %s, %d bars", g.Kind, g.Start.UTC().Format("2006-01-02T15:04Z"), g.End.UTC().Format("2006-01-02T15:04Z"), g.Bars)
}

// GapsIn returns the gaps of the series whose time window [Start, End) overlaps
// [from, to), in order and as they are: a gap that crosses an end of the range is
// returned whole, and its Bars is not cut. It is the windows that are compared, so
// a gap is returned even when none of its missing bars opens inside the range. A
// zero to leaves the range open-ended. The result shares nothing with the series.
// A nonzero to that is not after from is an empty range and matches nothing. A
// series that was not given its gaps, such as one read through the REST client, has
// none, which is not proof that none is missing.
func (s Series) GapsIn(from, to time.Time) []Gap {
	if !to.IsZero() && !to.After(from) {
		return nil
	}
	var out []Gap
	for _, g := range s.Gaps {
		if g.End.After(from) && (to.IsZero() || g.Start.Before(to)) {
			out = append(out, g)
		}
	}
	return out
}

// validateGaps reports ErrInvalidSeries for the first gap that is not what Series.Gaps
// says: a gap of another instrument, of a kind that is not missing, empty, out of
// order or overlapping, or with a bar opening inside it. Bars are in ascending order.
func (s Series) validateGaps() error {
	var prev Gap
	for i, g := range s.Gaps {
		at := g.Start.UTC().Format(time.RFC3339)
		switch {
		case g.Instrument != s.Instrument:
			return fmt.Errorf("%w: gap %s is of %q, the series is of %q", ErrInvalidSeries, at, g.Instrument, s.Instrument)
		case g.Kind == GapKnownClosure:
			return fmt.Errorf("%w: gap %s is a closure, which is not a missing observation", ErrInvalidSeries, at)
		case g.Kind != GapKnownHole && g.Kind != GapUnexplained:
			return fmt.Errorf("%w: gap %s has the unknown kind %q", ErrInvalidSeries, at, g.Kind)
		case g.Start.IsZero() || !g.End.After(g.Start):
			return fmt.Errorf("%w: gap %s does not end after it starts", ErrInvalidSeries, at)
		case g.Bars <= 0:
			return fmt.Errorf("%w: gap %s counts %d missing bars", ErrInvalidSeries, at, g.Bars)
		case i > 0 && g.Start.Before(prev.End):
			return fmt.Errorf("%w: gap %s is not after the gap before it", ErrInvalidSeries, at)
		}
		prev = g
	}
	// A bar inside a gap would contradict it: both lists are ascending.
	b := 0
	for _, g := range s.Gaps {
		for b < len(s.Bars) && s.Bars[b].Time.Before(g.Start) {
			b++
		}
		if b < len(s.Bars) && s.Bars[b].Time.Before(g.End) {
			return fmt.Errorf("%w: the bar %s opens inside the gap %s", ErrInvalidSeries,
				s.Bars[b].Time.UTC().Format(time.RFC3339), g.Start.UTC().Format(time.RFC3339))
		}
	}
	return nil
}
