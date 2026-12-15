package barclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata/barclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func incompleteCoverage() map[string]any {
	return map[string]any{"complete": false, "gaps": []any{map[string]any{"kind": "unexplained"}}}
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
