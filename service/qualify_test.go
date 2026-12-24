package service

import (
	"context"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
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
		mdservice.LoadResult{Months: []MonthStatus{{Year: 2024, Month: time.January, State: MonthLoaded, Digest: "sha256:a"}},
			FirstBar: from, LastBar: utc(2024, 1, 9, 2)}
}

// record writes the validation of January 2024 for the file of digest.
func record(t *testing.T, result mdservice.ValidationResult, digest string, at time.Time) {
	t.Helper()
	require.NoError(t, mdservice.WriteValidation(context.Background(),
		mdservice.MonthKey{Source: SourceOANDA, Instrument: "EURUSD", Interval: "h1", Year: 2024, Month: time.January},
		mdservice.Validation{ValidatedAt: at, Result: result, CanonicalFingerprint: digest}))
}

func TestQualify_TakesTheRawEvidenceFromTheRecordOfTheFileLoaded(t *testing.T) {
	at := utc(2026, 12, 1, 2)
	for name, tt := range map[string]struct {
		result        mdservice.ValidationResult
		digest        string
		want          marketdata.CoverageState
		wantValidated time.Time
	}{
		"verified":        {mdservice.ValidationVerified, "sha256:a", marketdata.CoverageComplete, at},
		"failed":          {mdservice.ValidationFailed, "sha256:a", marketdata.CoverageInvalid, at},
		"no raw":          {mdservice.ValidationNoRaw, "sha256:a", marketdata.CoverageUnknown, at},
		"another file":    {mdservice.ValidationVerified, "sha256:b", marketdata.CoverageUnknown, time.Time{}},
		"never validated": {"", "", marketdata.CoverageUnknown, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			req, got := oneLoadedMonth(SourceOANDA)
			if tt.result != "" {
				record(t, tt.result, tt.digest, at)
			}

			q, err := qualify(context.Background(), nil, req, got)

			require.NoError(t, err)
			assert.Equal(t, tt.want, q.State)
			assert.Equal(t, tt.wantValidated, q.ValidatedAt)
		})
	}
}

// validated_at is the oldest over the months judged, and absent when any of them
// has no record; a month a replay leaves out does not count.
func TestQualify_ValidatedAtIsTheOldestAndAbsentWhenAMonthHasNone(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceOANDA)
	req.To, req.AsOf = utc(2024, 3, 1, 0), utc(2024, 3, 2, 0)
	got.Months = append(got.Months, MonthStatus{Year: 2024, Month: time.February, State: MonthLoaded, Digest: "sha256:b"})
	record(t, mdservice.ValidationVerified, "sha256:a", utc(2026, 12, 2, 0))

	none, err := qualify(context.Background(), nil, req, got)
	require.NoError(t, err)
	require.NoError(t, mdservice.WriteValidation(context.Background(),
		mdservice.MonthKey{Source: SourceOANDA, Instrument: "EURUSD", Interval: "h1", Year: 2024, Month: time.February},
		mdservice.Validation{ValidatedAt: utc(2026, 12, 1, 0), Result: mdservice.ValidationVerified, CanonicalFingerprint: "sha256:b"}))
	both, err := qualify(context.Background(), nil, req, got)
	require.NoError(t, err)
	req.Replay, req.AsOf = true, utc(2024, 1, 20, 0)
	replay, err := qualify(context.Background(), nil, req, got)
	require.NoError(t, err)

	assert.True(t, none.ValidatedAt.IsZero())
	assert.Equal(t, utc(2026, 12, 1, 0), both.ValidatedAt)
	assert.Equal(t, utc(2026, 12, 2, 0), replay.ValidatedAt)
}

func TestQualify_AnUnusableRecordIsNoRecord(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceOANDA)
	require.NoError(t, store.Write(context.Background(), "oanda/validation/EURUSD/EURUSD-h1.json", []byte("{")))

	q, err := qualify(context.Background(), nil, req, got)

	require.NoError(t, err)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, q)
}

func TestQualify_OnlyOANDAHasARawCrossCheck(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceStooq)
	got.Data = &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}
	req.ObservedOnly = true

	q, err := qualify(context.Background(), nil, req, got)

	require.NoError(t, err)
	assert.Equal(t, marketdata.CoverageComplete, q.State)
	assert.True(t, q.ValidatedAt.IsZero())
}

func TestQualify_CancellationIsAnErrorNotAState(t *testing.T) {
	storetest.Root(t)
	req, got := oneLoadedMonth(SourceOANDA)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := qualify(ctx, nil, req, got)

	assert.ErrorIs(t, err, context.Canceled)
}
