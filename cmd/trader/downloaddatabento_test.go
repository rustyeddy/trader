package main

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

const databentoTestKey = "db-secret-789"

// databentoServer quotes 0.25 for every request and serves ESH2024's definition,
// one hourly bar and no status messages.
func databentoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, _, _ := r.BasicAuth(); key != databentoTestKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v0/metadata.get_cost" {
			_, _ = io.WriteString(w, "0.25")
			return
		}
		switch r.PostFormValue("schema") {
		case "definition":
			_, _ = io.WriteString(w, "raw_symbol,min_price_increment,unit_of_measure_qty,currency,expiration,symbol\n"+
				"ESH4,0.250000000,50.000000000,USD,2024-03-15T13:30:00.000000000Z,ESH4\n")
		case "ohlcv-1h":
			_, _ = io.WriteString(w, "ts_event,open,high,low,close,volume,symbol\n"+
				"2023-11-30T23:00:00.000000000Z,4580,4585,4579,4584,10,ESH4\n")
		default:
			_, _ = io.WriteString(w, "ts_event,action,reason,trading_event,symbol\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func databentoApp() *app {
	a := testApp(map[string]string{envDatabentoAPIKey: databentoTestKey})
	a.now = func() time.Time { return time.Date(2024, 4, 1, 12, 0, 0, 0, time.UTC) }
	return a
}

func assertNoDatabentoKey(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		assert.NotContains(t, text, databentoTestKey)
		assert.NotContains(t, text, base64.StdEncoding.EncodeToString([]byte(databentoTestKey+":")))
	}
}

func TestDataDatabento_QuoteAndDownload(t *testing.T) {
	root := storetest.Root(t)
	srv := databentoServer(t)
	args := []string{"data", "download", "--data-root", root, "--source", "databento", "--instrument", "esh2024", "--base-url", srv.URL}
	const bars = "databento ESH2024 ohlcv-1h 2023-11-30T22:00:00Z to 2024-03-16T00:00:00Z: quote USD 0.25\n"

	out, logs, err := runApp(t, databentoApp(), append(args, "--quote-only")...)

	require.NoError(t, err)
	assert.Contains(t, out, bars)
	assert.Contains(t, out, "databento ESH2024: total to buy USD 0.5\n")
	assert.NotContains(t, out, "response sha256")
	files, err := store.List("")
	require.NoError(t, err)
	assert.Empty(t, files)
	assertNoDatabentoKey(t, out, logs)

	out, logs, err = runApp(t, databentoApp(), append(args, "--max-cost", "0.4")...)
	require.ErrorContains(t, err, "total USD 0.5, maximum USD 0.4")
	assertNoDatabentoKey(t, out, logs, err.Error())

	out, logs, err = runApp(t, databentoApp(), append(args, "--max-cost", "1.00")...)

	require.NoError(t, err)
	raw := filepath.Join(root, "databento/raw/ESH2024/2023/11/ESH2024-2023-11-h1.csv")
	assert.Contains(t, out, bars)
	assert.Regexp(t, `(?s)total to buy USD 0\.5\n.*ohlcv-1h .*: response sha256 [0-9a-f]{64}\n`, out)
	assert.Contains(t, out, raw+": added, rows 1\n")
	assertNoDatabentoKey(t, out, logs)

	out, logs, err = runApp(t, databentoApp(), append(args, "--max-cost", "1", "--force")...)
	require.NoError(t, err)
	assert.Contains(t, out, raw+": same, rows 1\n")
	assertNoDatabentoKey(t, out, logs)

	out, logs, err = runApp(t, databentoApp(), append(args, "--from", "2024-01-02", "--to", "2024-01-05", "--max-cost", "1")...)
	require.NoError(t, err)
	assert.Contains(t, out, "-h1-status-20240102-20240105.csv: added, rows 0\n")
	assertNoDatabentoKey(t, out, logs)

	files, err = store.List("")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		data, err := store.Read(f)
		require.NoError(t, err)
		assertNoDatabentoKey(t, string(data))
	}
	_, _, err = runApp(t, databentoApp(), "data", "status", "--config", writeConfig(t, ""), "--data-root", root,
		"--instrument", "EURUSD", "--interval", "h1", "--from", "2024-01-01", "--to", "2024-02-01", "--allow-missing")
	assert.NoError(t, err, "data status still works on the root")
}

func TestDataDatabento_ReportsTheBadRowsKept(t *testing.T) {
	root := storetest.Root(t)
	inner := databentoServer(t).Config.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/metadata.get_cost" && r.PostFormValue("schema") == "ohlcv-1h" {
			const row = "2023-11-30T23:00:00.000000000Z,4580,4585,4579,4584,10,ESH4\n"
			_, _ = io.WriteString(w, "ts_event,open,high,low,close,volume,symbol\n"+row+row)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	out, _, err := runApp(t, databentoApp(), "data", "download", "--data-root", root, "--source", "databento",
		"--instrument", "ESH2024", "--max-cost", "1", "--base-url", srv.URL)

	require.NoError(t, err)
	raw := filepath.Join(root, "databento/raw/ESH2024/2023/11/ESH2024-2023-11-h1.csv")
	assert.Contains(t, out, raw+": added, rows 2, bad rows kept 1\n")
}

// The output is two quotes, the total, then a line for each step of each purchase.
func TestDataDatabento_NothingMoreIsBoughtOnceTheOutputFails(t *testing.T) {
	for okWrites, bought := range map[int]int{0: 0, 1: 0, 2: 0, 3: 1} {
		root := storetest.Root(t)
		inner := databentoServer(t).Config.Handler
		billed := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v0/timeseries.get_range" {
				billed++
			}
			inner.ServeHTTP(w, r)
		}))
		defer srv.Close()
		a := databentoApp()
		a.cmd.SetOut(&failingWriter{n: okWrites})
		a.cmd.SetErr(io.Discard)
		a.cmd.SetArgs([]string{"--log-output", filepath.Join(t.TempDir(), "run.log"), "data", "download", "--data-root", root,
			"--source", "databento", "--instrument", "ESH2024", "--base-url", srv.URL, "--max-cost", "1"})
		prev := slogDefault()

		err := a.execute()

		restoreSlog(prev)
		assert.ErrorContains(t, err, "write summary", "after %d writes", okWrites)
		assert.Equal(t, bought, billed, "after %d writes", okWrites)
	}
}

func TestDataDatabento_ARefusedKeyIsNotPrinted(t *testing.T) {
	root := storetest.Root(t)
	a := testApp(map[string]string{envDatabentoAPIKey: "another-key-000"})

	out, logs, err := runApp(t, a, "data", "download", "--data-root", root, "--source", "databento", "--instrument", "ESH2024",
		"--quote-only", "--base-url", databentoServer(t).URL)

	require.ErrorContains(t, err, "unauthorized")
	for _, text := range []string{out, logs, err.Error()} {
		assert.NotContains(t, text, "another-key-000")
	}
}

func TestDataDatabento_Refusals(t *testing.T) {
	root := storetest.Root(t)
	base := []string{"data", "download", "--data-root", root, "--source", "databento"}
	es := []string{"--instrument", "ESH2024"}
	with := func(extra ...string) []string { return append(append([]string{}, es...), extra...) }
	for _, tc := range []struct {
		want  string
		extra []string
	}{
		{"--interval does not apply to --source databento", with("--interval", "h1")},
		{"needs exactly one --instrument", []string{"--instrument", "ESH2024,ESM2024"}},
		{"a futures contract such as ESH2024", nil},
		{"not a futures contract", []string{"--instrument", "ESH4", "--quote-only"}},
		{"--from and --to must be given together", with("--from", "2024-01-01")},
		{`--from: "2024-01-01T00:00:00Z" is not YYYY-MM-DD`, with("--from", "2024-01-01T00:00:00Z", "--to", "2024-01-02")},
		{`--to: "x" is not YYYY-MM-DD`, with("--from", "2024-01-01", "--to", "x")},
		{"is not a number of US dollars", with("--max-cost", "$5")},
		{"is not a number of US dollars", with("--max-cost", " 2.50 ")},
		{`--from: " 2024-01-01" is not YYYY-MM-DD`, with("--from", " 2024-01-01", "--to", "2024-01-02")},
		{`--to: "2024-01-02 " is not YYYY-MM-DD`, with("--from", "2024-01-01", "--to", "2024-01-02 ")},
		{"--from: 0001-01-01 is not a date with data", with("--from", "0001-01-01", "--to", "0001-01-01")},
		{"--to: 0001-01-01 is not a date with data", with("--from", "2024-01-01", "--to", "0001-01-01")},
	} {
		_, _, err := runApp(t, databentoApp(), append(append([]string{}, base...), tc.extra...)...)

		assert.ErrorContains(t, err, tc.want, tc.extra)
	}
	_, _, err := runApp(t, testApp(nil), append(append([]string{}, base...), with("--quote-only")...)...)
	assert.ErrorContains(t, err, envDatabentoAPIKey+" is not set")

	for _, source := range []string{"oanda", "stooq", "alpaca", "composite"} {
		for _, flag := range [][]string{{"--quote-only"}, {"--max-cost", "1"}, {"--force"}} {
			_, _, err := runApp(t, testApp(nil), append([]string{"data", "download", "--data-root", root, "--source", source}, flag...)...)

			assert.ErrorContains(t, err, flag[0]+" applies only to --source databento", source)
		}
	}
	_, _, err = runApp(t, testApp(nil), "data", "download", "--source", "dukascopy")
	assert.ErrorContains(t, err, "is not oanda, stooq, alpaca, databento or composite")
	files, err := store.List("")
	require.NoError(t, err)
	assert.Empty(t, files)
}
