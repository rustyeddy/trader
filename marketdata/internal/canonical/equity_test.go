package canonical

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func minute(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

// The dates ADR-095 section 4 requires, with UTC times.
func TestUSEquitySession_ADRFixtures(t *testing.T) {
	for _, c := range []struct {
		name        string
		year        int
		month       time.Month
		day         int
		open, close time.Time
		early       bool
	}{
		{"last day before DST", 2024, 3, 8, minute(2024, 3, 8, 14, 30), minute(2024, 3, 8, 21, 0), false},
		{"first day of DST", 2024, 3, 11, minute(2024, 3, 11, 13, 30), minute(2024, 3, 11, 20, 0), false},
		{"last day of DST", 2024, 11, 1, minute(2024, 11, 1, 13, 30), minute(2024, 11, 1, 20, 0), false},
		{"first day after DST", 2024, 11, 4, minute(2024, 11, 4, 14, 30), minute(2024, 11, 4, 21, 0), false},
		{"normal day", 2024, 11, 27, minute(2024, 11, 27, 14, 30), minute(2024, 11, 27, 21, 0), false},
		{"early close", 2024, 11, 29, minute(2024, 11, 29, 14, 30), minute(2024, 11, 29, 18, 0), true},
		{"early close in DST", 2024, 7, 3, minute(2024, 7, 3, 13, 30), minute(2024, 7, 3, 17, 0), true},
		{"first day after the storm closure", 2012, 10, 31, minute(2012, 10, 31, 13, 30), minute(2012, 10, 31, 20, 0), false},
		{"the day Stooq SPY lacks is a session", 2011, 2, 17, minute(2011, 2, 17, 14, 30), minute(2011, 2, 17, 21, 0), false},
		{"New Year on a Saturday closes no Friday", 2010, 12, 31, minute(2010, 12, 31, 14, 30), minute(2010, 12, 31, 21, 0), false},
		{"first covered session", 1999, 1, 4, minute(1999, 1, 4, 14, 30), minute(1999, 1, 4, 21, 0), false},
		{"early close before Y2K", 1999, 12, 31, minute(1999, 12, 31, 14, 30), minute(1999, 12, 31, 18, 0), true},
		{"Friday before a Saturday New Year is open", 2004, 12, 31, minute(2004, 12, 31, 14, 30), minute(2004, 12, 31, 21, 0), false},
		{"reopening in September 2001", 2001, 9, 17, minute(2001, 9, 17, 13, 30), minute(2001, 9, 17, 20, 0), false},
		{"DST under the pre-2007 rule", 2000, 3, 15, minute(2000, 3, 15, 14, 30), minute(2000, 3, 15, 21, 0), false},
		{"the day Stooq lacks in 1999 is a session", 1999, 11, 16, minute(1999, 11, 16, 14, 30), minute(1999, 11, 16, 21, 0), false},
		{"last session of v2's years", 2026, 12, 31, minute(2026, 12, 31, 14, 30), minute(2026, 12, 31, 21, 0), false},
		{"first session of 2027", 2027, 1, 4, minute(2027, 1, 4, 14, 30), minute(2027, 1, 4, 21, 0), false},
		{"early close 2027, day after Thanksgiving", 2027, 11, 26, minute(2027, 11, 26, 14, 30), minute(2027, 11, 26, 18, 0), true},
		{"no early close before the observed July 4 2027", 2027, 7, 2, minute(2027, 7, 2, 13, 30), minute(2027, 7, 2, 20, 0), false},
		{"no early close before the observed Christmas 2027", 2027, 12, 23, minute(2027, 12, 23, 14, 30), minute(2027, 12, 23, 21, 0), false},
		{"New Year 2028 on a Saturday closes no Friday", 2027, 12, 31, minute(2027, 12, 31, 14, 30), minute(2027, 12, 31, 21, 0), false},
		{"first session of 2028", 2028, 1, 3, minute(2028, 1, 3, 14, 30), minute(2028, 1, 3, 21, 0), false},
		{"early close 2028, before July 4", 2028, 7, 3, minute(2028, 7, 3, 13, 30), minute(2028, 7, 3, 17, 0), true},
		{"early close 2028, day after Thanksgiving", 2028, 11, 24, minute(2028, 11, 24, 14, 30), minute(2028, 11, 24, 18, 0), true},
		{"last covered session", 2028, 12, 29, minute(2028, 12, 29, 14, 30), minute(2028, 12, 29, 21, 0), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := USEquitySession(c.year, c.month, c.day)
			require.NoError(t, err)
			available := c.close
			if c.year < 2009 {
				available = c.close.Add(15 * time.Minute)
			}
			assert.Equal(t, Session{Open: c.open, Close: c.close, Available: available, Early: c.early}, s)

			at, err := USEquitySessionAt(c.open)
			require.NoError(t, err)
			assert.Equal(t, s, at)
		})
	}
}

// Funds traded until 16:15 on the American Stock Exchange, so a session before
// 2009-03-01 is available 15 minutes after the stock close.
func TestUSEquitySession_IsAvailableAfterTheLateFundCloseBefore2009March(t *testing.T) {
	for name, c := range map[string]struct {
		day       time.Time
		available time.Time
	}{
		"a 2000 session":          {utc(2000, 3, 1, 0), minute(2000, 3, 1, 21, 15)},
		"a 2000 session in DST":   {utc(2000, 6, 1, 0), minute(2000, 6, 1, 20, 15)},
		"an early close":          {utc(1999, 11, 26, 0), minute(1999, 11, 26, 18, 15)},
		"after QQQ left Amex":     {utc(2005, 1, 3, 0), minute(2005, 1, 3, 21, 15)},
		"the last delayed day":    {utc(2009, 2, 27, 0), minute(2009, 2, 27, 21, 15)},
		"the first day on time":   {utc(2009, 3, 2, 0), minute(2009, 3, 2, 21, 0)},
		"an early close, on time": {utc(2009, 11, 27, 0), minute(2009, 11, 27, 18, 0)},
	} {
		s, err := USEquitySession(c.day.Year(), c.day.Month(), c.day.Day())
		require.NoError(t, err, name)
		assert.Equal(t, c.available, s.Available, name)
	}
}

func TestUSEquitySession_RefusesClosedDays(t *testing.T) {
	for name, d := range map[string]time.Time{
		"Thanksgiving":              utc(2024, 11, 28, 0),
		"September 2001":            utc(2001, 9, 14, 0),
		"day of mourning 2004":      utc(2004, 6, 11, 0),
		"Good Friday":               utc(2024, 3, 29, 0),
		"unscheduled storm":         utc(2012, 10, 29, 0),
		"storm, second day":         utc(2012, 10, 30, 0),
		"day of mourning 2007":      utc(2007, 1, 2, 0),
		"day of mourning 2018":      utc(2018, 12, 5, 0),
		"day of mourning 2025":      utc(2025, 1, 9, 0),
		"first observed Juneteenth": utc(2022, 6, 20, 0),
		"New Year's Day 2027":       utc(2027, 1, 1, 0),
		"Good Friday 2027":          utc(2027, 3, 26, 0),
		"Juneteenth 2027 observed":  utc(2027, 6, 18, 0),
		"July 4 2027 observed":      utc(2027, 7, 5, 0),
		"Christmas 2027 observed":   utc(2027, 12, 24, 0),
		"Christmas 2028":            utc(2028, 12, 25, 0),
		"Saturday":                  utc(2024, 3, 2, 0),
		"Sunday":                    utc(2024, 3, 3, 0),
	} {
		_, err := USEquitySession(d.Year(), d.Month(), d.Day())
		assert.ErrorIs(t, err, ErrNonSession, name)
	}
}

func TestUSEquitySession_RefusesDatesOutsideTheCalendar(t *testing.T) {
	for name, d := range map[string]struct {
		y int
		m time.Month
		d int
	}{
		"before": {1998, 12, 31}, "after": {2029, 1, 1}, "no such date": {2023, 2, 29}, "month 13": {2024, 13, 1},
	} {
		_, err := USEquitySession(d.y, d.m, d.d)
		assert.ErrorIs(t, err, ErrOutsideCalendar, name)
	}
	_, err := USEquitySessionAt(minute(2029, 1, 2, 14, 30))
	assert.ErrorIs(t, err, ErrOutsideCalendar)
}

func TestUSEquitySessionAt_RefusesAnythingButTheOpen(t *testing.T) {
	for name, at := range map[string]time.Time{
		"the FX daily open":          minute(2024, 3, 1, 22, 0),
		"midnight UTC":               minute(2024, 3, 4, 0, 0), // Sunday evening in New York
		"winter offset in summer":    minute(2024, 3, 11, 14, 30),
		"a nanosecond after":         minute(2024, 3, 1, 14, 30).Add(time.Nanosecond),
		"the close, not the open":    minute(2024, 3, 1, 21, 0),
		"the zero time is too early": {},
	} {
		_, err := USEquitySessionAt(at)
		assert.Error(t, err, name)
	}
	_, err := USEquitySessionAt(minute(2024, 3, 1, 22, 0))
	assert.ErrorIs(t, err, ErrMisaligned)
}

func TestUSEquityBar_IsNotConsumableBeforeTheClose(t *testing.T) {
	s, err := USEquitySession(2024, 11, 29)
	require.NoError(t, err)
	b := tradeBar(t, 2024, 11, 29)

	assert.False(t, b.IsAvailable(s.Available.Add(-time.Nanosecond)))
	assert.True(t, b.IsAvailable(s.Available))
}

// The table's version is its name: data built with it must not see it change.
func TestEquityCalendar_IsPinned(t *testing.T) {
	sum := sha256.Sum256(usEquityCalendarCSV)
	assert.Equal(t, "c8afe3ba5a939d14ffaa5d5fadc14c9d1652647a486acd0b57ea3b3085b0825e", hex.EncodeToString(sum[:]),
		"%s is never edited once data is built with it: add a new version", CalendarUSEquityV3)
}

// rowsHash hashes the table's rows dated in [from, to), compared as text.
func rowsHash(from, to string) string {
	h := sha256.New()
	for _, line := range strings.SplitAfter(string(usEquityCalendarCSV), "\n") {
		if (strings.HasPrefix(line, "19") || strings.HasPrefix(line, "20")) && line >= from && line < to {
			h.Write([]byte(line))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// v2 only added earlier years: the rows of 2005 to 2026 are byte for byte those
// of us-equity-calendar-v1, whose hash of those rows this is.
func TestEquityCalendar_KeepsTheRowsOfV1(t *testing.T) {
	assert.Equal(t, "1fe79256148440e314433dd922aa388ff6803aa515bb9ba62b88751eb6594455", rowsHash("2005", "2027"))
}

// v3 only adds later years: the rows of 1999 to 2026 are byte for byte those of
// us-equity-calendar-v2, whose hash of its rows this is.
func TestEquityCalendar_KeepsTheRowsOfV2(t *testing.T) {
	assert.Equal(t, "8b2169ceab661070636ea974298ad51415dcf510834d5454adf3ce98826bb3bf", rowsHash("1999", "2027"))
}

// Closures per year, scheduled and unscheduled, and the number of early closes, so
// a dropped or doubled row shows.
func TestEquityCalendar_YearlyCounts(t *testing.T) {
	days, err := usEquityCalendar()
	require.NoError(t, err)
	closed := map[string]int{}
	early := 0
	for date, kind := range days {
		if kind == dayClosed {
			closed[date[:4]]++
		} else {
			early++
		}
	}
	assert.Equal(t, map[string]int{
		"1999": 9, "2000": 8, "2001": 13, "2002": 9, "2003": 9, "2004": 10,
		"2005": 8, "2006": 9, "2007": 10, "2008": 9, "2009": 9, "2010": 9, "2011": 8, "2012": 11,
		"2013": 9, "2014": 9, "2015": 9, "2016": 9, "2017": 9, "2018": 10, "2019": 9, "2020": 9,
		"2021": 9, "2022": 9, "2023": 10, "2024": 10, "2025": 11, "2026": 10,
		"2027": 10, "2028": 9,
	}, closed)
	assert.Equal(t, 65, early, "15 from 1999 to 2004, 47 from 2005 to 2026, 1 in 2027 and 2 in 2028")
}

func TestParseEquityCalendar_RejectsMalformedTables(t *testing.T) {
	const head = "# source s https://example.test\ndate,kind,source\n"
	_, err := parseEquityCalendar([]byte(head + "2024-01-01,closed,s\n"))
	require.NoError(t, err)

	for name, text := range map[string]string{
		"no header":         "# source s https://example.test\n",
		"wrong header":      "date,kind\n",
		"source twice":      "# source s a\n# source s b\ndate,kind,source\n",
		"source, no url":    "# source s\ndate,kind,source\n",
		"field count":       head + "2024-01-01,closed\n",
		"bad date":          head + "2024-1-1,closed,s\n",
		"before the range":  head + "1998-01-01,closed,s\n",
		"after the range":   head + "2029-01-01,closed,s\n",
		"weekend":           head + "2024-01-06,closed,s\n",
		"out of order":      head + "2024-01-02,closed,s\n2024-01-01,closed,s\n",
		"duplicate":         head + "2024-01-01,closed,s\n2024-01-01,early,s\n",
		"unknown kind":      head + "2024-01-01,late,s\n",
		"undeclared source": head + "2024-01-01,closed,t\n",
		"line too long":     head + string(make([]byte, 70000)),
	} {
		_, err := parseEquityCalendar([]byte(text))
		assert.Error(t, err, name)
	}
}

func tradeBars(t *testing.T, days ...int) []marketdata.Bar {
	t.Helper()
	var bars []marketdata.Bar
	for _, d := range days {
		bars = append(bars, tradeBar(t, 2011, 2, d))
	}
	return bars
}

func TestUSEquityGaps_ClosuresAreNotGaps(t *testing.T) {
	// 19 and 20 are a weekend and 21 is Washington's Birthday.
	gaps, err := USEquityGaps(tradeBars(t, 16, 17, 18, 22))

	require.NoError(t, err)
	assert.Empty(t, gaps)
}

func TestUSEquityGaps_AMissingSessionIsAGap(t *testing.T) {
	gaps, err := USEquityGaps(tradeBars(t, 16, 18))

	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: minute(2011, 2, 17, 14, 30), End: minute(2011, 2, 18, 14, 30), Bars: 1, Closure: Open}}, gaps)
}

func TestUSEquityGaps_ARunCrossesClosuresAsOneGap(t *testing.T) {
	gaps, err := USEquityGaps(tradeBars(t, 16, 23))

	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: minute(2011, 2, 17, 14, 30), End: minute(2011, 2, 23, 14, 30), Bars: 3, Closure: Open}}, gaps)
}

// New Year's Day 2027 and the weekend after it are not a gap: the series runs
// from the last session of 2026 to the first of 2027 (#795).
func TestUSEquityGaps_TheYearEndIsNotAGap(t *testing.T) {
	gaps, err := USEquityGaps([]marketdata.Bar{tradeBar(t, 2026, 12, 31), tradeBar(t, 2027, 1, 4)})

	require.NoError(t, err)
	assert.Empty(t, gaps)
}

func TestUSEquityGaps_RefusesABarThatIsNotASessionOpen(t *testing.T) {
	bars := tradeBars(t, 16, 17)
	bars[1].Time = bars[1].Time.Add(time.Hour)
	_, err := USEquityGaps(bars)
	assert.ErrorIs(t, err, ErrMisaligned)

	gaps, err := USEquityGaps(nil)
	require.NoError(t, err)
	assert.Empty(t, gaps)
}

// knownSessions is a known-holes predicate for the sessions opening on the given
// February 2011 days.
func knownSessions(t *testing.T, days ...int) func(time.Time) (bool, error) {
	t.Helper()
	set := map[time.Time]bool{}
	for _, d := range days {
		set[tradeBar(t, 2011, 2, d).Time] = true
	}
	return func(open time.Time) (bool, error) { return set[open], nil }
}

func TestUSEquityGapsWith_AKnownMissingSessionIsAKnownHole(t *testing.T) {
	gaps, err := USEquityGapsWith(tradeBars(t, 16, 18), knownSessions(t, 17))

	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: minute(2011, 2, 17, 14, 30), End: minute(2011, 2, 18, 14, 30), Bars: 1, Closure: KnownHole}}, gaps)
}

// A run splits where the classification changes, and each part ends at the next
// session's open: 17 and 22 missing and unlisted, 18 listed (21 is a holiday).
func TestUSEquityGapsWith_ARunSplitsWhereTheClassificationChanges(t *testing.T) {
	gaps, err := USEquityGapsWith(tradeBars(t, 16, 23), knownSessions(t, 18))

	require.NoError(t, err)
	assert.Equal(t, []Gap{
		{Start: minute(2011, 2, 17, 14, 30), End: minute(2011, 2, 18, 14, 30), Bars: 1, Closure: Open},
		{Start: minute(2011, 2, 18, 14, 30), End: minute(2011, 2, 22, 14, 30), Bars: 1, Closure: KnownHole},
		{Start: minute(2011, 2, 22, 14, 30), End: minute(2011, 2, 23, 14, 30), Bars: 1, Closure: Open},
	}, gaps)
}

func TestUSEquityGapsWith_ANilPredicateIsUSEquityGapsAndAnErrorFromItStops(t *testing.T) {
	bars := tradeBars(t, 16, 23)
	plain, err := USEquityGaps(bars)
	require.NoError(t, err)
	nilKnown, err := USEquityGapsWith(bars, nil)
	require.NoError(t, err)
	assert.Equal(t, plain, nilKnown)

	_, err = USEquityGapsWith(bars, func(time.Time) (bool, error) { return false, assert.AnError })
	assert.ErrorIs(t, err, assert.AnError)
}

func TestLatestUSEquitySession(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		now    time.Time
		want   time.Time // the session's open
	}{
		{"at the close, the day's bar is available", PolicyUSEquityCloseV2, minute(2024, 11, 27, 21, 0), minute(2024, 11, 27, 14, 30)},
		{"a minute before the close, the day before", PolicyUSEquityCloseV2, minute(2024, 11, 27, 20, 59), minute(2024, 11, 26, 14, 30)},
		{"Thanksgiving: the day before", PolicyUSEquityCloseV2, minute(2024, 11, 28, 20, 0), minute(2024, 11, 27, 14, 30)},
		{"the weekend after an early close", PolicyUSEquityCloseV2, minute(2024, 11, 30, 12, 0), minute(2024, 11, 29, 14, 30)},
		{"before 2009 a bar is available 15 minutes after the close", PolicyUSEquityCloseV2, minute(2008, 2, 29, 21, 10), minute(2008, 2, 28, 14, 30)},
		{"before 2009, once available", PolicyUSEquityCloseV2, minute(2008, 2, 29, 21, 15), minute(2008, 2, 29, 14, 30)},
		{"New Year's Day 2027: the last session of 2026", PolicyUSEquityCloseV2, minute(2027, 1, 1, 17, 0), minute(2026, 12, 31, 14, 30)},
		{"a minute before the first 2027 close, still 2026", PolicyUSEquityCloseV2, minute(2027, 1, 4, 20, 59), minute(2026, 12, 31, 14, 30)},
		{"the first 2027 session, once available", PolicyUSEquityCloseV2, minute(2027, 1, 4, 21, 0), minute(2027, 1, 4, 14, 30)},
		{"after the 2027 early close", PolicyUSEquityCloseV2, minute(2027, 11, 26, 18, 0), minute(2027, 11, 26, 14, 30)},
		{"after the last covered session", PolicyUSEquityCloseV2, minute(2028, 12, 31, 12, 0), minute(2028, 12, 29, 14, 30)},
		{"overnight: at the stock close, the day before's", PolicyUSEquityOvernightV1, minute(2024, 11, 27, 21, 0), minute(2024, 11, 26, 14, 30)},
		{"overnight: at 20:00 New York, still the day before's", PolicyUSEquityOvernightV1, minute(2024, 11, 28, 1, 0), minute(2024, 11, 26, 14, 30)},
		{"overnight: a minute before 04:15 the next day", PolicyUSEquityOvernightV1, minute(2024, 11, 28, 9, 14), minute(2024, 11, 26, 14, 30)},
		{"overnight: at 04:15 New York the next day", PolicyUSEquityOvernightV1, minute(2024, 11, 28, 9, 15), minute(2024, 11, 27, 14, 30)},
		{"overnight: an early close waits for 04:15 too", PolicyUSEquityOvernightV1, minute(2024, 11, 30, 9, 14), minute(2024, 11, 27, 14, 30)},
		{"overnight: the early close once available", PolicyUSEquityOvernightV1, minute(2024, 11, 30, 9, 15), minute(2024, 11, 29, 14, 30)},
		{"overnight: in daylight time 04:15 is 08:15Z", PolicyUSEquityOvernightV1, minute(2024, 7, 16, 8, 15), minute(2024, 7, 15, 13, 30)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LatestUSEquitySession(tc.policy, tc.now)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Open)
		})
	}
}

func TestFirstUSEquitySessionIn(t *testing.T) {
	later := minute(2025, 1, 2, 0, 0)
	tests := []struct {
		name     string
		from, to time.Time
		now      time.Time
		want     time.Time // the session's open; zero when none is expected
	}{
		{"a weekday range expects its first session", minute(2024, 11, 26, 0, 0), minute(2024, 11, 30, 0, 0), later, minute(2024, 11, 26, 14, 30)},
		{"a session opening before from is not in the range", minute(2024, 11, 26, 15, 0), minute(2024, 11, 30, 0, 0), later, minute(2024, 11, 27, 14, 30)},
		{"a range holding the open but ending before noon New York", minute(2024, 11, 26, 14, 0), minute(2024, 11, 26, 16, 0), later, minute(2024, 11, 26, 14, 30)},
		{"a range ending one minute after the open", minute(2024, 11, 26, 14, 30), minute(2024, 11, 26, 14, 31), later, minute(2024, 11, 26, 14, 30)},
		{"to is exclusive", minute(2024, 11, 26, 0, 0), minute(2024, 11, 26, 14, 30), later, time.Time{}},
		{"Thanksgiving and a weekend expect none", minute(2024, 11, 28, 0, 0), minute(2024, 11, 29, 0, 0), later, time.Time{}},
		{"a weekend expects none", minute(2024, 11, 30, 0, 0), minute(2024, 12, 2, 0, 0), later, time.Time{}},
		{"a session not yet available is not expected", minute(2024, 11, 27, 0, 0), minute(2024, 11, 28, 0, 0), minute(2024, 11, 27, 20, 59), time.Time{}},
		{"once available it is", minute(2024, 11, 27, 0, 0), minute(2024, 11, 28, 0, 0), minute(2024, 11, 27, 21, 0), minute(2024, 11, 27, 14, 30)},
		{"across the year end, the first 2027 session", minute(2027, 1, 1, 0, 0), minute(2027, 1, 6, 0, 0), minute(2027, 2, 1, 0, 0), minute(2027, 1, 4, 14, 30)},
		{"New Year's Day 2027 and a weekend expect none", minute(2027, 1, 1, 0, 0), minute(2027, 1, 4, 0, 0), minute(2027, 2, 1, 0, 0), time.Time{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := FirstUSEquitySessionIn(PolicyUSEquityCloseV2, tc.from, tc.to, tc.now)
			require.NoError(t, err)
			assert.Equal(t, !tc.want.IsZero(), ok)
			assert.Equal(t, tc.want, got.Open)
		})
	}
	// Under the overnight policy a session is expected from 04:15 New York the next day.
	_, ok, err := FirstUSEquitySessionIn(PolicyUSEquityOvernightV1, minute(2024, 11, 27, 0, 0), minute(2024, 11, 28, 0, 0), minute(2024, 11, 28, 9, 14))
	require.NoError(t, err)
	assert.False(t, ok, "not before 04:15 New York the next day")
	got, ok, err := FirstUSEquitySessionIn(PolicyUSEquityOvernightV1, minute(2024, 11, 27, 0, 0), minute(2024, 11, 28, 0, 0), minute(2024, 11, 28, 9, 15))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, minute(2024, 11, 27, 14, 30), got.Open)
	_, _, err = FirstUSEquitySessionIn(PolicyUSEquityCloseV2, minute(2029, 1, 1, 0, 0), minute(2029, 1, 3, 0, 0), minute(2029, 2, 1, 0, 0))
	assert.ErrorIs(t, err, ErrOutsideCalendar)
}

func TestLatestUSEquitySession_OutsideTheCalendar(t *testing.T) {
	_, err := LatestUSEquitySession(PolicyUSEquityCloseV2, minute(2029, 1, 2, 12, 0))
	assert.ErrorIs(t, err, ErrOutsideCalendar)
	_, err = LatestUSEquitySession(PolicyUSEquityCloseV2, minute(1999, 1, 4, 12, 0))
	assert.ErrorIs(t, err, ErrOutsideCalendar, "the first covered session is not available yet, and the day before is outside")
}

func TestTradeAvailable(t *testing.T) {
	for _, tc := range []struct {
		date          [3]int
		v2, overnight time.Time
	}{
		{[3]int{2024, 11, 27}, minute(2024, 11, 27, 21, 0), minute(2024, 11, 28, 9, 15)}, // standard time
		{[3]int{2024, 11, 29}, minute(2024, 11, 29, 18, 0), minute(2024, 11, 30, 9, 15)}, // early close, Friday: Saturday 04:15
		{[3]int{2024, 7, 15}, minute(2024, 7, 15, 20, 0), minute(2024, 7, 16, 8, 15)},    // daylight time
		{[3]int{2008, 2, 29}, minute(2008, 2, 29, 21, 15), minute(2008, 3, 1, 9, 15)},    // the 16:15 years
		{[3]int{2024, 11, 1}, minute(2024, 11, 1, 20, 0), minute(2024, 11, 2, 8, 15)},    // the Friday before clocks go back
		{[3]int{2024, 3, 8}, minute(2024, 3, 8, 21, 0), minute(2024, 3, 9, 9, 15)},       // the Friday before clocks go forward
		{[3]int{2024, 12, 31}, minute(2024, 12, 31, 21, 0), minute(2025, 1, 1, 9, 15)},   // into the next year
	} {
		s, err := USEquitySession(tc.date[0], time.Month(tc.date[1]), tc.date[2])
		require.NoError(t, err)
		v2, err := TradeAvailable(PolicyUSEquityCloseV2, s)
		require.NoError(t, err)
		overnight, err := TradeAvailable(PolicyUSEquityOvernightV1, s)
		require.NoError(t, err)
		assert.Equal(t, tc.v2, v2, "%v", tc.date)
		assert.Equal(t, tc.overnight, overnight, "%v", tc.date)
	}
	_, err := TradeAvailable(PolicyScheduledCloseV1, Session{})
	assert.ErrorIs(t, err, ErrMalformedData)
}

func TestNextUSEquityOpening(t *testing.T) {
	for name, tt := range map[string]struct{ at, want time.Time }{
		"before the open":       {minute(2029, 1, 1, 0, 0), minute(2029, 1, 1, 14, 30)},
		"at the open":           {minute(2029, 1, 1, 14, 30), minute(2029, 1, 1, 14, 30)},
		"just after the open":   {minute(2029, 1, 1, 14, 30).Add(time.Nanosecond), minute(2029, 1, 2, 14, 30)},
		"in summer time":        {minute(1998, 7, 31, 14, 0), minute(1998, 8, 1, 13, 30)},
		"New York's day before": {minute(2029, 1, 2, 3, 0), minute(2029, 1, 2, 14, 30)},
	} {
		got, err := NextUSEquityOpening(tt.at)

		require.NoError(t, err, name)
		assert.Equal(t, tt.want, got, name)
	}
}
