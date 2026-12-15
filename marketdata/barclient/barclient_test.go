package barclient_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RED tests for #828: the public transport client for Trader's market-data REST
// API (docs/rest-api.md). Everything runs against httptest or saved bytes: no live
// network and no credentials.

const modulePath = "github.com/rustyeddy/trader"

var t0 = time.Date(2024, 5, 20, 0, 0, 0, 0, time.UTC)

// TestImports_TransportOnly: the client is a public transport. It may import the
// public models (marketdata, num) and the standard library, and never the
// application service, the REST server, the store, a provider or the engine.
func TestImports_TransportOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
				continue // standard library
			}
			assert.Contains(t, []string{modulePath + "/marketdata", modulePath + "/num"}, path,
				"%s imports %s: barclient may import only marketdata, num and the standard library", name, path)
		}
	}
	assert.Positive(t, checked, "barclient has production code")
}

// ohlc is the wire form of one price series.
func ohlc(o, h, l, c string) map[string]string {
	return map[string]string{"open": o, "high": h, "low": l, "close": c}
}

// midBar is an hourly mid-only bar opening at t, available an hour later.
func midBar(t time.Time, px map[string]string) map[string]any {
	return map[string]any{
		"time":         t.Format(time.RFC3339),
		"available_at": t.Add(time.Hour).Format(time.RFC3339),
		"volume":       100,
		"mid":          px,
	}
}

func goodBar(t time.Time) map[string]any {
	return midBar(t, ohlc("1.087265", "1.087725", "1.086905", "1.08752"))
}

// envelope is one page of the documented response. extra overrides or adds
// top-level fields.
func envelope(bars []map[string]any, extra map[string]any) map[string]any {
	env := map[string]any{
		"source":     "oanda",
		"instrument": "EURUSD",
		"interval":   "h1",
		"from":       "2024-05-20T00:00:00Z",
		"to":         "2024-05-21T00:00:00Z",
		"bars":       bars,
		"coverage": map[string]any{
			"from":     "2024-05-20T00:00:00Z", // a first page: the window its coverage describes starts at from
			"complete": true,
			"summary":  map[string]any{"months": 1, "loaded": 1, "bad": 0, "missing": 0, "stale": 0},
			"months":   []any{},
			"gaps":     []any{},
		},
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func incompleteCoverage() map[string]any {
	return map[string]any{"complete": false, "gaps": []any{map[string]any{"kind": "unexplained"}}}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// tradeData is the documented trade-series description; version distinguishes
// publications.
func tradeData(version string) map[string]any {
	return map[string]any{
		"price_basis": "trade", "currency": "USD", "volume_unit": "shares",
		"adjustment": "total-return", "adjustment_evidence": "observed",
		"availability_policy": "us-equity-close-v2", "calendar": "us-equity-calendar-v3",
		"snapshot_fingerprint": "sha256:54b6ee6b", "snapshot_as_of": "2026-09-10",
		"version": version,
	}
}

func tradeBar(day time.Time, px map[string]string) map[string]any {
	open := day.Add(14*time.Hour + 30*time.Minute)
	return map[string]any{
		"time":         open.Format(time.RFC3339),
		"available_at": open.Add(6*time.Hour + 30*time.Minute).Format(time.RFC3339),
		"volume":       1234567,
		"trade":        px,
	}
}
