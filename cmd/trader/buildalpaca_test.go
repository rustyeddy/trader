package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

func TestDataBuildAlpaca_Refusals(t *testing.T) {
	root := storetest.Root(t)
	base := []string{"data", "build", "--data-root", root, "--source", "alpaca"}
	for want, args := range map[string][]string{
		"exactly one --instrument":                 {},
		"--from does not apply to --source alpaca": {"--instrument", "SPY", "--from", "2024-01-01"},
		"--input does not apply":                   {"--instrument", "SPY", "--input", "x"},
		"has only d1":                              {"--instrument", "SPY", "--interval", "h1"},
		"supports only SPY d1":                     {"--instrument", "QQQ"},
		"no raw files":                             {"--instrument", "SPY"},
	} {
		t.Run(want, func(t *testing.T) {
			_, _, err := runData(t, nil, append(base, args...)...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
		})
	}
}

// TestDataBuildAlpaca_ARefusedSnapshotPublishesNothing: a refresh that lost a
// session fails, says the series on disk is unchanged, and it is.
func TestDataBuildAlpaca_ARefusedSnapshotPublishesNothing(t *testing.T) {
	root := storetest.Root(t)
	requests := 0
	now := time.Date(2024, 11, 30, 2, 0, 0, 0, time.UTC)
	srv := alpacaServer(t, "600", &requests)
	_, _, err := runApp(t, alpacaApp(now), "data", "download", "--data-root", root, "--source", "alpaca", "--instrument", "SPY", "--base-url", srv.URL)
	require.NoError(t, err)
	_, _, err = runApp(t, alpacaApp(now), "data", "build", "--data-root", root, "--source", "alpaca", "--instrument", "SPY")
	require.NoError(t, err)
	published, err := store.Read("alpaca/canonical/SPY/2024/11/SPY-2024-11-d1.csv")
	require.NoError(t, err)
	raw := "alpaca/raw/SPY/2024/11/SPY-2024-11-d1-sip-split-dividend.csv"
	text, err := store.Read(raw)
	require.NoError(t, err)
	lost := []byte{}
	for i, line := range splitLines(text) {
		if i != 3 { // drop 2024-11-26
			lost = append(lost, line...)
		}
	}
	require.NoError(t, store.Write(context.Background(), raw, lost))

	out, _, err := runApp(t, alpacaApp(now), "data", "build", "--data-root", root, "--source", "alpaca", "--instrument", "SPY")

	assert.ErrorContains(t, err, "lacks 1 bars")
	assert.Contains(t, out, "SPY: nothing published; the series on disk is unchanged\n")
	after, err := store.Read("alpaca/canonical/SPY/2024/11/SPY-2024-11-d1.csv")
	require.NoError(t, err)
	assert.Equal(t, published, after)
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i+1])
			start = i + 1
		}
	}
	return out
}
