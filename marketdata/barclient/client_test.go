package barclient_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/barclient"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedServer serves pages in order and records each request. A page is the body
// of one 200 response.
type pagedServer struct {
	*httptest.Server
	mu    sync.Mutex
	reqs  []*http.Request
	pages [][]byte
}

func newPagedServer(t *testing.T, pages ...[]byte) *pagedServer {
	t.Helper()
	s := &pagedServer{pages: pages}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reqs = append(s.reqs, r)
		n := len(s.reqs) - 1
		if n >= len(s.pages) {
			http.Error(w, "unexpected extra request", http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.pages[n])
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *pagedServer) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.reqs...)
}

func baseRequest() barclient.Request {
	return barclient.Request{Instrument: "EURUSD", Interval: "h1", From: t0, To: t0.Add(24 * time.Hour)}
}

func TestBars_PaginatesAndReturnsTypedExactPrices(t *testing.T) {
	px2 := map[string]string{"open": "1.08752", "high": "1.0880", "low": "1.08700", "close": "1.087265"}
	page1 := mustJSON(t, envelope([]map[string]any{goodBar(t0)},
		map[string]any{"next_cursor": "cur-1", "data": tradeData("v1")}))
	page2 := mustJSON(t, envelope([]map[string]any{midBar(t0.Add(time.Hour), px2)},
		map[string]any{"data": tradeData("v1")}))
	srv := newPagedServer(t, page1, page2)

	c := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	res, err := c.Bars(context.Background(), baseRequest())
	require.NoError(t, err)

	require.Len(t, res.Bars, 2, "both pages are joined")
	assert.NoError(t, res.Validate())
	assert.Equal(t, "oanda", res.Source)
	assert.Equal(t, num.MustParsePrice("1.087265"), res.Bars[0].Mid.Open)
	assert.Equal(t, num.MustParsePrice("1.087265"), res.Bars[1].Mid.Close)
	assert.True(t, res.Bars[1].Time.Equal(t0.Add(time.Hour)))
	assert.True(t, res.From.Equal(t0))
	assert.True(t, res.To.Equal(t0.Add(24*time.Hour)))
	assert.True(t, res.Complete)
	assert.Empty(t, res.Coverage, "no single coverage stands for several pages")
	require.Len(t, res.Pages, 2, "every page's raw coverage is kept in order")
	for _, p := range res.Pages {
		assert.Contains(t, string(p.Coverage), `"complete":true`)
		assert.True(t, p.Complete)
		assert.Equal(t, "v1", p.Version)
		assert.Equal(t, "sha256:54b6ee6b", p.Fingerprint)
		assert.JSONEq(t, string(mustJSON(t, tradeData("v1"))), string(p.Data), "each page keeps its own data block")
	}
	assert.Equal(t, "v1", res.Version)
	assert.Equal(t, "sha256:54b6ee6b", res.Fingerprint)
	assert.Nil(t, res.Data, "no single data block stands for several pages")

	reqs := srv.requests()
	require.Len(t, reqs, 2)
	for _, r := range reqs {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/marketdata/bars", r.URL.Path)
	}
	q1, q2 := reqs[0].URL.Query(), reqs[1].URL.Query()
	assert.Empty(t, q1.Get("cursor"), "the first request has no cursor")
	assert.Equal(t, "cur-1", q2.Get("cursor"))
	q2.Del("cursor")
	assert.Equal(t, q1, q2, "every other parameter is unchanged on the next page")
}

func TestBars_SendsRequestParameters(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)},
		map[string]any{"source": "stooq", "as_of": "2024-05-20T16:00:00Z"}))) // the server echoes as_of
	asOf := time.Date(2024, 5, 20, 12, 0, 0, 0, time.FixedZone("EDT", -4*3600)) // converted to UTC on the wire

	c := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := c.Bars(context.Background(), barclient.Request{
		Instrument: "EURUSD", Interval: "h1", Source: "stooq", From: t0, To: t0.Add(24 * time.Hour), AsOf: asOf})
	require.NoError(t, err)

	q := srv.requests()[0].URL.Query()
	assert.Equal(t, url.Values{
		"instrument": {"EURUSD"}, "interval": {"h1"}, "source": {"stooq"},
		"from": {"2024-05-20T00:00:00Z"}, "to": {"2024-05-21T00:00:00Z"},
		"as_of": {"2024-05-20T16:00:00Z"},
	}, q, "only what was asked is sent; the default is not strict")
}

func TestBars_DefaultOmitsOptionalParameters(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	c := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := c.Bars(context.Background(), baseRequest())
	require.NoError(t, err)

	q := srv.requests()[0].URL.Query()
	for _, k := range []string{"source", "as_of", "partial", "cursor"} {
		assert.False(t, q.Has(k), "%s is omitted when not set", k)
	}
}

func TestBars_StrictAsksForCompleteRange(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	c := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	req := baseRequest()
	req.Strict = true
	_, err := c.Bars(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"false"}, srv.requests()[0].URL.Query()["partial"])
}

func TestBars_StrictRefusalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"incomplete","message":"range is not complete"},"coverage":{"complete":false}}`))
	}))
	defer srv.Close()

	req := baseRequest()
	req.Strict = true
	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrIncomplete)
	assert.Contains(t, err.Error(), "422")
	assert.Contains(t, err.Error(), "incomplete")
	assert.Empty(t, res.Bars)
}

func TestBars_SendsBearerToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	}))
	defer srv.Close()

	_, err := barclient.Client{BaseURL: srv.URL, Token: "s3cret", HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.Equal(t, "Bearer s3cret", got)
}

func TestBars_NoTokenSendsNoAuthorization(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.Empty(t, srv.requests()[0].Header.Get("Authorization"))
}

// A token never appears in an error (ADR-078), including when the server echoes it.
func TestBars_ErrorNeverContainsToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token ` + r.Header.Get("Authorization") + `"}}`))
	}))
	defer srv.Close()

	_, err := barclient.Client{BaseURL: srv.URL, Token: "s3cret-token", HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret-token")
	assert.Contains(t, err.Error(), "401")
}

func TestBars_HTTPErrorStatuses(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":"x","message":"boom"}}`))
		}))
		res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
		srv.Close()
		require.Error(t, err, "status %d", status)
		assert.Empty(t, res.Bars)
	}
}

func TestBars_NilHTTPUsesDefaultClient(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	res, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.Len(t, res.Bars, 1)
}

func TestBars_BaseURLTrailingSlash(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	_, err := barclient.Client{BaseURL: srv.URL + "/", HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.Equal(t, "/v1/marketdata/bars", srv.requests()[0].URL.Path)
}

func TestBars_ContextCancelled(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(ctx, baseRequest())
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, srv.requests())
}

func TestBars_RequestValidation(t *testing.T) {
	good := baseRequest()
	cases := map[string]func(*barclient.Request){
		"no instrument": func(r *barclient.Request) { r.Instrument = "" },
		"no interval":   func(r *barclient.Request) { r.Interval = "" },
		"no from":       func(r *barclient.Request) { r.From = time.Time{} },
		"no to":         func(r *barclient.Request) { r.To = time.Time{} },
		"empty range":   func(r *barclient.Request) { r.To = r.From },
		"reversed":      func(r *barclient.Request) { r.To = r.From.Add(-time.Hour) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newPagedServer(t)
			r := good
			mutate(&r)
			_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), r)
			require.Error(t, err)
			assert.Empty(t, srv.requests(), "an invalid request never reaches the network")
		})
	}
}

// Partial OHLC on any page is refused before anything is exposed: a good first
// page does not leak out when the second page is bad.
func TestBars_PartialOHLCOnLaterPageRefusesWholeResult(t *testing.T) {
	bad := midBar(t0.Add(time.Hour), map[string]string{"open": "1.1", "high": "1.2", "close": "1.15"}) // no low
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "c"})),
		mustJSON(t, envelope([]map[string]any{bad}, nil)))

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.ErrorIs(t, err, marketdata.ErrInvalidBar)
	assert.Empty(t, res.Bars, "no result is exposed")
	assert.Empty(t, res.Coverage)
}

func TestBars_PartialOHLCOnFirstPageStopsPaging(t *testing.T) {
	bad := midBar(t0, map[string]string{"open": "1.1", "high": "1.2", "low": "", "close": "1.15"})
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{bad}, map[string]any{"next_cursor": "c"})),
		mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, nil)))

	_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.ErrorIs(t, err, marketdata.ErrInvalidBar)
	assert.Len(t, srv.requests(), 1, "a bad page is refused before the next is fetched")
}

func TestBars_InvalidAvailability(t *testing.T) {
	early := goodBar(t0)
	early["available_at"] = t0.Add(-time.Minute).Format(time.RFC3339)
	missing := goodBar(t0)
	delete(missing, "available_at")

	for name, bar := range map[string]map[string]any{"before it opens": early, "missing": missing} {
		t.Run(name, func(t *testing.T) {
			srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{bar}, nil)))
			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
			require.Error(t, err)
			assert.ErrorIs(t, err, marketdata.ErrInvalidBar)
			assert.Empty(t, res.Bars)
		})
	}
}

func TestBars_DuplicateBars(t *testing.T) {
	t.Run("within a page", func(t *testing.T) {
		srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0), goodBar(t0)}, nil)))
		res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
		require.Error(t, err)
		assert.ErrorIs(t, err, marketdata.ErrInvalidSeries)
		assert.Empty(t, res.Bars)
	})
	t.Run("repeated across pages", func(t *testing.T) {
		srv := newPagedServer(t,
			mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "c"})),
			mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
		res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
		require.Error(t, err)
		assert.ErrorIs(t, err, marketdata.ErrInvalidSeries)
		assert.Empty(t, res.Bars)
	})
}

// A rebuild between two requests publishes a new version: pages of two versions
// must never be joined (ADR-098).
func TestBars_ReportedVersionChangesAcrossPages(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	extra := func(version, cursor string) map[string]any {
		m := map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": tradeData(version),
			"from": "2024-05-20T00:00:00Z", "to": "2024-05-27T00:00:00Z"}
		if cursor != "" {
			m["next_cursor"] = cursor
		}
		return m
	}
	px := ohlc("187.10", "188.00", "186.50", "187.90")
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{tradeBar(day, px)}, extra("20261207T170252Z-aaaa", "c"))),
		mustJSON(t, envelope([]map[string]any{tradeBar(day.AddDate(0, 0, 1), px)}, extra("20261208T032121Z-bbbb", ""))))

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(),
		barclient.Request{Instrument: "SPY", Interval: "d1", Source: "stooq", From: day, To: day.AddDate(0, 0, 7)})
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrVersionChanged)
	assert.Empty(t, res.Bars)
	assert.Empty(t, res.Data)
}

func TestBars_SameVersionAcrossPagesIsAccepted(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	px := ohlc("187.10", "188.00", "186.50", "187.90")
	mk := func(d time.Time, cursor string) []byte {
		extra := map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": tradeData("v1"),
			"from": "2024-05-20T00:00:00Z", "to": "2024-05-27T00:00:00Z"}
		if cursor != "" {
			extra["next_cursor"] = cursor
		}
		return mustJSON(t, envelope([]map[string]any{tradeBar(d, px)}, extra))
	}
	srv := newPagedServer(t, mk(day, "c"), mk(day.AddDate(0, 0, 1), ""))

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(),
		barclient.Request{Instrument: "SPY", Interval: "d1", Source: "stooq", From: day, To: day.AddDate(0, 0, 7)})
	require.NoError(t, err)
	assert.Len(t, res.Bars, 2)
	assert.Equal(t, num.MustParsePrice("187.9"), res.Bars[1].Trade.Close)
}

// A page that carries no version while the first did (or the reverse) is also a
// change of what was read.
func TestBars_VersionAppearingOrVanishingIsAChange(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	px := ohlc("187.10", "188.00", "186.50", "187.90")
	rng := map[string]any{"from": "2024-05-20T00:00:00Z", "to": "2024-05-27T00:00:00Z"}
	withVersion := map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": tradeData("v1"), "next_cursor": "c"}
	without := map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1"}
	for k, v := range rng {
		withVersion[k], without[k] = v, v
	}
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{tradeBar(day, px)}, withVersion)),
		mustJSON(t, envelope([]map[string]any{tradeBar(day.AddDate(0, 0, 1), px)}, without)))

	_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(),
		barclient.Request{Instrument: "SPY", Interval: "d1", Source: "stooq", From: day, To: day.AddDate(0, 0, 7)})
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrVersionChanged)
}

// A server that keeps returning cursors must not loop forever.
func TestBars_RepeatedCursorIsRefused(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		bar := goodBar(t0.Add(time.Duration(n) * time.Hour))
		_, _ = w.Write(mustJSON(t, envelope([]map[string]any{bar}, map[string]any{"next_cursor": "same"})))
	}))
	defer srv.Close()

	_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.LessOrEqual(t, n, 3, "stops at the first repeated cursor")
}

// The envelope must describe the series that was asked for.
func TestBars_ResponseForAnotherSeriesIsRefused(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"instrument": "GBPUSD"})))
	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.Empty(t, res.Bars)
}

func TestBars_BaseURLMustBeCleanHTTP(t *testing.T) {
	for name, base := range map[string]string{
		"empty":     "",
		"no scheme": "127.0.0.1:8080",
		"ftp":       "ftp://example.com",
		"no host":   "http:///x",
		"userinfo":  "http://user:pw@example.com",
		"query":     "http://example.com?a=b",
		"empty ?":   "http://example.com?",
		"fragment":  "http://example.com/#f",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := barclient.Client{BaseURL: base}.Bars(context.Background(), baseRequest())
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "pw", "the URL is never echoed")
		})
	}
}

func TestBars_BaseURLPathPrefixIsKept(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	_, err := barclient.Client{BaseURL: srv.URL + "/api/", HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/marketdata/bars", srv.requests()[0].URL.Path)
}

// A requested as_of must be echoed exactly; a missing echo is refused.
func TestBars_AsOfMustBeEchoed(t *testing.T) {
	asOf := t0.Add(2 * time.Hour)
	req := baseRequest()
	req.AsOf = asOf
	for name, extra := range map[string]map[string]any{
		"missing": nil,
		"other":   {"as_of": "2024-05-20T03:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, extra)))
			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
			require.ErrorIs(t, err, barclient.ErrMismatch)
			assert.Empty(t, res.Bars)
		})
	}
	t.Run("unrequested echo", func(t *testing.T) {
		srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"as_of": "2024-05-20T03:00:00Z"})))
		_, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
		require.ErrorIs(t, err, barclient.ErrMismatch)
	})
}

// Pages are each valid; the order across the page boundary is still checked.
func TestBars_PagesOutOfOrderAcrossBoundary(t *testing.T) {
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, map[string]any{"next_cursor": "c"})),
		mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.ErrorIs(t, err, marketdata.ErrInvalidSeries)
	assert.Empty(t, res.Bars)
}

func TestBars_InstrumentIsCaseInsensitive(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	req := baseRequest()
	req.Instrument = "eurusd"
	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "EURUSD", res.Instrument, "the result carries the server's spelling")
}

// A gap reported only by a later page is not hidden by a complete first page.
func TestBars_LaterPageGapIsReportedNotComplete(t *testing.T) {
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "c"})),
		mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, map[string]any{"coverage": incompleteCoverage()})))

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())
	require.NoError(t, err)
	assert.False(t, res.Complete)
	require.Len(t, res.Pages, 2)
	assert.True(t, res.Pages[0].Complete)
	assert.False(t, res.Pages[1].Complete)
	assert.Contains(t, string(res.Pages[1].Coverage), "unexplained", "raw coverage is retained")
}

func TestBars_StrictFailsWhenAnyPageIsIncomplete(t *testing.T) {
	noCoverage := envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, nil)
	delete(noCoverage, "coverage")
	for name, later := range map[string]map[string]any{
		"gap":     envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, map[string]any{"coverage": incompleteCoverage()}),
		"missing": noCoverage,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newPagedServer(t,
				mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "c"})),
				mustJSON(t, later))
			req := baseRequest()
			req.Strict = true
			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
			require.Error(t, err)
			assert.ErrorIs(t, err, barclient.ErrIncomplete)
			assert.Empty(t, res.Bars)
		})
	}
}

func TestBars_FingerprintDriftIsRefused(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	px := ohlc("187.10", "188.00", "186.50", "187.90")
	other := tradeData("v1")
	other["snapshot_fingerprint"] = "sha256:other"
	mk := func(d time.Time, data map[string]any, cursor string) []byte {
		extra := map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": data,
			"from": "2024-05-20T00:00:00Z", "to": "2024-05-27T00:00:00Z"}
		if cursor != "" {
			extra["next_cursor"] = cursor
		}
		return mustJSON(t, envelope([]map[string]any{tradeBar(d, px)}, extra))
	}
	srv := newPagedServer(t, mk(day, tradeData("v1"), "c"), mk(day.AddDate(0, 0, 1), other, ""))
	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(),
		barclient.Request{Instrument: "SPY", Interval: "d1", Source: "stooq", From: day, To: day.AddDate(0, 0, 7)})
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrVersionChanged)
	assert.Empty(t, res.Bars)
}

func TestBars_RefusesMismatchedOrOutOfRangeResponses(t *testing.T) {
	asOf := t0.Add(2 * time.Hour)
	cases := map[string]struct {
		extra map[string]any
		bars  []map[string]any
		asOf  time.Time
	}{
		"other range":        {extra: map[string]any{"to": "2024-05-22T00:00:00Z"}},
		"other interval":     {extra: map[string]any{"interval": "d1"}},
		"other as_of":        {extra: map[string]any{"as_of": "2024-05-20T05:00:00Z"}, asOf: asOf},
		"bar before range":   {bars: []map[string]any{goodBar(t0.Add(-time.Hour))}},
		"bar at range end":   {bars: []map[string]any{goodBar(t0.Add(24 * time.Hour))}},
		"bar later as_of":    {bars: []map[string]any{goodBar(t0.Add(2 * time.Hour))}, asOf: asOf},
		"invalid decimal":    {bars: []map[string]any{midBar(t0, ohlc("1.1", "1.2", "1.0", "1.0000000001"))}},
		"source other asked": {extra: map[string]any{"source": "stooq"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			bars := tc.bars
			if bars == nil {
				bars = []map[string]any{goodBar(t0)}
			}
			extra := map[string]any{}
			for k, v := range tc.extra {
				extra[k] = v
			}
			if _, ok := extra["as_of"]; !ok && !tc.asOf.IsZero() {
				extra["as_of"] = tc.asOf.Format(time.RFC3339) // the server echoes the as_of it was given
			}
			srv := newPagedServer(t, mustJSON(t, envelope(bars, extra)))
			req := baseRequest()
			req.AsOf = tc.asOf
			req.Source = "oanda"
			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
			require.Error(t, err)
			assert.Empty(t, res.Bars)
		})
	}
}

func TestBars_DoesNotFollowRedirectsOrEchoRemoteErrors(t *testing.T) {
	var leaked string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	_, err := barclient.Client{BaseURL: redir.URL, Token: "s3cret", HTTP: redir.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.Empty(t, leaked, "the token is never sent to the redirect target")

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"bad request: <script>","message":"/etc/passwd"}}`))
	}))
	defer bad.Close()
	_, err = barclient.Client{BaseURL: bad.URL, HTTP: bad.Client()}.Bars(context.Background(), baseRequest())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "script")
	assert.NotContains(t, err.Error(), "passwd")
}

// coverage.from is for a saved page; reading live follows every page and does not
// need it. A server that sends it (the second page's starts later) and one from
// before it existed (none at all) are both read in full.
func TestBars_ReadsEveryPageWhetherOrNotCoverageSaysWhereItStarts(t *testing.T) {
	withFrom := func(from any) map[string]any { return map[string]any{"coverage": coverageWith(from)} }
	merge := func(a, b map[string]any) map[string]any {
		for k, v := range b {
			a[k] = v
		}
		return a
	}
	for name, covs := range map[string][2]any{
		"markers, the second later": {"2024-05-20T00:00:00Z", "2024-05-20T01:00:00Z"},
		"no markers":                {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			page1 := mustJSON(t, envelope([]map[string]any{goodBar(t0)}, merge(withFrom(covs[0]), map[string]any{"next_cursor": "cur-1"})))
			page2 := mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, withFrom(covs[1])))
			srv := newPagedServer(t, page1, page2)

			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())

			require.NoError(t, err)
			assert.Len(t, res.Bars, 2)
			assert.True(t, res.Complete)
		})
	}
}

func TestBars_AsRecordedIsAskedForEchoedAndReported(t *testing.T) {
	srv := newPagedServer(t, mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"session": "as_recorded"})))
	req := baseRequest()
	req.AsRecorded = true

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, "as_recorded", srv.requests()[0].URL.Query().Get("session"))
	assert.Equal(t, "as_recorded", res.Session)
}

func TestBars_ReportsTheSessionAndTheExcludedCountOfTheWholeRange(t *testing.T) {
	coverage := func(n int) map[string]any {
		return map[string]any{"complete": true, "summary": map[string]any{"excluded_bars": n}}
	}
	srv := newPagedServer(t,
		mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"session": "regular", "next_cursor": "c1", "coverage": coverage(48)})),
		mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour))}, map[string]any{"session": "regular", "coverage": coverage(2)})))

	res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), baseRequest())

	require.NoError(t, err)
	assert.Empty(t, srv.requests()[0].URL.Query().Get("session"), "the default is the server's")
	assert.Equal(t, "regular", res.Session)
	assert.Equal(t, 48, res.ExcludedBars)
}

func TestBars_ASessionThatWasNotAskedForIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		asRecorded bool
		pages      []string // each page's session; "" is a server that says none
	}{
		"a server that ignores the selection": {true, []string{""}},
		"regular for as recorded":             {true, []string{"regular"}},
		"as recorded for the default":         {false, []string{"as_recorded"}},
		"the selection changes between pages": {false, []string{"regular", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			var pages [][]byte
			for i, s := range tc.pages {
				over := map[string]any{}
				if s != "" {
					over["session"] = s
				}
				if i < len(tc.pages)-1 {
					over["next_cursor"] = "c1"
				}
				pages = append(pages, mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Duration(i) * time.Hour))}, over)))
			}
			srv := newPagedServer(t, pages...)
			req := baseRequest()
			req.AsRecorded = tc.asRecorded

			res, err := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)

			require.ErrorIs(t, err, barclient.ErrMismatch)
			assert.Empty(t, res.Bars)
		})
	}
}

func TestSessionAndExcludedCountMustAgree(t *testing.T) {
	for name, tc := range map[string]struct {
		session  string // "" leaves the field out
		excluded int
		ok       bool
	}{
		"regular":                          {"regular", 3, true},
		"regular with nothing excluded":    {"regular", 0, true},
		"as recorded":                      {"as_recorded", 0, true},
		"an older response":                {"", 0, true},
		"an unknown selection":             {"weekend", 0, false},
		"a negative count":                 {"regular", -1, false},
		"as recorded that excluded bars":   {"as_recorded", 2, false},
		"a count without naming a session": {"", 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			over := map[string]any{"coverage": map[string]any{"complete": true, "from": t0.Format(time.RFC3339),
				"summary": map[string]any{"excluded_bars": tc.excluded}}}
			if tc.session != "" {
				over["session"] = tc.session
			}
			body := mustJSON(t, envelope([]map[string]any{goodBar(t0)}, over))
			srv := newPagedServer(t, body)
			req := baseRequest()
			req.AsRecorded = tc.session == "as_recorded"

			live, lerr := barclient.Client{BaseURL: srv.URL, HTTP: srv.Client()}.Bars(context.Background(), req)
			saved, serr := barclient.Decode(body)
			unverified, uerr := barclient.DecodeUnverified(body)

			for _, got := range []struct {
				res barclient.Result
				err error
			}{{live, lerr}, {saved, serr}, {unverified, uerr}} {
				if tc.ok {
					require.NoError(t, got.err)
					assert.Equal(t, tc.session, got.res.Session)
					assert.Equal(t, tc.excluded, got.res.ExcludedBars)
					continue
				}
				require.ErrorIs(t, got.err, barclient.ErrMismatch)
				assert.Empty(t, got.res.Bars)
			}
		})
	}
}

// A read of several pages keeps the first page's state, which describes the whole
// range, unless a later page's state supersedes it.
func TestBars_TheCoverageStateOfSeveralPages(t *testing.T) {
	page := func(state, cursor string) []byte {
		next := ""
		if cursor != "" {
			next = `"next_cursor":"` + cursor + `",`
		}
		return []byte(`{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2024-01-09T00:00:00Z","to":"2024-01-09T05:00:00Z",` +
			next + `"bars":[],"coverage":{"qualification":{"state":"` + state + `"}}}`)
	}
	for _, tt := range []struct {
		first, second string
		want          marketdata.CoverageState
	}{
		{"incomplete", "complete", marketdata.CoverageIncomplete},
		{"complete", "invalid", marketdata.CoverageInvalid},
	} {
		srv := newPagedServer(t, page(tt.first, "a"), page(tt.second, ""))
		client := barclient.Client{BaseURL: srv.URL}

		got, err := client.Bars(context.Background(), barclient.Request{Instrument: "EURUSD", Interval: "h1",
			From: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), To: time.Date(2024, 1, 9, 5, 0, 0, 0, time.UTC)})

		require.NoError(t, err)
		assert.Equal(t, tt.want, got.Qualification.State, "%s then %s", tt.first, tt.second)
		assert.Equal(t, marketdata.CoverageState(tt.first), got.Pages[0].Qualification.State)
	}
}

// The counts of several pages are the larger of each, whichever page's state
// takes precedence (#847).
func TestBars_TheCoverageCountsOfSeveralPages(t *testing.T) {
	require.Equal(t, 6, reflect.TypeOf(marketdata.Qualification{}).NumField(),
		"a new field of Qualification needs a rule for combining pages")
	type q = marketdata.Qualification
	none := q{State: marketdata.CoverageUnknown}
	for name, tt := range map[string]struct {
		pages []*q // nil: the page reports no qualification
		want  q
	}{
		"the later state takes precedence": {
			[]*q{
				{State: marketdata.CoverageIncomplete, InvalidMonths: 0, UnexplainedBars: 9, UnknownMonths: 3, KnownHoleBars: 22},
				{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 4, UnknownMonths: 2, KnownHoleBars: 5},
			},
			q{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 9, UnknownMonths: 3, KnownHoleBars: 22},
		},
		"the first state takes precedence": {
			[]*q{
				{State: marketdata.CoverageInvalid, InvalidMonths: 2, UnexplainedBars: 1, UnknownMonths: 1, KnownHoleBars: 1},
				{State: marketdata.CoverageIncomplete, InvalidMonths: 1, UnexplainedBars: 7, UnknownMonths: 4, KnownHoleBars: 8},
			},
			q{State: marketdata.CoverageInvalid, InvalidMonths: 2, UnexplainedBars: 7, UnknownMonths: 4, KnownHoleBars: 8},
		},
		"three pages": {
			[]*q{
				{State: marketdata.CoverageQualified, KnownHoleBars: 6},
				{State: marketdata.CoverageIncomplete, UnexplainedBars: 3, KnownHoleBars: 2},
				{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 1},
			},
			q{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 3, KnownHoleBars: 6},
		},
		"no page reports one": {[]*q{nil, nil}, none},
		"only the first reports none": {
			[]*q{nil, {State: marketdata.CoverageQualified, KnownHoleBars: 4}},
			q{State: marketdata.CoverageUnknown, KnownHoleBars: 4},
		},
		"only the later reports none": {
			[]*q{{State: marketdata.CoverageQualified, KnownHoleBars: 4}, nil},
			q{State: marketdata.CoverageUnknown, KnownHoleBars: 4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies [][]byte
			for i, page := range tt.pages {
				coverage := map[string]any{}
				if page != nil {
					coverage["qualification"] = page
				}
				over := map[string]any{"coverage": coverage}
				if i < len(tt.pages)-1 {
					over["next_cursor"] = fmt.Sprintf("c%d", i)
				}
				bodies = append(bodies, mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Duration(i) * time.Hour))}, over)))
			}
			srv := newPagedServer(t, bodies...)

			got, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), baseRequest())

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Qualification)
			require.Len(t, got.Pages, len(tt.pages))
			for i, page := range tt.pages {
				want := none
				if page != nil {
					want = *page
				}
				assert.Equal(t, want, got.Pages[i].Qualification, "page %d keeps its own", i+1)
			}
		})
	}
}

// validated_at of several pages is the oldest, and absent when any page has none,
// an older server's included (#846).
func TestBars_TheValidatedAtOfSeveralPages(t *testing.T) {
	older, newer := t0.Add(-48*time.Hour), t0.Add(-24*time.Hour)
	for name, tt := range map[string]struct {
		pages []time.Time // zero: the page reports none
		want  time.Time
	}{
		"the later page is older": {[]time.Time{newer, older, newer}, older},
		"the first page is older": {[]time.Time{older, newer}, older},
		"the first reports none":  {[]time.Time{{}, older}, time.Time{}},
		"a later reports none":    {[]time.Time{older, {}, newer}, time.Time{}},
		"none reports one":        {[]time.Time{{}, {}}, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies [][]byte
			for i, at := range tt.pages {
				over := map[string]any{"coverage": map[string]any{"qualification": marketdata.Qualification{State: marketdata.CoverageComplete, ValidatedAt: at}}}
				if i < len(tt.pages)-1 {
					over["next_cursor"] = fmt.Sprintf("c%d", i)
				}
				bodies = append(bodies, mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Duration(i) * time.Hour))}, over)))
			}
			srv := newPagedServer(t, bodies...)

			got, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), baseRequest())

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Qualification.ValidatedAt)
			assert.Equal(t, tt.pages[0], got.Pages[0].Qualification.ValidatedAt, "a page keeps its own")
		})
	}
}

// A refusal for the data carries the coverage state the server sent with it, or
// unknown when it sent none this client can read; other errors are not one.
func TestBars_ARefusalHasTheCoverageState(t *testing.T) {
	invalid := `"coverage":{"complete":false,"summary":{"bad":1},"qualification":{"state":"invalid","invalid_months":1},"months":[`
	want := marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}
	unknown := marketdata.Qualification{State: marketdata.CoverageUnknown}
	for name, tt := range map[string]struct {
		status int
		body   string
		is     error // nil: neither sentinel
		want   marketdata.Qualification
	}{
		"incomplete":     {422, `{"error":{"code":"incomplete","message":"m"},` + invalid + `]}}`, barclient.ErrIncomplete, want},
		"no data":        {404, `{"error":{"code":"no_data","message":"m"},` + invalid + `]}}`, barclient.ErrNoData, want},
		"mixed":          {422, `{"error":{"code":"mixed_series","message":"m"},` + invalid + `]}}`, nil, want},
		"large coverage": {422, `{"error":{"code":"incomplete","message":"m"},` + invalid + strings.Repeat(`{"year":2024},`, 10000), barclient.ErrIncomplete, want},
		"coverage first": {422, `{` + invalid + `]},"error":{"code":"incomplete"}}`, barclient.ErrIncomplete, want},
		"no coverage":    {422, `{"error":{"code":"incomplete"}}`, barclient.ErrIncomplete, unknown},
		"unknown state":  {422, `{"error":{"code":"incomplete"},"coverage":{"qualification":{"state":"mostly","invalid_months":1}}}`, barclient.ErrIncomplete, unknown},
		"wrong type":     {422, `{"error":{"code":"incomplete"},"coverage":{"qualification":7}}`, barclient.ErrIncomplete, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			_, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), baseRequest())

			require.Error(t, err)
			var refused *barclient.CoverageError
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, tt.want, refused.Qualification)
			assert.Equal(t, tt.is == barclient.ErrIncomplete, errors.Is(err, barclient.ErrIncomplete))
			assert.Equal(t, tt.is == barclient.ErrNoData, errors.Is(err, barclient.ErrNoData))
			assert.Contains(t, err.Error(), "returned status")
		})
	}
}

// A served page that is not complete is refused by a strict read with its state.
func TestBars_AStrictReadOfAnIncompletePageHasItsState(t *testing.T) {
	page := envelope([]map[string]any{goodBar(t0)}, map[string]any{"coverage": map[string]any{
		"complete": false, "qualification": map[string]any{"state": "incomplete", "unexplained_bars": 2}}})
	srv := newPagedServer(t, mustJSON(t, page))
	req := baseRequest()
	req.Strict = true

	_, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), req)

	require.ErrorIs(t, err, barclient.ErrIncomplete)
	var refused *barclient.CoverageError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 2}, refused.Qualification)
}

// An error that is not a refusal for the data is returned once its code is read,
// however long the rest of its body takes.
func TestBars_AnotherErrorDoesNotWaitForItsBody(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"code":"bad_gateway",`))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := barclient.Client{BaseURL: srv.URL}.Bars(ctx, baseRequest())

	require.EqualError(t, err, "barclient: server returned status 502 (bad_gateway)")
	require.NoError(t, ctx.Err(), "not cut off by the deadline")
	var refused *barclient.CoverageError
	assert.False(t, errors.As(err, &refused))
}
