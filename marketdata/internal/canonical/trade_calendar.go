package canonical

import (
	"errors"
	"fmt"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// ErrUnknownCalendar reports a calendar name Trader has no trade calendar for.
// There is no default calendar: an empty name is unknown too.
var ErrUnknownCalendar = errors.New("canonical: unknown calendar")

// unknownCalendar is ErrUnknownCalendar with the name.
func unknownCalendar(calendar string) error {
	return fmt.Errorf("%w: %q", ErrUnknownCalendar, calendar)
}

// The functions below choose a trade calendar by name. Those that take an
// instrument need it for CalendarCMEEquityIndexV1, whose hours end with the
// contract, which instrument names (marketdata.ParseFuturesContract), and the
// interval they take says whether the bars are hourly or daily; the US equity
// calendar ignores both. Under the CME calendar the policy is ignored too: an
// hourly bar is available when its hour ends, and a daily (D1) bar when the
// last expected hour of its session does.

// TradeSession is USEquitySession for the named calendar.
func TradeSession(calendar string, year int, month time.Month, day int) (Session, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return USEquitySession(year, month, day)
	default:
		return Session{}, unknownCalendar(calendar)
	}
}

// TradeSessionAt is USEquitySessionAt for the named calendar.
func TradeSessionAt(calendar string, open time.Time) (Session, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return USEquitySessionAt(open)
	default:
		return Session{}, unknownCalendar(calendar)
	}
}

// TradeGapsWith is USEquityGapsWith for the named calendar. Under the CME
// calendar it is CMEEquityIndexGapsWith for hourly bars; daily bars open at
// session opens (ErrNonSession otherwise), and the missing bars are the sessions
// between two of them.
func TradeGapsWith(calendar, instrument string, interval Interval, bars []marketdata.Bar, known func(open time.Time) (bool, error)) ([]Gap, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return USEquityGapsWith(bars, known)
	case CalendarCMEEquityIndexV1:
		c, err := cmeContractOf(instrument)
		if err != nil {
			return nil, err
		}
		if interval == D1 {
			return cmeDailyGaps(c, bars, known)
		}
		return CMEEquityIndexGapsWith(c, bars, known)
	default:
		return nil, unknownCalendar(calendar)
	}
}

// LatestTradeSession is LatestUSEquitySession for the named calendar. Under the
// CME calendar it is the latest expected hour of the contract, or for D1 its
// latest session, that is over at now, as a Session; an expired contract has one
// after the calendar's end too, and a contract still trading then is
// ErrOutsideCalendar for a now past it.
func LatestTradeSession(calendar, instrument string, interval Interval, policy string, now time.Time) (Session, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return LatestUSEquitySession(policy, now)
	case CalendarCMEEquityIndexV1:
		if interval == D1 {
			return latestCMESession(instrument, now)
		}
		return latestCMEHour(instrument, now)
	default:
		return Session{}, unknownCalendar(calendar)
	}
}

// FirstTradeSessionIn is FirstUSEquitySessionIn for the named calendar. Under the
// CME calendar it is the first expected hour of the contract, or for D1 its first
// session, that opens in [from, to) and is over at now.
func FirstTradeSessionIn(calendar, instrument string, interval Interval, policy string, from, to, now time.Time) (Session, bool, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return FirstUSEquitySessionIn(policy, from, to, now)
	case CalendarCMEEquityIndexV1:
		var s Session
		found := false
		var err error
		if interval == D1 {
			err = cmeSessionsIn(instrument, from, to, now, func(first Session) (bool, error) {
				s, found = first, true
				return false, nil
			})
		} else {
			err = cmeExpectedIn(instrument, from, to, now, func(h time.Time) (bool, error) {
				s, found = cmeSessionOfHour(h), true
				return false, nil
			})
		}
		if err != nil {
			return Session{}, false, err
		}
		return s, found, nil
	default:
		return Session{}, false, unknownCalendar(calendar)
	}
}

// CountTradeExpected is CountUSEquityExpected for the named calendar. Under the
// CME calendar it counts the expected hours of the contract, or for D1 its
// sessions, that open in [from, to), are over at now and that known does not say
// the provider lacks.
func CountTradeExpected(calendar, instrument string, interval Interval, policy string, from, to, now time.Time, known func(open time.Time) (bool, error)) (int, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return CountUSEquityExpected(policy, from, to, now, known)
	case CalendarCMEEquityIndexV1:
		n := 0
		count := func(open time.Time) (bool, error) {
			if known != nil {
				hole, err := known(open)
				if err != nil || hole {
					return true, err
				}
			}
			n++
			return true, nil
		}
		var err error
		if interval == D1 {
			err = cmeSessionsIn(instrument, from, to, now, func(s Session) (bool, error) { return count(s.Open) })
		} else {
			err = cmeExpectedIn(instrument, from, to, now, count)
		}
		if err != nil {
			return 0, err
		}
		return n, nil
	default:
		return 0, unknownCalendar(calendar)
	}
}

// TradeCalendarSpan is USEquityCalendarSpan for the named calendar.
func TradeCalendarSpan(calendar string) (from, to time.Time, err error) {
	switch calendar {
	case CalendarUSEquityV3:
		from, to = USEquityCalendarSpan()
		return from, to, nil
	case CalendarCMEEquityIndexV1:
		ny, err := newYork()
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("canonical: %w", err)
		}
		from, to = cmeBounds(ny)
		return from, to, nil
	default:
		return time.Time{}, time.Time{}, unknownCalendar(calendar)
	}
}

// NextTradeOpening is NextUSEquityOpening for the named calendar. Under the CME
// calendar it is the first hour, or for D1 the first session open, at or after t
// that can hold a bar of the contract: outside the calendar's span only the
// regular week is known, and at or after the contract's last trade there is
// none, which is a time in the year 9999.
func NextTradeOpening(calendar, instrument string, interval Interval, t time.Time) (time.Time, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return NextUSEquityOpening(t)
	case CalendarCMEEquityIndexV1:
		if interval == D1 {
			return nextCMESessionOpening(instrument, t)
		}
		return nextCMEOpening(instrument, t)
	default:
		return time.Time{}, unknownCalendar(calendar)
	}
}
