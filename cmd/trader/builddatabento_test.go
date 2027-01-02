package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/service"
)

// esHours are made-up hourly bars of ESH2024's last session: 2024-03-14 18:00
// to 2024-03-15 09:00 New York, without those skip names.
func esHours(skip ...int) []time.Time {
	first := time.Date(2024, 3, 14, 22, 0, 0, 0, time.UTC)
	var out []time.Time
next:
	for i := range 16 {
		for _, s := range skip {
			if s == i {
				continue next
			}
		}
		out = append(out, first.Add(time.Duration(i)*time.Hour))
	}
	return out
}

// downloadES downloads the definition and the given hourly bars into root from a
// fixture server.
func downloadES(t *testing.T, root string, hours []time.Time) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v0/metadata.get_cost":
			_, _ = io.WriteString(w, "0.25")
		case r.PostFormValue("schema") == "definition":
			_, _ = io.WriteString(w, "raw_symbol,min_price_increment,unit_of_measure_qty,currency,expiration,symbol\n"+
				"ESH4,0.250000000,50.000000000,USD,2024-03-15T13:30:00.000000000Z,ESH4\n")
		default:
			_, _ = io.WriteString(w, "ts_event,open,high,low,close,volume,symbol\n")
			for _, h := range hours {
				_, _ = fmt.Fprintf(w, "%s,5100.25,5102,5099.5,5101.75,10,ESH4\n", h.Format(time.RFC3339))
			}
		}
	}))
	t.Cleanup(srv.Close)
	_, _, err := runApp(t, databentoApp(), "data", "download", "--data-root", root, "--source", "databento",
		"--instrument", "ESH2024", "--max-cost", "1", "--base-url", srv.URL)
	require.NoError(t, err)
}

func esArgs(root, command string, extra ...string) []string {
	return append([]string{"data", command, "--data-root", root, "--source", "databento", "--instrument", "ESH2024"}, extra...)
}

var esRange = []string{"--from", "2024-03-14T22:00:00Z", "--to", "2024-04-01"}

func TestDataBuildDatabento_BuildStatusAuditAndRebuild(t *testing.T) {
	root := storetest.Root(t)
	downloadES(t, root, esHours())

	out, _, err := runApp(t, databentoApp(), esArgs(root, "build")...)

	require.NoError(t, err)
	assert.Contains(t, out, "databento/versions/ESH2024/h1/")
	assert.Contains(t, out, "good 16, bad 0\n")
	assert.Contains(t, out, "total: built 1, unchanged 0, replaced 0; good bars 16\n")
	assert.NotContains(t, out, "no good bar")

	out, _, err = runApp(t, databentoApp(), esArgs(root, "status", esRange...)...)
	require.NoError(t, err)
	assert.Contains(t, out, "ESH2024: 16 bars\n")
	out, _, err = runApp(t, databentoApp(), esArgs(root, "audit", esRange...)...)
	require.NoError(t, err)
	assert.Contains(t, out, "audit: OK\n")

	snaps, err := store.List("databento/snapshots/ESH2024")
	require.NoError(t, err)
	fingerprint := ""
	for _, s := range snaps {
		if name, ok := strings.CutSuffix(s, ".raw"); ok {
			fingerprint = "sha256:" + name[strings.LastIndexByte(name, '/')+1:]
		}
	}
	out, _, err = runApp(t, databentoApp(), esArgs(root, "rebuild", "--snapshot", fingerprint)...)
	require.NoError(t, err)
	assert.Contains(t, out, "snapshot: "+fingerprint+" as of 2024-04-01")
}

func TestDataBuildDatabento_AMissingHourSucceeds(t *testing.T) {
	root := storetest.Root(t)
	downloadES(t, root, esHours(3))

	out, _, err := runApp(t, databentoApp(), esArgs(root, "build")...)

	require.NoError(t, err)
	assert.Contains(t, out, "ESH2024: 1 expected hour without a good bar; trader data audit --allow-missing --allow-bad lists them\n")
	_, _, err = runApp(t, databentoApp(), esArgs(root, "status", esRange...)...)
	assert.Error(t, err)
}

func TestDataBuildDatabento_ABadRowIsPublishedAndFails(t *testing.T) {
	root := storetest.Root(t)
	downloadES(t, root, append(esHours(), time.Date(2024, 3, 15, 14, 0, 0, 0, time.UTC)))

	out, _, err := runApp(t, databentoApp(), esArgs(root, "build")...)

	assert.ErrorIs(t, err, errBadRecords)
	assert.Contains(t, out, "good 16, bad 1\n")
	assert.Contains(t, out, "ESH2024: 1 bad record\n")
	_, _, err = runApp(t, databentoApp(), esArgs(root, "status", append(esRange, "--allow-bad")...)...)
	assert.NoError(t, err, "published")
}

func TestDataBuildDatabento_DailyBuildStatusAndAudit(t *testing.T) {
	root := storetest.Root(t)
	downloadES(t, root, esHours())
	_, _, err := runApp(t, databentoApp(), esArgs(root, "build")...)
	require.NoError(t, err)

	out, _, err := runApp(t, databentoApp(), esArgs(root, "build", "--interval", "d1")...)

	require.NoError(t, err)
	assert.Contains(t, out, "databento/versions/ESH2024/d1/")
	assert.Contains(t, out, "data: built from h1 version ")
	assert.Contains(t, out, "total: built 1, unchanged 0, replaced 0; good bars 1\n")
	assert.NotContains(t, out, "no daily bar")

	// The one bar opens on 2024-03-14 at 22:00 UTC, where esRange starts.
	d1 := append([]string{"--interval", "d1"}, esRange...)
	out, _, err = runApp(t, databentoApp(), esArgs(root, "status", d1...)...)
	require.NoError(t, err)
	assert.Contains(t, out, "; built from h1 version ")
	assert.Contains(t, out, "ESH2024: 1 bars\n")
	out, _, err = runApp(t, databentoApp(), esArgs(root, "audit", d1...)...)
	require.NoError(t, err)
	assert.Contains(t, out, "; built from h1 version ")
	assert.Contains(t, out, "audit: OK\n")
}

func TestDataBuildDatabento_DailyListsAMissingDayAndNeedsTheHourlySeries(t *testing.T) {
	root := storetest.Root(t)
	downloadES(t, root, esHours(3))

	out, _, err := runApp(t, databentoApp(), esArgs(root, "build", "--interval", "d1")...)
	assert.ErrorIs(t, err, service.ErrNotPublished)
	assert.ErrorContains(t, err, "build the h1 series first")
	assert.Contains(t, out, "ESH2024: nothing published")

	_, _, err = runApp(t, databentoApp(), esArgs(root, "build")...)
	require.NoError(t, err)
	out, _, err = runApp(t, databentoApp(), esArgs(root, "build", "--interval", "d1")...)
	require.NoError(t, err, "a missing day does not fail the command")
	assert.Contains(t, out, "ESH2024: 2024-03-15: no daily bar, 1 of 16 expected hours missing\n")
}

func TestDataBuildDatabento_Refusals(t *testing.T) {
	root := storetest.Root(t)
	base := []string{"data", "build", "--data-root", root, "--source", "databento"}
	for want, args := range map[string][]string{
		"needs exactly one --instrument": {},
		"--from does not apply":          {"--instrument", "ESH2024", "--from", "2024-01-01"},
		"--to does not apply":            {"--instrument", "ESH2024", "--to", "2024-01-01"},
		"--input does not apply":         {"--instrument", "ESH2024", "--input", "x"},
		"--member does not apply":        {"--instrument", "ESH2024", "--member", "x"},
		"--snapshot-as-of does not":      {"--instrument", "ESH2024", "--snapshot-as-of", "2024-01-01"},
		"has only h1 and d1":             {"--instrument", "ESH2024", "--interval", "m1"},
		"not a futures contract":         {"--instrument", "SPY"},
		"no raw files":                   {"--instrument", "ESH2024"},
	} {
		t.Run(want, func(t *testing.T) {
			_, _, err := runData(t, nil, append(base, args...)...)
			assert.ErrorContains(t, err, want)
		})
	}
}
