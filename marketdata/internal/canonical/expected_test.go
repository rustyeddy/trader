package canonical

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A session the provider is known not to have is not expected (#822): February
// 16 to 18 2011 holds three sessions, and the 17th is listed.
func TestCountUSEquityExpected_SkipsAKnownHole(t *testing.T) {
	from, to, now := minute(2011, 2, 16, 0, 0), minute(2011, 2, 19, 0, 0), minute(2026, 1, 1, 0, 0)

	all, err := CountUSEquityExpected(PolicyUSEquityCloseV2, from, to, now, nil)
	require.NoError(t, err)
	known, err := CountUSEquityExpected(PolicyUSEquityCloseV2, from, to, now, knownSessions(t, 17))
	require.NoError(t, err)

	assert.Equal(t, 3, all)
	assert.Equal(t, 2, known)
	_, err = CountUSEquityExpected(PolicyUSEquityCloseV2, from, to, now, func(time.Time) (bool, error) { return false, assert.AnError })
	assert.ErrorIs(t, err, assert.AnError)
}

// The calendar is asked only about sessions that would open in the range, so the
// whole of its span can be counted, and one instant more on either side cannot.
func TestCountUSEquityExpected_CountsUpToTheEdgesOfTheCalendar(t *testing.T) {
	from, to := USEquityCalendarSpan()
	now := minute(2030, 1, 1, 0, 0)

	first, err := CountUSEquityExpected(PolicyUSEquityCloseV2, from, minute(1999, 1, 5, 0, 0), now, nil)
	require.NoError(t, err)
	last, err := CountUSEquityExpected(PolicyUSEquityCloseV2, minute(2028, 12, 29, 0, 0), to, now, nil)
	require.NoError(t, err)
	_, before := CountUSEquityExpected(PolicyUSEquityCloseV2, from.AddDate(0, 0, -1), to, now, nil)
	_, after := CountUSEquityExpected(PolicyUSEquityCloseV2, to, to.AddDate(0, 0, 1), now, nil)

	assert.Equal(t, 1, first, "January 4 1999")
	assert.Equal(t, 1, last, "December 29 2028")
	assert.ErrorIs(t, before, ErrOutsideCalendar)
	assert.ErrorIs(t, after, ErrOutsideCalendar)
}
