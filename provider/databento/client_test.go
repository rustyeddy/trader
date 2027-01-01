package databento

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "db-test-key-123"

type fixedKey string

func (k fixedKey) Key(context.Context) (string, error) { return string(k), nil }

func testRequest(t *testing.T) Request {
	t.Helper()
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)
	return Request{Contract: c, Schema: SchemaBars, Start: start, End: end}
}

// serve returns a client of a server running handler, and the request count.
func serve(t *testing.T, handler http.HandlerFunc) (*Client, *int) {
	t.Helper()
	requests := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(ClientConfig{BaseURL: srv.URL, Credential: fixedKey(testKey)})
	require.NoError(t, err)
	return c, requests
}

func TestCost_IsAGetWithQueryParametersAndReturnsTheExactText(t *testing.T) {
	client, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v0/metadata.get_cost", r.URL.Path)
		user, password, ok := r.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, testKey, user)
		assert.Empty(t, password)
		q := r.URL.Query()
		assert.Equal(t, map[string]string{"dataset": "GLBX.MDP3", "symbols": "ESH4", "schema": "ohlcv-1h",
			"start": "2023-11-30T22:00:00Z", "end": "2024-03-16T00:00:00Z", "stype_in": "raw_symbol"},
			map[string]string{"dataset": q.Get("dataset"), "symbols": q.Get("symbols"), "schema": q.Get("schema"),
				"start": q.Get("start"), "end": q.Get("end"), "stype_in": q.Get("stype_in")})
		_, _ = io.WriteString(w, "0.012500000000\n")
	})

	got, err := client.Cost(context.Background(), testRequest(t))

	require.NoError(t, err)
	assert.Equal(t, "0.012500000000", got)
}

func TestCost_RejectsWhatIsNotANonNegativeNumber(t *testing.T) {
	for _, body := range []string{"", "-1", `"1.5"`, "NaN", "{}", "1/2", "+1", "01", "1.", ".5", "null",
		"\u00a01", "1\u2003", "\v1", "1\f"} {
		client, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })

		_, err := client.Cost(context.Background(), testRequest(t))

		assert.ErrorIs(t, err, ErrResponse, body)
	}
	for _, body := range []string{"0", "12", "1.5e-05", "1E+2", "1e-100", "1e400",
		"1234567890123456789012", "0." + strings.Repeat("1", 40)} {
		client, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, " \t"+body+"\r\n") })

		got, err := client.Cost(context.Background(), testRequest(t))

		require.NoError(t, err, body)
		assert.Equal(t, body, got)
	}
}

func TestCost_BoundsTheResourcesAValidNumberMayTake(t *testing.T) {
	for name, body := range map[string]string{
		"an exponent too large to hold": "1e999999999",
		"a body too long":               strings.Repeat("1", maxShort+1),
	} {
		client, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })

		_, err := client.Cost(context.Background(), testRequest(t))

		assert.ErrorIs(t, err, ErrResponse, name)
	}
}

func TestNewClient_ASuppliedHTTPClientStillFollowsNoRedirectAndHasATimeout(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Redirect(w, r, "/elsewhere", http.StatusPermanentRedirect)
	}))
	t.Cleanup(srv.Close)
	for given, want := range map[time.Duration]time.Duration{0: 5 * time.Minute, time.Hour: 5 * time.Minute, time.Second: time.Second} {
		supplied := &http.Client{Timeout: given}

		client, err := NewClient(ClientConfig{BaseURL: srv.URL, Credential: fixedKey(testKey), HTTPClient: supplied})

		require.NoError(t, err)
		assert.Equal(t, want, client.http.Timeout)
		assert.Nil(t, supplied.CheckRedirect, "the caller's client is not changed")
		requests = 0
		_, err = client.Fetch(context.Background(), testRequest(t))
		require.ErrorIs(t, err, ErrResponse)
		assert.Equal(t, 1, requests)
	}
}

type failingKey struct{ err error }

func (k failingKey) Key(context.Context) (string, error) { return testKey, k.err }

func TestClient_ScrubsACredentialError(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte(testKey + ":"))
	client, requests := serve(t, func(http.ResponseWriter, *http.Request) {})
	client.credential = failingKey{fmt.Errorf("vault said %s %s: %w", testKey, encoded, context.Canceled)}

	_, fetchErr := client.Fetch(context.Background(), testRequest(t))
	_, costErr := client.Cost(context.Background(), testRequest(t))

	for _, err := range []error{fetchErr, costErr} {
		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), testKey)
		assert.NotContains(t, err.Error(), encoded)
	}
	assert.Zero(t, *requests)
}

func TestFetch_IsAPostWithFormFieldsAndReturnsTheBodyUnchanged(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusPartialContent} {
		client, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/v0/timeseries.get_range", r.URL.Path)
			assert.Empty(t, r.URL.RawQuery)
			user, password, _ := r.BasicAuth()
			assert.Equal(t, testKey, user)
			assert.Empty(t, password)
			assert.NoError(t, r.ParseForm())
			for name, want := range map[string]string{"dataset": "GLBX.MDP3", "symbols": "ESH4", "schema": "ohlcv-1h",
				"start": "2023-11-30T22:00:00Z", "end": "2024-03-16T00:00:00Z", "stype_in": "raw_symbol",
				"encoding": "csv", "compression": "none", "stype_out": "instrument_id",
				"pretty_px": "true", "pretty_ts": "true", "map_symbols": "true"} {
				assert.Equal(t, want, r.PostForm.Get(name), name)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, barsBody)
		})

		got, err := client.Fetch(context.Background(), testRequest(t))

		require.NoError(t, err)
		assert.Equal(t, Response{Body: []byte(barsBody), Status: status}, got)
	}
}

func TestFetch_ReadsTheWarnings(t *testing.T) {
	for name, tc := range map[string]struct {
		header string
		want   []string
	}{
		"a JSON array": {`["2024-01-02 is degraded","no data"]`, []string{"2024-01-02 is degraded", "no data"}},
		"malformed":    {"something odd [", []string{"something odd ["}},
		"absent":       {"", nil},
		"an empty one": {"[]", nil},
		"null":         {"null", []string{"null"}},
		"a null item":  {`["a",null]`, []string{`["a",null]`}},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("X-Warning", tc.header)
				}
				_, _ = io.WriteString(w, barsBody)
			})

			got, err := client.Fetch(context.Background(), testRequest(t))

			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Warnings)
		})
	}
}

func TestClient_AFailureIsClassifiedAndNeverRetried(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusUnauthorized:        ErrUnauthorized,
		http.StatusForbidden:           ErrUnauthorized,
		http.StatusTooManyRequests:     ErrUnavailable,
		http.StatusInternalServerError: ErrUnavailable,
		http.StatusBadGateway:          ErrUnavailable,
		http.StatusUnprocessableEntity: ErrRequest,
		http.StatusNoContent:           ErrResponse,
	} {
		client, requests := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, strings.Repeat("x", 2000))
		})

		got, err := client.Fetch(context.Background(), testRequest(t))

		require.ErrorIs(t, err, want, status)
		assert.Equal(t, 1, *requests, status)
		assert.Empty(t, got.Body)
		assert.Less(t, len(err.Error()), 700, "the excerpt is bounded")
		_, err = client.Cost(context.Background(), testRequest(t))
		require.ErrorIs(t, err, want, status)
		assert.Equal(t, 2, *requests, status)
	}
}

func TestClient_FollowsNoRedirect(t *testing.T) {
	client, requests := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})

	_, err := client.Fetch(context.Background(), testRequest(t))

	require.ErrorIs(t, err, ErrResponse)
	assert.Equal(t, 1, *requests)
}

func TestFetch_ATruncatedBodyReturnsNoData(t *testing.T) {
	client, requests := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100000")
		_, _ = io.WriteString(w, barsBody)
	})

	got, err := client.Fetch(context.Background(), testRequest(t))

	require.ErrorIs(t, err, ErrResponse)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, Response{}, got)
	assert.Equal(t, 1, *requests)
}

func TestClient_NeverPutsTheKeyInAnError(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte(testKey + ":"))
	for _, padding := range []int{0, 505} { // the second puts the key across the excerpt's cut
		client, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			key, _, _ := r.BasicAuth()
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, strings.Repeat(".", padding)+key+" "+r.Header.Get("Authorization"))
		})

		_, fetchErr := client.Fetch(context.Background(), testRequest(t))
		_, costErr := client.Cost(context.Background(), testRequest(t))

		for _, err := range []error{fetchErr, costErr} {
			require.ErrorIs(t, err, ErrUnauthorized)
			assert.NotContains(t, err.Error(), testKey[:6])
			assert.NotContains(t, err.Error(), encoded[:6])
		}
	}
	client, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, testKey) })
	_, err := client.Cost(context.Background(), testRequest(t))
	require.ErrorIs(t, err, ErrResponse)
	assert.NotContains(t, err.Error(), testKey)
}

// A body is saved unchanged and quoted in errors, now and on a later replay with
// another key, so one that holds the key must not get out of the client.
func TestFetch_RefusesABodyThatHoldsTheKey(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte(testKey + ":"))
	for name, secret := range map[string]string{"key": testKey, "basic encoding": encoded} {
		for _, status := range []int{http.StatusOK, http.StatusPartialContent} {
			client, requests := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, barsBody+"row with "+secret+"\n")
			})

			got, err := client.Fetch(context.Background(), testRequest(t))

			require.ErrorIs(t, err, ErrResponse, name)
			assert.Zero(t, got, name)
			assert.NotContains(t, err.Error(), secret, name)
			assert.Equal(t, 1, *requests, name)
		}
	}
}

func TestScrub_KeepsTheClassification(t *testing.T) {
	err := scrub(context.Canceled, "canceled")

	assert.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "canceled")
}

func TestNewClient_Refusals(t *testing.T) {
	for _, base := range []string{"", "hist.databento.com", "http://hist.databento.com", "https://u:p@hist.databento.com", "ftp://127.0.0.1"} {
		_, err := NewClient(ClientConfig{BaseURL: base, Credential: fixedKey(testKey)})
		assert.Error(t, err, base)
	}
	_, err := NewClient(ClientConfig{BaseURL: DefaultBaseURL})
	assert.Error(t, err, "no credential")
	for _, base := range []string{DefaultBaseURL, "http://localhost:1", "http://127.0.0.1:1"} {
		_, err := NewClient(ClientConfig{BaseURL: base, Credential: fixedKey(testKey)})
		assert.NoError(t, err, base)
	}
}

func TestClient_RefusesARequestBeforeSendingIt(t *testing.T) {
	client, requests := serve(t, func(http.ResponseWriter, *http.Request) {})
	for name, change := range map[string]func(*Request){
		"no contract": func(r *Request) { r.Contract.Root.Root = "" },
		"schema":      func(r *Request) { r.Schema = "trades" },
		"empty range": func(r *Request) { r.End = r.Start.Add(-time.Hour) },
	} {
		req := testRequest(t)
		change(&req)

		_, err := client.Fetch(context.Background(), req)

		assert.ErrorIs(t, err, ErrRequest, name)
	}
	client.credential = fixedKey("")
	_, err := client.Cost(context.Background(), testRequest(t))
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Zero(t, *requests)
}
