package canonical

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// PolicyCMESessionCloseV1 names the availability rule of CME daily bars: a bar is
// available when the last expected hour of its session ends (ADR-103).
const PolicyCMESessionCloseV1 = "cme-session-close-v1"

// The functions below are the calendar dispatch of CME daily bars: one bar per
// session of a trade date (CMEEquityIndexSession), opening when the session opens
// and available under PolicyCMESessionCloseV1.

// cmeDailySession is the Session of the daily bar of s.
func cmeDailySession(s CMESession) Session {
	return Session{Open: s.Open, Close: s.Close, Available: s.LastHour.Add(time.Hour)}
}

// cmeSessionAt is the session of contract c that opens at open. A time at which
// no session opens is ErrNonSession, one off the hour included (it is
// ErrMisaligned too); the other errors of CMEEquityIndexExpected pass through.
func cmeSessionAt(c CMEContract, open time.Time) (Session, error) {
	date, err := CMEEquityIndexTradeDate(c, open)
	if errors.Is(err, ErrMisaligned) {
		return Session{}, fmt.Errorf("%w: no session opens off the hour: %w", ErrNonSession, err)
	}
	if err != nil {
		return Session{}, err
	}
	s, err := CMEEquityIndexSession(c, date.Year(), date.Month(), date.Day())
	if err != nil {
		return Session{}, err
	}
	if !s.Open.Equal(open) {
		return Session{}, fmt.Errorf("%w: no session opens at %s", ErrNonSession, open.UTC().Format(time.RFC3339))
	}
	return cmeDailySession(s), nil
}

// cmeSessions returns, in order, every session of contract c that the calendar
// covers.
func cmeSessions(c CMEContract) ([]Session, error) {
	var out []Session
	for date := cmeFirstDate; !date.After(cmeLastDate); date = date.AddDate(0, 0, 1) {
		s, err := CMEEquityIndexSession(c, date.Year(), date.Month(), date.Day())
		if errors.Is(err, ErrNonSession) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, cmeDailySession(s))
	}
	return out, nil
}

// cmeDailyGaps is CMEEquityIndexGapsWith for daily bars, which open at session
// opens: the missing bars are the sessions between two stored bars, and Bars
// counts sessions.
func cmeDailyGaps(c CMEContract, bars []marketdata.Bar, known func(open time.Time) (bool, error)) ([]Gap, error) {
	sessions, err := cmeSessions(c)
	if err != nil {
		return nil, err
	}
	var gaps []Gap
	prev := 0 // the index in sessions of the bar before
	for n := range bars {
		s, err := cmeSessionAt(c, bars[n].Time)
		if err != nil {
			return nil, err
		}
		at, _ := slices.BinarySearchFunc(sessions, s.Open, func(a Session, t time.Time) int { return a.Open.Compare(t) })
		if n == 0 {
			prev = at
			continue
		}
		run := -1 // the index in gaps of the run the last missing session extended
		for i := prev + 1; i < at; i++ {
			open := sessions[i].Open
			class := Open
			if known != nil {
				hole, err := known(open)
				if err != nil {
					return nil, err
				}
				if hole {
					class = KnownHole
				}
			}
			if run >= 0 && gaps[run].Closure == class {
				gaps[run].Bars++
				continue
			}
			if run >= 0 {
				gaps[run].End = open
			}
			gaps = append(gaps, Gap{Start: open, Closure: class, Bars: 1})
			run = len(gaps) - 1
		}
		if run >= 0 {
			gaps[run].End = s.Open
		}
		prev = at
	}
	return gaps, nil
}

// latestCMESession is LatestTradeSession for CME daily bars.
func latestCMESession(instrument string, now time.Time) (Session, error) {
	c, ny, last, err := cmeDispatch(instrument)
	if err != nil {
		return Session{}, err
	}
	// As for latestCMEHour: a contract still trading at the calendar's end has
	// sessions after it that the calendar cannot judge.
	_, end := cmeBounds(ny)
	if last.After(end) && now.After(end) {
		return Session{}, fmt.Errorf("%w: %s, %s ends at %s", ErrOutsideCalendar, now.UTC().Format(time.RFC3339),
			CalendarCMEEquityIndexV1, end.UTC().Format(time.RFC3339))
	}
	sessions, err := cmeSessions(c)
	if err != nil {
		return Session{}, err
	}
	for i := len(sessions) - 1; i >= 0; i-- {
		if s := sessions[i]; !s.Available.After(now) && s.Open.Before(last) {
			return s, nil
		}
	}
	return Session{}, fmt.Errorf("%w: no session of %s is over at %s", ErrOutsideCalendar, instrument,
		now.UTC().Format(time.RFC3339))
}

// cmeSessionsIn calls visit, in order, with each session of instrument that
// opens in [from, to) and is available at now, until visit returns false. A
// span, cut at now and at the contract's last trade, that is not empty and
// reaches outside the calendar is ErrOutsideCalendar.
func cmeSessionsIn(instrument string, from, to, now time.Time, visit func(s Session) (bool, error)) error {
	c, ny, last, err := cmeDispatch(instrument)
	if err != nil {
		return err
	}
	to = minTime(to, last)
	if end := minTime(to, now); from.Before(end) {
		if first, limit := cmeBounds(ny); from.Before(first) || end.After(limit) {
			return fmt.Errorf("%w: [%s, %s), %s covers [%s, %s)", ErrOutsideCalendar,
				from.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), CalendarCMEEquityIndexV1,
				first.Format(time.RFC3339), limit.Format(time.RFC3339))
		}
	}
	sessions, err := cmeSessions(c)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.Open.Before(from) || !s.Open.Before(to) || s.Available.After(now) {
			continue
		}
		more, err := visit(s)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

// nextCMESessionOpening is NextTradeOpening for CME daily bars.
func nextCMESessionOpening(instrument string, t time.Time) (time.Time, error) {
	c, ny, last, err := cmeDispatch(instrument)
	if err != nil {
		return time.Time{}, err
	}
	beforeLast := func(open time.Time) time.Time {
		if open.Before(last) {
			return open
		}
		return cmeFarFuture
	}
	from, to := cmeBounds(ny)
	if t.Before(from) {
		if open := cmeEveningFrom(t, ny); open.Before(from) {
			return beforeLast(open), nil
		}
		t = from
	}
	if t.Before(to) {
		sessions, err := cmeSessions(c)
		if err != nil {
			return time.Time{}, err
		}
		for _, s := range sessions {
			if !s.Open.Before(t) {
				return beforeLast(s.Open), nil
			}
		}
		t = to
	}
	return beforeLast(cmeEveningFrom(t, ny)), nil
}

// cmeEveningFrom is the first regular evening opening, 18:00 New York on a
// Sunday to a Thursday, at or after t. It is for times the calendar does not
// cover.
func cmeEveningFrom(t time.Time, ny *time.Location) time.Time {
	y, m, d := t.In(ny).Date()
	for ; ; d++ {
		open := time.Date(y, m, d, cmeOpenHour, 0, 0, 0, ny)
		if wd := open.Weekday(); wd != time.Friday && wd != time.Saturday && !open.Before(t) {
			return open.UTC()
		}
	}
}
