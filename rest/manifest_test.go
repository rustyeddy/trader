package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/service"
)

func sampleManifest() service.Manifest {
	last := utc(2024, 1, 10, 11)
	return service.Manifest{Version: service.ManifestVersion, AsOf: utc(2024, 1, 10, 12), Datasets: []service.ManifestDataset{{
		Source: "oanda", Instrument: "EURUSD", Interval: "h1", State: service.SeriesCurrent,
		Freshness: service.Freshness{State: service.FreshCurrent, LastBar: &last, LatestExpected: &last},
	}}}
}

func manifestOf(m service.Manifest, err error) ManifestFunc {
	return func(context.Context) (service.Manifest, error) { return m, err }
}

func TestManifest_ServesTheServiceManifestAsItMarshals(t *testing.T) {
	m := sampleManifest()

	rec := serve(t, Config{Manifest: manifestOf(m, nil)}, ManifestPath)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	want, err := json.Marshal(m)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), rec.Body.String())
}

func TestManifest_RefusesParametersAndOtherMethods(t *testing.T) {
	called := false
	cfg := Config{Manifest: func(context.Context) (service.Manifest, error) { called = true; return sampleManifest(), nil }}

	param := serve(t, cfg, ManifestPath+"?instrument=EURUSD")
	post := httptest.NewRecorder()
	NewHandler(cfg).ServeHTTP(post, httptest.NewRequest(http.MethodPost, ManifestPath, nil))

	assert.Equal(t, http.StatusBadRequest, param.Code)
	assert.Equal(t, "invalid_parameter", decode[errorBody](t, param).Error.Code)
	assert.Equal(t, http.StatusMethodNotAllowed, post.Code)
	assert.Equal(t, "GET", post.Header().Get("Allow"))
	assert.False(t, called)
}

func TestManifest_Errors(t *testing.T) {
	tests := []struct {
		err  error
		code int
		name string
	}{
		{context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout"},
		{context.Canceled, 499, "cancelled"},
		{errors.New("disk on fire"), http.StatusInternalServerError, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(t, Config{Manifest: manifestOf(service.Manifest{}, tc.err)}, ManifestPath)

			assert.Equal(t, tc.code, rec.Code)
			body := decode[errorBody](t, rec)
			assert.Equal(t, tc.name, body.Error.Code)
			assert.NotContains(t, body.Error.Message, "disk on fire", "an internal error is logged, not served")
		})
	}
}

func TestManifest_IsBoundedByTheTimeoutAndNeedsTheToken(t *testing.T) {
	slow := func(ctx context.Context) (service.Manifest, error) {
		<-ctx.Done()
		return service.Manifest{}, ctx.Err()
	}
	assert.Equal(t, http.StatusGatewayTimeout, serve(t, Config{Manifest: slow, ManifestTimeout: 20 * time.Millisecond}, ManifestPath).Code)

	var left time.Duration
	budget := func(ctx context.Context) (service.Manifest, error) {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return sampleManifest(), nil
	}
	require.Equal(t, http.StatusOK, serve(t, Config{Manifest: budget, Timeout: time.Millisecond}, ManifestPath).Code)
	assert.Greater(t, left, DefaultManifestTimeout-time.Minute, "the bars' timeout does not bound the manifest")

	cfg := Config{Manifest: manifestOf(sampleManifest(), nil), Token: "t0ken"}
	assert.Equal(t, http.StatusUnauthorized, serve(t, cfg, ManifestPath).Code)
	assert.Equal(t, http.StatusOK, serve(t, cfg, ManifestPath, "Authorization", "Bearer t0ken").Code)
}
