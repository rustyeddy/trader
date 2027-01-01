package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
)

var alpacaEnv = map[string]string{envAlpacaKeyID: "key-id-123", envAlpacaSecretKey: "secret-456"}

// alpacaServer serves SPY's daily bars for the last sessions of November 2024,
// with close as every close, and counts the requests.
func alpacaServer(t *testing.T, close string, requests *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		if r.Header.Get("APCA-API-KEY-ID") != "key-id-123" || r.URL.Query().Get("feed") != "sip" || r.URL.Query().Get("adjustment") != "split,dividend" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var bars []string
		for _, d := range []string{"2024-11-25", "2024-11-26", "2024-11-27", "2024-11-29"} {
			bars = append(bars, fmt.Sprintf(`{"t":"%sT05:00:00Z","o":600,"h":605,"l":595,"c":%s,"v":40000000,"n":500000,"vw":601.5}`, d, close))
		}
		_, _ = fmt.Fprintf(w, `{"bars":[%s],"next_page_token":null,"symbol":"SPY"}`, strings.Join(bars, ","))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// alpacaApp is the command with the Alpaca keys and its clock at now.
func alpacaApp(now time.Time) *app {
	a := testApp(alpacaEnv)
	a.now = func() time.Time { return now }
	return a
}

// TestDataAlpaca_DownloadBuildAndSummary is the whole refresh at a fixture
// server: download, build, and the series shows as current; nothing prints a key.
func TestDataAlpaca_DownloadBuildAndSummary(t *testing.T) {
	root := storetest.Root(t)
	requests := 0
	srv := alpacaServer(t, "600", &requests)
	now := time.Date(2024, 11, 30, 10, 0, 0, 0, time.UTC) // Saturday 05:00 New York

	out, logs, err := runApp(t, alpacaApp(now), "data", "download", "--data-root", root, "--source", "alpaca", "--instrument", "spy", "--base-url", srv.URL)

	require.NoError(t, err)
	assert.Equal(t, 1, requests)
	assert.Contains(t, out, filepath.Join(root, "alpaca/raw/SPY/2024/11/SPY-2024-11-d1-sip-split-dividend.csv")+": added, bars 4\n")
	assert.Contains(t, out, "alpaca SPY d1: feed sip, adjustment split,dividend; retrieved 2024-11-30T10:00:00Z, bars stamped through 2024-11-29T05:45:00Z\n")
	assert.Contains(t, out, "total: months 1 (added 1, changed 0, same 0); bars 4, 2024-11-25 to 2024-11-29\n")
	for _, text := range []string{out, logs} {
		assert.NotContains(t, text, "key-id-123")
		assert.NotContains(t, text, "secret-456")
	}

	out, _, err = runApp(t, alpacaApp(now), "data", "build", "--data-root", root, "--source", "alpaca", "--instrument", "SPY")
	require.NoError(t, err)
	assert.Regexp(t, regexp.QuoteMeta(filepath.Join(root, "alpaca/versions/SPY/d1"))+`/[^/]+/2024/11/SPY-2024-11-d1\.csv: built, good 4, bad 0\n`, out)
	assert.Regexp(t, `\nversion \d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}\n`, out)
	assert.Contains(t, out, "as of 2024-11-30, archived at "+filepath.Join(root, "alpaca/snapshots/SPY"))
	assert.Contains(t, out, "data: feed sip, adjustment split,dividend (total-return, documented), available at 04:15 New York the next day (us-equity-overnight-v1)\n")
	assert.Contains(t, out, "total: built 1, unchanged 0, replaced 0; good bars 4\n")

	status := []string{"data", "status", "--data-root", root, "--source", "alpaca", "--instrument", "SPY", "--from", "2024-11-25", "--to", "2024-12-01"}
	out, _, err = runApp(t, alpacaApp(now), status...)
	require.NoError(t, err)
	assert.Regexp(t, `^SPY: data: trade prices in USD, adjustment total-return \(documented\), calendar us-equity-calendar-v3, feed sip; snapshot sha256:[0-9a-f]{64} as of 2024-11-30, version \S+\n`, out)
	assert.Contains(t, out, "SPY: 4 bars\n")
	out, _, err = runApp(t, alpacaApp(now), append(status, "--format", "json")...)
	require.NoError(t, err)
	assert.Contains(t, out, `"feed": "sip"`)
	assert.Contains(t, out, `"availability_policy": "us-equity-overnight-v1"`)
	out, _, err = runApp(t, alpacaApp(now), "data", "audit", "--data-root", root, "--source", "alpaca", "--instrument", "SPY", "--from", "2024-11-25", "--to", "2024-12-01")
	require.NoError(t, err)
	assert.Contains(t, out, ", feed sip;")
	assert.Contains(t, out, "note: no raw cross-check: the alpaca series is built from one snapshot")

	out, _, err = runApp(t, alpacaApp(now), "data", "summary", "--data-root", root)
	require.NoError(t, err)
	assert.Regexp(t, `alpaca\s+d1\s+1\s+1\s+0\s+0\s+0\s+0`, out, "one instrument, current")
}

// TestDataAlpaca_ARevisedDownloadReplacesTheSeriesAndKeepsTheOld: a dividend
// revised every close; the build replaces the series whole and says where the
// old one is kept.
func TestDataAlpaca_ARevisedDownloadReplacesTheSeriesAndKeepsTheOld(t *testing.T) {
	root := storetest.Root(t)
	requests := 0
	now := time.Date(2024, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, close := range []string{"600", "598.5"} {
		srv := alpacaServer(t, close, &requests)
		_, _, err := runApp(t, alpacaApp(now), "data", "download", "--data-root", root, "--source", "alpaca", "--instrument", "SPY", "--base-url", srv.URL)
		require.NoError(t, err)
		out, _, err := runApp(t, alpacaApp(now), "data", "build", "--data-root", root, "--source", "alpaca", "--instrument", "SPY")
		require.NoError(t, err)
		if close == "598.5" {
			assert.Contains(t, out, ": replaced, good 4, bad 0\n")
			assert.Regexp(t, `\nversion \S+, replacing \S+, which is kept\n`, out)
		}
		now = now.Add(time.Hour)
	}
}

func TestDataDownloadAlpaca_Refusals(t *testing.T) {
	root := storetest.Root(t)
	requests := 0
	srv := alpacaServer(t, "600", &requests)
	base := []string{"data", "download", "--data-root", root, "--source", "alpaca", "--base-url", srv.URL}
	for want, tc := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"exactly one --instrument":                            {alpacaEnv, base},
		"--from does not apply":                               {alpacaEnv, append(base, "--instrument", "SPY", "--from", "2024-01-01")},
		"--interval does not apply":                           {alpacaEnv, append(base, "--instrument", "SPY", "--interval", "d1")},
		"TRADER_ALPACA_KEY_ID and":                            {map[string]string{envAlpacaKeyID: "k"}, append(base, "--instrument", "SPY")},
		"alpaca supports only EFA, GLD":                       {alpacaEnv, append(base, "--instrument", "DIA")},
		"is not oanda, stooq, alpaca, databento or composite": {alpacaEnv, []string{"data", "download", "--source", "bogus"}},
	} {
		t.Run(want, func(t *testing.T) {
			_, _, err := runData(t, tc.env, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
		})
	}
	assert.Zero(t, requests, "refused before any request")
}

func TestDataDownloadAlpaca_ARefusedRequestFailsAndWritesNothing(t *testing.T) {
	root := storetest.Root(t)
	requests := 0
	srv := alpacaServer(t, "600", &requests)
	env := map[string]string{envAlpacaKeyID: "wrong", envAlpacaSecretKey: "secret-456"}

	_, _, err := runData(t, env, "data", "download", "--data-root", root, "--source", "alpaca", "--instrument", "SPY", "--base-url", srv.URL)

	assert.ErrorContains(t, err, "http 403")
	assert.NotContains(t, err.Error(), "secret-456")
	assert.NoDirExists(t, filepath.Join(root, "alpaca"))
}
