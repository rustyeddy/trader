package barclient_test

import (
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

	assert.JSONEq(t, `{"complete":true,"summary":{"months":1,"loaded":1,"bad":0,"missing":0,"stale":0},"months":[],"gaps":[]}`,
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
