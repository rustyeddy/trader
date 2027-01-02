package canonical

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// march2025 is a contract that does not expire within the calendar.
var march2025 = CMEContract{Year: 2025, Month: time.March}

// cmeTime returns a New York wall time of the pinned zone, in UTC.
func cmeTime(t *testing.T, y int, m time.Month, d, h, min int) time.Time {
	t.Helper()
	ny, err := newYork()
	require.NoError(t, err)
	return time.Date(y, m, d, h, min, 0, 0, ny).UTC()
}

// cmeHour is the opening of the New York hour h of a date in 2024.
func cmeHour(t *testing.T, m time.Month, d, h int) time.Time {
	t.Helper()
	return cmeTime(t, 2024, m, d, h, 0)
}

func cmeBars(times ...time.Time) []marketdata.Bar {
	bars := make([]marketdata.Bar, len(times))
	for i, at := range times {
		bars[i].Time = at
	}
	return bars
}

func assertCMEExpected(t *testing.T, c CMEContract, at time.Time, want bool) {
	t.Helper()
	got, err := CMEEquityIndexExpected(c, at)
	require.NoError(t, err)
	assert.Equal(t, want, got, "expected at %s", at.Format(time.RFC3339))
}

func TestCMEEquityIndexTradeDate(t *testing.T) {
	june := CMEContract{Year: 2024, Month: time.June}
	for _, tc := range []struct {
		name string
		open time.Time
		want time.Time
	}{
		{"an evening", cmeHour(t, time.March, 4, 18), utc(2024, 3, 5, 0)},
		{"a morning", cmeHour(t, time.March, 5, 9), utc(2024, 3, 5, 0)},
		{"the evening before a halt day", cmeHour(t, time.February, 18, 18), utc(2024, 2, 20, 0)},
		{"a halt day", cmeHour(t, time.February, 19, 12), utc(2024, 2, 20, 0)},
		{"the evening of a halt day", cmeHour(t, time.February, 19, 18), utc(2024, 2, 20, 0)},
	} {
		got, err := CMEEquityIndexTradeDate(june, tc.open)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
	for name, tc := range map[string]struct {
		open time.Time
		want error
	}{
		"the daily break": {cmeHour(t, time.March, 5, 17), ErrNonSession},
		"a weekend":       {cmeHour(t, time.March, 9, 12), ErrNonSession},
		"off the hour":    {cmeHour(t, time.March, 5, 9).Add(time.Minute), ErrMisaligned},
		"outside":         {utc(2025, 2, 3, 12), ErrOutsideCalendar},
	} {
		_, err := CMEEquityIndexTradeDate(june, tc.open)
		assert.ErrorIs(t, err, tc.want, name)
	}
}

func TestCMEEquityIndexCalendar_Table(t *testing.T) {
	days, err := cmeEquityIndexCalendar()
	require.NoError(t, err)
	assert.Equal(t, map[string]dayKind{
		"2023-12-25": dayClosed,
		"2024-01-01": dayClosed,
		"2024-01-15": dayHalt,
		"2024-02-19": dayHalt,
		"2024-03-29": dayClosed,
		"2024-05-27": dayHalt,
		"2024-06-19": dayHalt,
		"2024-07-03": dayEarly,
		"2024-07-04": dayHalt,
		"2024-09-02": dayHalt,
		"2024-11-28": dayHalt,
		"2024-11-29": dayEarly,
		"2024-12-24": dayEarly,
		"2024-12-25": dayClosed,
	}, days)
}

func TestCMEEquityIndexCalendar_RowsCiteTheirSources(t *testing.T) {
	text := string(cmeEquityIndexCalendarCSV)
	for _, row := range []string{
		"2023-12-25,closed,D1,C2",
		"2024-01-01,closed,D1,C1",
		"2024-01-15,halt,D2,C1",
		"2024-02-19,halt,D3,C1",
		"2024-03-29,closed,D4,C1",
		"2024-05-27,halt,D5,C1",
		"2024-06-19,halt,D6,C1",
		"2024-07-03,early,D7,C3",
		"2024-07-04,halt,D7,C1",
		"2024-09-02,halt,D8,C1",
		"2024-11-28,halt,D9,C1",
		"2024-11-29,early,D9,C4",
		"2024-12-24,early,D10,C5",
		"2024-12-25,closed,D10,C1",
	} {
		assert.Contains(t, text, "\n"+row+"\n")
	}
}

func TestParseCMECalendar_RejectsMalformedTables(t *testing.T) {
	const (
		sources = "# source D https://example.com/d\n# source C https://example.com/c\n"
		header  = "date,kind,source,cme\n"
	)
	days, err := parseCMECalendar([]byte(sources + header + "2024-01-01,closed,D,\n2024-01-15,halt,D,C\n"))
	require.NoError(t, err, "an empty cme field is allowed")
	assert.Len(t, days, 2)

	for name, table := range map[string]string{
		"empty":                 "",
		"no header":             sources,
		"row before header":     sources + "2024-01-01,closed,D,C\n",
		"three fields":          sources + header + "2024-01-01,closed,D\n",
		"five fields":           sources + header + "2024-01-01,closed,D,C,x\n",
		"duplicate source":      sources + "# source D https://example.com/e\n" + header,
		"source without URL":    "# source D\n" + header,
		"bare source":           sources + "# source\n" + header,
		"bare source, spaces":   sources + "# source   \n" + header,
		"source with a bad URL": "# source D not-a-url\n" + header + "2024-01-01,closed,D,\n",
		"source URL, no host":   "# source D https:\n" + header,
		"source with a title":   "# source D https://example.com/d title\n" + header,
		"bad date":              sources + header + "2024-02-30,closed,D,C\n",
		"weekend":               sources + header + "2024-01-06,closed,D,C\n",
		"before the span":       sources + header + "2023-11-30,closed,D,C\n",
		"after the span":        sources + header + "2025-01-01,closed,D,C\n",
		"repeated date":         sources + header + "2024-01-01,closed,D,C\n2024-01-01,closed,D,C\n",
		"descending dates":      sources + header + "2024-01-15,halt,D,C\n2024-01-01,closed,D,C\n",
		"unknown kind":          sources + header + "2024-01-01,holiday,D,C\n",
		"undeclared source":     sources + header + "2024-01-01,closed,X,C\n",
		"empty source":          sources + header + "2024-01-01,closed,,C\n",
		"undeclared cme source": sources + header + "2024-01-01,closed,D,X\n",
	} {
		_, err := parseCMECalendar([]byte(table))
		assert.Error(t, err, name)
	}
}

func TestCMEEquityIndexSession_CountsTradeDates(t *testing.T) {
	sessions := 0
	last := utc(2024, time.December, 31, 0)
	for day := utc(2023, time.December, 1, 0); !day.After(last); day = day.AddDate(0, 0, 1) {
		_, err := CMEEquityIndexSession(march2025, day.Year(), day.Month(), day.Day())
		if err != nil {
			require.ErrorIs(t, err, ErrNonSession, day.Format(time.DateOnly))
			continue
		}
		sessions++
	}
	assert.Equal(t, 272, sessions)
}

func TestCMEEquityIndexSession_Hours(t *testing.T) {
	s, err := CMEEquityIndexSession(march2025, 2024, time.March, 5)
	require.NoError(t, err)
	assert.Equal(t, CMESession{
		Open:     utc(2024, time.March, 4, 23),
		Close:    utc(2024, time.March, 5, 22),
		LastHour: utc(2024, time.March, 5, 21),
	}, s)

	for _, tc := range []struct {
		name     string
		month    time.Month
		day      int
		open     time.Time
		closing  time.Time
		lastHour time.Time
	}{
		{"after New Year", time.January, 2, cmeHour(t, time.January, 1, 18), cmeHour(t, time.January, 2, 17), cmeHour(t, time.January, 2, 16)},
		{"early close", time.July, 3, cmeHour(t, time.July, 2, 18), cmeTime(t, 2024, time.July, 3, 13, 15), cmeHour(t, time.July, 3, 13)},
		{"after Presidents Day", time.February, 20, cmeHour(t, time.February, 18, 18), cmeHour(t, time.February, 20, 17), cmeHour(t, time.February, 20, 16)},
		{"after July 4", time.July, 5, cmeHour(t, time.July, 3, 18), cmeHour(t, time.July, 5, 17), cmeHour(t, time.July, 5, 16)},
		{"after Thanksgiving", time.November, 29, cmeHour(t, time.November, 27, 18), cmeTime(t, 2024, time.November, 29, 13, 15), cmeHour(t, time.November, 29, 13)},
		{"after Christmas", time.December, 26, cmeHour(t, time.December, 25, 18), cmeHour(t, time.December, 26, 17), cmeHour(t, time.December, 26, 16)},
	} {
		s, err := CMEEquityIndexSession(march2025, 2024, tc.month, tc.day)
		require.NoError(t, err, tc.name)
		assert.Equal(t, CMESession{Open: tc.open, Close: tc.closing, LastHour: tc.lastHour}, s, tc.name)
	}

	for name, date := range map[string]time.Time{
		"weekend":        utc(2024, time.March, 9, 0),
		"full closure":   utc(2024, time.March, 29, 0),
		"Presidents Day": utc(2024, time.February, 19, 0),
	} {
		_, err := CMEEquityIndexSession(march2025, date.Year(), date.Month(), date.Day())
		assert.ErrorIs(t, err, ErrNonSession, name)
	}
}

func TestCMEEquityIndexExpected_Hours(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"before the daily break", cmeHour(t, time.March, 5, 16), true},
		{"daily break", cmeHour(t, time.March, 5, 17), false},
		{"after the daily break", cmeHour(t, time.March, 5, 18), true},
		{"Friday afternoon", cmeHour(t, time.March, 8, 16), true},
		{"Friday evening", cmeHour(t, time.March, 8, 18), false},
		{"Saturday", cmeHour(t, time.March, 9, 12), false},
		{"Saturday evening", cmeHour(t, time.March, 9, 18), false},
		{"Sunday before the open", cmeHour(t, time.March, 10, 17), false},
		{"Sunday open", cmeHour(t, time.March, 10, 18), true},
		{"winter Sunday before daylight saving", utc(2024, time.March, 3, 23), true},
		{"summer Sunday after it starts", utc(2024, time.March, 10, 22), true},
		{"summer Sunday before it ends", utc(2024, time.October, 27, 22), true},
		{"winter Sunday after it ends", utc(2024, time.November, 3, 23), true},
		{"eve of Good Friday", cmeHour(t, time.March, 28, 18), false},
		{"Good Friday", cmeHour(t, time.March, 29, 10), false},
		{"Sunday after Good Friday", cmeHour(t, time.March, 31, 18), true},
		{"eve of Christmas 2023", cmeTime(t, 2023, time.December, 24, 18, 0), false},
		{"eve of New Year 2024", cmeTime(t, 2023, time.December, 31, 18, 0), false},
		{"early close hour", cmeHour(t, time.July, 3, 13), true},
		{"after the early close", cmeHour(t, time.July, 3, 14), false},
		{"evening of an early close", cmeHour(t, time.July, 3, 18), true},
		{"Christmas Eve evening", cmeHour(t, time.December, 24, 18), false},
		{"eve of Presidents Day", cmeHour(t, time.February, 18, 18), true},
		{"Presidents Day before the halt", cmeHour(t, time.February, 19, 12), true},
		{"Presidents Day halt", cmeHour(t, time.February, 19, 13), false},
		{"Presidents Day evening", cmeHour(t, time.February, 19, 18), true},
		{"first covered hour", cmeTime(t, 2023, time.November, 30, 18, 0), true},
		{"last expected hour", cmeHour(t, time.December, 31, 16), true},
		{"last covered hour", cmeHour(t, time.December, 31, 17), false},
	} {
		got, err := CMEEquityIndexExpected(march2025, tc.at)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestCMEEquityIndexExpected_DaylightSavingInstants(t *testing.T) {
	assert.Equal(t, utc(2024, time.March, 3, 23), cmeHour(t, time.March, 3, 18))
	assert.Equal(t, utc(2024, time.March, 10, 22), cmeHour(t, time.March, 10, 18))
	assert.Equal(t, utc(2024, time.October, 27, 22), cmeHour(t, time.October, 27, 18))
	assert.Equal(t, utc(2024, time.November, 3, 23), cmeHour(t, time.November, 3, 18))
}

func TestCMEEquityIndex_Expiry(t *testing.T) {
	march2024 := CMEContract{Year: 2024, Month: time.March}
	assertCMEExpected(t, march2024, cmeHour(t, time.March, 15, 9), true)
	assertCMEExpected(t, march2024, cmeHour(t, time.March, 15, 10), false)
	assertCMEExpected(t, march2024, cmeHour(t, time.March, 17, 18), false)

	s, err := CMEEquityIndexSession(march2024, 2024, time.March, 15)
	require.NoError(t, err)
	assert.Equal(t, CMESession{
		Open:     utc(2024, time.March, 14, 22),
		Close:    minute(2024, time.March, 15, 13, 30),
		LastHour: utc(2024, time.March, 15, 13),
	}, s)

	_, err = CMEEquityIndexSession(march2024, 2024, time.March, 18)
	assert.ErrorIs(t, err, ErrNonSession)
}

func TestCMEEquityIndex_FarContractYear(t *testing.T) {
	far := CMEContract{Year: math.MaxInt, Month: time.March}
	assertCMEExpected(t, far, cmeHour(t, time.March, 5, 10), true)
	assertCMEExpected(t, far, cmeHour(t, time.December, 31, 16), true)

	_, err := CMEEquityIndexSession(far, 2024, time.December, 31)
	assert.NoError(t, err)
}

func TestCMEEquityIndex_Errors(t *testing.T) {
	for name, at := range map[string]time.Time{
		"before the calendar": cmeTime(t, 2023, time.November, 30, 17, 0),
		"after the calendar":  cmeHour(t, time.December, 31, 18),
	} {
		_, err := CMEEquityIndexExpected(march2025, at)
		assert.ErrorIs(t, err, ErrOutsideCalendar, name)
	}

	for name, date := range map[string]struct {
		year  int
		month time.Month
		day   int
	}{
		"before the calendar": {2023, time.November, 30},
		"after the calendar":  {2025, time.January, 2},
		"no such date":        {2024, time.February, 30},
	} {
		_, err := CMEEquityIndexSession(march2025, date.year, date.month, date.day)
		assert.ErrorIs(t, err, ErrOutsideCalendar, name)
	}

	_, err := CMEEquityIndexExpected(march2025, cmeTime(t, 2024, time.March, 5, 10, 30))
	assert.ErrorIs(t, err, ErrMisaligned)

	for name, c := range map[string]CMEContract{
		"no month":       {Year: 2025},
		"month too high": {Year: 2025, Month: 13},
		"no year":        {Month: time.March},
	} {
		_, err := CMEEquityIndexExpected(c, cmeHour(t, time.March, 5, 10))
		assert.ErrorIs(t, err, ErrMalformedData, name)
		_, err = CMEEquityIndexSession(c, 2024, time.March, 5)
		assert.ErrorIs(t, err, ErrMalformedData, name)
		_, err = CMEEquityIndexGapsWith(c, nil, nil)
		assert.ErrorIs(t, err, ErrMalformedData, name)
	}
}

func TestCMEEquityIndexGapsWith_NoGaps(t *testing.T) {
	for name, bars := range map[string][]marketdata.Bar{
		"no bars":        nil,
		"one bar":        cmeBars(cmeHour(t, time.March, 5, 10)),
		"daily break":    cmeBars(cmeHour(t, time.March, 5, 16), cmeHour(t, time.March, 5, 18)),
		"weekend":        cmeBars(cmeHour(t, time.March, 8, 16), cmeHour(t, time.March, 10, 18)),
		"full closure":   cmeBars(cmeHour(t, time.March, 28, 16), cmeHour(t, time.March, 31, 18)),
		"Presidents Day": cmeBars(cmeHour(t, time.February, 19, 12), cmeHour(t, time.February, 19, 18)),
	} {
		gaps, err := CMEEquityIndexGapsWith(march2025, bars, nil)
		require.NoError(t, err, name)
		assert.Empty(t, gaps, name)
	}
}

func TestCMEEquityIndexGapsWith_ReportsRuns(t *testing.T) {
	gaps, err := CMEEquityIndexGapsWith(march2025,
		cmeBars(cmeHour(t, time.March, 5, 10), cmeHour(t, time.March, 5, 12)), nil)
	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: cmeHour(t, time.March, 5, 11), End: cmeHour(t, time.March, 5, 12), Bars: 1, Closure: Open}}, gaps)

	gaps, err = CMEEquityIndexGapsWith(march2025,
		cmeBars(cmeHour(t, time.March, 5, 15), cmeHour(t, time.March, 5, 19)), nil)
	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: cmeHour(t, time.March, 5, 16), End: cmeHour(t, time.March, 5, 19), Bars: 2, Closure: Open}}, gaps,
		"the daily break does not split a run")
}

func TestCMEEquityIndexGapsWith_KnownHoles(t *testing.T) {
	bars := cmeBars(cmeHour(t, time.March, 5, 15), cmeHour(t, time.March, 5, 20))
	from := cmeHour(t, time.March, 5, 18)

	gaps, err := CMEEquityIndexGapsWith(march2025, bars, func(at time.Time) (bool, error) {
		return !at.Before(from), nil
	})
	require.NoError(t, err)
	assert.Equal(t, []Gap{
		{Start: cmeHour(t, time.March, 5, 16), End: from, Bars: 1, Closure: Open},
		{Start: from, End: cmeHour(t, time.March, 5, 20), Bars: 2, Closure: KnownHole},
	}, gaps)

	broken := errors.New("broken list")
	_, err = CMEEquityIndexGapsWith(march2025, bars, func(time.Time) (bool, error) { return false, broken })
	assert.ErrorIs(t, err, broken)
}

func TestCMEEquityIndexGapsWith_RejectsBars(t *testing.T) {
	for name, tc := range map[string]struct {
		at   time.Time
		want error
	}{
		"closed hour":  {cmeHour(t, time.March, 5, 17), ErrNonSession},
		"outside":      {cmeTime(t, 2025, time.January, 2, 10, 0), ErrOutsideCalendar},
		"off the hour": {cmeTime(t, 2024, time.March, 5, 10, 30), ErrMisaligned},
	} {
		_, err := CMEEquityIndexGapsWith(march2025, cmeBars(tc.at), nil)
		assert.ErrorIs(t, err, tc.want, name)
	}
}
