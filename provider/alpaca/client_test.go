package alpaca

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type keys struct {
	id, secret string
	err        error
}

func (k keys) Keys(context.Context) (string, string, error) { return k.id, k.secret, k.err }

var testKeys = keys{id: "key-id-123", secret: "secret-456"}

// barJSON is one bar as Alpaca writes it.
func barJSON(stamp, close string) string {
	return fmt.Sprintf(`{"c":%s,"h":201.03,"l":198.59,"n":655489,"o":200.49,"t":%q,"v":225903783,"vw":199.753436}`, close, stamp)
}

// server answers each request with the next page and records the requests.
type server struct {
	mu    sync.Mutex
	reqs  []*http.Request
	pages []string
	code  int
}

func (s *server) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reqs = append(s.reqs, r)
		if s.code != 0 {
			w.WriteHeader(s.code)
			_, _ = w.Write([]byte(`{"message":"subscription does not permit querying recent SIP data"}`))
			return
		}
		page := s.pages[0]
		s.pages = s.pages[1:]
		_, _ = w.Write([]byte(page))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newClient(t *testing.T, base string) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{BaseURL: base, Credential: testKeys})
	require.NoError(t, err)
	return c
}

var end = time.Date(2016, 1, 6, 4, 0, 0, 0, time.UTC)

func TestFetchDaily_AsksForSIPSplitAndDividendDailyBarsAndFollowsPages(t *testing.T) {
	s := &server{pages: []string{
		`{"bars":[` + barJSON("2016-01-04T05:00:00Z", "201.0192") + `],"next_page_token":"tok 1","symbol":"SPY"}`,
		`{"bars":[` + barJSON("2016-01-05T05:00:00Z", "201.36") + `],"next_page_token":null,"symbol":"SPY"}`,
	}}
	srv := s.start(t)

	got, err := newClient(t, srv.URL+"/").FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})

	require.NoError(t, err)
	assert.Equal(t, []Bar{
		{T: "2016-01-04T05:00:00Z", O: "200.49", H: "201.03", L: "198.59", C: "201.0192", V: "225903783", N: "655489", VW: "199.753436"},
		{T: "2016-01-05T05:00:00Z", O: "200.49", H: "201.03", L: "198.59", C: "201.36", V: "225903783", N: "655489", VW: "199.753436"},
	}, got, "the numbers are Alpaca's text, unchanged")
	require.Len(t, s.reqs, 2)
	q := s.reqs[0].URL.Query()
	assert.Equal(t, "/v2/stocks/SPY/bars", s.reqs[0].URL.Path)
	assert.Equal(t, map[string]string{"timeframe": "1Day", "feed": "sip", "adjustment": "split,dividend", "start": "2016-01-01T00:00:00Z",
		"end": "2016-01-06T04:00:00Z", "limit": "10000", "sort": "asc"},
		map[string]string{"timeframe": q.Get("timeframe"), "feed": q.Get("feed"), "adjustment": q.Get("adjustment"), "start": q.Get("start"),
			"end": q.Get("end"), "limit": q.Get("limit"), "sort": q.Get("sort")})
	assert.Empty(t, q.Get("page_token"))
	assert.Equal(t, "tok 1", s.reqs[1].URL.Query().Get("page_token"))
	assert.Equal(t, "key-id-123", s.reqs[0].Header.Get("APCA-API-KEY-ID"))
	assert.Equal(t, "secret-456", s.reqs[0].Header.Get("APCA-API-SECRET-KEY"))
}

func TestFetchDaily_AnEmptyHistoryIsNoBars(t *testing.T) {
	s := &server{pages: []string{`{"bars":null,"next_page_token":null,"symbol":"SPY"}`}}
	got, err := newClient(t, s.start(t).URL).FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFetchDaily_RefusedRequestsKeepTheKeysOut(t *testing.T) {
	for code, want := range map[int]error{401: ErrUnauthorized, 403: ErrUnauthorized, 422: ErrRequest, 429: ErrUnavailable, 503: ErrUnavailable, 302: ErrResponse} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := &server{code: code}
			_, err := newClient(t, s.start(t).URL).FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
			assert.ErrorIs(t, err, want)
			assert.Len(t, s.reqs, 1, "never retried")
			assert.NotContains(t, err.Error(), testKeys.secret)
			assert.NotContains(t, err.Error(), testKeys.id)
		})
	}
	s := &server{code: 403}
	_, err := newClient(t, s.start(t).URL).FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
	assert.ErrorContains(t, err, "subscription does not permit querying recent SIP data", "Alpaca's reason is shown")
}

func TestFetchDaily_UnusableResponses(t *testing.T) {
	for name, page := range map[string]string{
		"not JSON":       `<html>`,
		"another symbol": `{"bars":[],"next_page_token":null,"symbol":"QQQ"}`,
		"no close":       `{"bars":[{"t":"2016-01-04T05:00:00Z","o":1,"h":1,"l":1,"v":1}],"symbol":"SPY"}`,
		"out of order": `{"bars":[` + barJSON("2016-01-05T05:00:00Z", "1") + `,` + barJSON("2016-01-04T05:00:00Z", "1") +
			`],"next_page_token":null,"symbol":"SPY"}`,
		"a stamp with a comma": `{"bars":[` + barJSON("2016-01-04T05:00:00Z,x", "1") + `],"symbol":"SPY"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := &server{pages: []string{page}}
			_, err := newClient(t, s.start(t).URL).FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
			assert.ErrorIs(t, err, ErrResponse)
		})
	}
	s := &server{pages: []string{`{"bars":[],"next_page_token":"same","symbol":"SPY"}`, `{"bars":[],"next_page_token":"same","symbol":"SPY"}`}}
	_, err := newClient(t, s.start(t).URL).FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
	assert.ErrorIs(t, err, ErrResponse, "a page token that repeats")
}

func TestFetchDaily_RefusesBeforeAnyRequest(t *testing.T) {
	s := &server{}
	srv := s.start(t)
	c := newClient(t, srv.URL)
	for name, req := range map[string]DailyRequest{
		"no symbol":       {End: end},
		"a path":          {Symbol: "SPY/../x", End: end},
		"end before 2016": {Symbol: "SPY", End: HistoryStart},
	} {
		_, err := c.FetchDaily(context.Background(), req)
		assert.ErrorIs(t, err, ErrRequest, name)
	}
	noKeys, err := NewClient(ClientConfig{BaseURL: srv.URL, Credential: keys{}})
	require.NoError(t, err)
	_, err = noKeys.FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
	assert.ErrorIs(t, err, ErrUnauthorized)
	failing, err := NewClient(ClientConfig{BaseURL: srv.URL, Credential: keys{err: errors.New("no env")}})
	require.NoError(t, err)
	_, err = failing.FetchDaily(context.Background(), DailyRequest{Symbol: "SPY", End: end})
	assert.ErrorContains(t, err, "no env")
	assert.Empty(t, s.reqs)
}

func TestFetchDaily_Cancelled(t *testing.T) {
	s := &server{pages: []string{`{}`}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newClient(t, s.start(t).URL).FetchDaily(ctx, DailyRequest{Symbol: "SPY", End: end})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestNewClient_Refusals(t *testing.T) {
	for _, base := range []string{"", "data.alpaca.markets", "http://data.alpaca.markets", "https://u:p@data.alpaca.markets", "ftp://x"} {
		_, err := NewClient(ClientConfig{BaseURL: base, Credential: testKeys})
		assert.Error(t, err, base)
	}
	_, err := NewClient(ClientConfig{BaseURL: DefaultBaseURL})
	assert.ErrorContains(t, err, "no credential")
	for _, base := range []string{DefaultBaseURL, "http://127.0.0.1:1", "http://localhost:1"} {
		_, err := NewClient(ClientConfig{BaseURL: base, Credential: testKeys})
		assert.NoError(t, err, base)
	}
}

func TestScrub_RedactsAndKeepsTheClass(t *testing.T) {
	err := scrub(fmt.Errorf("%w: echo key-id-123 and secret-456", ErrUnavailable), "key-id-123", "secret-456")
	assert.Equal(t, "alpaca: unavailable: echo [redacted] and [redacted]", err.Error())
	assert.ErrorIs(t, err, ErrUnavailable)
	plain := errors.New("nothing secret")
	assert.Same(t, plain, scrub(plain, "key-id-123"))
	assert.False(t, strings.Contains(scrub(plain, "").Error(), "["))
}
