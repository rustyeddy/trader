package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// ErrInvalidDatasetRequest reports a dataset request of the wrong form: no client
// name, or a series listed twice.
var ErrInvalidDatasetRequest = errors.New("service: invalid dataset request")

var clientPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// RequestOutcome is what applying a client's desired set did to the store.
type RequestOutcome struct {
	// Series is each wanted series' entry after the request, in the order
	// wanted; a series the request did not add (unavailable, say) is absent.
	Series []Enrollment
	// Withdrawn are the client's series the set no longer holds, now Inactive.
	Withdrawn []Enrollment
	// Changed reports whether the store changed.
	Changed bool
}

// ApplyRequest makes the store follow a client's whole desired set (ADR-102).
// want holds the series to enroll, each with the State the application
// service decided: Active for a series held and current, Pending for one to
// acquire. keep names further series of the set that are not to be changed now
// (unavailable ones, say); they are not withdrawn.
//
//   - A series not in the store is added, requested by client.
//   - A series the client requested, or an Inactive one, takes want's From and
//     state, except that an Active series is never made Pending again.
//   - A live series enrolled by hand or for another client is left as it is.
//   - A live series the client requested that is in neither want nor keep is
//     withdrawn: Inactive, and nothing of it is deleted.
//
// With dryRun it computes the outcome from the store as it is and writes
// nothing. Applying the same set again changes nothing.
func ApplyRequest(ctx context.Context, client string, want []Enrollment, keep []SeriesKey, now time.Time, dryRun bool) (RequestOutcome, error) {
	if !clientPattern.MatchString(client) {
		return RequestOutcome{}, fmt.Errorf("%w: client %q is not a lower-case name", ErrInvalidDatasetRequest, client)
	}
	seen := map[SeriesKey]bool{}
	for i := range want {
		w := &want[i]
		w.SeriesKey = NormalSeriesKey(w.SeriesKey)
		if err := validEnrollment(w.SeriesKey, w.From); err != nil {
			return RequestOutcome{}, err
		}
		if w.State != Active && w.State != Pending {
			return RequestOutcome{}, fmt.Errorf("%w: %s: state %q (want active or pending)", ErrInvalidDatasetRequest, w.SeriesKey, w.State)
		}
		if seen[w.SeriesKey] {
			return RequestOutcome{}, fmt.Errorf("%w: %s is listed twice", ErrInvalidDatasetRequest, w.SeriesKey)
		}
		seen[w.SeriesKey] = true
	}
	for _, k := range keep {
		if k = NormalSeriesKey(k); seen[k] {
			return RequestOutcome{}, fmt.Errorf("%w: %s is listed twice", ErrInvalidDatasetRequest, k)
		}
		seen[k] = true
	}
	var out RequestOutcome
	if dryRun {
		s, err := ReadEnrolled()
		if err != nil {
			return RequestOutcome{}, err
		}
		out = applyRequest(&s, client, want, seen, now.UTC())
		return out, nil
	}
	err := updateEnrolled(ctx, func(s *Enrolled) error {
		out = applyRequest(s, client, want, seen, now.UTC())
		if !out.Changed {
			return store.ErrUnchanged
		}
		return nil
	})
	return out, err
}

func applyRequest(s *Enrolled, client string, want []Enrollment, set map[SeriesKey]bool, now time.Time) RequestOutcome {
	var out RequestOutcome
	for _, w := range want {
		i := s.index(w.SeriesKey)
		if i < 0 {
			e := Enrollment{SeriesKey: w.SeriesKey, From: w.From, State: w.State, EnrolledAt: now,
				RequestedBy: client, UnfetchedHistory: w.UnfetchedHistory}
			s.Series = append(s.Series, e)
			out.Series, out.Changed = append(out.Series, e), true
			continue
		}
		cur := &s.Series[i]
		if cur.RequestedBy != client && cur.State != Inactive {
			out.Series = append(out.Series, *cur) // someone else's live series
			continue
		}
		before := *cur
		state := w.State
		if cur.State == Active && cur.RequestedBy == client {
			state = Active // never made Pending again
		}
		if cur.State != state {
			cur.State, cur.EnrolledAt, cur.WithdrawnAt = state, now, time.Time{}
		}
		cur.From, cur.RequestedBy, cur.UnfetchedHistory = w.From, client, w.UnfetchedHistory
		if !sameEnrollment(before, *cur) {
			out.Changed = true
		}
		out.Series = append(out.Series, *cur)
	}
	for i := range s.Series {
		cur := &s.Series[i]
		if cur.RequestedBy == client && cur.State != Inactive && !set[cur.SeriesKey] {
			cur.State, cur.WithdrawnAt = Inactive, now
			out.Withdrawn, out.Changed = append(out.Withdrawn, *cur), true
		}
	}
	return out
}

func sameEnrollment(a, b Enrollment) bool {
	return a.SeriesKey == b.SeriesKey && a.From == b.From && a.State == b.State && a.EnrolledAt.Equal(b.EnrolledAt) &&
		a.WithdrawnAt.Equal(b.WithdrawnAt) && a.RequestedBy == b.RequestedBy && sameGap(a.UnfetchedHistory, b.UnfetchedHistory)
}

func sameGap(a, b *HistoryGap) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.From == b.From && a.To.Equal(b.To)
}

// NormalSeriesKey trims a series' names and lower-cases its interval, as Enroll
// does.
func NormalSeriesKey(k SeriesKey) SeriesKey {
	return SeriesKey{Source: strings.TrimSpace(k.Source), Instrument: strings.TrimSpace(k.Instrument),
		Interval: strings.ToLower(strings.TrimSpace(k.Interval))}
}

// ValidateEnrollment checks the form of a series and its history start, as
// Enroll does: names that can be path components and a YYYY-MM-DD date.
func ValidateEnrollment(k SeriesKey, from string) error { return validEnrollment(k, from) }

// UnfetchedHistory is the history wanted from from (YYYY-MM-DD) that a series
// whose earliest canonical bar opens at firstBar does not hold, judged at now:
// nil when firstBar is zero (no bar yet) or when the calendar expects no bar
// before it from from. An OANDA series is judged by the FX calendar and its
// known provider holes (canonical.LatestExpected), a trade-price series by the
// US equity sessions (canonical.FirstUSEquitySessionIn).
func UnfetchedHistory(k SeriesKey, from string, firstBar, now time.Time) (*HistoryGap, error) {
	if firstBar.IsZero() {
		return nil, nil
	}
	start, err := time.Parse(time.DateOnly, from)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: from %q is not YYYY-MM-DD", ErrInvalidEnrollment, k, from)
	}
	if !firstBar.After(start) {
		return nil, nil
	}
	var missing bool
	if !isTradeSeries(k) {
		i := canonical.Interval(k.Interval)
		// The latest bar expected and available by the time the first bar opens:
		// if it opens on or after from, the series lacks it.
		prev, err := canonical.LatestExpected(i, firstBar, func(open time.Time) (bool, error) {
			return canonical.InKnownHole(k.Source, k.Instrument, i, open)
		})
		if err != nil {
			return nil, err
		}
		missing = !prev.Before(start)
	} else {
		_, ok, err := canonical.FirstUSEquitySessionIn(canonical.PolicyUSEquityCloseV2, start, firstBar, now)
		if err != nil {
			return nil, err
		}
		missing = ok
	}
	if !missing {
		return nil, nil
	}
	return &HistoryGap{From: from, To: firstBar.UTC()}, nil
}

// isTradeSeries reports whether a series is trade-price data, judged by the US
// equity calendar: one whose market rules Trader has (a profile) or a composed
// one. Every other series is quote (FX) data.
func isTradeSeries(k SeriesKey) bool {
	id := seriesID{k.Source, k.Instrument, k.Interval}
	_, profiled := profiles[id]
	_, composed := compositions[id]
	return profiled || composed
}
