package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

// TestDataRebuild_RepublishesAStooqSeriesAnUpgradeMadeStale builds a Stooq
// series, makes its months stale as a calendar upgrade would, and rebuilds it
// from its archived input: a new version, the previous one kept, and status
// loads it again.
func TestDataRebuild_RepublishesAStooqSeriesAnUpgradeMadeStale(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	buildSPY(t, root, spyAroundEaster)
	files, err := store.List("stooq/versions")
	require.NoError(t, err)
	fingerprint := ""
	for _, f := range files {
		if !strings.HasSuffix(f, ".csv") {
			continue
		}
		data, err := store.Read(f)
		require.NoError(t, err)
		require.NoError(t, store.Write(ctx, f, bytes.ReplaceAll(data, []byte("us-equity-calendar-v3"), []byte("us-equity-calendar-v2"))))
	}
	snaps, err := store.List("stooq/snapshots/SPY")
	require.NoError(t, err)
	for _, s := range snaps {
		if name, ok := strings.CutSuffix(s, ".raw"); ok {
			fingerprint = "sha256:" + name[strings.LastIndexByte(name, '/')+1:]
		}
	}
	_, _, err = runData(t, nil, spyStatusArgs(t, root, "status", "2024-05-01")...)
	require.Error(t, err, "stale after the upgrade")

	out, _, err := runData(t, nil, "data", "rebuild", "--data-root", root, "--source", "stooq", "--instrument", "spy", "--snapshot", fingerprint)

	require.NoError(t, err)
	assert.Contains(t, out, "snapshot: "+fingerprint+" as of 2026-09-10")
	assert.Contains(t, out, "months not compared (unreadable) 2")
	assert.Regexp(t, `\nversion \S+, replacing \S+, which is kept\n`, out)
	assert.Contains(t, out, "total: built 0, unchanged 0, replaced 2; good bars 2\n")
	_, _, err = runData(t, nil, spyStatusArgs(t, root, "status", "2024-05-01")...)
	require.NoError(t, err, "loadable again")
}

func TestDataRebuild_Refusals(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)
	before, err := store.List("stooq/versions")
	require.NoError(t, err)
	base := []string{"data", "rebuild", "--data-root", root}
	for want, args := range map[string][]string{
		`--source "oanda" is not stooq, alpaca, databento or composite`: append(base, "--source", "oanda", "--instrument", "SPY", "--snapshot", "sha256:x"),
		"--instrument is required":                                      append(base, "--source", "stooq", "--snapshot", "sha256:x"),
		"--snapshot is required":                                        append(base, "--source", "stooq", "--instrument", "SPY"),
		"no such file":                                                  append(base, "--source", "stooq", "--instrument", "SPY", "--snapshot", "sha256:"+strings.Repeat("0", 64)),
	} {
		_, _, err := runData(t, nil, args...)
		require.Error(t, err, want)
		assert.ErrorContains(t, err, want)
	}
	after, err := store.List("stooq/versions")
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing was written")
}
