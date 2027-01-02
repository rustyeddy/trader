package canonical

import (
	"bufio"
	"bytes"
	_ "embed" // cmeEquityIndexCalendarCSV
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// CalendarCMEEquityIndexV1 names the calendar and hourly trading hours of ES and
// MES (ADR-103): CME trade dates 2023-12-01 to 2024-12-31. Regular hours are
// 18:00 to 17:00 New York, Sunday to Friday, and the embedded table lists the
// full closures, the 13:00 halts and the 13:15 early closes. Its hours agree
// with CME's status messages for the whole span (#909); unscheduled halts of
// seconds are not listed.
const CalendarCMEEquityIndexV1 = "cme-equity-index-v1"

//go:embed cme_equity_index_calendar_v1.csv
var cmeEquityIndexCalendarCSV []byte

// dayHalt is a date whose session halts at 13:00 New York and belongs to the next
// trade date.
const dayHalt dayKind = "halt"

// The hours of CalendarCMEEquityIndexV1, New York. A limit is the first hour of
// the day at which no bar is expected before the evening opening.
const (
	cmeOpenHour   = 18 // the evening opening
	cmeCloseHour  = 17 // the regular close
	cmeHaltHour   = 13 // the halt of a holiday
	cmeEarlyLimit = 14 // the 13:00 hour holds the 13:15 close
)

// The trade dates CalendarCMEEquityIndexV1 covers, inclusive, at UTC midnight.
var (
	cmeFirstDate = time.Date(2023, time.December, 1, 0, 0, 0, 0, time.UTC)
	cmeLastDate  = time.Date(2024, time.December, 31, 0, 0, 0, 0, time.UTC)
)

// CMEContract is a futures contract month. Its trading ends at 09:30 New York on
// the third Friday of that month.
type CMEContract struct {
	Year  int
	Month time.Month
}

// lastTrade returns when trading in c ends, or ErrMalformedData when c is not a
// contract month. A contract year further than one past the covered trade dates
// is held at that year: its last trade is after every covered time either way,
// and a very large year would overflow time.Time into the past.
func (c CMEContract) lastTrade(ny *time.Location) (time.Time, error) {
	if c.Year < 1 || c.Month < time.January || c.Month > time.December {
		return time.Time{}, fmt.Errorf("%w: contract year %d month %d", ErrMalformedData, c.Year, int(c.Month))
	}
	return cmeExpiry(min(c.Year, cmeLastDate.Year()+1), c.Month, ny), nil
}

// cmeExpiry is 09:30 New York on the third Friday of month in year, which must be
// small enough for time.Time: a symbol's four digits always are.
func cmeExpiry(year int, month time.Month, ny *time.Location) time.Time {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	friday := 1 + (int(time.Friday)-int(first.Weekday())+7)%7
	return time.Date(year, month, friday+14, 9, 30, 0, 0, ny)
}

// CMESession is the session of one CME trade date, in UTC.
type CMESession struct {
	// Open is when the session opens.
	Open time.Time
	// Close is when the session closes, or when the contract stops trading if
	// that is earlier.
	Close time.Time
	// LastHour is the opening time of the last expected hourly bar.
	LastHour time.Time
}

var cmeEquityIndexCalendar = sync.OnceValues(func() (map[string]dayKind, error) {
	return parseCMECalendar(cmeEquityIndexCalendarCSV)
})

// parseCMECalendar reads the table: comment lines starting with '#', among them
// one "# source <key> <url>" per publication, then the header
// date,kind,source,cme and one row per date. It is strict, since a wrong entry
// would silently move or excuse a bar: dates must be weekdays inside the covered
// trade dates, ascending and listed once, the kind known and the sources
// declared. The cme field may be empty.
func parseCMECalendar(data []byte) (map[string]dayKind, error) {
	out := map[string]dayKind{}
	sources := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	var prev string
	sawHeader := false
	n := 0
	for sc.Scan() {
		n++
		bad := func(format string, args ...any) error {
			return fmt.Errorf("CME calendar line %d: %s", n, fmt.Sprintf(format, args...))
		}
		line := strings.TrimSpace(sc.Text())
		// A bare "# source" is a malformed declaration, not a comment.
		if rest, ok := strings.CutPrefix(line, "# source"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			f := strings.Fields(rest)
			if len(f) != 2 || sources[f[0]] || !isWebURL(f[1]) {
				return nil, bad("a source needs a new key and a URL")
			}
			sources[f[0]] = true
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !sawHeader {
			if line != "date,kind,source,cme" {
				return nil, bad("want the header date,kind,source,cme")
			}
			sawHeader = true
			continue
		}
		f := strings.Split(line, ",")
		if len(f) != 4 {
			return nil, bad("want 4 fields, got %d", len(f))
		}
		date, err := time.Parse(time.DateOnly, f[0])
		if err != nil {
			return nil, bad("date: %v", err)
		}
		switch kind := dayKind(f[1]); {
		case date.Before(cmeFirstDate) || date.After(cmeLastDate):
			return nil, bad("%s is outside %s to %s", f[0],
				cmeFirstDate.Format(time.DateOnly), cmeLastDate.Format(time.DateOnly))
		case isWeekend(date):
			return nil, bad("%s is a weekend", f[0])
		case f[0] <= prev:
			return nil, bad("%s is not after the date before it", f[0])
		case kind != dayClosed && kind != dayHalt && kind != dayEarly:
			return nil, bad("kind %q is not closed, halt or early", f[1])
		case !sources[f[2]]:
			return nil, bad("source %q is not declared", f[2])
		case f[3] != "" && !sources[f[3]]:
			return nil, bad("cme source %q is not declared", f[3])
		default:
			out[f[0]], prev = kind, f[0]
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !sawHeader {
		return nil, errors.New("CME calendar: no header")
	}
	return out, nil
}

// isWebURL reports whether s is an absolute http or https URL with a host.
func isWebURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// cmeLoad returns what the functions of the calendar need: the pinned zone, the
// last trade of c and the listed dates.
func cmeLoad(c CMEContract) (*time.Location, time.Time, map[string]dayKind, error) {
	ny, err := newYork()
	if err != nil {
		return nil, time.Time{}, nil, fmt.Errorf("canonical: %w", err)
	}
	last, err := c.lastTrade(ny)
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	days, err := cmeEquityIndexCalendar()
	if err != nil {
		return nil, time.Time{}, nil, fmt.Errorf("canonical: %w", err)
	}
	return ny, last, days, nil
}

// cmeTrades reports whether date (UTC midnight) has a daytime session: a Monday
// to Friday that is not closed.
func cmeTrades(days map[string]dayKind, date time.Time) bool {
	return !isWeekend(date) && days[date.Format(time.DateOnly)] != dayClosed
}

// CMEEquityIndexExpected reports whether an hourly bar of contract c opening at
// open is expected under CalendarCMEEquityIndexV1. It returns ErrMalformedData
// for an invalid contract, ErrMisaligned when open is not on the hour and
// ErrOutsideCalendar when open is outside [2023-11-30 18:00, 2024-12-31 18:00)
// New York.
func CMEEquityIndexExpected(c CMEContract, open time.Time) (bool, error) {
	ny, last, days, err := cmeLoad(c)
	if err != nil {
		return false, err
	}
	aligned, err := Aligned(H1, open)
	if err != nil {
		return false, err
	}
	if !aligned {
		return false, fmt.Errorf("%w: %s is not on the hour", ErrMisaligned, open.UTC().Format(time.RFC3339Nano))
	}
	from, to := cmeBounds(ny)
	if open.Before(from) || !open.Before(to) {
		return false, fmt.Errorf("%w: %s, %s covers [%s, %s)", ErrOutsideCalendar, open.UTC().Format(time.RFC3339),
			CalendarCMEEquityIndexV1, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	}
	if !open.Before(last) {
		return false, nil
	}
	local := open.In(ny)
	y, m, d := local.Date()
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	switch h := local.Hour(); {
	case h >= cmeOpenHour: // the evening belongs to the next date's session
		return cmeTrades(days, date.AddDate(0, 0, 1)), nil
	case h >= cmeCloseHour:
		return false, nil
	default:
		limit := cmeCloseHour
		switch days[date.Format(time.DateOnly)] {
		case dayHalt:
			limit = cmeHaltHour
		case dayEarly:
			limit = cmeEarlyLimit
		}
		return cmeTrades(days, date) && h < limit, nil
	}
}

// CMEEquityIndexTradeDate returns the CME trade date, at UTC midnight, of the
// hour of contract c opening at open: its New York date, or the next one for an
// evening hour, moved past any date whose session halts for a holiday. An hour
// at which no bar is expected is ErrNonSession, and the errors of
// CMEEquityIndexExpected pass through.
func CMEEquityIndexTradeDate(c CMEContract, open time.Time) (time.Time, error) {
	expected, err := CMEEquityIndexExpected(c, open)
	if err != nil {
		return time.Time{}, err
	}
	if !expected {
		return time.Time{}, fmt.Errorf("%w: no bar is expected at %s", ErrNonSession, open.UTC().Format(time.RFC3339))
	}
	ny, _, days, err := cmeLoad(c)
	if err != nil {
		return time.Time{}, err
	}
	local := open.In(ny)
	y, m, d := local.Date()
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if local.Hour() >= cmeOpenHour {
		date = date.AddDate(0, 0, 1)
	}
	for days[date.Format(time.DateOnly)] == dayHalt {
		date = date.AddDate(0, 0, 1)
	}
	return date, nil
}

// cmeBounds is the span [from, to) of opening times the calendar can judge.
func cmeBounds(ny *time.Location) (from, to time.Time) {
	from = time.Date(cmeFirstDate.Year(), cmeFirstDate.Month(), cmeFirstDate.Day()-1, cmeOpenHour, 0, 0, 0, ny).UTC()
	to = time.Date(cmeLastDate.Year(), cmeLastDate.Month(), cmeLastDate.Day(), cmeOpenHour, 0, 0, 0, ny).UTC()
	return from, to
}

// cmeContractOf is the contract month a Trader symbol such as ESH2024 names, or
// ErrMalformedData.
func cmeContractOf(symbol string) (CMEContract, error) {
	c, err := marketdata.ParseFuturesContract(symbol)
	if err != nil {
		return CMEContract{}, fmt.Errorf("%w: %w", ErrMalformedData, err)
	}
	return CMEContract{Year: c.Year, Month: c.Month}, nil
}

// cmeFarFuture stands for "never": no bar opens at or after it.
var cmeFarFuture = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

// cmeDispatch is what the calendar dispatch needs of an instrument: its contract,
// the pinned zone and when its trading ends. The end is that of the contract's own
// year, also past the calendar, where lastTrade holds it at an earlier one.
func cmeDispatch(instrument string) (c CMEContract, ny *time.Location, last time.Time, err error) {
	if c, err = cmeContractOf(instrument); err != nil {
		return c, nil, time.Time{}, err
	}
	if ny, _, _, err = cmeLoad(c); err != nil {
		return c, nil, time.Time{}, err
	}
	return c, ny, cmeExpiry(c.Year, c.Month, ny), nil
}

// ceilHour is the first whole hour at or after t, in UTC.
func ceilHour(t time.Time) time.Time {
	h := t.UTC().Truncate(time.Hour)
	if h.Before(t) {
		h = h.Add(time.Hour)
	}
	return h
}

// cmeExpectedIn calls visit, in order, with each hour h of instrument that a bar
// is expected at, with from <= h < to, h before the contract's last trade and the
// hour over by now, until visit returns false.
func cmeExpectedIn(instrument string, from, to, now time.Time, visit func(h time.Time) (bool, error)) error {
	c, _, last, err := cmeDispatch(instrument)
	if err != nil {
		return err
	}
	to = minTime(to, last)
	for h := ceilHour(from); h.Before(to) && !h.Add(time.Hour).After(now); h = h.Add(time.Hour) {
		expected, err := CMEEquityIndexExpected(c, h)
		if err != nil {
			return err
		}
		if !expected {
			continue
		}
		more, err := visit(h)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

// cmeSessionOfHour is the Session of the hourly bar opening at h: it closes, and
// is available, when the hour ends.
func cmeSessionOfHour(h time.Time) Session {
	end := h.Add(time.Hour)
	return Session{Open: h, Close: end, Available: end}
}

// latestCMEHour is LatestTradeSession for the CME calendar.
func latestCMEHour(instrument string, now time.Time) (Session, error) {
	c, ny, last, err := cmeDispatch(instrument)
	if err != nil {
		return Session{}, err
	}
	// A contract still trading at the calendar's end has hours after it that the
	// calendar cannot judge, so no hour is known to be the latest.
	if _, end := cmeBounds(ny); last.After(end) && now.After(end) {
		return Session{}, fmt.Errorf("%w: %s, %s ends at %s", ErrOutsideCalendar, now.UTC().Format(time.RFC3339),
			CalendarCMEEquityIndexV1, end.UTC().Format(time.RFC3339))
	}
	h := now.UTC().Add(-time.Hour).Truncate(time.Hour)
	// The last hour that opens before the contract's last trade.
	h = minTime(h, last.Add(-time.Nanosecond).UTC().Truncate(time.Hour))
	// Before the calendar's first hour CMEEquityIndexExpected fails, so the walk
	// ends.
	for ; ; h = h.Add(-time.Hour) {
		expected, err := CMEEquityIndexExpected(c, h)
		if err != nil {
			return Session{}, err
		}
		if expected {
			return cmeSessionOfHour(h), nil
		}
	}
}

// nextCMEOpening is NextTradeOpening for the CME calendar.
func nextCMEOpening(instrument string, t time.Time) (time.Time, error) {
	c, ny, last, err := cmeDispatch(instrument)
	if err != nil {
		return time.Time{}, err
	}
	from, to := cmeBounds(ny)
	for h := ceilHour(t); h.Before(last); h = h.Add(time.Hour) {
		if !h.Before(from) && h.Before(to) {
			expected, err := CMEEquityIndexExpected(c, h)
			if err != nil {
				return time.Time{}, err
			}
			if expected {
				return h, nil
			}
			continue
		}
		if cmeRegularHour(h.In(ny)) {
			return h, nil
		}
	}
	return cmeFarFuture, nil
}

// cmeRegularHour reports whether the New York wall time local is in the regular
// week: Sunday 18:00 to Friday 17:00, without the daily 17:00 hour. It is for
// times the calendar does not cover.
func cmeRegularHour(local time.Time) bool {
	h := local.Hour()
	switch local.Weekday() {
	case time.Saturday:
		return false
	case time.Sunday:
		return h >= cmeOpenHour
	case time.Friday:
		return h < cmeCloseHour
	}
	return h != cmeCloseHour
}

// CMEEquityIndexSession returns the session of the CME trade date year-month-day
// for contract c under CalendarCMEEquityIndexV1. A date whose session halts for
// a holiday is not a trade date: the next trade date's session opens before it.
// It returns ErrMalformedData for an invalid contract, ErrOutsideCalendar for a
// date the calendar does not cover, including one that does not exist, and
// ErrNonSession for a weekend, a closure, a holiday halt or a session after the
// contract's last trade.
func CMEEquityIndexSession(c CMEContract, year int, month time.Month, day int) (CMESession, error) {
	ny, last, days, err := cmeLoad(c)
	if err != nil {
		return CMESession{}, err
	}
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	text := date.Format(time.DateOnly)
	if date.Year() != year || date.Month() != month || date.Day() != day || date.Before(cmeFirstDate) || date.After(cmeLastDate) {
		return CMESession{}, fmt.Errorf("%w: %04d-%02d-%02d, %s covers %s to %s", ErrOutsideCalendar,
			year, int(month), day, CalendarCMEEquityIndexV1,
			cmeFirstDate.Format(time.DateOnly), cmeLastDate.Format(time.DateOnly))
	}
	if !cmeTrades(days, date) || days[text] == dayHalt {
		return CMESession{}, fmt.Errorf("%w: %s", ErrNonSession, text)
	}
	first := date
	for days[first.AddDate(0, 0, -1).Format(time.DateOnly)] == dayHalt {
		first = first.AddDate(0, 0, -1)
	}
	open := time.Date(first.Year(), first.Month(), first.Day()-1, cmeOpenHour, 0, 0, 0, ny)
	if !open.Before(last) {
		return CMESession{}, fmt.Errorf("%w: %s, the contract %04d-%02d has expired", ErrNonSession,
			text, c.Year, int(c.Month))
	}
	end := time.Date(year, month, day, cmeCloseHour, 0, 0, 0, ny)
	if days[text] == dayEarly {
		end = time.Date(year, month, day, cmeHaltHour, 15, 0, 0, ny)
	}
	if last.Before(end) {
		end = last
	}
	return CMESession{
		Open:     open.UTC(),
		Close:    end.UTC(),
		LastHour: end.Add(-time.Minute).UTC().Truncate(time.Hour),
	}, nil
}

// CMEEquityIndexGapsWith returns the interior gaps of the hourly bars of contract
// c, which must be in ascending order and open at hours CMEEquityIndexExpected
// expects (ErrNonSession otherwise): every run of expected hours with no bar
// between two stored bars. Hours that are not expected are neither counted nor
// split a run. A missing hour is classified KnownHole when known says the
// provider does not have it (nil: none are) and Open otherwise; a run splits
// where the classification changes. Each gap starts at its first missing hour
// and ends at the next expected hour after it, the first of the next run or the
// next stored bar. Bars out of order are not detected.
func CMEEquityIndexGapsWith(c CMEContract, bars []marketdata.Bar, known func(open time.Time) (bool, error)) ([]Gap, error) {
	if _, _, _, err := cmeLoad(c); err != nil {
		return nil, err
	}
	var gaps []Gap
	for n := range bars {
		expected, err := CMEEquityIndexExpected(c, bars[n].Time)
		if err != nil {
			return nil, err
		}
		if !expected {
			return nil, fmt.Errorf("%w: no bar is expected at %s", ErrNonSession, bars[n].Time.UTC().Format(time.RFC3339))
		}
		if n == 0 {
			continue
		}
		run := -1 // the index in gaps of the run the last missing hour extended
		for t := bars[n-1].Time.UTC().Add(time.Hour); t.Before(bars[n].Time); t = t.Add(time.Hour) {
			expected, err := CMEEquityIndexExpected(c, t)
			if err != nil {
				return nil, err
			}
			if !expected {
				continue
			}
			class := Open
			if known != nil {
				hole, err := known(t)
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
				gaps[run].End = t
			}
			gaps = append(gaps, Gap{Start: t, Closure: class, Bars: 1})
			run = len(gaps) - 1
		}
		if run >= 0 {
			gaps[run].End = bars[n].Time.UTC()
		}
	}
	return gaps, nil
}
