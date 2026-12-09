package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/service"
)

var dataKey = service.SeriesKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}

func do(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestEnroll_CreatesThenReportsUnchanged(t *testing.T) {
	enrolled := map[service.SeriesKey]bool{}
	h := NewHandler(Config{Enroll: func(_ context.Context, e service.Enrollment) (service.Enrollment, bool, error) {
		if e.Source != "oanda" {
			return service.Enrollment{}, false, fmt.Errorf("%w: %s", service.ErrUnsupportedSeries, e.SeriesKey)
		}
		if e.From == "" {
			return service.Enrollment{}, false, fmt.Errorf("%w: no from", service.ErrInvalidEnrollment)
		}
		changed := !enrolled[e.SeriesKey]
		enrolled[e.SeriesKey] = true
		e.State = service.EnrollmentActive
		return e, changed, nil
	}})
	body := `{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2020-01-01"}`

	code, out := do(t, h, http.MethodPost, EnrollmentsPath, body)
	assert.Equal(t, http.StatusCreated, code)
	assert.Equal(t, true, out["changed"])
	assert.Equal(t, "EURUSD", out["enrollment"].(map[string]any)["instrument"])

	code, out = do(t, h, http.MethodPost, EnrollmentsPath, body)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, out["changed"])

	code, out = do(t, h, http.MethodPost, EnrollmentsPath, `{"source":"nosuch","instrument":"X","interval":"h1","from":"2020-01-01"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "unsupported", errCode(out))

	code, out = do(t, h, http.MethodPost, EnrollmentsPath, `{"source":"oanda","instrument":"EURUSD","interval":"h1"}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "invalid_request", errCode(out))

	code, out = do(t, h, http.MethodPost, EnrollmentsPath, `{"source":"oanda","instrumnet":"EURUSD"}`)
	assert.Equal(t, http.StatusBadRequest, code, "an unknown field is refused")
	assert.Equal(t, "invalid_request", errCode(out))

	code, _ = do(t, h, http.MethodGet, EnrollmentsPath, "")
	assert.Equal(t, http.StatusMethodNotAllowed, code)
}

func TestWithdraw_ReportsTheEntryOrNotEnrolled(t *testing.T) {
	h := NewHandler(Config{Withdraw: func(_ context.Context, k service.SeriesKey) (service.Enrollment, error) {
		if k != dataKey {
			return service.Enrollment{}, fmt.Errorf("%w: %s", service.ErrNotEnrolled, k)
		}
		return service.Enrollment{SeriesKey: k, State: service.EnrollmentInactive}, nil
	}})
	code, out := do(t, h, http.MethodPost, WithdrawPath, `{"source":"oanda","instrument":"EURUSD","interval":"h1"}`)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "inactive", out["enrollment"].(map[string]any)["state"])

	code, out = do(t, h, http.MethodPost, WithdrawPath, `{"source":"oanda","instrument":"GBPUSD","interval":"h1"}`)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "not_enrolled", errCode(out))
}

func TestRefresh_StartsAJobAnswersWithItsPlanAndReportsIt(t *testing.T) {
	release := make(chan struct{})
	plan := service.RefreshPlan{AsOf: utc(2024, 1, 3, 12), Items: []service.RefreshItem{{SeriesKey: dataKey, Action: service.ActionDownload}}}
	h := NewHandler(Config{Refresh: func(_ context.Context, planned func(service.RefreshPlan), report func(service.SeriesRefresh)) (service.RefreshReport, error) {
		planned(plan)
		<-release
		r := service.SeriesRefresh{SeriesKey: dataKey, Action: service.ActionDownload, Record: service.RefreshRecord{Result: service.RefreshOK}}
		report(r)
		return service.RefreshReport{Plan: plan, Results: []service.SeriesRefresh{r}}, nil
	}})

	code, out := do(t, h, http.MethodPost, RefreshPath, "")
	require.Equal(t, http.StatusAccepted, code)
	id, _ := out["job_id"].(string)
	require.True(t, strings.HasPrefix(id, "refresh_"), id)
	items := out["plan"].(map[string]any)["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, "download", items[0].(map[string]any)["action"])

	code, out = do(t, h, http.MethodPost, RefreshPath, "")
	assert.Equal(t, http.StatusConflict, code, "one refresh at a time")
	assert.Equal(t, "refresh_running", errCode(out))
	assert.Equal(t, id, out["job_id"])

	code, out = do(t, h, http.MethodGet, RefreshPath+"/"+id, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "running", out["state"])

	close(release)
	require.Eventually(t, func() bool {
		_, out = do(t, h, http.MethodGet, RefreshPath+"/"+id, "")
		return out["state"] == "done"
	}, 5*time.Second, 10*time.Millisecond)
	assert.Len(t, out["results"], 1)

	code, out = do(t, h, http.MethodGet, RefreshPath+"/refresh_nosuch", "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "not_found", errCode(out))
}

func TestRefresh_ALockHeldElsewhereIsAConflict(t *testing.T) {
	h := NewHandler(Config{Refresh: func(context.Context, func(service.RefreshPlan), func(service.SeriesRefresh)) (service.RefreshReport, error) {
		return service.RefreshReport{}, fmt.Errorf("%w: pid 7 on host", service.ErrRefreshRunning)
	}})
	code, out := do(t, h, http.MethodPost, RefreshPath, "")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "refresh_running", errCode(out))

	h = NewHandler(Config{Refresh: func(context.Context, func(service.RefreshPlan), func(service.SeriesRefresh)) (service.RefreshReport, error) {
		return service.RefreshReport{}, errors.New("disk full")
	}})
	code, out = do(t, h, http.MethodPost, RefreshPath, "")
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Equal(t, "internal", errCode(out))
}

func TestDataEndpoints_AreServedOnlyWhenConfigured(t *testing.T) {
	h := NewHandler(Config{})
	code, out := do(t, h, http.MethodPost, RefreshPath, "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "no such endpoint; the API has "+BarsPath+", "+ManifestPath, out["error"].(map[string]any)["message"])
}
