package canonical

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/marketdata"
)

func TestTradeCalendar_USEquityGivesWhatTheUSEquityFunctionsGive(t *testing.T) {
	const cal = CalendarUSEquityV3
	const policy = PolicyUSEquityCloseV2
	from, to, now := utc(2024, 3, 1, 0), utc(2024, 3, 12, 0), utc(2024, 3, 12, 0)

	want, werr := USEquitySession(2024, time.March, 1)
	got, gerr := TradeSession(cal, 2024, time.March, 1)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	assert.Equal(t, want, got)

	got, gerr = TradeSessionAt(cal, want.Open)
	require.NoError(t, gerr)
	assert.Equal(t, want, got)
	_, gerr = TradeSessionAt(cal, want.Open.Add(time.Minute))
	assert.ErrorIs(t, gerr, ErrMisaligned)
	_, gerr = TradeSession(cal, 2024, time.March, 2)
	assert.ErrorIs(t, gerr, ErrNonSession)
	_, gerr = TradeSession(cal, 2029, time.January, 2)
	assert.ErrorIs(t, gerr, ErrOutsideCalendar)

	bars := []marketdata.Bar{{Time: want.Open}, {Time: minute(2024, 3, 6, 14, 30)}}
	wantGaps, werr := USEquityGapsWith(bars, nil)
	gotGaps, gerr := TradeGapsWith(cal, "SPY", D1, bars, nil)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	require.NotEmpty(t, wantGaps)
	assert.Equal(t, wantGaps, gotGaps)

	wantLatest, werr := LatestUSEquitySession(policy, now)
	gotLatest, gerr := LatestTradeSession(cal, "SPY", D1, policy, now)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	assert.Equal(t, wantLatest, gotLatest)

	wantFirst, wantOK, werr := FirstUSEquitySessionIn(policy, from, to, now)
	gotFirst, gotOK, gerr := FirstTradeSessionIn(cal, "SPY", D1, policy, from, to, now)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	assert.True(t, gotOK)
	assert.Equal(t, wantOK, gotOK)
	assert.Equal(t, wantFirst, gotFirst)

	wantN, werr := CountUSEquityExpected(policy, from, to, now, nil)
	gotN, gerr := CountTradeExpected(cal, "SPY", D1, policy, from, to, now, nil)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	assert.Positive(t, gotN)
	assert.Equal(t, wantN, gotN)

	wantFrom, wantTo := USEquityCalendarSpan()
	gotFrom, gotTo, gerr := TradeCalendarSpan(cal)
	require.NoError(t, gerr)
	assert.Equal(t, wantFrom, gotFrom)
	assert.Equal(t, wantTo, gotTo)

	wantNext, werr := NextUSEquityOpening(from)
	gotNext, gerr := NextTradeOpening(cal, "SPY", D1, from)
	require.NoError(t, werr)
	require.NoError(t, gerr)
	assert.Equal(t, wantNext, gotNext)
}

func TestTradeCalendar_AnUnknownNameIsNeverAFallback(t *testing.T) {
	at := minute(2024, 3, 1, 14, 30)
	policy := PolicyUSEquityCloseV2
	for _, cal := range []string{"", "no-such-calendar"} {
		for name, call := range map[string]func() error{
			"TradeSession":   func() error { _, err := TradeSession(cal, 2024, time.March, 1); return err },
			"TradeSessionAt": func() error { _, err := TradeSessionAt(cal, at); return err },
			"TradeGapsWith":  func() error { _, err := TradeGapsWith(cal, "ESH2024", H1, nil, nil); return err },
			"LatestTradeSession": func() error {
				_, err := LatestTradeSession(cal, "ESH2024", H1, policy, at)
				return err
			},
			"FirstTradeSessionIn": func() error {
				_, _, err := FirstTradeSessionIn(cal, "ESH2024", H1, policy, at, at.AddDate(0, 0, 1), at)
				return err
			},
			"CountTradeExpected": func() error {
				_, err := CountTradeExpected(cal, "ESH2024", H1, policy, at, at.AddDate(0, 0, 1), at, nil)
				return err
			},
			"TradeCalendarSpan": func() error { _, _, err := TradeCalendarSpan(cal); return err },
			"NextTradeOpening":  func() error { _, err := NextTradeOpening(cal, "ESH2024", H1, at); return err },
		} {
			assert.ErrorIs(t, call(), ErrUnknownCalendar, "%s %q", name, cal)
		}
	}
}
