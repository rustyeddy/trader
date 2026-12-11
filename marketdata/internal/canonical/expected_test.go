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
