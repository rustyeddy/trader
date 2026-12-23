package canonical

import (
	"errors"
	"fmt"
	"time"
)

// CountExpected counts the bars of interval i that the FX calendar expects, that
// open in [from, to) and that are available at now under PolicyScheduledCloseV1.
// A bar the weekly close or a holiday window explains (ClosureAt), or that known
// says the provider does not have (nil: none), is not expected.
func CountExpected(i Interval, from, to, now time.Time, known func(open time.Time) (bool, error)) (int, error) {
	if !i.Valid() {
		return 0, fmt.Errorf("%w: %q", ErrUnsupportedInterval, string(i))
	}
	open := from.UTC().Truncate(time.Hour) // the first H1 boundary at or after from
	if open.Before(from) {
		open = open.Add(time.Hour)
	}
	if i == D1 {
		ny, err := newYork()
		if err != nil {
			return 0, fmt.Errorf("canonical: %w", err)
		}
		l := from.In(ny)
		open = time.Date(l.Year(), l.Month(), l.Day(), sessionHour, 0, 0, 0, ny)
		if open.Before(from) {
			open = time.Date(l.Year(), l.Month(), l.Day()+1, sessionHour, 0, 0, 0, ny)
		}
		open = open.UTC()
	}
	n := 0
	for open.Before(to) {
		available, err := AvailableAt(i, open)
		if err != nil {
			return 0, err
		}
		if available.After(now) {
			break // so is every later bar
		}
		c, err := ClosureAt(i, open)
		if err != nil {
			return 0, err
		}
		if c == Open {
			hole := false
			if known != nil {
				if hole, err = known(open); err != nil {
					return 0, err
				}
			}
			if !hole {
				n++
			}
		}
		if open, err = nextOpen(i, open); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// CountUSEquityExpected counts the sessions of CalendarUSEquityV3 whose daily bar
// opens in [from, to) and is available at now under policy (TradeAvailable).
// Weekends and full closures are not sessions, and a session known says the
// provider does not have (a known provider hole; nil: none) is not counted, as
// for CountExpected. It reports ErrOutsideCalendar when the count reaches a date
// the calendar does not cover.
func CountUSEquityExpected(policy string, from, to, now time.Time, known func(open time.Time) (bool, error)) (int, error) {
	ny, err := newYork()
	if err != nil {
		return 0, fmt.Errorf("canonical: %w", err)
	}
	y, m, d := from.In(ny).Date()
	n := 0
	// A date that starts after now has no bar available, so the calendar is not
	// asked about it.
	for day := time.Date(y, m, d, 0, 0, 0, 0, ny); day.Before(to) && !day.After(now); day = day.AddDate(0, 0, 1) {
		// The calendar is asked only about dates whose session would open in the
		// range, so a range at the edge of what it covers is counted.
		open := time.Date(day.Year(), day.Month(), day.Day(), 9, 30, 0, 0, ny)
		if open.Before(from) {
			continue
		}
		if !open.Before(to) {
			break
		}
		s, err := USEquitySession(day.Year(), day.Month(), day.Day())
		if errors.Is(err, ErrNonSession) {
			continue
		}
		if err != nil {
			return 0, err
		}
		available, err := TradeAvailable(policy, s)
		if err != nil {
			return 0, err
		}
		if available.After(now) {
			break
		}
		if known != nil {
			hole, err := known(s.Open)
			if err != nil {
				return 0, err
			}
			if hole {
				continue
			}
		}
		n++
	}
	return n, nil
}
