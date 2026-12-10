package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

var refreshGBPUSD = SeriesKey{Source: SourceOANDA, Instrument: "GBPUSD", Interval: "h1"}

type fakeToken struct{}

func (fakeToken) Token(context.Context) (string, error) { return "token", nil }

// requestCfg is a request at refreshNow with an OANDA credential configured.
func requestCfg(dryRun bool) RequestConfig {
	return RequestConfig{Refresh: RefreshConfig{Now: refreshNow, Owner: "test", Run: "req-1",
		OANDA: ProviderConfig{Credential: fakeToken{}}}, DryRun: dryRun}
}

func ask(k SeriesKey, from string) DatasetRequest { return DatasetRequest{SeriesKey: k, From: from} }

func enrolledEntry(t *testing.T, k SeriesKey) Enrollment {
	t.Helper()
	s, err := ReadEnrolled()
	require.NoError(t, err)
	for _, e := range s.Series {
		if e.SeriesKey == k {
			return e
		}
	}
	t.Fatalf("%s is not in the store", k)
	return Enrollment{}
}

func TestRequest_AcquiresANewSeriesAndEnrollsItOnlyOnceValid(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)} // through 2024-01-03 11:00
	var answered RequestAnswers
	var pendingAtAnswer EnrollmentState
	rep, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, func(a RequestAnswers) {
			answered = a
			pendingAtAnswer = enrolledEntry(t, refreshEURUSD).State
			assert.Empty(t, f.reqs, "the answers come before any download")
		}, nil)
	require.NoError(t, err)

	require.Len(t, answered.Datasets, 1)
	assert.Equal(t, AnswerWillAcquire, answered.Datasets[0].Answer)
	assert.Equal(t, EnrollmentPending, pendingAtAnswer, "not enrolled until its backfill passes")
	require.Len(t, rep.Acquired.Results, 1)
	assert.Equal(t, RefreshOK, rep.Acquired.Results[0].Record.Result)

	e := enrolledEntry(t, refreshEURUSD)
	assert.Equal(t, EnrollmentActive, e.State, "active once its acquisition passed")
	assert.Equal(t, "strategies", e.RequestedBy)

	require.Len(t, rep.Results, 1, "the terminal result is the series' manifest row")
	row := rep.Results[0]
	assert.Equal(t, "active", row.Enrollment.State)
	require.NotNil(t, row.Coverage)
	assert.Equal(t, utc(2024, 1, 3, 11), *row.Coverage.LastBar)
	require.NotNil(t, row.Validation)
	assert.True(t, row.Validation.OK)

	// Repeating it: available, no download, nothing changed.
	f.reqs = nil
	rep, err = request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, AnswerAvailable, rep.Answers.Datasets[0].Answer)
	assert.False(t, rep.Answers.Changed)
	assert.Empty(t, f.reqs, "a repeated request launches no work")
}

func TestRequest_AFailedAcquisitionStaysPendingAndTheNightlyRefreshRetriesIt(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 30)} // stops short at 05:00
	rep, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	assert.Equal(t, RefreshIncomplete, rep.Acquired.Results[0].Record.Result)
	assert.Equal(t, EnrollmentPending, enrolledEntry(t, refreshEURUSD).State)
	require.Len(t, rep.Results, 1, "a failed acquisition still reports where it stands")
	assert.Equal(t, "pending", rep.Results[0].Enrollment.State)

	// The nightly refresh plans pending series and activates one that passes.
	f.series = dlHourly(utc(2024, 1, 2, 0), 36)
	_, err = refreshEnrolled(context.Background(), nil, oandaOnly(f), "nightly", "run-2", refreshNow, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, EnrollmentActive, enrolledEntry(t, refreshEURUSD).State)
}

func TestRequest_AnswersUnsupportedAndUnavailableAndChangesNothingForThem(t *testing.T) {
	storetest.Root(t)
	cfg := requestCfg(false)
	cfg.Refresh.OANDA.Credential = nil
	f := &dlFetcher{}
	rep, err := request(context.Background(), nil, oandaOnly(f), cfg, "strategies", []DatasetRequest{
		ask(SeriesKey{Source: SourceOANDA, Instrument: "EURUSD", Interval: "m1"}, "2024-01-02"),
		ask(refreshEURUSD, "2024-01-02"),
		ask(SeriesKey{Source: SourceStooq, Instrument: "SPY", Interval: "d1"}, "2024-01-02"),
	}, nil, nil)
	require.NoError(t, err)
	got := rep.Answers.Datasets
	assert.Equal(t, AnswerUnsupported, got[0].Answer)
	assert.Equal(t, AnswerUnavailable, got[1].Answer)
	assert.Equal(t, "credentials not configured for oanda", got[1].Reason)
	assert.Equal(t, AnswerUnavailable, got[2].Answer)
	assert.Contains(t, got[2].Reason, "historical source")
	assert.False(t, rep.Answers.Changed)
	assert.Empty(t, f.reqs)
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Empty(t, s.Series)
}

func TestRequest_WithdrawsWhatTheSetDropsButNotWhatIsUnavailable(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}
	_, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02"), ask(refreshGBPUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)

	// Without credentials GBPUSD is unavailable to fetch now, but still wanted;
	// EURUSD leaves the set.
	cfg := requestCfg(false)
	cfg.Refresh.Now = refreshNow.Add(2 * time.Hour) // both are behind now
	cfg.Refresh.OANDA.Credential = nil
	rep, err := request(context.Background(), nil, oandaOnly(f), cfg, "strategies",
		[]DatasetRequest{ask(refreshGBPUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, AnswerUnavailable, rep.Answers.Datasets[0].Answer)
	require.Len(t, rep.Answers.Withdrawn, 1)
	assert.Equal(t, refreshEURUSD, rep.Answers.Withdrawn[0].SeriesKey)
	assert.Equal(t, EnrollmentInactive, enrolledEntry(t, refreshEURUSD).State)
	assert.Equal(t, EnrollmentActive, enrolledEntry(t, refreshGBPUSD).State, "an unavailable series is not withdrawn")
}

func TestRequest_ExitsWhenTheRefreshLockIsHeld(t *testing.T) {
	storetest.Root(t)
	release, err := mdservice.LockRefresh("pid 42 on elsewhere", refreshNow.Add(-time.Hour))
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}
	_, err = request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, func(RequestAnswers) { t.Error("answered while the lock is held") }, nil)
	require.ErrorIs(t, err, ErrRefreshRunning)
	assert.Contains(t, err.Error(), "pid 42 on elsewhere")
	s, err := ReadEnrolled()
	require.NoError(t, err)
	assert.Empty(t, s.Series, "nothing changes")

	// A dry run takes no lock and writes nothing.
	rep, err := request(context.Background(), nil, oandaOnly(f), requestCfg(true), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, AnswerWillAcquire, rep.Answers.Datasets[0].Answer)
	assert.True(t, rep.Answers.Changed, "it says what would change")
	s, err = ReadEnrolled()
	require.NoError(t, err)
	assert.Empty(t, s.Series)
	assert.Empty(t, f.reqs)
}

func TestRequest_NotesHistoryBeforeTheFirstBar(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}
	_, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)

	// Wanting it from a week earlier: held and current, so available, with the
	// earlier week noted for a backfill.
	rep, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2023-12-26")}, nil, nil)
	require.NoError(t, err)
	a := rep.Answers.Datasets[0]
	assert.Equal(t, AnswerAvailable, a.Answer)
	assert.Contains(t, a.Reason, "history from 2023-12-26")
	e := enrolledEntry(t, refreshEURUSD)
	require.NotNil(t, e.UnfetchedHistory)
	assert.Equal(t, HistoryGap{From: "2023-12-26", To: utc(2024, 1, 2, 0)}, *e.UnfetchedHistory)
	assert.Equal(t, "2023-12-26", e.From)
}

func TestRequest_RefusesAMalformedRequest(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{}
	_, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-1-2")}, nil, nil)
	assert.ErrorIs(t, err, ErrInvalidEnrollment)
	_, err = request(context.Background(), nil, oandaOnly(f), requestCfg(false), "Strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	assert.ErrorIs(t, err, ErrInvalidDatasetRequest)
	_, err = request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02"), ask(refreshEURUSD, "2023-01-02")}, nil, nil)
	assert.ErrorIs(t, err, ErrInvalidDatasetRequest)
}

func TestRequest_AMissingDatasetsListIsRefusedAndChangesNothing(t *testing.T) {
	storetest.Root(t)
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}
	_, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies",
		[]DatasetRequest{ask(refreshEURUSD, "2024-01-02")}, nil, nil)
	require.NoError(t, err)

	_, err = request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies", nil, nil, nil)
	require.ErrorIs(t, err, ErrInvalidDatasetRequest)
	assert.Contains(t, err.Error(), "datasets is required")
	assert.Equal(t, EnrollmentActive, enrolledEntry(t, refreshEURUSD).State, "a missing list withdraws nothing")

	rep, err := request(context.Background(), nil, oandaOnly(f), requestCfg(false), "strategies", []DatasetRequest{}, nil, nil)
	require.NoError(t, err)
	require.Len(t, rep.Answers.Withdrawn, 1, "an explicit empty list withdraws the client's series")
	assert.Equal(t, EnrollmentInactive, enrolledEntry(t, refreshEURUSD).State)
}

func TestRequest_HeldDataThatFailsValidationIsUnavailable(t *testing.T) {
	// EURUSD H1 at 06:00 and 11:00 only: an unexplained gap inside what is held.
	for name, now := range map[string]time.Time{"current": manifestNow, "behind": manifestNow.Add(6 * time.Hour)} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 10, 6), true), rec(utc(2024, 1, 10, 11), true))
			require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
			cfg := requestCfg(false)
			cfg.Refresh.Now = now
			f := &dlFetcher{}

			rep, err := request(context.Background(), nil, oandaOnly(f), cfg, "strategies",
				[]DatasetRequest{ask(refreshEURUSD, "2024-01-10")}, nil, nil)
			require.NoError(t, err)
			a := rep.Answers.Datasets[0]
			assert.Equal(t, AnswerUnavailable, a.Answer, "no acquisition is promised that a refresh cannot pass")
			assert.Contains(t, a.Reason, "fails validation (1 unexplained gaps), which a refresh cannot repair")
			assert.Contains(t, a.Reason, "trader data audit")
			assert.Nil(t, a.Enrollment)
			assert.False(t, rep.Answers.Changed)
			assert.Empty(t, rep.Acquired.Results)
			assert.Empty(t, f.reqs)
		})
	}
}

func TestRefresh_APendingSeriesWhoseDataFailsValidationStaysPending(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 10, 6), true), rec(utc(2024, 1, 10, 11), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	_, err := mdservice.ApplyRequest(context.Background(), "strategies",
		[]Enrollment{{SeriesKey: refreshEURUSD, From: "2024-01-10", State: EnrollmentPending}}, nil, manifestNow, false)
	require.NoError(t, err)
	f := &dlFetcher{}

	rep, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "nightly", "run-2", manifestNow, nil, nil)
	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	r := rep.Results[0]
	assert.Equal(t, ActionNone, r.Action)
	assert.Equal(t, RefreshFailed, r.Record.Result)
	assert.Contains(t, r.Record.Error, "the acquired data fails validation")
	assert.Equal(t, EnrollmentPending, enrolledEntry(t, refreshEURUSD).State, "never activated on data that fails the audit")
	assert.Empty(t, f.reqs)
}

func TestRequest_AHeldStooqSeriesIsAvailableOnlyWhenValid(t *testing.T) {
	spy := SeriesKey{Source: SourceStooq, Instrument: "SPY", Interval: "d1"}
	cfg := requestCfg(false)
	cfg.Refresh.Now = manifestNow

	storetest.Root(t)
	buildSPY(t, stooqRow("20240327", "10"), stooqRow("20240328", "20"))
	rep, err := request(context.Background(), nil, oandaOnly(&dlFetcher{}), cfg, "strategies", []DatasetRequest{ask(spy, "2024-03-27")}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, AnswerAvailable, rep.Answers.Datasets[0].Answer)

	storetest.Root(t)
	buildSPY(t, stooqRow("20240325", "10"), stooqRow("20240328", "20")) // two sessions missing between
	rep, err = request(context.Background(), nil, oandaOnly(&dlFetcher{}), cfg, "strategies", []DatasetRequest{ask(spy, "2024-03-25")}, nil, nil)
	require.NoError(t, err)
	a := rep.Answers.Datasets[0]
	assert.Equal(t, AnswerUnavailable, a.Answer)
	assert.Contains(t, a.Reason, "fails validation")
	assert.Nil(t, a.Enrollment, "it is not enrolled")
}
