package canonical

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// esOpen is the opening of the session of the trade date after the March 2024
// evening of day d.
func esOpen(t *testing.T, d int) time.Time {
	t.Helper()
	return cmeHour(t, time.March, d, 18)
}

func TestCMEDailyDispatch_Gaps(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	gaps, err := TradeGapsWith(cal, "ESM2024", D1, cmeBars(esOpen(t, 3), esOpen(t, 6)), nil)
	require.NoError(t, err)
	assert.Equal(t, []Gap{{Start: esOpen(t, 4), End: esOpen(t, 6), Bars: 2, Closure: Open}}, gaps)

	gaps, err = TradeGapsWith(cal, "ESM2024", D1, cmeBars(esOpen(t, 3), esOpen(t, 6)),
		func(open time.Time) (bool, error) { return open.Equal(esOpen(t, 5)), nil })
	require.NoError(t, err)
	assert.Equal(t, []Gap{
		{Start: esOpen(t, 4), End: esOpen(t, 5), Bars: 1, Closure: Open},
		{Start: esOpen(t, 5), End: esOpen(t, 6), Bars: 1, Closure: KnownHole},
	}, gaps, "a run splits where the classification changes")

	gaps, err = TradeGapsWith(cal, "ESM2024", D1,
		cmeBars(cmeHour(t, time.February, 29, 18), esOpen(t, 3)), nil)
	require.NoError(t, err)
	assert.Empty(t, gaps, "a weekend is no gap")

	_, err = TradeGapsWith(cal, "ESM2024", D1, cmeBars(cmeHour(t, time.March, 5, 9)), nil)
	assert.ErrorIs(t, err, ErrNonSession, "an hour that opens no session")

	_, err = TradeGapsWith(cal, "ESM2024", D1, cmeBars(esOpen(t, 3).Add(time.Minute)), nil)
	assert.ErrorIs(t, err, ErrNonSession, "a time off the hour opens no session")
}

func TestCMEDailyDispatch_Latest(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	expiry := Session{Open: esOpen(t, 14), Close: cmeTime(t, 2024, time.March, 15, 9, 30), Available: cmeHour(t, time.March, 15, 10)}
	for _, now := range []time.Time{expiry.Available, utc(2026, 6, 1, 0)} {
		s, err := LatestTradeSession(cal, "ESH2024", D1, "", now)
		require.NoError(t, err)
		assert.Equal(t, expiry, s, "%s", now)
	}
	s, err := LatestTradeSession(cal, "ESH2024", D1, "", expiry.Available.Add(-time.Minute))
	require.NoError(t, err)
	assert.Equal(t, esOpen(t, 13), s.Open, "the expiry session is not over")

	for _, now := range []time.Time{utc(2023, 11, 1, 0), utc(2025, 2, 3, 12)} {
		_, err = LatestTradeSession(cal, "ESH2025", D1, "", now)
		assert.ErrorIs(t, err, ErrOutsideCalendar, "%s", now)
	}
}

func TestCMEDailyDispatch_CountAndFirst(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	later := utc(2026, 1, 1, 0)
	// The sessions of the trade dates 12 to 15 March open in the range.
	from, to := utc(2024, 3, 11, 0), utc(2024, 4, 1, 0)
	count := func(now time.Time, known func(time.Time) (bool, error)) int {
		n, err := CountTradeExpected(cal, "ESH2024", D1, "", from, to, now, known)
		require.NoError(t, err)
		return n
	}
	assert.Equal(t, 4, count(later, nil))
	assert.Equal(t, 3, count(cmeHour(t, time.March, 15, 9), nil), "the expiry session is not over")
	assert.Equal(t, 3, count(later, func(open time.Time) (bool, error) { return open.Equal(esOpen(t, 11)), nil }))

	first, ok, err := FirstTradeSessionIn(cal, "ESH2024", D1, "", from, to, later)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, Session{Open: esOpen(t, 11), Close: cmeHour(t, time.March, 12, 17), Available: cmeHour(t, time.March, 12, 17)}, first)

	for _, from := range []time.Time{utc(2023, 11, 1, 0), utc(2025, 1, 2, 12)} {
		_, err = CountTradeExpected(cal, "ESH2025", D1, "", from, from.Add(48*time.Hour), later, nil)
		assert.ErrorIs(t, err, ErrOutsideCalendar, "%s", from)
		_, _, err = FirstTradeSessionIn(cal, "ESH2025", D1, "", from, from.Add(48*time.Hour), later)
		assert.ErrorIs(t, err, ErrOutsideCalendar, "%s", from)
	}

	// Wholly after a contract past the calendar expired, there is nothing to ask.
	n, err := CountTradeExpected(cal, "ESH2030", D1, "", utc(2030, 6, 3, 0), utc(2030, 7, 1, 0), utc(2031, 1, 1, 0), nil)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestCMEDailyDispatch_NextOpening(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	next := func(instrument string, at time.Time) time.Time {
		got, err := NextTradeOpening(cal, instrument, D1, at)
		require.NoError(t, err)
		return got
	}
	assert.Equal(t, esOpen(t, 5), next("ESM2024", cmeHour(t, time.March, 5, 9)))
	assert.Equal(t, esOpen(t, 5), next("ESM2024", esOpen(t, 5)))
	assert.Equal(t, esOpen(t, 31), next("ESM2024", cmeHour(t, time.March, 28, 19)), "a holiday")
	assert.Equal(t, cmeTime(t, 2023, time.November, 30, 18, 0), next("ESM2024", cmeTime(t, 2023, time.November, 30, 17, 0)))
	// Outside the span only the regular week is known.
	assert.Equal(t, cmeTime(t, 2023, time.November, 1, 18, 0), next("ESM2024", utc(2023, 11, 1, 0)))
	assert.Equal(t, cmeTime(t, 2025, time.March, 2, 18, 0), next("ESM2025", cmeTime(t, 2025, time.March, 1, 0, 0)))
	assert.Equal(t, cmeTime(t, 2025, time.March, 4, 18, 0), next("ESM2025", cmeTime(t, 2025, time.March, 4, 17, 0)))
	for _, at := range []time.Time{cmeHour(t, time.March, 14, 19), utc(2027, 1, 1, 0)} {
		assert.Equal(t, 9999, next("ESH2024", at).Year(), "no session after expiry: %s", at)
	}
	assert.Equal(t, 9999, next("ESH2030", utc(2030, 6, 3, 0)).Year(), "no session after expiry past the calendar")
}
