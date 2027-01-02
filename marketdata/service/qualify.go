package service

import (
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// QualifyRequest names the selection a LoadResult is judged for.
type QualifyRequest struct {
	Source, Instrument, Interval string
	// From and To bound the selection by opening time; To is exclusive.
	From, To time.Time
	// AsOf is the instant a bar must be available by to be expected before the
	// first observed bar or after the last one, as for MissingTail.
	AsOf time.Time
	// Replay marks AsOf as an instant in the past that the state is judged at
	// (#848): only what was due by it is judged. A missing bar between two
	// observed ones counts only once available at AsOf, as at the ends, and a
	// month starting after AsOf is left out, whatever its state (Ignores). Bad
	// records still count by whole month, and the files held now are judged.
	// False judges every gap and month of the load.
	Replay bool
	// ObservedOnly judges the data held and not how far it reaches: nothing before
	// the first observed bar or after the last is expected. A report that states
	// freshness on its own uses it.
	ObservedOnly bool
}

// Ignores reports whether the state leaves the month m out: in a replay, one that
// starts after AsOf.
func (r QualifyRequest) Ignores(m MonthStatus) bool {
	return r.Replay && time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC).After(r.AsOf)
}

// Qualify is the coverage state of a selection (#840), from a load of it that left
// nothing out for being incomplete: AllowBad, AllowMissing and SkipStale, or a
// stricter load that succeeded. It uses the rules Load uses and reads no file:
//
//   - a month with bad records, or whose file cannot be read, is invalid, even
//     when the file is also from another build;
//   - any other month whose file is from another build is unknown. No bar is judged
//     missing, or a known hole, inside a month of another build;
//   - a selection with no month read is unknown;
//   - an unexplained gap, and a bar the calendar expects before the first observed
//     bar or after the last, is unexplained;
//   - a gap or such a bar on the list of known provider holes is a known hole;
//   - weekends, holiday closures and bars the regular session leaves out are
//     not missing.
//
// Both kinds of missing bar are counted by one rule: outside the observed bars, and
// in a Replay between them too, only once available at AsOf. A Replay also leaves
// out the months starting after AsOf. A month the calendar does not cover is
// unknown, and the rest of the selection is still judged. A bar is never created,
// moved or filled.
func Qualify(req QualifyRequest, got LoadResult) marketdata.Qualification {
	if req.Replay {
		got.Months = slices.DeleteFunc(slices.Clone(got.Months), req.Ignores)
	}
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
			if m.Unreadable || m.Bad > 0 {
				q.InvalidMonths++
			} else {
				q.UnknownMonths++
			}
		}
	}
	if !read || (req.ObservedOnly && got.FirstBar.IsZero()) {
		// Nothing to judge from. A stale or bad month is already counted.
		for _, m := range got.Months {
			if m.State != Stale && m.State != Bad {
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

// allDue is an instant by which every bar between two observed ones is available,
// for a selection that is not a Replay.
var allDue = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

// countHoles adds to q the expected bars of the selection that got does not hold,
// the unexplained ones and the known provider holes, and the months the calendar
// does not cover. stale are the months in which no bar is judged missing.
func countHoles(q *marketdata.Qualification, req QualifyRequest, got LoadResult, stale []time.Time) error {
	uncovered := map[time.Time]bool{}
	count := func(from, to, asOf time.Time) error {
		calendar := "" // quote data
		if got.Data != nil {
			// Looked up only when there is something to count: a selection with
			// nothing to count needs no calendar.
			var err error
			if calendar, err = tradeCalendar(req.Source, req.Instrument, req.Interval); err != nil {
				return err
			}
			first, end, err := canonical.TradeCalendarSpan(calendar)
			if err != nil {
				return err
			}
			beyond := append(outside(from, minTime(to, first), stale), outside(maxTime(from, end), to, stale)...)
			if err := markMonths(uncovered, calendar, req.Instrument, canonical.Interval(req.Interval), beyond); err != nil {
				return err
			}
			from, to = maxTime(from, first), minTime(to, end)
		}
		for _, part := range outside(from, to, stale) {
			unexplained, known, err := missingBars(req, got.Data, calendar, part[0], part[1], asOf)
			if err != nil {
				return err
			}
			q.UnexplainedBars += unexplained
			q.KnownHoleBars += known
		}
		return nil
	}
	due := allDue
	if req.Replay {
		due = req.AsOf
	}
	for _, g := range got.Gaps {
		// A gap outside the observed bars is bounded by a bar the regular session
		// left out; the head or the tail below counts it.
		if g.Start.Before(got.FirstBar) || g.Start.After(got.LastBar) {
			continue
		}
		// In a replay a gap is recounted: not all of it may have been due.
		whole := !req.Replay && slices.Equal(outside(g.Start, g.End, stale), [][2]time.Time{{g.Start, g.End}})
		switch {
		case g.Kind != KnownHole && g.Kind != Unexplained:
		case whole && g.Kind == KnownHole:
			q.KnownHoleBars += g.Bars
		case whole:
			q.UnexplainedBars += g.Bars
		default:
			if err := count(g.Start, minTime(g.End, due), due); err != nil {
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
		if err := count(end[0], minTime(end[1], req.AsOf), req.AsOf); err != nil {
			return err
		}
	}
	q.UnknownMonths += len(uncovered)
	return nil
}

// missingBars counts the bars the calendar expects to open in [from, to) and to be
// available at asOf, in a span that holds none: the unexplained ones, and those on
// the list of known provider holes.
func missingBars(req QualifyRequest, data *DataInfo, calendar string, from, to, asOf time.Time) (unexplained, known int, err error) {
	interval := canonical.Interval(req.Interval)
	hole := func(open time.Time) (bool, error) {
		in, err := canonical.InKnownHole(req.Source, req.Instrument, interval, open)
		if in {
			known++
		}
		return in, err
	}
	if data != nil {
		unexplained, err = canonical.CountTradeExpected(calendar, req.Instrument, interval, data.AvailabilityPolicy, from, to, asOf, hole)
	} else {
		unexplained, err = canonical.CountExpected(interval, from, to, asOf, hole)
	}
	return unexplained, known, err
}

// markMonths adds to months the first instant of each UTC month in which a
// session of the calendar could open inside one of the parts.
func markMonths(months map[time.Time]bool, calendar, instrument string, interval canonical.Interval, parts [][2]time.Time) error {
	for _, p := range parts {
		from := p[0].UTC()
		for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); m.Before(p[1]); m = m.AddDate(0, 1, 0) {
			open, err := canonical.NextTradeOpening(calendar, instrument, interval, maxTime(from, m))
			if err != nil {
				return err
			}
			if open.Before(minTime(p[1], m.AddDate(0, 1, 0))) {
				months[m] = true
			}
		}
	}
	return nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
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
