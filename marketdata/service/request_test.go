package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

var (
	gbpusdH1 = SeriesKey{Source: "oanda", Instrument: "GBPUSD", Interval: "h1"}
	usdjpyD1 = SeriesKey{Source: "oanda", Instrument: "USDJPY", Interval: "d1"}
)

func want(k SeriesKey, state EnrollmentState) Enrollment {
	return Enrollment{SeriesKey: k, From: "2020-01-01", State: state}
}

func TestApplyRequest_AddsWithdrawsAndIsIdempotent(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()

	out, err := ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Active), want(gbpusdH1, Pending)}, nil, enrollNow, false)
	require.NoError(t, err)
	assert.True(t, out.Changed)
	require.Len(t, out.Series, 2)
	assert.Equal(t, Active, out.Series[0].State)
	assert.Equal(t, Pending, out.Series[1].State)
	assert.Equal(t, "strategies", out.Series[1].RequestedBy)

	out, err = ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Active), want(gbpusdH1, Pending)}, nil, enrollNow.Add(time.Hour), false)
	require.NoError(t, err)
	assert.False(t, out.Changed, "the same set again changes nothing")
	assert.Equal(t, enrollNow, out.Series[1].EnrolledAt)

	// GBPUSD leaves the set: it is withdrawn, not deleted.
	out, err = ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Active)}, nil, enrollNow.Add(2*time.Hour), false)
	require.NoError(t, err)
	require.Len(t, out.Withdrawn, 1)
	assert.Equal(t, gbpusdH1, out.Withdrawn[0].SeriesKey)
	s, err := ReadEnrolled()
	require.NoError(t, err)
	require.Len(t, s.Series, 2, "nothing is deleted")
	g := s.Series[s.index(gbpusdH1)]
	assert.Equal(t, Inactive, g.State)
	assert.Equal(t, enrollNow.Add(2*time.Hour), g.WithdrawnAt)
}

func TestApplyRequest_NeverDemotesAndKeepsOthersSeries(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// Enrolled by hand: no request may change or withdraw it.
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: usdjpyD1, From: "2010-01-01"}, enrollNow)
	require.NoError(t, err)
	_, err = ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Active)}, nil, enrollNow, false)
	require.NoError(t, err)

	out, err := ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Pending), want(usdjpyD1, Pending)}, nil, enrollNow.Add(time.Hour), false)
	require.NoError(t, err)
	assert.Equal(t, Active, out.Series[0].State, "an active series is never made pending again")
	assert.Equal(t, Active, out.Series[1].State, "a series enrolled by hand is left as it is")
	assert.Equal(t, "2010-01-01", out.Series[1].From)
	assert.Empty(t, out.Series[1].RequestedBy)

	out, err = ApplyRequest(ctx, "strategies", nil, nil, enrollNow.Add(2*time.Hour), false)
	require.NoError(t, err)
	require.Len(t, out.Withdrawn, 1, "only the client's own series is withdrawn")
	assert.Equal(t, eurusdH1, out.Withdrawn[0].SeriesKey)

	// Another client's request does not touch strategies' series either.
	_, err = ApplyRequest(ctx, "strategies", []Enrollment{want(gbpusdH1, Pending)}, nil, enrollNow.Add(3*time.Hour), false)
	require.NoError(t, err)
	out, err = ApplyRequest(ctx, "other", nil, nil, enrollNow.Add(4*time.Hour), false)
	require.NoError(t, err)
	assert.False(t, out.Changed)
}

func TestApplyRequest_KeepIsNotWithdrawn(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Active)}, nil, enrollNow, false)
	require.NoError(t, err)
	out, err := ApplyRequest(ctx, "strategies", nil, []SeriesKey{eurusdH1}, enrollNow.Add(time.Hour), false)
	require.NoError(t, err)
	assert.False(t, out.Changed, "a series kept (unavailable for now) is not withdrawn")
}

func TestApplyRequest_ReactivatesAWithdrawnSeriesAndClaimsIt(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, _, err := Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2005-01-03"}, enrollNow)
	require.NoError(t, err)
	_, err = Withdraw(ctx, eurusdH1, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	out, err := ApplyRequest(ctx, "strategies", []Enrollment{want(eurusdH1, Pending)}, nil, enrollNow.Add(2*time.Hour), false)
	require.NoError(t, err)
	e := out.Series[0]
	assert.Equal(t, Pending, e.State)
	assert.Equal(t, "strategies", e.RequestedBy)
	assert.True(t, e.WithdrawnAt.IsZero())
	assert.Equal(t, enrollNow.Add(2*time.Hour), e.EnrolledAt)
}

func TestApplyRequest_DryRunWritesNothing(t *testing.T) {
	storetest.Root(t)
	out, err := ApplyRequest(context.Background(), "strategies", []Enrollment{want(eurusdH1, Pending)}, nil, enrollNow, true)
	require.NoError(t, err)
	assert.True(t, out.Changed)
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Empty(t, s.Series)
}

func TestApplyRequest_RefusesABadRequest(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		client string
		want   []Enrollment
		keep   []SeriesKey
	}{
		"no client":        {"", nil, nil},
		"upper-case":       {"Strategies", nil, nil},
		"twice":            {"s", []Enrollment{want(eurusdH1, Active), want(eurusdH1, Pending)}, nil},
		"wanted and kept":  {"s", []Enrollment{want(eurusdH1, Active)}, []SeriesKey{eurusdH1}},
		"inactive state":   {"s", []Enrollment{want(eurusdH1, Inactive)}, nil},
		"malformed series": {"s", []Enrollment{{SeriesKey: SeriesKey{Source: "oanda"}, From: "2020-01-01", State: Active}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ApplyRequest(ctx, tc.client, tc.want, tc.keep, enrollNow, false)
			assert.Error(t, err)
		})
	}
}

func TestUnfetchedHistory(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	spy := SeriesKey{Source: "alpaca", Instrument: "SPY", Interval: "d1"}
	for name, tc := range map[string]struct {
		k     SeriesKey
		from  string
		first time.Time
		gap   bool
	}{
		"no bar yet": {eurusdH1, "2020-01-01", time.Time{}, false},
		// 2020-01-01 is a holiday; the first H1 bar after it opens 2020-01-01 23:00 UTC.
		"holds its start": {eurusdH1, "2020-01-01", time.Date(2020, 1, 1, 23, 0, 0, 0, time.UTC), false},
		"lacks a year":    {eurusdH1, "2019-01-01", time.Date(2020, 1, 1, 23, 0, 0, 0, time.UTC), true},
		// From a Saturday to the Sunday reopening: the weekend expects nothing.
		"weekend only":         {eurusdH1, "2026-12-05", time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC), false},
		"equity holds start":   {spy, "2026-01-01", time.Date(2026, 1, 2, 14, 30, 0, 0, time.UTC), false},
		"equity lacks a month": {spy, "2025-12-01", time.Date(2026, 1, 2, 14, 30, 0, 0, time.UTC), true},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := UnfetchedHistory(tc.k, tc.from, tc.first, now)
			require.NoError(t, err)
			if !tc.gap {
				assert.Nil(t, g)
				return
			}
			require.NotNil(t, g)
			assert.Equal(t, HistoryGap{From: tc.from, To: tc.first}, *g)
		})
	}
	_, err := UnfetchedHistory(eurusdH1, "2020", time.Now(), now)
	assert.ErrorIs(t, err, ErrInvalidEnrollment)
}

func TestUnfetchedHistory_AsksTheProfilesCalendar(t *testing.T) {
	setProfileCalendar(t, seriesID{"alpaca", "SPY", "d1"}, "cme-equity-index-v1")
	spy := SeriesKey{Source: "alpaca", Instrument: "SPY", Interval: "d1"}

	_, err := UnfetchedHistory(spy, "2025-12-01", time.Date(2026, 1, 2, 14, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))

	assert.ErrorIs(t, err, canonical.ErrUnknownCalendar)
}

func TestEnroll_ByHandTakesASeriesFromItsClient(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := ApplyRequest(ctx, "strategies", []Enrollment{want(gbpusdH1, Pending), want(eurusdH1, Active)}, nil, enrollNow, false)
	require.NoError(t, err)

	// A pending series enrolled by hand, and an active one enrolled again from
	// the same start: both become the operator's.
	got, changed, err := Enroll(ctx, Enrollment{SeriesKey: gbpusdH1, From: "2020-01-01"}, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, Active, got.State)
	assert.Empty(t, got.RequestedBy)
	got, changed, err = Enroll(ctx, Enrollment{SeriesKey: eurusdH1, From: "2020-01-01"}, enrollNow.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, changed, "clearing the client is a change")
	assert.Empty(t, got.RequestedBy)

	out, err := ApplyRequest(ctx, "strategies", []Enrollment{}, nil, enrollNow.Add(2*time.Hour), false)
	require.NoError(t, err)
	assert.Empty(t, out.Withdrawn, "the former client's empty set withdraws neither")
	s, err := ReadEnrolled()
	require.NoError(t, err)
	for _, e := range s.Series {
		assert.Equal(t, Active, e.State, e.String())
	}
}
