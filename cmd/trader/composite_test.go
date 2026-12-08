package main

import (
	"context"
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

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

// The composed SPY series' fixtures use its reviewed rule (ADR-100): Stooq
// before 2022-07-05, Alpaca from it. Stooq runs from 2022-05-02 and Alpaca from
// 2022-06-01, to 2022-08-31; Alpaca's closes are twice Stooq's.

// sessions2022 are the US equity sessions from 2022-05-02 to 2022-08-31.
func sessions2022() []time.Time {
	holidays := map[string]bool{"2022-05-30": true, "2022-06-20": true, "2022-07-04": true}
	var out []time.Time
	for d := utc(2022, 5, 2, 0); d.Before(utc(2022, 9, 1, 0)); d = d.AddDate(0, 0, 1) {
		if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday && !holidays[d.Format(time.DateOnly)] {
			out = append(out, d)
		}
	}
	return out
}

// close2022 is Stooq's close on the i-th session, 298 to 302 in halves.
func close2022(i int) float64 { return 300 + float64((i*7)%9-4)/2 }

// buildStooq2022 writes and builds the Stooq half under root.
func buildStooq2022(t *testing.T, root string) {
	t.Helper()
	text := "<TICKER>,<PER>,<DATE>,<TIME>,<OPEN>,<HIGH>,<LOW>,<CLOSE>,<VOL>,<OPENINT>\r\n"
	for i, d := range sessions2022() {
		c := fmt.Sprintf("%.1f", close2022(i))
		text += fmt.Sprintf("SPY.US,D,%s,000000,%s,%s,%s,%s,1000,0\r\n", d.Format("20060102"), c, c, c, c)
	}
	require.NoError(t, store.Write(context.Background(), "stooq/raw/spy.us.txt", []byte(text)))
	_, _, err := runApp(t, testApp(nil), "data", "build", "--data-root", root, "--source", "stooq", "--instrument", "SPY",
		"--input", "stooq/raw/spy.us.txt", "--snapshot-as-of", "2022-09-01")
	require.NoError(t, err)
}

// alpaca2022Server serves Alpaca's SIP bars from 2022-06-01 to 2022-08-31,
// stamped at midnight New York (EDT), each closing at twice Stooq's close.
func alpaca2022Server(t *testing.T) *httptest.Server {
	t.Helper()
	var bars []string
	for i, d := range sessions2022() {
		if d.Before(utc(2022, 6, 1, 0)) {
			continue
		}
		bars = append(bars, fmt.Sprintf(`{"t":"%sT04:00:00Z","o":600,"h":605,"l":595,"c":%.2f,"v":40000000,"n":500000,"vw":601.5}`,
			d.Format(time.DateOnly), 2*close2022(i)))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("APCA-API-KEY-ID") != "key-id-123" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, `{"bars":[%s],"next_page_token":null,"symbol":"SPY"}`, strings.Join(bars, ","))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDataComposite_RefreshBuildStatusAndRebuild is the composed series through
// the commands: one download refreshes it and reports its freshness; status
// names its composition; a build of the same inputs publishes nothing; a rebuild
// from its snapshot is accepted.
func TestDataComposite_RefreshBuildStatusAndRebuild(t *testing.T) {
	root := storetest.Root(t)
	buildStooq2022(t, root)
	now := time.Date(2022, 9, 1, 10, 0, 0, 0, time.UTC) // Thursday 06:00 New York

	out, logs, err := runApp(t, alpacaApp(now), "data", "download", "--data-root", root, "--source", "composite",
		"--instrument", "SPY", "--base-url", alpaca2022Server(t).URL)

	require.NoError(t, err)
	assert.Contains(t, out, "alpaca SPY d1: raw months 3; bars 64, 2022-06-01 to 2022-08-31\n")
	assert.Regexp(t, `composite SPY d1: composed: stooq sha256:[0-9a-f]{64} \(version \S+\) before 2022-07-05, alpaca sip sha256:[0-9a-f]{64} \(version \S+\) from it; stooq prices x 2 \(before-ohlc-times-close-ratio-at-cutover-v1\)\n`, out)
	assert.Contains(t, out, "composite SPY d1: inputs: stooq bars 43 before 2022-07-05, alpaca bars 42 from it\n")
	assert.Contains(t, out, "composite SPY d1: overlap 2022-06-01 to 2022-08-31, 64 sessions; tolerance 0.0001, level window 20 sessions; first verified session 2022-06-30\n")
	assert.Contains(t, out, "composite SPY d1: discrepancies before the cutover, which stooq supplies: 0\n")
	assert.Contains(t, out, "composite SPY d1: discrepancies after the cutover, on the reviewed list: 0\n")
	assert.Regexp(t, `composite SPY d1: version \d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}\n`, out)
	assert.Contains(t, out, "composite SPY d1: current, last bar 2022-08-31, latest expected 2022-08-31\n")
	for _, text := range []string{out, logs} {
		assert.NotContains(t, text, "key-id-123")
		assert.NotContains(t, text, "secret-456")
	}

	out, _, err = runApp(t, testApp(nil), "data", "status", "--data-root", root, "--source", "composite", "--instrument", "SPY",
		"--from", "2022-05-01", "--to", "2022-09-01")
	require.NoError(t, err)
	assert.Regexp(t, `^SPY: data: trade prices in USD, adjustment total-return \(observed\), calendar us-equity-calendar-v3; snapshot (sha256:[0-9a-f]{64}) as of 2022-09-01, version \S+; composed: stooq sha256:`, out)
	assert.Contains(t, out, "SPY: 85 bars\n")
	snapshot := regexp.MustCompile(`snapshot (sha256:[0-9a-f]{64})`).FindStringSubmatch(out)[1]

	out, _, err = runApp(t, testApp(nil), "data", "build", "--data-root", root, "--source", "composite", "--instrument", "SPY")
	require.NoError(t, err)
	assert.Contains(t, out, "composite SPY d1: snapshot "+snapshot+" as of 2022-09-01, archived at "+filepath.Join(root, "composite/snapshots/SPY"))
	assert.Regexp(t, `composite SPY d1: version \S+, unchanged\n`, out)

	_, _, err = runApp(t, testApp(nil), "data", "rebuild", "--data-root", root, "--source", "composite", "--instrument", "SPY", "--snapshot", snapshot)
	require.NoError(t, err)
}

func TestDataComposite_Refusals(t *testing.T) {
	root := storetest.Root(t)
	for want, args := range map[string][]string{
		"--from does not apply to --source composite":       {"data", "build", "--source", "composite", "--instrument", "SPY", "--from", "2024-01-01"},
		"--input does not apply to --source composite":      {"data", "build", "--source", "composite", "--instrument", "SPY", "--input", "x"},
		"--source composite needs exactly one --instrument": {"data", "build", "--source", "composite", "--instrument", "SPY,QQQ"},
		`--source composite has only d1, not "h1"`:          {"data", "build", "--source", "composite", "--instrument", "SPY", "--interval", "h1"},
		"--to does not apply to --source composite":         {"data", "download", "--source", "composite", "--instrument", "SPY", "--to", "2024-01-01"},
		"the series cannot be composed":                     {"data", "build", "--source", "composite", "--instrument", "SPY"},
	} {
		t.Run(want, func(t *testing.T) {
			_, _, err := runApp(t, alpacaApp(utc(2024, 1, 1, 0)), append(args, "--data-root", root)...)
			assert.ErrorContains(t, err, want)
		})
	}
	_, _, err := runApp(t, testApp(nil), "data", "download", "--data-root", root, "--source", "composite", "--instrument", "SPY")
	assert.ErrorContains(t, err, envAlpacaKeyID+" and "+envAlpacaSecretKey+" must be set")
}
