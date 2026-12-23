package service

import (
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// QualifyRequest names the selection a LoadResult is judged for.
type QualifyRequest struct {
	Source, Instrument, Interval string
	// From and To bound the selection by opening time; To is exclusive.
	From, To time.Time
	// AsOf is the instant a bar must be available by to be expected before the
	// first observed bar or after the last one, as for MissingTail.
	AsOf time.Time
	// ObservedOnly judges the data held and not how far it reaches: nothing before
	// the first observed bar or after the last is expected. A report that states
	// freshness on its own uses it.
	ObservedOnly bool
}

// Qualify is the coverage state of a selection (#840), from a load of it that left
// nothing out for being incomplete: AllowBad, AllowMissing and SkipStale, or a
// stricter load that succeeded. It uses the rules Load uses and reads no file:
//
//   - a month with bad records, or whose file cannot be read, is invalid;
//   - a month whose file is from another build is unknown, and no bar is judged
//     missing inside it;
//   - a selection with no month read is unknown;
//   - an unexplained gap, and a bar the calendar expects before the first observed
//     bar or after the last, is unexplained;
//   - a gap or such a bar on the list of known provider holes is a known hole;
//   - weekends, holiday closures and bars the regular session leaves out are
//     not missing.
//
// A selection the calendar cannot judge is unknown. A bar is never created, moved
// or filled.
func Qualify(req QualifyRequest, got LoadResult) marketdata.Qualification {
	var q marketdata.Qualification
	var stale []time.Time // the first instant of each month no bar is judged in
	read := false
	for _, m := range got.Months {
		switch m.State {
		case Bad:
			q.InvalidMonths++
			read = true
		case Loaded:
			read = true
		case Stale:
			stale = append(stale, time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC))
			if m.Unreadable {
				q.InvalidMonths++
			} else {
				q.UnknownMonths++
			}
		}
	}
	if !read || (req.ObservedOnly && got.FirstBar.IsZero()) {
		// Nothing to judge from. A stale month is already counted.
		for _, m := range got.Months {
			if m.State != Stale {
				q.UnknownMonths++
			}
		}
		if len(got.Months) == 0 {
			q.UnknownMonths = 1
		}
		return q.Classify()
	}
	if err := countHoles(&q, req, got, stale); err != nil {
		q.UnknownMonths = max(q.UnknownMonths, 1)
	}
	return q.Classify()
}

// countHoles adds to q the expected bars of the selection that got does not hold:
// the unexplained ones and the known provider holes. stale are the months in which
// no bar is judged missing.
func countHoles(q *marketdata.Qualification, req QualifyRequest, got LoadResult, stale []time.Time) error {
	missing := func(from, to time.Time) error {
		for _, part := range outside(from, to, stale) {
			n, err := MissingTail(MissingTailRequest{Source: req.Source, Instrument: req.Instrument, Interval: req.Interval,
				Data: got.Data, From: part[0], To: part[1], AsOf: req.AsOf})
			if err != nil {
				return err
			}
			q.UnexplainedBars += n
		}
		return nil
	}
	for _, g := range got.Gaps {
		// A gap outside the observed bars is bounded by a bar the regular session
		// left out; the head or the tail below counts it.
		if g.Start.Before(got.FirstBar) || g.Start.After(got.LastBar) {
			continue
		}
		switch {
		case g.Kind == KnownHole:
			q.KnownHoleBars += g.Bars
		case g.Kind != Unexplained:
		case slices.Equal(outside(g.Start, g.End, stale), [][2]time.Time{{g.Start, g.End}}):
			q.UnexplainedBars += g.Bars
		default:
			if err := missing(g.Start, g.End); err != nil {
				return err
			}
		}
	}
	if req.ObservedOnly {
		return nil
	}
	ends := [][2]time.Time{{req.From, req.To}} // no bar observed: the whole range
	if !got.FirstBar.IsZero() {
		ends = [][2]time.Time{{req.From, got.FirstBar}, {got.LastBar.Add(time.Nanosecond), req.To}}
	}
	for _, end := range ends {
		from, to := end[0], end[1]
		if req.AsOf.Before(to) {
			to = req.AsOf
		}
		if !from.Before(to) {
			continue
		}
		if err := missing(from, to); err != nil {
			return err
		}
		holes, err := KnownHolesIn(req.Source, req.Instrument, req.Interval, got.Data != nil, from, to)
		if err != nil {
			return err
		}
		for _, h := range holes {
			q.KnownHoleBars += h.Bars
		}
	}
	return nil
}

// outside is [from, to) without the months starting at the given instants, which
// are in order, as half-open parts.
func outside(from, to time.Time, months []time.Time) [][2]time.Time {
	var parts [][2]time.Time
	for _, m := range months {
		end := m.AddDate(0, 1, 0)
		if !end.After(from) || !m.Before(to) {
			continue
		}
		if from.Before(m) {
			parts = append(parts, [2]time.Time{from, m})
		}
		from = end
	}
	if from.Before(to) {
		parts = append(parts, [2]time.Time{from, to})
	}
	return parts
}
