package rest

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/barclient"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/rustyeddy/trader/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }

func utc(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }

func px(s string) num.Price { return num.MustParsePrice(s) }

// fake is a ReadBarsFunc that records the request it got and returns what the test says.
type fake struct {
	got  []service.BarsRequest
	page service.BarsPage
	err  error
	do   func(ctx context.Context, req service.BarsRequest) (service.BarsPage, error)
}

func (f *fake) read(ctx context.Context, req service.BarsRequest) (service.BarsPage, error) {
	f.got = append(f.got, req)
	if f.do != nil {
		return f.do(ctx, req)
	}
	return f.page, f.err
}

func serve(t *testing.T, cfg Config, target string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	NewHandler(cfg).ServeHTTP(rec, req)
	return rec
}

const goodQuery = BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-01T00:00:00Z&to=2024-02-01T00:00:00Z"

func samplePage() service.BarsPage {
	bid := marketdata.OHLC{Open: px("1.10000"), High: px("1.10100"), Low: px("1.09900"), Close: px("1.10050")}
	ask := marketdata.OHLC{Open: px("1.10010"), High: px("1.10110"), Low: px("1.09910"), Close: px("1.10060")}
	mid, _ := marketdata.MidOf(bid, ask)
	return service.BarsPage{
		Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0),
		Bars:     []marketdata.Bar{{Instrument: "EURUSD", Time: utc(2024, 1, 9, 0), AvailableAt: utc(2024, 1, 9, 1), Volume: 100, Bid: bid, Ask: ask, Mid: mid}},
		Coverage: service.BarsCoverage{Complete: true, Summary: service.CoverageSummary{Months: 1, Loaded: 1}},
	}
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

func TestBars_ReturnsTheDocumentedSchemaWithExactPricesAndUTCTimes(t *testing.T) {
	f := &fake{page: samplePage()}

	rec := serve(t, Config{ReadBars: f.read}, goodQuery)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Equal(t, "oanda", raw["source"])
	assert.Equal(t, "2024-01-01T00:00:00Z", raw["from"])
	assert.NotContains(t, raw, "as_of", "left out when none was asked")
	assert.NotContains(t, raw, "next_cursor", "left out on the last page")
	bar := raw["bars"].([]any)[0].(map[string]any)
	assert.Equal(t, "2024-01-09T00:00:00Z", bar["time"])
	assert.Equal(t, "2024-01-09T01:00:00Z", bar["available_at"], "the opening time and the availability are both given")
	assert.Equal(t, float64(100), bar["volume"])
	assert.Equal(t, map[string]any{"open": "1.10000", "high": "1.10100", "low": "1.09900", "close": "1.10050"}, bar["bid"], "prices are exact decimal strings")
	assert.Contains(t, bar, "ask")
	assert.Contains(t, bar, "mid")
	assert.NotContains(t, bar, "trade", "a price basis the bar does not have is left out")
	cov := raw["coverage"].(map[string]any)
	assert.Equal(t, true, cov["complete"])
	assert.Equal(t, []any{}, cov["months"], "empty lists, never null")
	assert.Equal(t, []any{}, cov["gaps"])
}

func TestBars_NormalizesParametersIntoTheServiceRequest(t *testing.T) {
	f := &fake{page: samplePage()}
	q := BarsPath + "?instrument=eurusd&interval=H1&source=OANDA&from=2024-01-01&to=2024-02-01T01:00:00%2B01:00&as_of=2024-01-15T00:00:00Z&limit=250"

	rec := serve(t, Config{ReadBars: f.read}, q)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, f.got, 1)
	assert.Equal(t, service.BarsRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0), AsOf: utc(2024, 1, 15, 0), Limit: 250, Strict: false}, f.got[0],
		"names are normalized, an offset becomes UTC, a bare date is midnight UTC, and partial is the default")
}

func TestBars_PartialFalseAsksTheServiceForStrict(t *testing.T) {
	f := &fake{page: samplePage()}

	serve(t, Config{ReadBars: f.read}, goodQuery+"&partial=false")
	serve(t, Config{ReadBars: f.read}, goodQuery+"&partial=true")

	require.Len(t, f.got, 2)
	assert.True(t, f.got[0].Strict)
	assert.False(t, f.got[1].Strict)
}

func TestBars_AsOfIsEchoedAndANextCursorContinuesTheSameQueryOnly(t *testing.T) {
	f := &fake{}
	f.do = func(_ context.Context, req service.BarsRequest) (service.BarsPage, error) {
		p := samplePage()
		p.AsOf = req.AsOf
		if req.After.IsZero() {
			p.NextAfter = utc(2024, 1, 9, 0)
		}
		return p, nil
	}
	cfg := Config{ReadBars: f.read}
	q := goodQuery + "&as_of=2024-01-20T00:00:00Z&limit=1"

	first := decode[map[string]any](t, serve(t, cfg, q))
	cursor, _ := first["next_cursor"].(string)
	require.NotEmpty(t, cursor)
	assert.Equal(t, "2024-01-20T00:00:00Z", first["as_of"])

	second := serve(t, cfg, q+"&cursor="+url.QueryEscape(cursor))
	require.Equal(t, http.StatusOK, second.Code)
	require.Len(t, f.got, 2)
	assert.Equal(t, utc(2024, 1, 9, 0), f.got[1].After, "the cursor carries the position to the service")
	assert.NotContains(t, decode[map[string]any](t, second), "next_cursor")

	otherQuery := serve(t, cfg, strings.Replace(q, "EURUSD", "GBPUSD", 1)+"&cursor="+url.QueryEscape(cursor))
	assert.Equal(t, http.StatusBadRequest, otherQuery.Code)
	assert.Equal(t, "invalid_cursor", decode[errorBody](t, otherQuery).Error.Code)
	assert.Contains(t, decode[errorBody](t, otherQuery).Error.Message, "different query")
	assert.Len(t, f.got, 2, "the service is not asked")
}

func TestBars_ALimitChangeBetweenPagesIsAllowedButAnyOtherChangeIsNot(t *testing.T) {
	f := &fake{}
	f.do = func(_ context.Context, req service.BarsRequest) (service.BarsPage, error) {
		p := samplePage()
		p.NextAfter = utc(2024, 1, 9, 0)
		return p, nil
	}
	cfg := Config{ReadBars: f.read}
	first := decode[map[string]any](t, serve(t, cfg, goodQuery+"&limit=1"))
	cursor := url.QueryEscape(first["next_cursor"].(string))

	biggerPage := serve(t, cfg, goodQuery+"&limit=500&cursor="+cursor)
	strict := serve(t, cfg, goodQuery+"&partial=false&cursor="+cursor)

	assert.Equal(t, http.StatusOK, biggerPage.Code)
	assert.Equal(t, http.StatusBadRequest, strict.Code, "strict and partial are different queries")
}

func TestBars_AnEmptyPageHasEmptyListsNotNulls(t *testing.T) {
	page := samplePage()
	page.Bars = nil
	f := &fake{page: page}

	rec := serve(t, Config{ReadBars: f.read}, goodQuery)

	assert.Contains(t, rec.Body.String(), `"bars":[]`)
}

func TestBars_ClientErrorsNameTheParameterAndNeverReachTheService(t *testing.T) {
	tests := map[string]string{
		"no instrument":             BarsPath + "?interval=h1&from=2024-01-01&to=2024-02-01",
		"no interval":               BarsPath + "?instrument=EURUSD&from=2024-01-01&to=2024-02-01",
		"no from":                   BarsPath + "?instrument=EURUSD&interval=h1&to=2024-02-01",
		"no to":                     BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-01",
		"a bad from":                goodQuery + "&from=yesterday",
		"a bad to":                  strings.Replace(goodQuery, "to=2024-02-01T00:00:00Z", "to=31-01-2024", 1),
		"a bad as_of":               goodQuery + "&as_of=noon",
		"limit zero":                goodQuery + "&limit=0",
		"limit too big":             goodQuery + "&limit=" + strconv.Itoa(service.MaxBarsLimit+1),
		"limit not a number":        goodQuery + "&limit=many",
		"partial not bool":          goodQuery + "&partial=maybe",
		"an unknown param":          goodQuery + "&format=csv",
		"a repeated param":          goodQuery + "&instrument=GBPUSD",
		"a garbage cursor":          goodQuery + "&cursor=!!!",
		"a cursor that is not ours": goodQuery + "&cursor=" + "e30",
	}
	for name, target := range tests {
		t.Run(name, func(t *testing.T) {
			f := &fake{page: samplePage()}

			rec := serve(t, Config{ReadBars: f.read}, target)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			body := decode[errorBody](t, rec)
			assert.NotEmpty(t, body.Error.Code)
			assert.NotEmpty(t, body.Error.Message)
			assert.Empty(t, f.got, "a bad request is refused before any data is read")
		})
	}
}

func TestBars_ServiceErrorsBecomePredictableStatuses(t *testing.T) {
	coverage := service.BarsCoverage{Summary: service.CoverageSummary{Months: 2, Missing: 2},
		Months: []service.MonthStatus{{Year: 2024, Month: time.January, State: service.MonthMissing}}}
	tests := []struct {
		name       string
		err        error
		status     int
		code       string
		hasCovered bool
	}{
		{"an invalid request", errors.Join(service.ErrInvalidBarsRequest, errors.New("limit")), http.StatusBadRequest, "invalid_request", false},
		{"no data", service.ErrNoData, http.StatusNotFound, "no_data", true},
		{"an incomplete range in strict mode", service.ErrBarsIncomplete, http.StatusUnprocessableEntity, "incomplete", true},
		{"a timeout", context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout", false},
		{"a cancellation", context.Canceled, 499, "cancelled", false},
		{"anything else", errors.New("open /srv/data/secret/path: permission denied"), http.StatusInternalServerError, "internal", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{page: service.BarsPage{Coverage: coverage}, err: tc.err}

			rec := serve(t, Config{ReadBars: f.read}, goodQuery)

			assert.Equal(t, tc.status, rec.Code)
			body := decode[errorBody](t, rec)
			assert.Equal(t, tc.code, body.Error.Code)
			assert.Equal(t, tc.hasCovered, body.Coverage != nil, "what is missing is described when the range is empty or incomplete")
			assert.NotContains(t, rec.Body.String(), "/srv/data", "an internal failure never leaks a path or its detail")
			assert.NotContains(t, rec.Body.String(), "permission denied")
		})
	}
}

func TestBars_AServiceThatTakesTooLongIsCutOff(t *testing.T) {
	f := &fake{do: func(ctx context.Context, _ service.BarsRequest) (service.BarsPage, error) {
		<-ctx.Done()
		return service.BarsPage{}, ctx.Err()
	}}

	rec := serve(t, Config{ReadBars: f.read, Timeout: 20 * time.Millisecond}, goodQuery)

	assert.Equal(t, http.StatusGatewayTimeout, rec.Code)
	assert.Equal(t, "timeout", decode[errorBody](t, rec).Error.Code)
}

func TestHandler_OtherMethodsAndPathsGetJSONErrors(t *testing.T) {
	f := &fake{page: samplePage()}
	h := NewHandler(Config{ReadBars: f.read})

	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, goodQuery, nil))
	missing := httptest.NewRecorder()
	h.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/v1/marketdata/everything", nil))

	assert.Equal(t, http.StatusMethodNotAllowed, post.Code)
	assert.Equal(t, "GET", post.Header().Get("Allow"))
	assert.Equal(t, "method_not_allowed", decode[errorBody](t, post).Error.Code)
	assert.Equal(t, http.StatusNotFound, missing.Code)
	assert.Equal(t, "not_found", decode[errorBody](t, missing).Error.Code)
	assert.Empty(t, f.got)
}

func TestHandler_ATokenWhenConfiguredIsRequiredAndNeverEchoed(t *testing.T) {
	const token = "s3cret-token-value"
	f := &fake{page: samplePage()}
	cfg := Config{ReadBars: f.read, Token: token}

	none := serve(t, cfg, goodQuery)
	wrong := serve(t, cfg, goodQuery, "Authorization", "Bearer nope")
	wrongScheme := serve(t, cfg, goodQuery, "Authorization", "Basic "+token)
	right := serve(t, cfg, goodQuery, "Authorization", "Bearer "+token)
	notFound := serve(t, cfg, "/nothing")

	for _, rec := range []*httptest.ResponseRecorder{none, wrong, wrongScheme} {
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, `Bearer realm="trader"`, rec.Header().Get("WWW-Authenticate"))
		assert.Equal(t, "unauthorized", decode[errorBody](t, rec).Error.Code)
		assert.NotContains(t, rec.Body.String(), token)
	}
	assert.Equal(t, http.StatusOK, right.Code)
	assert.Equal(t, http.StatusUnauthorized, notFound.Code, "no endpoint, not even a 404, is open without the token")
	assert.Len(t, f.got, 1, "only the authenticated request reached the service")
}

// --- end to end: real service over canonical files, no live credentials ---

func writeRaw(t *testing.T, recs ...oanda.Record) {
	t.Helper()
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	require.NoError(t, oanda.WritePartition(context.Background(), key, recs, true))
	require.NoError(t, service.BuildCanonical(context.Background(), nil,
		service.BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}, nil))
}

func rawRec(at time.Time) oanda.Record {
	return oanda.Record{Time: at, BidOpen: px("1.10000"), BidHigh: px("1.10100"), BidLow: px("1.09900"), BidClose: px("1.10050"),
		AskOpen: px("1.10010"), AskHigh: px("1.10110"), AskLow: px("1.09910"), AskClose: px("1.10060"), Volume: 100, Complete: true}
}

func realHandler() http.Handler {
	return NewHandler(Config{ReadBars: func(ctx context.Context, req service.BarsRequest) (service.BarsPage, error) {
		return service.ReadBars(ctx, nil, req)
	}})
}

func get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestEndToEnd_PagesOverHTTPNeitherRepeatNorOmitABarAndTheGapIsListedOnce(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 24 {
		if h == 10 { // a missing hour on a Tuesday that nothing explains
			continue
		}
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)
	h := realHandler()
	base := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09T00:00:00Z&to=2024-01-10T00:00:00Z&limit=6"

	var times []string
	var gaps []gapJSON
	target := base
	pages := 0
	for {
		rec := get(t, h, target)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		page := decode[barsJSON](t, rec)
		pages++
		for _, b := range page.Bars {
			times = append(times, b.Time.Format(time.RFC3339))
		}
		gaps = append(gaps, page.Coverage.Gaps...)
		if page.NextCursor == "" {
			break
		}
		require.Less(t, pages, 20)
		target = base + "&cursor=" + url.QueryEscape(page.NextCursor)
	}

	assert.Len(t, times, 23, "every stored bar, once")
	for i := 1; i < len(times); i++ {
		assert.Less(t, times[i-1], times[i], "ascending, no duplicates")
	}
	assert.NotContains(t, times, "2024-01-09T10:00:00Z")
	assert.Equal(t, 4, pages, "23 bars in pages of 6")
	require.Len(t, gaps, 1)
	assert.Equal(t, "unexplained", gaps[0].Kind)
	assert.Equal(t, utc(2024, 1, 9, 10), gaps[0].Start)
	assert.Equal(t, utc(2024, 1, 9, 11), gaps[0].End)
}

func TestEndToEnd_APartialRangeIsServedAndStrictRefusesItWithTheSameCoverage(t *testing.T) {
	storetest.Root(t)
	writeRaw(t, rawRec(utc(2024, 1, 9, 0)), rawRec(utc(2024, 1, 9, 1)))
	h := realHandler()
	q := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-01&to=2024-03-01" // February is missing

	partial := get(t, h, q)
	strict := get(t, h, q+"&partial=false")

	require.Equal(t, http.StatusOK, partial.Code, "partial is the default")
	page := decode[barsJSON](t, partial)
	assert.Len(t, page.Bars, 2)
	assert.False(t, page.Coverage.Complete)
	assert.Equal(t, 1, page.Coverage.Summary.Missing)
	require.Len(t, page.Coverage.Months, 1)
	assert.Equal(t, "missing", page.Coverage.Months[0].State)
	assert.Equal(t, 2, page.Coverage.Months[0].Month)
	require.Equal(t, http.StatusUnprocessableEntity, strict.Code)
	body := decode[errorBody](t, strict)
	assert.Equal(t, "incomplete", body.Error.Code)
	require.NotNil(t, body.Coverage)
	assert.Equal(t, page.Coverage, *body.Coverage, "the same description of what is missing")
}

// Coverage must not claim a range that expects bars after the last stored one
// (#773). "to" is exclusive, so a range ending where the last bar ends is whole.
func TestEndToEnd_ARangeRunningPastTheLastBarIsNotComplete(t *testing.T) {
	// Tuesday 9 January 2024, 00:00 to 04:00: the last bar ends at 05:00.
	tuesday := []time.Time{utc(2024, 1, 9, 0), utc(2024, 1, 9, 1), utc(2024, 1, 9, 2), utc(2024, 1, 9, 3), utc(2024, 1, 9, 4)}
	// Friday 12 January: the 21:00Z bar is the last before the weekly close at
	// 22:00Z; the market reopens Sunday 14 January at 22:00Z.
	friday := []time.Time{utc(2024, 1, 12, 19), utc(2024, 1, 12, 20), utc(2024, 1, 12, 21)}

	for name, tc := range map[string]struct {
		bars    []time.Time
		to      string
		missing int // expected bars after the last one; zero is a complete range
	}{
		"ends exactly at the last bar":  {tuesday, "2024-01-09T05:00:00Z", 0},
		"ends hours after the last bar": {tuesday, "2024-01-09T10:00:00Z", 5}, // 05:00 to 09:00
		// 89 hours to Friday's close, two weeks of 120, and 74 to the end of January.
		"the final month stops part way":      {tuesday, "2024-02-01", 403},
		"only the weekly close follows":       {friday, "2024-01-14T22:00:00Z", 0},
		"bars expected after the weekly open": {friday, "2024-01-15T03:00:00Z", 5}, // Sunday 22:00 to Monday 02:00
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			var recs []oanda.Record
			for _, at := range tc.bars {
				recs = append(recs, rawRec(at))
			}
			writeRaw(t, recs...)
			h := realHandler()
			q := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-01&to=" + tc.to

			partial := get(t, h, q)
			strict := get(t, h, q+"&partial=false")

			require.Equal(t, http.StatusOK, partial.Code, partial.Body.String())
			page := decode[barsJSON](t, partial)
			assert.Len(t, page.Bars, len(tc.bars), "what is stored is still served")
			assert.Equal(t, tc.missing == 0, page.Coverage.Complete)
			assert.Equal(t, tc.missing, page.Coverage.Summary.TailMissingBars)
			if tc.missing == 0 {
				require.Equal(t, http.StatusOK, strict.Code, strict.Body.String())
				for _, rec := range []*httptest.ResponseRecorder{partial, strict} {
					assert.NotContains(t, rec.Body.String(), "missing_tail")
					assert.NotContains(t, rec.Body.String(), "tail_missing_bars")
				}
				return
			}
			want := &missingTailJSON{LastBar: &tc.bars[len(tc.bars)-1], Bars: tc.missing}
			assert.Equal(t, want, page.Coverage.MissingTail)
			require.Equal(t, http.StatusUnprocessableEntity, strict.Code, strict.Body.String())
			body := decode[errorBody](t, strict)
			assert.Equal(t, "incomplete", body.Error.Code)
			require.NotNil(t, body.Coverage)
			assert.False(t, body.Coverage.Complete)
			assert.Equal(t, tc.missing, body.Coverage.Summary.TailMissingBars)
			assert.Equal(t, want, body.Coverage.MissingTail)
		})
	}
}

func TestEndToEnd_TheTailIsCountedOnEveryPageAndDetailedOnTheLast(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 5 {
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)
	h := realHandler()
	base := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-09T10:00:00Z&limit=2"
	lastBar := utc(2024, 1, 9, 4)
	want := &missingTailJSON{LastBar: &lastBar, Bars: 5}

	target := base
	for n, size := range []int{2, 2, 1} {
		rec := get(t, h, target)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		page := decode[barsJSON](t, rec)

		assert.Len(t, page.Bars, size, "page %d", n+1)
		assert.False(t, page.Coverage.Complete, "page %d", n+1)
		assert.Equal(t, 5, page.Coverage.Summary.TailMissingBars, "page %d", n+1)
		if n < 2 {
			require.NotEmpty(t, page.NextCursor, "page %d", n+1)
			assert.NotContains(t, rec.Body.String(), `"missing_tail"`, "page %d", n+1)
			target = base + "&cursor=" + url.QueryEscape(page.NextCursor)
			continue
		}
		assert.Empty(t, page.NextCursor)
		assert.Equal(t, want, page.Coverage.MissingTail)
		assert.Equal(t, rec.Body.String(), get(t, h, target).Body.String(), "replaying a cursor gives the same page")
	}
}

func TestEndToEnd_TheTailAsOfCountsOnlyBarsAvailableByThen(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 5 {
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)
	h := realHandler()
	q := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-09T10:00:00Z&as_of="
	lastBar := utc(2024, 1, 9, 4)

	// The 05:00 and 06:00 bars are available by 07:30; the 07:00 bar, at 08:00, is not.
	rec := get(t, h, q+"2024-01-09T07:30:00Z")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	page := decode[barsJSON](t, rec)
	assert.False(t, page.Coverage.Complete)
	assert.Equal(t, 2, page.Coverage.Summary.TailMissingBars)
	assert.Equal(t, &missingTailJSON{LastBar: &lastBar, Bars: 2}, page.Coverage.MissingTail)

	// At 05:30 even the 05:00 bar is still forming: nothing is missing yet.
	early := get(t, h, q+"2024-01-09T05:30:00Z&partial=false")
	require.Equal(t, http.StatusOK, early.Code, early.Body.String())
	assert.True(t, decode[barsJSON](t, early).Coverage.Complete)
	assert.NotContains(t, early.Body.String(), "missing_tail")
	assert.NotContains(t, early.Body.String(), "tail_missing_bars")
}

func TestEndToEnd_AnUnknownInstrumentIsNoDataAndAnInvalidOneIsABadRequest(t *testing.T) {
	storetest.Root(t)
	writeRaw(t, rawRec(utc(2024, 1, 9, 0)))
	h := realHandler()

	unknown := get(t, h, BarsPath+"?instrument=NOPE&interval=h1&from=2024-01-01&to=2024-02-01")
	path := get(t, h, BarsPath+"?instrument=..%2Fx&interval=h1&from=2024-01-01&to=2024-02-01")
	badInterval := get(t, h, BarsPath+"?instrument=EURUSD&interval=h4&from=2024-01-01&to=2024-02-01")
	reversed := get(t, h, BarsPath+"?instrument=EURUSD&interval=h1&from=2024-02-01&to=2024-01-01")

	assert.Equal(t, http.StatusNotFound, unknown.Code)
	assert.Equal(t, "no_data", decode[errorBody](t, unknown).Error.Code)
	for _, rec := range []*httptest.ResponseRecorder{path, badInterval, reversed} {
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, "invalid_request", decode[errorBody](t, rec).Error.Code)
	}
}

func TestEndToEnd_AsOfLeavesOutABarThatIsNotYetAvailable(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 6 {
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)
	h := realHandler()

	rec := get(t, h, BarsPath+"?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-10&as_of=2024-01-09T03:00:00Z")

	require.Equal(t, http.StatusOK, rec.Code)
	page := decode[barsJSON](t, rec)
	require.Len(t, page.Bars, 3, "the 03:00 bar closes at 04:00: not yet usable at 03:00")
	for _, b := range page.Bars {
		assert.False(t, b.AvailableAt.After(utc(2024, 1, 9, 3)))
	}
	require.NotNil(t, page.AsOf)
}

// --- the boundary ---

// TestRest_ImportsOnlyTheServiceAndThePublicModel keeps the transport thin and
// provider-free (ADR-091, #680): within the module a non-test file may import only
// the application service and the public market-data model.
func TestRest_ImportsOnlyTheServiceAndThePublicModel(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/marketdata": true}
	files, err := os.ReadDir(".")
	require.NoError(t, err)
	checked := 0
	for _, e := range files {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		checked++
		f, perr := parser.ParseFile(token.NewFileSet(), e.Name(), nil, parser.ImportsOnly)
		require.NoError(t, perr)
		for _, imp := range f.Imports {
			path, uerr := strconv.Unquote(imp.Path.Value)
			require.NoError(t, uerr)
			if path == mod || strings.HasPrefix(path, mod+"/") {
				assert.True(t, allowed[path], "%s imports %s", e.Name(), path)
			}
			assert.NotContains(t, path, "/provider/", "no provider in the transport")
		}
	}
	assert.Positive(t, checked)
}

func TestBars_TradeDataIsDescribedAndQuoteDataIsNot(t *testing.T) {
	page := samplePage()
	plain := decode[map[string]any](t, serve(t, Config{ReadBars: (&fake{page: page}).read}, goodQuery))
	assert.NotContains(t, plain, "data")

	page.Data = &service.DataInfo{AvailabilityPolicy: "p", Calendar: "c", PriceBasis: "trade", Currency: "USD", VolumeUnit: "shares",
		Adjustment: "total-return", AdjustmentEvidence: "observed", SnapshotFingerprint: "sha256:ab", SnapshotAsOf: "2026-09-10"}
	got := decode[map[string]any](t, serve(t, Config{ReadBars: (&fake{page: page}).read}, goodQuery))

	assert.Equal(t, map[string]any{"availability_policy": "p", "calendar": "c", "price_basis": "trade", "currency": "USD",
		"volume_unit": "shares", "adjustment": "total-return", "adjustment_evidence": "observed",
		"snapshot_fingerprint": "sha256:ab", "snapshot_as_of": "2026-09-10"}, got["data"], "no feed for a source with one")

	page.Data.Feed = "sip"
	got = decode[map[string]any](t, serve(t, Config{ReadBars: (&fake{page: page}).read}, goodQuery))
	assert.Equal(t, "sip", got["data"].(map[string]any)["feed"])
	assert.NotContains(t, got["data"], "composition", "none for a series from one provider")

	page.Data.Feed = ""
	page.Data.Composition = service.Composition{Cutover: "2022-07-05",
		Before: service.CompositionInput{Source: "stooq", Snapshot: "sha256:ab", Version: "v1"},
		From:   service.CompositionInput{Source: "alpaca", Feed: "sip", Snapshot: "sha256:cd", Version: "v2"},
		Rebase: "before-ohlc-times-close-ratio-at-cutover-v1", Factor: "0.98363647"}
	got = decode[map[string]any](t, serve(t, Config{ReadBars: (&fake{page: page}).read}, goodQuery))
	assert.Equal(t, map[string]any{"cutover": "2022-07-05",
		"before": map[string]any{"source": "stooq", "snapshot": "sha256:ab", "version": "v1"},
		"from":   map[string]any{"source": "alpaca", "feed": "sip", "snapshot": "sha256:cd", "version": "v2"},
		"rebase": "before-ohlc-times-close-ratio-at-cutover-v1", "factor": "0.98363647"}, got["data"].(map[string]any)["composition"])
}

func TestBars_AMixedSeriesIsItsOwnError(t *testing.T) {
	f := &fake{do: func(context.Context, service.BarsRequest) (service.BarsPage, error) {
		return service.BarsPage{Coverage: service.BarsCoverage{Qualification: marketdata.Qualification{State: marketdata.CoverageInvalid}}},
			fmt.Errorf("%w: two snapshots", service.ErrBarsMixed)
	}}

	rec := serve(t, Config{ReadBars: f.read}, goodQuery)

	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	body := decode[errorBody](t, rec)
	assert.Equal(t, "mixed_series", body.Error.Code)
	require.NotNil(t, body.Coverage)
	assert.Equal(t, marketdata.CoverageInvalid, body.Coverage.Qualification.State)
	assert.False(t, body.Coverage.Complete)
}

// quoteBar is a bar with bid, ask and the exact mid, whose prices differ per n.
func quoteBar(at time.Time, n int) marketdata.Bar {
	d := func(base string, k int) num.Price { return px(fmt.Sprintf("%s%02d", base, k)) } // five decimals
	bid := marketdata.OHLC{Open: d("1.100", n), High: d("1.101", n), Low: d("1.099", n), Close: d("1.100", n+50)}
	ask := marketdata.OHLC{Open: d("1.100", n+10), High: d("1.101", n+10), Low: d("1.099", n+10), Close: d("1.100", n+60)}
	mid, _ := marketdata.MidOf(bid, ask)
	return marketdata.Bar{Instrument: "EURUSD", Time: at, AvailableAt: at.Add(time.Hour), Volume: int64(100 + n), Bid: bid, Ask: ask, Mid: mid}
}

func TestBarClient_ReadsATwoPageQuoteSeriesThroughTheRealHandler(t *testing.T) {
	asOf := utc(2024, 1, 20, 0)
	first, second := quoteBar(utc(2024, 1, 9, 0), 1), quoteBar(utc(2024, 1, 9, 1), 2)
	f := &fake{}
	f.do = func(_ context.Context, req service.BarsRequest) (service.BarsPage, error) {
		p := samplePage()
		p.AsOf = req.AsOf
		if req.After.IsZero() {
			p.Bars, p.NextAfter = []marketdata.Bar{first}, first.Time
		} else {
			p.Bars = []marketdata.Bar{second}
		}
		return p, nil
	}
	srv := httptest.NewServer(NewHandler(Config{ReadBars: f.read}))
	defer srv.Close()

	res, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{
		Instrument: "EURUSD", Interval: "h1", Source: "oanda", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0), AsOf: asOf})

	require.NoError(t, err)
	require.Len(t, f.got, 2, "one request per page")
	assert.Equal(t, asOf, f.got[0].AsOf)
	assert.Equal(t, asOf, f.got[1].AsOf, "as_of is kept on the continuation")
	assert.Equal(t, first.Time, f.got[1].After)
	require.Len(t, res.Bars, 2)
	for i, want := range []marketdata.Bar{first, second} {
		got := res.Bars[i]
		assert.True(t, want.Time.Equal(got.Time) && want.AvailableAt.Equal(got.AvailableAt), "bar %d times", i)
		assert.Equal(t, want.Volume, got.Volume)
		assert.Equal(t, want.Bid, got.Bid, "bar %d bid is exact", i)
		assert.Equal(t, want.Ask, got.Ask, "bar %d ask is exact", i)
		assert.Equal(t, want.Mid, got.Mid, "bar %d mid is exact", i)
		assert.True(t, got.Trade.IsZero())
	}
	assert.Equal(t, "oanda", res.Source)
	assert.Equal(t, "EURUSD", res.Instrument)
	assert.Equal(t, "h1", res.Interval)
	assert.True(t, res.From.Equal(utc(2024, 1, 1, 0)))
	assert.True(t, res.To.Equal(utc(2024, 2, 1, 0)))
	assert.True(t, res.AsOf.Equal(asOf), "the as_of the server echoed")
	assert.True(t, res.Complete)
	assert.Empty(t, res.Version)
	assert.Empty(t, res.Fingerprint)
	require.Len(t, res.Pages, 2)
	for _, p := range res.Pages {
		assert.True(t, p.Complete)
		assert.Empty(t, p.Data, "quote data has no data block")
		var cov struct {
			Complete bool `json:"complete"`
			Summary  struct {
				Months int `json:"months"`
				Loaded int `json:"loaded"`
			} `json:"summary"`
			Gaps []json.RawMessage `json:"gaps"`
		}
		require.NoError(t, json.Unmarshal(p.Coverage, &cov))
		assert.True(t, cov.Complete)
		assert.Equal(t, 1, cov.Summary.Months)
		assert.Equal(t, 1, cov.Summary.Loaded)
		assert.Empty(t, cov.Gaps)
	}
	assert.Nil(t, res.Coverage, "a multi-page result keeps coverage per page")
	assert.Nil(t, res.Data)
}

func TestBarClient_AStrictRefusalWithCoverageOver64KiBIsStillErrIncomplete(t *testing.T) {
	gaps := make([]service.Gap, 0, 2000)
	for i := 0; i < 2000; i++ { // unique, so the body cannot be small
		start := utc(2024, 1, 1, 0).Add(time.Duration(2*i) * time.Hour)
		gaps = append(gaps, service.Gap{Kind: service.GapUnexplained, Start: start, End: start.Add(time.Hour), Bars: 1})
	}
	page := service.BarsPage{Coverage: service.BarsCoverage{Summary: service.CoverageSummary{Months: 1, Loaded: 1}, Gaps: gaps}}
	f := &fake{page: page, err: service.ErrBarsIncomplete}
	h := NewHandler(Config{ReadBars: f.read})

	// The payload is checked for size only, never printed.
	rec := get(t, h, goodQuery+"&partial=false")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Greater(t, rec.Body.Len(), 64<<10, "the refusal is larger than the client's error-body limit")
	require.Equal(t, "incomplete", decode[errorBody](t, rec).Error.Code)

	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{
		Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0), Strict: true})

	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrIncomplete)
	assert.Empty(t, res.Bars)
	assert.Contains(t, err.Error(), "422")
	assert.Less(t, len(err.Error()), 512, "the error never carries the payload")
}

// A no_data refusal comes from the real handler as 404, and is neither an
// incomplete read nor a generic 404.
func TestBarClient_NoDataIsErrNoDataThroughTheRealHandler(t *testing.T) {
	f := &fake{err: fmt.Errorf("%w: EURUSD h1", service.ErrNoData)}
	h := NewHandler(Config{ReadBars: f.read})
	require.Contains(t, get(t, h, goodQuery).Body.String(), "EURUSD", "the server's message names the instrument")
	srv := httptest.NewServer(h)
	defer srv.Close()

	res, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{
		Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)})

	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrNoData)
	assert.NotErrorIs(t, err, barclient.ErrIncomplete)
	assert.Empty(t, res.Bars)
	assert.Contains(t, err.Error(), "404")
	assert.Contains(t, err.Error(), "no_data")
	assert.NotContains(t, err.Error(), "EURUSD", "the server's message is never carried")
}

func TestBarClient_AGenericNotFoundIsNeitherNoDataNorIncomplete(t *testing.T) {
	srv := httptest.NewServer(NewHandler(Config{ReadBars: (&fake{}).read}))
	defer srv.Close()

	// The real handler's not_found: a different endpoint under the same server.
	hc := srv.Client()
	hc.Transport = rewritePath{base: http.DefaultTransport, path: "/v1/marketdata/everything"}
	_, err := barclient.Client{BaseURL: srv.URL, HTTP: hc}.Bars(context.Background(), barclient.Request{
		Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
	assert.NotErrorIs(t, err, barclient.ErrNoData)
	assert.NotErrorIs(t, err, barclient.ErrIncomplete)
}

// rewritePath sends every request to a fixed path of the same server.
type rewritePath struct {
	base http.RoundTripper
	path string
}

func (r rewritePath) RoundTrip(req *http.Request) (*http.Response, error) {
	c := req.Clone(req.Context())
	c.URL.Path = r.path
	return r.base.RoundTrip(c)
}

func TestHandler_ANotFoundNamesBothEndpoints(t *testing.T) {
	rec := serve(t, Config{}, "/v1/marketdata/everything")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, decode[errorBody](t, rec).Error.Message, BarsPath+", "+ManifestPath)
}

// A saved page shows whether it is the whole range (#830). Real service and
// handler over canonical files; each page body is saved as a consumer would, and
// decoded on its own.
func TestEndToEnd_ASavedPageShowsWhetherItIsTheWholeRange(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 24 {
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)
	h := realHandler()
	base := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09T00:00:00Z&to=2024-01-10T00:00:00Z"

	t.Run("a paged read: no saved page is a whole export", func(t *testing.T) {
		target, n := base+"&limit=10", 0
		for {
			require.Less(t, n, 10, "pagination must end")
			rec := get(t, h, target)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			saved := rec.Body.Bytes()
			page := decode[barsJSON](t, rec)
			n++
			_, err := barclient.Decode(saved)
			if page.NextCursor != "" {
				assert.ErrorIs(t, err, barclient.ErrNextCursor, "page %d has more behind it", n)
				target = base + "&limit=10&cursor=" + url.QueryEscape(page.NextCursor)
				continue
			}
			assert.ErrorIs(t, err, barclient.ErrNotWholeRange, "the last page, saved alone, is only the tail")
			_, err = barclient.DecodeUnverified(saved)
			assert.NoError(t, err, "the caller who knows better can still read it")
			break
		}
		assert.Equal(t, 3, n, "24 bars in pages of 10")
	})

	t.Run("a one-page read is a whole export equal to what the client reads", func(t *testing.T) {
		rec := get(t, h, base)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var env barsJSON
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		require.NotNil(t, env.Coverage.From)
		assert.True(t, env.Coverage.From.Equal(env.From), "a first page's coverage starts at from")

		saved, err := barclient.Decode(rec.Body.Bytes())
		require.NoError(t, err)

		srv := httptest.NewServer(h)
		defer srv.Close()
		live, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{
			Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 9, 0), To: utc(2024, 1, 10, 0), Strict: true})
		require.NoError(t, err)
		assert.Equal(t, live, saved, "the whole Result: bars, range, coverage, data and provenance")
		assert.Len(t, saved.Bars, 24)
	})
}

// The wire format of a real handler response, frozen from the response before
// coverage.from existed (generated on main at d827f48, independently of this
// change). The only differences are coverage.from and, since #842, session,
// coverage.summary.excluded_bars and coverage.inputs, and since #840,
// coverage.qualification.
const goldenBarsResponse = `{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2024-01-09T00:00:00Z","to":"2024-01-09T03:00:00Z","as_of":"2024-01-09T04:00:00Z","bars":[` +
	`{"time":"2024-01-09T00:00:00Z","available_at":"2024-01-09T01:00:00Z","volume":100,"bid":{"open":"1.10000","high":"1.10100","low":"1.09900","close":"1.10050"},"ask":{"open":"1.10010","high":"1.10110","low":"1.09910","close":"1.10060"},"mid":{"open":"1.10005","high":"1.10105","low":"1.09905","close":"1.10055"}},` +
	`{"time":"2024-01-09T01:00:00Z","available_at":"2024-01-09T02:00:00Z","volume":100,"bid":{"open":"1.10000","high":"1.10100","low":"1.09900","close":"1.10050"},"ask":{"open":"1.10010","high":"1.10110","low":"1.09910","close":"1.10060"},"mid":{"open":"1.10005","high":"1.10105","low":"1.09905","close":"1.10055"}},` +
	`{"time":"2024-01-09T02:00:00Z","available_at":"2024-01-09T03:00:00Z","volume":100,"bid":{"open":"1.10000","high":"1.10100","low":"1.09900","close":"1.10050"},"ask":{"open":"1.10010","high":"1.10110","low":"1.09910","close":"1.10060"},"mid":{"open":"1.10005","high":"1.10105","low":"1.09905","close":"1.10055"}}],` +
	`"coverage":{"from":"2024-01-09T00:00:00Z","complete":true,"summary":{"months":1,"loaded":1,"bad":0,"missing":0,"stale":0,"gaps_unexplained":0,"gaps_known_hole":0,"gaps_known_closure":0,"excluded_bars":0},"months":[],"gaps":[]},"session":"regular"}`

func TestEndToEnd_TheWireFormatIsTheOldOnePlusTheNewFields(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 3 {
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)

	rec := get(t, realHandler(), BarsPath+"?instrument=EURUSD&interval=h1&from=2024-01-09T00:00:00Z&to=2024-01-09T03:00:00Z&as_of=2024-01-09T04:00:00Z")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	coverage := body["coverage"].(map[string]any)
	inputs := coverage["inputs"].([]any)
	require.Len(t, inputs, 1)
	in := inputs[0].(map[string]any)
	assert.EqualValues(t, 2024, in["year"])
	assert.EqualValues(t, 1, in["month"])
	for _, k := range []string{"raw_fingerprint", "builder_version", "validator_version", "availability_policy"} {
		assert.NotEmpty(t, in[k], k)
	}
	delete(coverage, "inputs") // its fingerprint is the fixture's, checked above
	qualification := coverage["qualification"].(map[string]any)
	at, err := time.Parse(time.RFC3339Nano, qualification["validated_at"].(string)) // added by #846
	require.NoError(t, err)
	assert.False(t, at.IsZero())
	delete(qualification, "validated_at")
	assert.Equal(t, map[string]any{"state": "complete", "invalid_months": 0.0, "unexplained_bars": 0.0,
		"unknown_months": 0.0, "known_hole_bars": 0.0}, coverage["qualification"]) // added by #840
	delete(coverage, "qualification")
	rest, err := json.Marshal(body)
	require.NoError(t, err)
	assert.JSONEq(t, goldenBarsResponse, string(rest))
}

// The error bodies that carry coverage carry the same marker, so a refused strict
// read says where its coverage starts too.
func TestEndToEnd_ACoverageBearingErrorSaysWhereItsCoverageStarts(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for h := range 6 {
		if h == 3 { // a missing hour on a Tuesday that nothing explains
			continue
		}
		recs = append(recs, rawRec(utc(2024, 1, 9, h)))
	}
	writeRaw(t, recs...)

	rec := get(t, realHandler(), BarsPath+"?instrument=EURUSD&interval=h1&from=2024-01-09T00:00:00Z&to=2024-01-09T06:00:00Z&partial=false")

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	body := decode[errorBody](t, rec)
	assert.Equal(t, "incomplete", body.Error.Code)
	require.NotNil(t, body.Coverage)
	require.NotNil(t, body.Coverage.From)
	assert.True(t, body.Coverage.From.Equal(utc(2024, 1, 9, 0)))
}

// Trader's times carry nanoseconds when they have them; a saved first page with a
// fractional start is still a whole export, and its continuation is not.
func TestBars_AFractionalSecondStartSurvivesTheWireAndDecode(t *testing.T) {
	start := utc(2024, 1, 1, 0).Add(123456789 * time.Nanosecond)
	more := false // whether the first page has a page behind it
	f := &fake{page: samplePage()}
	f.do = func(_ context.Context, req service.BarsRequest) (service.BarsPage, error) {
		p := samplePage()
		p.From, p.Coverage.From = start, start
		switch {
		case !req.After.IsZero():
			p.Coverage.From = p.Bars[0].Time // a continuation starts at its first bar
		case more:
			p.NextAfter = p.Bars[0].Time
		}
		return p, nil
	}
	h := NewHandler(Config{ReadBars: f.read})
	q := BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-01T00:00:00.123456789Z&to=2024-02-01T00:00:00Z"

	whole := get(t, h, q)
	require.Equal(t, http.StatusOK, whole.Code, whole.Body.String())
	res, err := barclient.Decode(whole.Body.Bytes())
	require.NoError(t, err)
	assert.True(t, res.Pages[0].CoverageFrom.Equal(start), "the nanoseconds are kept")

	more = true
	first := get(t, h, q)
	cursor := decode[barsJSON](t, first).NextCursor
	require.NotEmpty(t, cursor)
	last := get(t, h, q+"&cursor="+url.QueryEscape(cursor))
	require.Equal(t, http.StatusOK, last.Code, last.Body.String())
	_, err = barclient.Decode(last.Body.Bytes())
	assert.ErrorIs(t, err, barclient.ErrNotWholeRange)
}

func TestBars_TheSessionParameterReachesTheServiceAndItsAnswerIsWritten(t *testing.T) {
	f := &fake{page: samplePage()}
	f.page.Session = service.SessionRegular
	f.page.Coverage.Summary.ExcludedBars = 3
	cfg := Config{ReadBars: f.read}
	const base = BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-10"

	for _, s := range []string{"", "&session=regular", "&session=AS_RECORDED"} {
		rec := serve(t, cfg, base+s)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, s == "&session=AS_RECORDED", f.got[len(f.got)-1].AsRecorded, "%q", s)
		got := decode[barsJSON](t, rec)
		assert.Equal(t, "regular", got.Session, "what the service read")
		assert.Equal(t, 3, got.Coverage.Summary.ExcludedBars)
	}

	rec := serve(t, cfg, base+"&session=weekend")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "as_recorded")
}

func TestBars_ACursorBelongsToItsSessionSelection(t *testing.T) {
	f := &fake{page: samplePage()}
	f.page.NextAfter = utc(2024, 1, 9, 1)
	cfg := Config{ReadBars: f.read}
	const base = BarsPath + "?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-10"
	regular := decode[barsJSON](t, serve(t, cfg, base)).NextCursor
	recorded := decode[barsJSON](t, serve(t, cfg, base+"&session=as_recorded")).NextCursor

	assert.Equal(t, http.StatusOK, serve(t, cfg, base+"&session=regular&cursor="+regular).Code, "the default, spelled out")
	assert.Equal(t, http.StatusOK, serve(t, cfg, base+"&session=as_recorded&cursor="+recorded).Code)
	assert.Equal(t, http.StatusBadRequest, serve(t, cfg, base+"&cursor="+recorded).Code)
	assert.Equal(t, http.StatusBadRequest, serve(t, cfg, base+"&session=as_recorded&cursor="+regular).Code)
}

func TestBars_ACursorFromBeforeTheSessionSelectionMustBeRestarted(t *testing.T) {
	f := &fake{page: samplePage()}
	// What the API issued before #842: version 1, over the query without a session.
	key := "|EURUSD|h1|2024-01-09T00:00:00Z|2024-01-10T00:00:00Z|0001-01-01T00:00:00Z|false"
	sum := sha256.Sum256([]byte(key))
	old := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"q":"` + hex.EncodeToString(sum[:])[:16] + `","a":"2024-01-09T01:00:00Z"}`))

	rec := serve(t, Config{ReadBars: f.read}, BarsPath+"?instrument=EURUSD&interval=h1&from=2024-01-09&to=2024-01-10&cursor="+old)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid_cursor")
	assert.Contains(t, rec.Body.String(), "restart the query without a cursor")
	assert.Empty(t, f.got, "nothing is read")
}

func TestDecodeCursor_AnUnknownVersionIsNotOurs(t *testing.T) {
	for _, v := range []string{"0", "3"} {
		token := base64.RawURLEncoding.EncodeToString([]byte(`{"v":` + v + `,"q":"q","a":"2024-01-09T01:00:00Z"}`))
		_, err := decodeCursor(token, "q")
		assert.ErrorContains(t, err, "not a cursor this API issued", "version %s", v)
	}
}

// The real handler and SDK over an offline fixture: every hour from Friday
// 2024-01-05 12:00 to Monday 12:00 UTC, the weekly close (48 bars, Friday 22:00
// to Sunday 22:00) included.
func TestEndToEnd_TheSessionSelectionAndAsOfThroughTheSDK(t *testing.T) {
	storetest.Root(t)
	from, to := utc(2024, 1, 5, 12), utc(2024, 1, 8, 12)
	var recs []oanda.Record
	for at := from; at.Before(to); at = at.Add(time.Hour) {
		recs = append(recs, rawRec(at))
	}
	writeRaw(t, recs...)
	srv := httptest.NewServer(realHandler())
	defer srv.Close()
	reopening := utc(2024, 1, 7, 22) // the first eligible bar after the close
	available := reopening.Add(time.Hour)

	for _, tc := range []struct {
		name       string
		asOf       time.Time
		asRecorded bool
		bars       int
		last       time.Time
	}{
		{"regular, just before the reopening bar is available", available.Add(-time.Nanosecond), false, 10, utc(2024, 1, 5, 21)},
		{"regular, as it becomes available", available, false, 11, reopening},
		{"as recorded, just before", available.Add(-time.Nanosecond), true, 58, reopening.Add(-time.Hour)},
		{"as recorded, as it becomes available", available, true, 59, reopening},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{
				Instrument: "EURUSD", Interval: "h1", From: from, To: to, AsOf: tc.asOf, AsRecorded: tc.asRecorded})

			require.NoError(t, err)
			require.Len(t, res.Bars, tc.bars)
			assert.True(t, res.Bars[tc.bars-1].Time.Equal(tc.last), "last bar %s", res.Bars[tc.bars-1].Time)
			assert.True(t, res.Bars[0].Time.Equal(from))
			assert.Equal(t, service.SessionSelection(tc.asRecorded), res.Session)
			want := 48
			if tc.asRecorded {
				want = 0
			}
			assert.Equal(t, want, res.ExcludedBars)
			assert.Contains(t, string(res.Coverage), `"raw_fingerprint":"sha256:`)
		})
	}
}

// The REST response and the SDK carry the coverage state the service computed,
// beside the unchanged complete, and it is the audit's and the manifest's for the
// same selection (#840).
func TestEndToEnd_TheCoverageStateAgreesThroughRESTAndTheSDK(t *testing.T) {
	storetest.Root(t)
	writeRaw(t, rawRec(utc(2024, 1, 9, 0)), rawRec(utc(2024, 1, 9, 2)))
	srv := httptest.NewServer(realHandler())
	defer srv.Close()
	client := barclient.Client{BaseURL: srv.URL}
	want := marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 1}

	got, err := client.Bars(context.Background(), barclient.Request{Instrument: "EURUSD", Interval: "h1", From: utc(2024, 1, 9, 0), To: utc(2024, 1, 9, 3)})
	require.NoError(t, err)
	audit, err := service.Audit(context.Background(), nil, service.AuditRequest{Instruments: []string{"EURUSD"}, Interval: "h1",
		From: utc(2024, 1, 9, 0), To: utc(2024, 1, 9, 3)})
	require.ErrorIs(t, err, service.ErrAuditFailed)
	rec := get(t, NewHandler(Config{Manifest: func(ctx context.Context) (service.Manifest, error) {
		return service.BuildManifest(ctx, nil, utc(2024, 1, 10, 12))
	}}), ManifestPath)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	manifest := decode[service.Manifest](t, rec)

	assert.Equal(t, want, counts(got.Qualification), "SDK")
	assert.Equal(t, want, counts(audit.Instruments[0].Qualification), "audit")
	require.Len(t, manifest.Datasets, 1)
	assert.Equal(t, want, counts(manifest.Datasets[0].Qualification), "manifest")
	assert.False(t, got.Qualification.ValidatedAt.IsZero())
	assert.Equal(t, got.Qualification.ValidatedAt, audit.Instruments[0].Qualification.ValidatedAt)
	assert.Equal(t, got.Qualification.ValidatedAt, manifest.Datasets[0].Qualification.ValidatedAt)
	assert.False(t, got.Complete)
}

// For one selection over two months, the audit, REST, a paginated SDK read and the
// manifest give one state, raw cross-check included, and complete and the bars
// are not affected by it (#840).
func TestEndToEnd_TheRawCrossCheckAgreesAcrossAuditRESTSDKAndManifest(t *testing.T) {
	from, to := utc(2024, 1, 31, 22), utc(2024, 2, 1, 2)
	february := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.February}
	for name, tt := range map[string]struct {
		spoil func(t *testing.T, root string)
		want  marketdata.Qualification
	}{
		"raw matches": {func(*testing.T, string) {}, marketdata.Qualification{State: marketdata.CoverageComplete}},
		"raw of the last month disagrees": {func(t *testing.T, _ string) {
			require.NoError(t, oanda.WritePartition(context.Background(), february, []oanda.Record{rawRec(utc(2024, 2, 1, 5))}, false))
		}, marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}},
		"raw is absent": {func(t *testing.T, root string) {
			require.NoError(t, os.RemoveAll(filepath.Join(root, "oanda", "raw")))
		}, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			for _, m := range []struct {
				month time.Month
				hours []time.Time
			}{{time.January, []time.Time{from, utc(2024, 1, 31, 23)}}, {time.February, []time.Time{utc(2024, 2, 1, 0), utc(2024, 2, 1, 1)}}} {
				var recs []oanda.Record
				for _, h := range m.hours {
					recs = append(recs, rawRec(h))
				}
				require.NoError(t, oanda.WritePartition(context.Background(),
					oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: m.month}, recs, true))
			}
			require.NoError(t, service.BuildCanonical(context.Background(), nil,
				service.BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 3, 1, 0)}, nil))
			tt.spoil(t, root)
			if err := service.SweepValidation(context.Background(), nil, service.SweepRequest{}, nil); !errors.Is(err, service.ErrVerifyFailed) {
				require.NoError(t, err)
			}

			srv := httptest.NewServer(realHandler())
			defer srv.Close()
			paged := &http.Client{Transport: rewriteLimit{"1"}}
			sdk, err := barclient.Client{BaseURL: srv.URL, HTTP: paged}.Bars(context.Background(),
				barclient.Request{Instrument: "EURUSD", Interval: "h1", From: from, To: to, Strict: true})
			require.NoError(t, err, "a raw problem never refuses the bars, even strict")
			rec := get(t, realHandler(), BarsPath+"?instrument=EURUSD&interval=h1&from="+from.Format(time.RFC3339)+"&to="+to.Format(time.RFC3339))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := decode[barsJSON](t, rec)
			audit, err := service.Audit(context.Background(), nil, service.AuditRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: from, To: to})
			if err != nil {
				require.ErrorIs(t, err, service.ErrAuditFailed)
			}
			manifest, err := service.BuildManifest(context.Background(), nil, utc(2024, 2, 2, 0))
			require.NoError(t, err)

			at := audit.Instruments[0].Qualification.ValidatedAt
			assert.False(t, at.IsZero())
			assert.Equal(t, tt.want, counts(audit.Instruments[0].Qualification), "audit")
			assert.Equal(t, tt.want, counts(body.Coverage.Qualification), "REST")
			assert.Equal(t, tt.want, counts(sdk.Qualification), "SDK")
			require.Len(t, sdk.Pages, 4)
			assert.Equal(t, tt.want, counts(sdk.Pages[0].Qualification), "the first page describes the whole range")
			require.Len(t, manifest.Datasets, 1)
			assert.Equal(t, tt.want, counts(manifest.Datasets[0].Qualification), "manifest: the same bounds")
			assert.Equal(t, at, body.Coverage.Qualification.ValidatedAt, "REST validated_at")
			assert.Equal(t, at, sdk.Qualification.ValidatedAt, "SDK validated_at")
			assert.Equal(t, at, manifest.Datasets[0].Qualification.ValidatedAt, "manifest validated_at")
			assert.True(t, sdk.Complete)
			assert.True(t, body.Coverage.Complete)
			assert.Len(t, sdk.Bars, 4)
			assert.Len(t, body.Bars, 4)
		})
	}
}

// rewriteLimit sets the page size of every request, so a short range is paginated.
type rewriteLimit struct{ limit string }

func (l rewriteLimit) RoundTrip(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	q.Set("limit", l.limit)
	req.URL.RawQuery = q.Encode()
	return http.DefaultTransport.RoundTrip(req)
}

// A refusal has the coverage state a served page would, through the SDK too.
func TestEndToEnd_ARefusalKeepsTheCoverageState(t *testing.T) {
	bad := rawRec(utc(2024, 1, 9, 1))
	bad.Complete = false
	for name, tt := range map[string]struct {
		raw  []oanda.Record
		is   error
		want marketdata.Qualification
	}{
		"strict, invalid": {[]oanda.Record{rawRec(utc(2024, 1, 9, 0)), bad, rawRec(utc(2024, 1, 9, 2))}, barclient.ErrIncomplete,
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 1}},
		"no data": {nil, barclient.ErrNoData, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			if tt.raw != nil {
				writeRaw(t, tt.raw...)
			}
			srv := httptest.NewServer(realHandler())
			defer srv.Close()

			_, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), barclient.Request{Instrument: "EURUSD", Interval: "h1",
				From: utc(2024, 1, 9, 0), To: utc(2024, 1, 9, 3), Strict: true})

			require.ErrorIs(t, err, tt.is)
			var refused *barclient.CoverageError
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, tt.want, counts(refused.Qualification))
		})
	}
}

// counts is q without when it was validated, which its own tests check.
func counts(q marketdata.Qualification) marketdata.Qualification {
	q.ValidatedAt = time.Time{}
	return q
}

// publishRollPair publishes a made-up ESH2024 near 5100 and ESM2024 60 points
// above it over the sessions of Friday 2024-03-08 and Monday 03-11, the first of
// ESM2024.
func publishRollPair(t *testing.T) {
	t.Helper()
	for symbol, price := range map[string]num.Price{"ESH2024": px("5100"), "ESM2024": px("5160")} {
		p := marketdata.SourcePartition{Source: "databento", Instrument: symbol, Interval: "h1", Year: 2024, Month: time.March,
			Fingerprint: "sha256:" + symbol}
		for _, open := range []time.Time{utc(2024, 3, 7, 23), utc(2024, 3, 10, 22)} {
			for i := range 23 {
				p.Rows = append(p.Rows, marketdata.SourceRow{Row: len(p.Rows) + 1, Complete: true, Bar: marketdata.Bar{Instrument: symbol,
					Time: open.Add(time.Duration(i) * time.Hour), Volume: 10, Trade: marketdata.OHLC{Open: price, High: price, Low: price, Close: price}}})
			}
		}
		_, err := mdservice.BuildSeries(context.Background(), mdservice.Snapshot{Data: []byte(symbol), AsOf: "2024-12-01", File: symbol,
			Partitions: []marketdata.SourcePartition{p}}, utc(2025, 1, 1, 0))
		require.NoError(t, err)
	}
}

func TestEndToEnd_AContinuousSeriesReadsThroughBarclient(t *testing.T) {
	storetest.Root(t)
	publishRollPair(t)
	srv := httptest.NewServer(realHandler())
	defer srv.Close()
	c := barclient.Client{BaseURL: srv.URL}
	ask := barclient.Request{Instrument: "ES", Interval: "h1", From: utc(2024, 3, 7, 23), To: utc(2024, 3, 11, 21), Strict: true}
	direct, err := service.ReadBars(context.Background(), nil, service.BarsRequest{Instrument: "ES", Interval: "h1", From: ask.From, To: ask.To})
	require.NoError(t, err)

	got, err := c.Bars(context.Background(), ask)

	require.NoError(t, err)
	require.Len(t, got.Bars, 46)
	require.NotNil(t, got.Continuity)
	assert.Equal(t, *direct.Continuity, *got.Continuity)
	assert.Equal(t, marketdata.AdjustForwardAdditiveV1, got.Continuity.Adjustment)
	assert.Equal(t, got.Continuity.Fingerprint, got.Fingerprint)
	assert.Equal(t, []string{"ESH2024", "ESM2024"}, []string{got.Contracts[22], got.Contracts[23]})
	assert.Equal(t, px("5160"), got.Bars[23].Trade.Close, "the contract's actual price")
	assert.Equal(t, px("5100"), got.Adjusted[23].Close)
	assert.True(t, got.Complete)

	ask.Adjustment = marketdata.AdjustNone
	none, err := c.Bars(context.Background(), ask)
	require.NoError(t, err)
	assert.Equal(t, marketdata.AdjustNone, none.Continuity.Adjustment)
	assert.Equal(t, px("5160"), none.Adjusted[23].Close)
	assert.NotEqual(t, got.Fingerprint, none.Fingerprint)

	ask.Switch = "volume-crossover-v1"
	_, err = c.Bars(context.Background(), ask)
	assert.ErrorContains(t, err, "invalid_request")
}

func TestBars_AContinuousSeriesPagesAndItsCursorKeepsTheChoices(t *testing.T) {
	storetest.Root(t)
	publishRollPair(t)
	h := realHandler()
	query := BarsPath + "?instrument=es&interval=h1&from=2024-03-07T23:00:00Z&to=2024-03-11T21:00:00Z&limit=30"

	first := get(t, h, query+"&adjustment=none")

	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var page barsJSON
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(t, page.NextCursor)
	assert.Equal(t, http.StatusOK, get(t, h, query+"&adjustment=none&cursor="+page.NextCursor).Code)
	for _, other := range []string{"", "&adjustment=forward-additive-v1", "&adjustment=none&switch=expiry-week-monday-v1"} {
		rec := get(t, h, query+other+"&cursor="+page.NextCursor)
		assert.Equal(t, http.StatusBadRequest, rec.Code, other)
		assert.Contains(t, rec.Body.String(), "invalid_cursor", other)
	}
	rec := get(t, h, BarsPath+"?instrument=EURUSD&interval=h1&from=2024-03-01&to=2024-03-02&adjustment=none")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestBars_ARollOffsetThatCannotBeTakenIs422(t *testing.T) {
	f := &fake{err: fmt.Errorf("%w: ESH2024 to ESM2024", service.ErrNoRollOffset)}
	rec := serve(t, Config{ReadBars: f.read}, BarsPath+"?instrument=ES&interval=h1&from=2024-03-01&to=2024-03-02")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), `"no_roll_offset"`)
}
