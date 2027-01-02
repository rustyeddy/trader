package barclient_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/barclient"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecode_TraderEnvelope(t *testing.T) {
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0), goodBar(t0.Add(time.Hour))},
		map[string]any{"as_of": "2024-05-20T12:00:00Z"}))

	res, err := barclient.Decode(src)
	require.NoError(t, err)

	assert.Equal(t, "oanda", res.Source)
	assert.Equal(t, "EURUSD", res.Instrument)
	assert.Equal(t, "h1", res.Interval)
	assert.True(t, res.From.Equal(t0))
	assert.True(t, res.To.Equal(t0.Add(24*time.Hour)))
	assert.True(t, res.AsOf.Equal(time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)))
	require.Len(t, res.Bars, 2)
	assert.NoError(t, res.Validate())

	b := res.Bars[0]
	assert.Equal(t, "EURUSD", b.Instrument, "each bar carries the series' instrument")
	assert.True(t, b.Time.Equal(t0))
	assert.True(t, b.AvailableAt.Equal(t0.Add(time.Hour)))
	assert.Equal(t, int64(100), b.Volume)
	// Exact: a mid between two ticks keeps its sixth decimal.
	want := marketdata.OHLC{Open: num.MustParsePrice("1.087265"), High: num.MustParsePrice("1.087725"),
		Low: num.MustParsePrice("1.086905"), Close: num.MustParsePrice("1.08752")}
	assert.Equal(t, want, b.Mid)
	assert.True(t, b.Bid.IsZero() && b.Ask.IsZero() && b.Trade.IsZero(), "a basis the wire omits is absent, never inferred")

	assert.JSONEq(t, `{"from":"2024-05-20T00:00:00Z","complete":true,"summary":{"months":1,"loaded":1,"bad":0,"missing":0,"stale":0},"months":[],"gaps":[]}`,
		string(res.Coverage))
	assert.Empty(t, res.Data, "quote data has no data block")
}

func TestDecode_AsOfAbsentIsZero(t *testing.T) {
	res, err := barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, nil)))
	require.NoError(t, err)
	assert.True(t, res.AsOf.IsZero())
}

func TestDecode_TradeBarsAndDataRetained(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	src := mustJSON(t, envelope(
		[]map[string]any{tradeBar(day, ohlc("187.10", "188.00", "186.50", "187.90"))},
		map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": tradeData("v1")}))

	res, err := barclient.Decode(src)
	require.NoError(t, err)
	require.Len(t, res.Bars, 1)
	assert.Equal(t, num.MustParsePrice("187.9"), res.Bars[0].Trade.Close)
	assert.True(t, res.Bars[0].Mid.IsZero())
	assert.JSONEq(t, string(mustJSON(t, tradeData("v1"))), string(res.Data))
}

// An archived Investor-shaped envelope wraps the same Trader fields and adds its
// own metadata: unknown fields are tolerated, not an error.
func TestDecode_ArchivalEnvelopeWithExtraMetadata(t *testing.T) {
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{
		"retrieved_at": "2026-12-01T10:00:00Z",
		"request":      map[string]any{"base_url": "http://trader.local", "strict": true},
		"investor":     map[string]any{"run": "r-17", "notes": []string{"a", "b"}},
	}))

	res, err := barclient.Decode(src)
	require.NoError(t, err)
	require.Len(t, res.Bars, 1)
	assert.Equal(t, "EURUSD", res.Instrument)
}

// A saved page that is not the whole range cannot be replayed offline: following
// the cursor would need the server.
func TestDecode_RefusesNextCursor(t *testing.T) {
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "eyJ2IjoxLC"}))

	res, err := barclient.Decode(src)
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrNextCursor)
	assert.Empty(t, res.Bars, "nothing is exposed from a refused envelope")
}

// coverageWith is the default coverage with its from replaced (nil removes it).
func coverageWith(from any) map[string]any {
	cov := envelope(nil, nil)["coverage"].(map[string]any)
	if from == nil {
		delete(cov, "from")
	} else {
		cov["from"] = from
	}
	return cov
}

// The final page of a longer read repeats the whole requested from/to but its
// coverage starts where the page does: saved alone it is not a whole export (#830).
func TestDecode_RefusesAContinuationPage(t *testing.T) {
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(10 * time.Hour))},
		map[string]any{"coverage": coverageWith("2024-05-20T10:00:00Z")}))

	res, err := barclient.Decode(src)
	require.Error(t, err)
	assert.ErrorIs(t, err, barclient.ErrNotWholeRange)
	assert.NotErrorIs(t, err, barclient.ErrNextCursor)
	assert.Contains(t, err.Error(), "continues an earlier page")
	assert.Empty(t, res.Bars, "nothing is exposed from a refused envelope")
}

// An export written before coverage.from existed cannot be told apart from a
// final page, so Decode refuses it; nothing is inferred from counts or calendars.
func TestDecode_RefusesAnExportThatDoesNotSayWhereItsCoverageStarts(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"no from in coverage": {"coverage": coverageWith(nil)},
		"no coverage":         {"coverage": nil},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, extra)))
			require.Error(t, err)
			assert.ErrorIs(t, err, barclient.ErrNotWholeRange)
			assert.Contains(t, err.Error(), "DecodeUnverified")
			assert.Empty(t, res.Bars)
		})
	}
}

func TestDecode_AcceptsAWholeExportWhoseCoverageStartsAtFrom(t *testing.T) {
	// The same instant in another UTC offset is the same start.
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0)},
		map[string]any{"coverage": coverageWith("2024-05-20T02:00:00+02:00")}))
	res, err := barclient.Decode(src)
	require.NoError(t, err)
	assert.True(t, res.Pages[0].CoverageFrom.Equal(t0), "the coverage start is exposed")
	assert.True(t, res.From.Equal(t0))
}

// A coverage start before the range start is not a continuation of anything the
// request asked for; it is not the whole range either, so it is refused.
func TestDecode_RefusesACoverageStartingBeforeFrom(t *testing.T) {
	_, err := barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)},
		map[string]any{"coverage": coverageWith("2024-05-19T00:00:00Z")})))
	require.ErrorIs(t, err, barclient.ErrNotWholeRange)
	assert.Contains(t, err.Error(), "before the range start")
	assert.NotContains(t, err.Error(), "continues an earlier page", "an earlier start is a mismatch, not a continuation")
}

// Trader writes nanoseconds when it has them: a fractional start is compared as an
// instant, not as text, and a start one nanosecond off is not the range start.
func TestDecode_CoverageStartIsComparedToTheNanosecond(t *testing.T) {
	from := "2024-05-20T00:00:00.123456789Z"
	whole := envelope([]map[string]any{goodBar(t0.Add(time.Hour))},
		map[string]any{"from": from, "coverage": coverageWith("2024-05-20T00:00:00.123456789+00:00")})
	_, err := barclient.Decode(mustJSON(t, whole))
	assert.NoError(t, err)

	off := envelope([]map[string]any{goodBar(t0.Add(time.Hour))},
		map[string]any{"from": from, "coverage": coverageWith("2024-05-20T00:00:00.123456790Z")})
	_, err = barclient.Decode(mustJSON(t, off))
	assert.ErrorIs(t, err, barclient.ErrNotWholeRange)
}

func TestDecode_CoverageFromMustBeATime(t *testing.T) {
	_, err := barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)},
		map[string]any{"coverage": coverageWith("yesterday")})))
	require.Error(t, err)
	assert.NotErrorIs(t, err, barclient.ErrNotWholeRange, "a malformed coverage is a decode error, not a guess")
}

// DecodeUnverified is what Decode was before #830: for an export the caller knows
// is whole. It accepts a final page and an older export, and still refuses a page
// that has a next_cursor.
func TestDecodeUnverified_AcceptsWhatTheCallerKnowsIsWhole(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"final page":   {"coverage": coverageWith("2024-05-20T10:00:00Z")},
		"older export": {"coverage": coverageWith(nil)},
		"no coverage":  {"coverage": nil},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := barclient.DecodeUnverified(mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(10 * time.Hour))}, extra)))
			require.NoError(t, err)
			assert.Len(t, res.Bars, 1)
		})
	}
	_, err := barclient.DecodeUnverified(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": "eyJ2IjoxLC"})))
	assert.ErrorIs(t, err, barclient.ErrNextCursor)
}

func TestDecode_EmptyNextCursorIsLastPage(t *testing.T) {
	_, err := barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"next_cursor": ""})))
	assert.NoError(t, err)
}

// The caller keeps the original bytes as the archive; Decode neither alters them
// nor aliases them in what it returns.
func TestDecode_CallerRetainsOriginalBytes(t *testing.T) {
	src := mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"data": tradeData("v1")}))
	orig := append([]byte(nil), src...)

	res, err := barclient.Decode(src)
	require.NoError(t, err)
	assert.Equal(t, orig, src, "Decode does not modify its input")

	cov, data := string(res.Coverage), string(res.Data)
	for i := range src {
		src[i] = 'x'
	}
	assert.Equal(t, cov, string(res.Coverage), "Coverage does not alias the input")
	assert.Equal(t, data, string(res.Data), "Data does not alias the input")
}

func TestDecode_Errors(t *testing.T) {
	partial := func(px map[string]string) []map[string]any { return []map[string]any{midBar(t0, px)} }
	cases := []struct {
		name    string
		src     []byte
		wantErr error
	}{
		{"not json", []byte(`{"bars":`), nil},
		{"empty input", nil, nil},
		{"no source", mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"source": ""})), marketdata.ErrInvalidSeries},
		{"no instrument", mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"instrument": ""})), marketdata.ErrInvalidSeries},
		{"partial OHLC: field missing", mustJSON(t, envelope(partial(map[string]string{"open": "1.1", "high": "1.2", "close": "1.15"}), nil)), marketdata.ErrInvalidBar},
		{"partial OHLC: empty price", mustJSON(t, envelope(partial(ohlc("1.1", "1.2", "", "1.15")), nil)), marketdata.ErrInvalidBar},
		{"partial OHLC: zero price", mustJSON(t, envelope(partial(ohlc("1.1", "1.2", "0", "1.15")), nil)), marketdata.ErrInvalidBar},
		{"malformed price", mustJSON(t, envelope(partial(ohlc("1.1", "abc", "1.0", "1.15")), nil)), marketdata.ErrInvalidBar},
		{"high below close", mustJSON(t, envelope(partial(ohlc("1.1", "1.12", "1.0", "1.15")), nil)), marketdata.ErrInvalidBar},
		{"no prices at all", mustJSON(t, envelope([]map[string]any{{
			"time": t0.Format(time.RFC3339), "available_at": t0.Add(time.Hour).Format(time.RFC3339), "volume": 1}}, nil)), marketdata.ErrInvalidBar},
		{"missing availability", mustJSON(t, envelope([]map[string]any{{
			"time": t0.Format(time.RFC3339), "volume": 1, "mid": ohlc("1.1", "1.2", "1.0", "1.15")}}, nil)), marketdata.ErrInvalidBar},
		{"available before it opens", mustJSON(t, envelope([]map[string]any{{
			"time": t0.Format(time.RFC3339), "available_at": t0.Add(-time.Hour).Format(time.RFC3339), "volume": 1,
			"mid": ohlc("1.1", "1.2", "1.0", "1.15")}}, nil)), marketdata.ErrInvalidBar},
		{"negative volume", mustJSON(t, envelope([]map[string]any{{
			"time": t0.Format(time.RFC3339), "available_at": t0.Add(time.Hour).Format(time.RFC3339), "volume": -1,
			"mid": ohlc("1.1", "1.2", "1.0", "1.15")}}, nil)), marketdata.ErrInvalidBar},
		{"empty bid object beside a valid mid", mustJSON(t, envelope([]map[string]any{func() map[string]any {
			b := goodBar(t0)
			b["bid"] = map[string]string{}
			return b
		}()}, nil)), marketdata.ErrInvalidBar},
		{"empty bid object beside a valid trade basis", mustJSON(t, envelope([]map[string]any{func() map[string]any {
			b := tradeBar(time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC), ohlc("187.10", "188.00", "186.50", "187.90"))
			b["bid"] = map[string]string{}
			return b
		}()}, map[string]any{"source": "stooq", "instrument": "SPY", "interval": "d1", "data": tradeData("v1")})), marketdata.ErrInvalidBar},
		{"ask object all zero beside a valid mid", mustJSON(t, envelope([]map[string]any{func() map[string]any {
			b := goodBar(t0)
			b["ask"] = ohlc("0", "0", "0", "0")
			return b
		}()}, nil)), marketdata.ErrInvalidBar},
		{"bars missing", mustJSON(t, map[string]any{"source": "oanda", "instrument": "EURUSD", "interval": "h1",
			"from": "2024-05-20T00:00:00Z", "to": "2024-05-21T00:00:00Z"}), barclient.ErrMismatch},
		{"bars null", []byte(`{"source":"oanda","instrument":"EURUSD","interval":"h1",` +
			`"from":"2024-05-20T00:00:00Z","to":"2024-05-21T00:00:00Z","bars":null}`), barclient.ErrMismatch},
		{"no range, no bars", mustJSON(t, map[string]any{"source": "oanda", "instrument": "EURUSD", "interval": "h1",
			"bars": []any{}}), barclient.ErrMismatch},
		{"no to, no bars", mustJSON(t, envelope([]map[string]any{}, map[string]any{"to": nil})), barclient.ErrMismatch},
		{"reversed range, no bars", mustJSON(t, envelope([]map[string]any{}, map[string]any{
			"from": "2024-05-21T00:00:00Z", "to": "2024-05-20T00:00:00Z"})), barclient.ErrMismatch},
		{"duplicate bar", mustJSON(t, envelope([]map[string]any{goodBar(t0), goodBar(t0)}, nil)), marketdata.ErrInvalidSeries},
		{"bars out of order", mustJSON(t, envelope([]map[string]any{goodBar(t0.Add(time.Hour)), goodBar(t0)}, nil)), marketdata.ErrInvalidSeries},
		{"availability not ascending", mustJSON(t, envelope([]map[string]any{goodBar(t0), {
			"time": t0.Add(time.Hour).Format(time.RFC3339), "available_at": t0.Add(time.Hour).Format(time.RFC3339), "volume": 1,
			"mid": ohlc("1.1", "1.2", "1.0", "1.15")}}, nil)), marketdata.ErrInvalidSeries},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := barclient.Decode(tc.src)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			assert.Empty(t, res.Bars, "no bars are exposed alongside an error")
		})
	}
}

// Prices are strings on the wire; a JSON number would pass through a float.
func TestDecode_RefusesNumericPrices(t *testing.T) {
	src := []byte(`{"source":"oanda","instrument":"EURUSD","interval":"h1",
"from":"2024-05-20T00:00:00Z","to":"2024-05-21T00:00:00Z",
"bars":[{"time":"2024-05-20T00:00:00Z","available_at":"2024-05-20T01:00:00Z","volume":1,
"mid":{"open":1.1,"high":1.2,"low":1.0,"close":1.15}}],"coverage":{"complete":true}}`)
	res, err := barclient.Decode(src)
	require.Error(t, err)
	assert.ErrorIs(t, err, marketdata.ErrInvalidBar)
	assert.Empty(t, res.Bars)
}

func TestDecode_ExposesFingerprintVersionAndRetrievedAt(t *testing.T) {
	day := time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)
	src := mustJSON(t, envelope([]map[string]any{tradeBar(day, ohlc("187.10", "188.00", "186.50", "187.90"))},
		map[string]any{"data": tradeData("v1"), "retrieved_at": "2026-12-01T10:00:00Z"}))
	res, err := barclient.Decode(src)
	require.NoError(t, err)
	assert.Equal(t, "sha256:54b6ee6b", res.Fingerprint)
	assert.Equal(t, "v1", res.Version)
	assert.True(t, res.RetrievedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)))
	assert.True(t, res.Complete)

	res, err = barclient.Decode(mustJSON(t, envelope([]map[string]any{goodBar(t0)}, map[string]any{"fingerprint": "sha256:top"})))
	require.NoError(t, err)
	assert.Equal(t, "sha256:top", res.ArchiveFingerprint)
	assert.Empty(t, res.Fingerprint, "the archive fingerprint is not the snapshot fingerprint")
	assert.Empty(t, res.Version, "an unversioned source is not claimed to be pinned")

	// Both present and different: two separate facts, neither an error nor merged.
	res, err = barclient.Decode(mustJSON(t, envelope([]map[string]any{tradeBar(day, ohlc("187.10", "188.00", "186.50", "187.90"))},
		map[string]any{"data": tradeData("v1"), "fingerprint": "sha256:top"})))
	require.NoError(t, err)
	assert.Equal(t, "sha256:54b6ee6b", res.Fingerprint)
	assert.Equal(t, "sha256:top", res.ArchiveFingerprint)
}

// qualifiedPage is a saved one-bar response whose coverage is coverage.
func qualifiedPage(coverage string) []byte {
	return []byte(`{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2024-01-09T00:00:00Z","to":"2024-01-09T01:00:00Z","bars":[],"coverage":` + coverage + `}`)
}

func TestDecodeUnverified_TheCoverageState(t *testing.T) {
	t.Run("reported", func(t *testing.T) {
		got, err := barclient.DecodeUnverified(qualifiedPage(`{"complete":true,"qualification":{"state":"qualified","known_hole_bars":3}}`))

		require.NoError(t, err)
		want := marketdata.Qualification{State: marketdata.CoverageQualified, KnownHoleBars: 3}
		assert.Equal(t, want, got.Qualification)
		assert.Equal(t, want, got.Pages[0].Qualification)
		assert.True(t, got.Complete)
	})
	t.Run("a server from before the state is unknown, whatever complete says", func(t *testing.T) {
		got, err := barclient.DecodeUnverified(qualifiedPage(`{"complete":true}`))

		require.NoError(t, err)
		assert.Equal(t, marketdata.CoverageUnknown, got.Qualification.State)
		assert.True(t, got.Complete)
	})
	t.Run("a state the client does not know is refused", func(t *testing.T) {
		_, err := barclient.DecodeUnverified(qualifiedPage(`{"qualification":{"state":"mostly"}}`))

		assert.ErrorIs(t, err, barclient.ErrMismatch)
	})
}

func TestDecode_RefusesContractAndAdjustedPricesThatDoNotFit(t *testing.T) {
	price := ohlc("5160", "5160", "5160", "5160")
	envelope := func(continuity any, contract string, adjusted any) []byte {
		env := map[string]any{"source": "databento", "instrument": "ES", "interval": "h1",
			"from": "2024-03-11T00:00:00Z", "to": "2024-03-12T00:00:00Z",
			"coverage": map[string]any{"from": "2024-03-11T00:00:00Z", "complete": true},
			"bars": []any{map[string]any{"time": "2024-03-11T00:00:00Z", "available_at": "2024-03-11T01:00:00Z", "volume": 1,
				"trade": price, "contract": contract, "adjusted": adjusted}}}
		if continuity != nil {
			env["continuity"] = continuity
		}
		b, err := json.Marshal(env)
		require.NoError(t, err)
		return b
	}
	good := forwardContinuity()
	want := ohlc("5100", "5100", "5100", "5100")

	got, err := barclient.Decode(envelope(good, "ESM2024", want))

	require.NoError(t, err)
	assert.Equal(t, []string{"ESM2024"}, got.Contracts)
	assert.Equal(t, "ES", got.Bars[0].Instrument)
	require.Len(t, got.Adjusted, 1)
	assert.Equal(t, "5100", got.Adjusted[0].Close.String())
	for name, body := range map[string][]byte{
		"wrong adjusted":   envelope(good, "ESM2024", price),
		"no adjusted":      envelope(good, "ESM2024", nil),
		"unknown contract": envelope(good, "ESU2024", want),
		"no continuity":    envelope(nil, "ESM2024", want),
		"offset with none": envelope(map[string]any{"root": "ES", "switch": "s", "adjustment": "none", "fingerprint": "f",
			"contracts": []any{map[string]any{"symbol": "ESM2024", "cumulative_offset": "60"}}}, "ESM2024", want),
		"empty continuity": envelope(map[string]any{"root": "ES"}, "ESM2024", want),
		"unreadable":       envelope("x", "ESM2024", want),
		"another root":     envelope(map[string]any{"root": "MES", "switch": "s", "adjustment": "none", "fingerprint": "f"}, "ESM2024", want),
	} {
		_, err := barclient.Decode(body)
		assert.Error(t, err, name)
	}
}

func TestClient_RefusesAContinuousResponseThatDoesNotFollowTheRequest(t *testing.T) {
	body := func(continuity string) string {
		return `{"source":"databento","instrument":"ES","interval":"h1","from":"2024-03-11T00:00:00Z","to":"2024-03-12T00:00:00Z","bars":[]` + continuity + `}`
	}
	said := `,"continuity":{"root":"ES","switch":"expiry-week-monday-v1","adjustment":"none","fingerprint":"sha256:x"}`
	from := time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		body string
		req  barclient.Request
		ok   bool
	}{
		"followed":         {body(said), barclient.Request{Adjustment: marketdata.AdjustNone}, true},
		"spelled loosely":  {body(said), barclient.Request{Adjustment: " NONE ", Switch: "Expiry-Week-Monday-v1"}, true},
		"defaults named":   {body(said), barclient.Request{}, true},
		"no continuity":    {body(""), barclient.Request{}, false},
		"other adjustment": {body(said), barclient.Request{Adjustment: marketdata.AdjustForwardAdditiveV1}, false},
		"other switch":     {body(said), barclient.Request{Switch: "volume-crossover-v1"}, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for name, asked := range map[string]string{"adjustment": string(c.req.Adjustment), "switch": string(c.req.Switch)} {
				assert.Equal(t, strings.ToLower(strings.TrimSpace(asked)), r.URL.Query().Get(name))
			}
			_, _ = io.WriteString(w, c.body)
		}))
		c.req.Instrument, c.req.Interval, c.req.From, c.req.To = "ES", "h1", from, from.Add(24*time.Hour)
		_, err := barclient.Client{BaseURL: srv.URL}.Bars(context.Background(), c.req)
		srv.Close()
		if c.ok {
			assert.NoError(t, err, name)
		} else {
			assert.ErrorIs(t, err, barclient.ErrMismatch, name)
		}
	}
}

func TestDecode_RefusesAContinuousRootWithoutItsContinuity(t *testing.T) {
	body := []byte(`{"source":"databento","instrument":"ES","interval":"h1","from":"2024-03-11T00:00:00Z","to":"2024-03-12T00:00:00Z",` +
		`"coverage":{"from":"2024-03-11T00:00:00Z","complete":true},"bars":[{"time":"2024-03-11T00:00:00Z","available_at":"2024-03-11T01:00:00Z",` +
		`"volume":1,"trade":{"open":"5160","high":"5160","low":"5160","close":"5160"}}]}`)
	for name, decode := range map[string]func([]byte) (barclient.Result, error){"Decode": barclient.Decode, "DecodeUnverified": barclient.DecodeUnverified} {
		_, err := decode(body)
		assert.ErrorIs(t, err, barclient.ErrMismatch, name)
	}
}

// forwardContinuity is a forward-adjusted continuity with the March 2024 roll.
func forwardContinuity() map[string]any {
	return map[string]any{"root": "ES", "switch": "expiry-week-monday-v1", "adjustment": "forward-additive-v1", "fingerprint": "sha256:x",
		"first_contract": "ESH2024",
		"contracts": []any{map[string]any{"symbol": "ESH2024", "cumulative_offset": "0"},
			map[string]any{"symbol": "ESM2024", "cumulative_offset": "60"}},
		"rolls": []any{map[string]any{"trade_date": "2024-03-11", "switch_at": "2024-03-10T22:00:00Z", "from": "ESH2024", "to": "ESM2024",
			"offset": map[string]any{"measured_at": "2024-03-08T21:00:00Z", "from_close": "5100", "to_close": "5160",
				"difference": "60", "available_at": "2024-03-08T22:00:00Z"}}}}
}

func TestDecode_RefusesASavedReplayItsRollTableContradicts(t *testing.T) {
	// saved is a response as of Monday 2024-03-11 01:00 with one bar.
	saved := func(asOf, contract, adjusted string, change func(c, roll, offset map[string]any)) []byte {
		c := forwardContinuity()
		roll := c["rolls"].([]any)[0].(map[string]any)
		change(c, roll, roll["offset"].(map[string]any))
		env := map[string]any{"source": "databento", "instrument": "ES", "interval": "h1",
			"from": "2024-03-11T00:00:00Z", "to": "2024-03-12T00:00:00Z", "continuity": c,
			"coverage": map[string]any{"from": "2024-03-11T00:00:00Z", "complete": true},
			"bars": []any{map[string]any{"time": "2024-03-11T00:00:00Z", "available_at": "2024-03-11T01:00:00Z", "volume": 1,
				"trade": ohlc("5160", "5160", "5160", "5160"), "contract": contract,
				"adjusted": ohlc(adjusted, adjusted, adjusted, adjusted)}}}
		if asOf != "" {
			env["as_of"] = asOf
		}
		b, err := json.Marshal(env)
		require.NoError(t, err)
		return b
	}
	const asOf = "2024-03-11T01:00:00Z"
	unchanged := func(c, roll, offset map[string]any) {}
	_, err := barclient.Decode(saved(asOf, "ESM2024", "5100", unchanged))
	require.NoError(t, err)
	cumulative := func(c map[string]any, v string) {
		c["contracts"].([]any)[1].(map[string]any)["cumulative_offset"] = v
	}

	for name, body := range map[string][]byte{
		"offset after as_of": saved(asOf, "ESM2024", "5100", func(_, _, o map[string]any) { o["available_at"] = "2024-03-12T22:00:00Z" }),
		"offset after the switch, no as_of": saved("", "ESM2024", "5100", func(_, _, o map[string]any) {
			o["available_at"] = "2024-03-12T22:00:00Z"
		}),
		"offset before as_of only":    saved("2024-03-08T21:30:00Z", "ESM2024", "5100", unchanged),
		"cumulative ignores the roll": saved(asOf, "ESM2024", "5160", func(c, _, _ map[string]any) { cumulative(c, "0") }),
		"cumulative is not the sum":   saved(asOf, "ESM2024", "5140", func(c, _, _ map[string]any) { cumulative(c, "20") }),
		"difference is not the closes": saved(asOf, "ESM2024", "5140", func(c, _, o map[string]any) {
			o["difference"] = "20"
			cumulative(c, "20")
		}),
		"no offset for a used contract":     saved(asOf, "ESM2024", "5100", func(_, r, _ map[string]any) { delete(r, "offset") }),
		"no roll to the contract":           saved(asOf, "ESM2024", "5100", func(c, _, _ map[string]any) { c["rolls"] = []any{} }),
		"another first contract":            saved(asOf, "ESM2024", "5100", func(c, _, _ map[string]any) { c["first_contract"] = "ESZ2023" }),
		"the old contract after the switch": saved(asOf, "ESH2024", "5160", unchanged),
		"an unknown adjustment":             saved(asOf, "ESM2024", "5100", func(c, _, _ map[string]any) { c["adjustment"] = "back" }),
		"an offset with none": saved(asOf, "ESM2024", "5160", func(c, _, _ map[string]any) {
			c["adjustment"] = "none"
			cumulative(c, "0")
		}),
		"a broken chain": saved(asOf, "ESM2024", "5100", func(c, _, _ map[string]any) {
			c["rolls"] = append(c["rolls"].([]any), map[string]any{"switch_at": "2024-06-16T22:00:00Z", "from": "ESH2024", "to": "ESU2024"})
		}),
	} {
		_, err := barclient.Decode(body)
		assert.ErrorIs(t, err, barclient.ErrMismatch, name)
		_, err = barclient.DecodeUnverified(body)
		assert.ErrorIs(t, err, barclient.ErrMismatch, name)
	}
}

// A contract two rolls along carries the sum of both offsets.
func TestDecode_SumsTheOffsetsAlongTheRolls(t *testing.T) {
	saved := func(cumulative, adjusted string) []byte {
		c := forwardContinuity()
		c["contracts"] = append(c["contracts"].([]any), map[string]any{"symbol": "ESU2024", "cumulative_offset": cumulative})
		c["rolls"] = append(c["rolls"].([]any), map[string]any{"trade_date": "2024-06-17", "switch_at": "2024-06-16T22:00:00Z",
			"from": "ESM2024", "to": "ESU2024", "offset": map[string]any{"measured_at": "2024-06-14T20:00:00Z", "from_close": "5200",
				"to_close": "5250", "difference": "50", "available_at": "2024-06-14T21:00:00Z"}})
		b, err := json.Marshal(map[string]any{"source": "databento", "instrument": "ES", "interval": "h1",
			"from": "2024-06-17T00:00:00Z", "to": "2024-06-18T00:00:00Z", "continuity": c,
			"coverage": map[string]any{"from": "2024-06-17T00:00:00Z", "complete": true},
			"bars": []any{map[string]any{"time": "2024-06-17T00:00:00Z", "available_at": "2024-06-17T01:00:00Z", "volume": 1,
				"trade": ohlc("5260", "5260", "5260", "5260"), "contract": "ESU2024", "adjusted": ohlc(adjusted, adjusted, adjusted, adjusted)}}})
		require.NoError(t, err)
		return b
	}

	got, err := barclient.Decode(saved("110", "5150"))
	require.NoError(t, err)
	assert.Equal(t, "5150", got.Adjusted[0].Close.String())
	_, err = barclient.Decode(saved("50", "5210"))
	assert.ErrorIs(t, err, barclient.ErrMismatch, "only the last offset")
}
