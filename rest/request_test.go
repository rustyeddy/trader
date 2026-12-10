package rest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/service"
)

const requestJSON = `{"client":"strategies","datasets":[{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2020-01-01"}]}`

func answersFor(ds []service.DatasetRequest, a service.Answer) service.RequestAnswers {
	out := service.RequestAnswers{Client: "strategies", Datasets: []service.DatasetAnswer{}, Withdrawn: []service.Enrollment{}}
	for _, d := range ds {
		out.Datasets = append(out.Datasets, service.DatasetAnswer{DatasetRequest: d, Answer: a})
	}
	return out
}

func TestRequest_StartsAJobAnswersAndReportsTheTerminalResults(t *testing.T) {
	release := make(chan struct{})
	var gotClient string
	var gotDry bool
	h := NewHandler(Config{Request: func(_ context.Context, client string, ds []service.DatasetRequest, dryRun bool,
		answered func(service.RequestAnswers), report func(service.SeriesRefresh)) (service.RequestReport, error) {
		gotClient, gotDry = client, dryRun
		a := answersFor(ds, service.AnswerWillAcquire)
		answered(a)
		<-release
		r := service.SeriesRefresh{SeriesKey: dataKey, Action: service.ActionDownload, Record: service.RefreshRecord{Result: service.RefreshOK}}
		report(r)
		row := service.ManifestDataset{Source: "oanda", Instrument: "EURUSD", Interval: "h1",
			Enrollment: service.ManifestEnrollment{State: "active", RequestedBy: "strategies"}}
		return service.RequestReport{Answers: a, Acquired: service.RefreshReport{Results: []service.SeriesRefresh{r}},
			Results: []service.ManifestDataset{row}}, nil
	}})

	code, out := do(t, h, http.MethodPost, RequestsPath, requestJSON)
	require.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, "strategies", gotClient)
	assert.False(t, gotDry)
	id, _ := out["job_id"].(string)
	require.True(t, strings.HasPrefix(id, "request_"), id)
	ds := out["answers"].(map[string]any)["datasets"].([]any)
	require.Len(t, ds, 1)
	assert.Equal(t, "will_acquire", ds[0].(map[string]any)["answer"])

	code, out = do(t, h, http.MethodPost, RequestsPath, requestJSON)
	assert.Equal(t, http.StatusConflict, code, "a repeated request while one runs launches nothing")
	assert.Equal(t, "refresh_running", errCode(out))
	code, _ = do(t, h, http.MethodPost, RefreshPath, "")
	assert.Equal(t, http.StatusNotFound, code, "refresh is not configured here")

	close(release)
	require.Eventually(t, func() bool {
		_, out = do(t, h, http.MethodGet, RequestsPath+"/"+id, "")
		return out["state"] == "done"
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "request", out["kind"])
	require.Len(t, out["datasets"], 1)
	row := out["datasets"].([]any)[0].(map[string]any)
	assert.Equal(t, "active", row["enrollment"].(map[string]any)["state"])
	assert.Len(t, out["results"], 1)

	code, _ = do(t, h, http.MethodGet, RequestsPath+"/request_nosuch", "")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestRequest_DryRunAnswersAndStartsNoJob(t *testing.T) {
	h := NewHandler(Config{Request: func(_ context.Context, _ string, ds []service.DatasetRequest, dryRun bool,
		_ func(service.RequestAnswers), _ func(service.SeriesRefresh)) (service.RequestReport, error) {
		require.True(t, dryRun)
		return service.RequestReport{Answers: answersFor(ds, service.AnswerAvailable)}, nil
	}})
	code, out := do(t, h, http.MethodPost, RequestsPath+"?dry_run=true", requestJSON)
	require.Equal(t, http.StatusOK, code)
	assert.Nil(t, out["job_id"])
	assert.Equal(t, "available", out["answers"].(map[string]any)["datasets"].([]any)[0].(map[string]any)["answer"])
}

func TestRequest_FailuresBeforeAnsweringChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		name string
	}{
		{fmt.Errorf("%w: pid 7 on host since 2026-12-10T10:00:00Z", service.ErrRefreshRunning), http.StatusConflict, "refresh_running"},
		{fmt.Errorf("%w: client %q", service.ErrInvalidDatasetRequest, "X"), http.StatusBadRequest, "invalid_request"},
		{fmt.Errorf("%w: bad from", service.ErrInvalidEnrollment), http.StatusBadRequest, "invalid_request"},
		{fmt.Errorf("disk full"), http.StatusInternalServerError, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler(Config{Request: func(context.Context, string, []service.DatasetRequest, bool,
				func(service.RequestAnswers), func(service.SeriesRefresh)) (service.RequestReport, error) {
				return service.RequestReport{}, tc.err
			}})
			code, out := do(t, h, http.MethodPost, RequestsPath, requestJSON)
			assert.Equal(t, tc.code, code)
			assert.Equal(t, tc.name, errCode(out))
			if tc.code == http.StatusConflict {
				assert.Contains(t, out["error"].(map[string]any)["message"], "pid 7 on host", "it names who holds the lock")
			}
		})
	}
}

func TestRequest_RefusesAnUnknownField(t *testing.T) {
	h := NewHandler(Config{Request: func(context.Context, string, []service.DatasetRequest, bool,
		func(service.RequestAnswers), func(service.SeriesRefresh)) (service.RequestReport, error) {
		t.Error("called with a bad body")
		return service.RequestReport{}, nil
	}})
	code, out := do(t, h, http.MethodPost, RequestsPath, `{"client":"strategies","datasets":[],"delete":true}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "invalid_request", errCode(out))
}

func TestRequest_AMissingDatasetsListIsRefusedEndToEnd(t *testing.T) {
	storetest.Root(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	eur := service.SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	_, err := mdservice.ApplyRequest(context.Background(), "strategies",
		[]service.Enrollment{{SeriesKey: eur, From: "2020-01-01", State: service.EnrollmentActive}}, nil, now, false)
	require.NoError(t, err)
	h := NewHandler(Config{Request: func(ctx context.Context, client string, ds []service.DatasetRequest, dryRun bool,
		answered func(service.RequestAnswers), report func(service.SeriesRefresh)) (service.RequestReport, error) {
		return service.Request(ctx, nil, service.RequestConfig{Refresh: service.RefreshConfig{Now: now, Owner: "test"}, DryRun: dryRun},
			client, ds, answered, report)
	}})
	for _, body := range []string{`{"client":"strategies"}`, `{"client":"strategies","datasets":null}`} {
		for _, path := range []string{RequestsPath, RequestsPath + "?dry_run=true"} {
			code, out := do(t, h, http.MethodPost, path, body)
			assert.Equal(t, http.StatusBadRequest, code, body)
			assert.Equal(t, "invalid_request", errCode(out))
		}
	}
	s, err := mdservice.ReadEnrolled()
	require.NoError(t, err)
	assert.Equal(t, mdservice.Active, s.Series[0].State, "nothing was withdrawn")
}
