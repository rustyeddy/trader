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

// TradeGapsWith is USEquityGapsWith for the named calendar.
func TradeGapsWith(calendar string, bars []marketdata.Bar, known func(open time.Time) (bool, error)) ([]Gap, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return USEquityGapsWith(bars, known)
	default:
		return nil, unknownCalendar(calendar)
	}
}

// LatestTradeSession is LatestUSEquitySession for the named calendar.
func LatestTradeSession(calendar, policy string, now time.Time) (Session, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return LatestUSEquitySession(policy, now)
	default:
		return Session{}, unknownCalendar(calendar)
	}
}

// FirstTradeSessionIn is FirstUSEquitySessionIn for the named calendar.
func FirstTradeSessionIn(calendar, policy string, from, to, now time.Time) (Session, bool, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return FirstUSEquitySessionIn(policy, from, to, now)
	default:
		return Session{}, false, unknownCalendar(calendar)
	}
}

// CountTradeExpected is CountUSEquityExpected for the named calendar.
func CountTradeExpected(calendar, policy string, from, to, now time.Time, known func(open time.Time) (bool, error)) (int, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return CountUSEquityExpected(policy, from, to, now, known)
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
	default:
		return time.Time{}, time.Time{}, unknownCalendar(calendar)
	}
}

// NextTradeOpening is NextUSEquityOpening for the named calendar.
func NextTradeOpening(calendar string, t time.Time) (time.Time, error) {
	switch calendar {
	case CalendarUSEquityV3:
		return NextUSEquityOpening(t)
	default:
		return time.Time{}, unknownCalendar(calendar)
	}
}
