package service

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// A suspect observation is a bar of an OANDA quote series, inside the regular
// session, whose prices rest on very little evidence: it has few quotes, or its bid
// and ask did not move, or they repeat the bar before it. It is a HEURISTIC to
// review a bar by, never proof of a bad price: quiet markets produce the same
// bars. A flag changes nothing: Suspects reads the bars and returns a report; no
// bar is rejected, removed, filled or modified, and no load, coverage state,
// strict read or backtest depends on it (ADR-090 section 12).
//
// It is not the stale-build concept. A "stale" month is a canonical file made by a
// build other than the one in force (MonthStale); a suspect observation is about
// the prices of a bar that is present in a current file.

// SuspectMaxQuotes is the largest quote count that is "few quotes": a bar with
// this many quotes or fewer has the reason SuspectFewQuotes. It is fixed, not a
// parameter (owner decision, 2026-12-23).
const SuspectMaxQuotes = 3

// ErrSuspectNotJudged reports a series Suspects cannot judge: a regular-session
// bar without both a bid and an ask, such as a trade-price series or a one-sided
// quote series. The check never returns a clean report for data it cannot read.
var ErrSuspectNotJudged = errors.New("service: suspect observations: not judged")

// SuspectReason is why a bar is suspect. A bar may have several; they are listed
// in the order of the constants below.
type SuspectReason string

const (
	// SuspectFewQuotes: Bar.Volume, OANDA's count of the quotes of the bar, is at
	// most SuspectMaxQuotes.
	SuspectFewQuotes SuspectReason = "few_quotes"
	// SuspectFlatBidAsk: the bid series and the ask series are both flat, each
	// with open, high, low and close equal. One side flat is not flat.
	SuspectFlatBidAsk SuspectReason = "flat_bid_ask"
	// SuspectRepeatedBidAsk: all eight bid and ask prices equal the previous
	// bar's. The previous bar is the one that opens exactly one interval earlier
	// (the next boundary after it is this bar's time) and that is in the regular
	// session. Across a missing bar, a weekend, a year-end closure or an excluded
	// bar there is no comparison. A run of n identical bars flags the 2nd to the
	// nth. The quote counts are not compared.
	SuspectRepeatedBidAsk SuspectReason = "repeated_bid_ask"
)

// SuspectContext says where in the calendar a suspect bar lies, so a legitimately
// quiet period is visible and a reader can set it apart. A flagged bar has exactly
// one, the first that applies of year_end, week_open and week_close, else regular.
// The contexts come from the FX calendar (canonical.ClosureAt), never from whether
// a neighbouring bar is stored.
type SuspectContext string

const (
	// SuspectRegular: none of the others.
	SuspectRegular SuspectContext = "regular"
	// SuspectWeekOpen: an h1 bar whose previous hour is in the weekly close: the
	// first hour after the market reopens (Sunday 17:00 New York).
	SuspectWeekOpen SuspectContext = "week_open"
	// SuspectWeekClose: an h1 bar whose next hour is in the weekly close: the
	// last hour before it (Friday 16:00 New York).
	SuspectWeekClose SuspectContext = "week_close"
	// SuspectYearEnd: the bar opens inside a year-end holiday window of the
	// calendar (ClosureAt says Holiday). It takes precedence over a week edge.
	SuspectYearEnd SuspectContext = "year_end"
)

// SuspectBar is one suspect bar.
type SuspectBar struct {
	// Time is when the bar opens, UTC.
	Time time.Time `json:"time"`
	// Quotes is the bar's quote count (Bar.Volume).
	Quotes  int64           `json:"quotes"`
	Reasons []SuspectReason `json:"reasons"`
	Context SuspectContext  `json:"context"`
}

// SuspectReasonCounts counts the suspect bars that have each reason. A bar with
// several reasons counts once in each, so the counts can exceed Flagged.
type SuspectReasonCounts struct {
	FewQuotes      int `json:"few_quotes"`
	FlatBidAsk     int `json:"flat_bid_ask"`
	RepeatedBidAsk int `json:"repeated_bid_ask"`
}

// SuspectContextCounts counts the suspect bars in each context; they add up to
// Flagged.
type SuspectContextCounts struct {
	Regular   int `json:"regular"`
	WeekOpen  int `json:"week_open"`
	WeekClose int `json:"week_close"`
	YearEnd   int `json:"year_end"`
}

// SuspectReport is what Suspects found. The counts are exact whatever the limit.
type SuspectReport struct {
	// MaxQuotes is SuspectMaxQuotes, so a report says the rule it applied.
	MaxQuotes int64 `json:"few_quotes_max"`
	// Checked counts the regular-session bars examined: what regularSession keeps.
	Checked   int                  `json:"checked"`
	Flagged   int                  `json:"flagged"`
	ByReason  SuspectReasonCounts  `json:"by_reason"`
	ByContext SuspectContextCounts `json:"by_context"`
	// Bars lists at most the requested limit of the suspect bars: regular ones
	// first, then week_open and week_close, then year_end, each group by time.
	Bars []SuspectBar `json:"observations"`
	// Omitted counts the suspect bars the limit left out of Bars.
	Omitted int `json:"omitted"`
}

// Suspects applies the three reasons to the bars of one OANDA quote series, h1 or
// d1 (interval "h1" or "d1"), and reports the suspect ones. bars must be in
// strictly ascending time order, as a load returns them, and are not changed.
//
// Only regular-session bars are judged: every bar except one opening in the weekly
// close (the rule of Load); weekly-close bars in bars are skipped, and a bar after
// a skipped one has no previous bar to repeat. Bars in a year-end window are judged
// and labelled SuspectYearEnd. For d1 the contexts are regular and year_end only.
//
// limit is how many suspect bars Bars lists, zero for none; the counts are always
// complete and Omitted says how many were left out. A negative limit, an
// unsupported interval or bars out of order is ErrInvalidRequest (wrapped). A
// regular-session bar without a bid or an ask, as in a trade-price series, is
// ErrSuspectNotJudged: the result would otherwise read as clean. Nothing is read
// or written outside bars.
func Suspects(interval string, bars []marketdata.Bar, limit int) (SuspectReport, error) {
	iv := canonical.Interval(interval)
	if !iv.Valid() {
		return SuspectReport{}, fmt.Errorf("%w: %w: %q", ErrInvalidRequest, canonical.ErrUnsupportedInterval, interval)
	}
	if limit < 0 {
		return SuspectReport{}, fmt.Errorf("%w: suspect limit %d is negative", ErrInvalidRequest, limit)
	}
	rep := SuspectReport{MaxQuotes: SuspectMaxQuotes}
	var flagged []SuspectBar
	var prev *marketdata.Bar // the last regular-session bar before this one
	for i := range bars {
		b := &bars[i]
		if i > 0 && !b.Time.After(bars[i-1].Time) {
			return SuspectReport{}, fmt.Errorf("%w: bars out of order at %s", ErrInvalidRequest, b.Time.UTC().Format(time.RFC3339))
		}
		c, err := canonical.ClosureAt(iv, b.Time)
		if err != nil {
			return SuspectReport{}, err
		}
		if !inRegularSession(c) {
			continue // a closure bar is never the previous bar: the one after it is not adjacent to an earlier one
		}
		if b.Bid.IsZero() || b.Ask.IsZero() {
			return SuspectReport{}, fmt.Errorf("%w: the bar of %s has no bid and ask", ErrSuspectNotJudged, b.Time.UTC().Format(time.RFC3339))
		}
		rep.Checked++
		var reasons []SuspectReason
		if b.Volume <= SuspectMaxQuotes {
			reasons = append(reasons, SuspectFewQuotes)
		}
		if flatOHLC(b.Bid) && flatOHLC(b.Ask) {
			reasons = append(reasons, SuspectFlatBidAsk)
		}
		if prev != nil {
			next, err := canonical.AvailableAt(iv, prev.Time)
			if err != nil {
				return SuspectReport{}, err
			}
			if next.Equal(b.Time) && b.Bid == prev.Bid && b.Ask == prev.Ask {
				reasons = append(reasons, SuspectRepeatedBidAsk)
			}
		}
		prev = b
		if len(reasons) == 0 {
			continue
		}
		ctx, err := suspectContext(iv, c, b.Time)
		if err != nil {
			return SuspectReport{}, err
		}
		rep.Flagged++
		for _, r := range reasons {
			switch r {
			case SuspectFewQuotes:
				rep.ByReason.FewQuotes++
			case SuspectFlatBidAsk:
				rep.ByReason.FlatBidAsk++
			case SuspectRepeatedBidAsk:
				rep.ByReason.RepeatedBidAsk++
			}
		}
		switch ctx {
		case SuspectRegular:
			rep.ByContext.Regular++
		case SuspectWeekOpen:
			rep.ByContext.WeekOpen++
		case SuspectWeekClose:
			rep.ByContext.WeekClose++
		case SuspectYearEnd:
			rep.ByContext.YearEnd++
		}
		flagged = append(flagged, SuspectBar{Time: b.Time.UTC(), Quotes: b.Volume, Reasons: reasons, Context: ctx})
	}
	// Regular bars first, week edges next, year-end last; each by time (the input
	// order, which the stable sort keeps).
	slices.SortStableFunc(flagged, func(a, b SuspectBar) int { return suspectRank(a.Context) - suspectRank(b.Context) })
	rep.Bars = []SuspectBar{}
	if limit < len(flagged) {
		rep.Omitted = len(flagged) - limit
		flagged = flagged[:limit]
	}
	rep.Bars = append(rep.Bars, flagged...)
	return rep, nil
}

func suspectRank(c SuspectContext) int {
	switch c {
	case SuspectRegular:
		return 0
	case SuspectYearEnd:
		return 2
	}
	return 1
}

// suspectContext is the context of the regular-session bar opening at t whose
// closure is c: year_end first, then (h1 only) week_open and week_close from the
// closure of the hour before and after, else regular. For d1 the neighbouring hour
// is in the same session day, so a d1 bar is only ever year_end or regular.
func suspectContext(iv canonical.Interval, c canonical.Closure, t time.Time) (SuspectContext, error) {
	if c == canonical.Holiday {
		return SuspectYearEnd, nil
	}
	before, err := canonical.ClosureAt(iv, t.Add(-time.Hour))
	if err != nil {
		return "", err
	}
	if before == canonical.Weekend {
		return SuspectWeekOpen, nil
	}
	after, err := canonical.ClosureAt(iv, t.Add(time.Hour))
	if err != nil {
		return "", err
	}
	if after == canonical.Weekend {
		return SuspectWeekClose, nil
	}
	return SuspectRegular, nil
}

// flatOHLC reports whether open, high, low and close are all equal.
func flatOHLC(o marketdata.OHLC) bool {
	return o.Open == o.High && o.High == o.Low && o.Low == o.Close
}
