package service

import (
	"context"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// January 2024, loaded, with every hour asked for observed. No raw is on disk.
func oneLoadedMonth(source string) (mdservice.QualifyRequest, mdservice.LoadResult) {
	from, to := utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)
	return mdservice.QualifyRequest{Source: source, Instrument: "EURUSD", Interval: "h1", From: from, To: to, AsOf: to.Add(time.Hour)},
		mdservice.LoadResult{Months: []MonthStatus{{Year: 2024, Month: time.January, State: MonthLoaded}},
			FirstBar: from, LastBar: utc(2024, 1, 9, 2)}
}

func TestQualify_UsesTheCheckedMonthsAndChecksTheRest(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceOANDA)
	checked := func(state string) []AuditPartition {
		return []AuditPartition{{Year: 2024, Month: 1, State: state}}
	}
	for name, tt := range map[string]struct {
		checked []AuditPartition
		want    marketdata.CoverageState
	}{
		"verified":     {checked(VerifyOK), marketdata.CoverageComplete},
		"failed":       {checked(VerifyBad), marketdata.CoverageInvalid},
		"unverifiable": {checked(AuditUnverifiable), marketdata.CoverageUnknown},
		"not checked":  {nil, marketdata.CoverageUnknown}, // checked here: there is no raw
	} {
		t.Run(name, func(t *testing.T) {
			q, err := qualify(context.Background(), nil, req, got, tt.checked)

			require.NoError(t, err)
			assert.Equal(t, tt.want, q.State)
		})
	}
}

func TestQualify_OnlyOANDAHasARawCrossCheck(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceStooq)
	got.Data = &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}
	req.ObservedOnly = true

	q, err := qualify(context.Background(), nil, req, got, nil)

	require.NoError(t, err)
	assert.Equal(t, marketdata.CoverageComplete, q.State)
}

func TestQualify_ACancelledCheckIsAnErrorNotAState(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceOANDA)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := qualify(ctx, nil, req, got, nil)

	assert.ErrorIs(t, err, context.Canceled)
}

// publishHours writes raw hours of January 9 2024 and builds them, replacing what
// was published.
func publishHours(t *testing.T, hours ...int) {
	t.Helper()
	var recs []oanda.Record
	for _, h := range hours {
		recs = append(recs, rec(utc(2024, 1, 9, h), true))
	}
	require.NoError(t, oanda.WritePartition(context.Background(),
		oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}, recs, false))
	require.NoError(t, BuildCanonical(context.Background(), nil, BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}, nil))
}

// A check of a month published after the bars were loaded says nothing about those
// bars, whether it runs here or was run by the caller.
func TestQualify_ACheckOfAnotherPublicationIsNotEvidence(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	from, to := utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)
	load := func() mdservice.LoadResult {
		got, err := mdservice.Load(ctx, mdservice.LoadRequest{Source: SourceOANDA, Instrument: "EURUSD", Interval: "h1", From: from, To: to})
		require.NoError(t, err)
		return got
	}
	check := func() (parts []AuditPartition) {
		require.NoError(t, VerifyCanonical(ctx, nil, VerifyRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: from, To: to},
			func(p PartitionVerification) { parts = append(parts, auditPartition(p)) }))
		return parts
	}
	req := mdservice.QualifyRequest{Source: SourceOANDA, Instrument: "EURUSD", Interval: "h1", From: from, To: to, AsOf: to}
	publishHours(t, 0, 1, 2)
	loaded, checked := load(), check()
	publishHours(t, 0, 1, 2, 3) // sound, and not what was loaded
	reloaded, rechecked := load(), check()

	for name, tt := range map[string]struct {
		got     mdservice.LoadResult
		checked []AuditPartition
		want    marketdata.Qualification
	}{
		"checked here after the publication":   {loaded, nil, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
		"checked by the caller after it":       {loaded, rechecked, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
		"checked by the caller, the same file": {loaded, checked, marketdata.Qualification{State: marketdata.CoverageComplete}},
		"loaded after it, checked before":      {reloaded, checked, marketdata.Qualification{State: marketdata.CoverageComplete}},
	} {
		t.Run(name, func(t *testing.T) {
			q, err := qualify(ctx, nil, req, tt.got, tt.checked)

			require.NoError(t, err)
			assert.Equal(t, tt.want, q)
		})
	}
}
