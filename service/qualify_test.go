package service

import (
	"context"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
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
