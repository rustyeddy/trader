package stooq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var retrieved = time.Date(2026, 12, 4, 22, 0, 0, 0, time.FixedZone("x", -5*3600))

// serve answers every request with status, content type and body, and records
// the requests.
func serve(t *testing.T, status int, contentType, body string) (*Client, *[]*http.Request) {
	t.Helper()
	var got []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(ClientConfig{BaseURL: srv.URL, Now: func() time.Time { return retrieved }})
	require.NoError(t, err)
	return c, &got
}

func TestClient_FetchDailyReturnsTheBodyUnchangedWithItsProvenance(t *testing.T) {
	body := downloadHead + "2024-03-01,10,11.5,9.25,10.1234,100\r\n"
	c, got := serve(t, http.StatusOK, "text/csv", body)

	dl, err := c.FetchDaily(context.Background(), "SPY")

	require.NoError(t, err)
	require.Len(t, *got, 1, "one request")
	req := (*got)[0]
	assert.Equal(t, "/q/d/l/", req.URL.Path)
	assert.Equal(t, "spy.us", req.URL.Query().Get("s"))
	assert.Equal(t, "d", req.URL.Query().Get("i"))
	assert.Empty(t, req.Header.Get("Authorization"), "no credential")
	assert.Equal(t, body, string(dl.Data))
	assert.Equal(t, c.DownloadURL("SPY"), dl.URL)
	assert.Equal(t, "spy_us_d.csv", dl.File)
	assert.Equal(t, retrieved.UTC(), dl.RetrievedAt)
	assert.Equal(t, time.UTC, dl.RetrievedAt.Location())
}

func TestClient_FetchDailyRefusesWhatIsNotAHistory(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		contentType string
		body        string
		want        string
	}{
		"browser check": {http.StatusOK, "text/html; charset=utf-8", "<!DOCTYPE html><html></html>", "an HTML page"},
		"not found":     {http.StatusNotFound, "text/plain", "", "status 404"},
		"server error":  {http.StatusServiceUnavailable, "text/plain", "busy", "status 503"},
		"empty":         {http.StatusOK, "text/csv", "", "an empty body"},
		"too large":     {http.StatusOK, "text/csv", strings.Repeat("x", maxSnapshot+1), "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			c, got := serve(t, tc.status, tc.contentType, tc.body)

			dl, err := c.FetchDaily(context.Background(), "SPY")

			assert.ErrorIs(t, err, ErrDownload)
			assert.ErrorContains(t, err, tc.want)
			assert.Empty(t, dl.Data)
			assert.Len(t, *got, 1, "never retried")
		})
	}
}

func TestClient_FetchDailyReportsANetworkFailure(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, err := NewClient(ClientConfig{BaseURL: srv.URL})
	require.NoError(t, err)

	_, err = c.FetchDaily(context.Background(), "SPY")

	assert.ErrorIs(t, err, ErrDownload)
}

func TestClient_FetchDailyStopsWhenCancelled(t *testing.T) {
	c, got := serve(t, http.StatusOK, "text/csv", "x")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.FetchDaily(ctx, "SPY")

	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, *got)
}

func TestClient_FetchDailyNeedsASymbol(t *testing.T) {
	c, got := serve(t, http.StatusOK, "text/csv", "x")

	_, err := c.FetchDaily(context.Background(), "")

	assert.ErrorIs(t, err, ErrUnsupportedSeries)
	assert.Empty(t, *got)
}

func TestNewClient_ChecksTheBaseURL(t *testing.T) {
	c, err := NewClient(ClientConfig{})
	require.NoError(t, err)
	assert.Equal(t, "https://stooq.com/q/d/l/?i=d&s=qqq.us", c.DownloadURL("QQQ"))
	c, err = NewClient(ClientConfig{BaseURL: "https://mirror.example/stooq/"})
	require.NoError(t, err)
	assert.Equal(t, "https://mirror.example/stooq/q/d/l/?i=d&s=spy.us", c.DownloadURL("SPY"))

	for _, base := range []string{"stooq.com", "ftp://stooq.com", "https://user:pw@stooq.com", "://"} {
		_, err := NewClient(ClientConfig{BaseURL: base})
		assert.Error(t, err, base)
	}
}

// errDoer fails every request.
type errDoer struct{}

func (errDoer) Do(*http.Request) (*http.Response, error) { return nil, errors.New("no network") }

func TestClient_UsesTheInjectedHTTPDoer(t *testing.T) {
	c, err := NewClient(ClientConfig{HTTP: errDoer{}})
	require.NoError(t, err)

	_, err = c.FetchDaily(context.Background(), "SPY")

	assert.ErrorIs(t, err, ErrDownload)
	assert.ErrorContains(t, err, "no network")
}
