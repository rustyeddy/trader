package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/service"
)

// fakeStooqHost serves body for every daily history request, with contentType,
// and counts the requests.
func fakeStooqHost(t *testing.T, contentType string, body *string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/q/d/l/" || r.URL.Query().Get("i") != "d" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(*body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// stooqDownloadArgs is a download with a config file that describes the OANDA
// data, which the Stooq download must not take its instruments or host from.
func stooqDownloadArgs(t *testing.T, root, baseURL string, extra ...string) []string {
	t.Helper()
	config := writeConfig(t, "marketdata:\n  instruments: [EURUSD]\n  interval: h1\n  base_url: https://api-fxpractice.oanda.com\n")
	return append([]string{"data", "download", "--config", config, "--data-root", root, "--source", "stooq", "--base-url", baseURL}, extra...)
}

func TestDataDownloadStooq_RefreshesAndReportsTheNewSnapshotAndItsChanges(t *testing.T) {
	root := storetest.Root(t)
	body := "Date,Open,High,Low,Close,Volume\r\n2024-03-04,10,11,9,10.5,100\r\n"
	srv, hits := fakeStooqHost(t, "text/csv", &body)
	args := stooqDownloadArgs(t, root, srv.URL, "--instrument", "spy")

	out, _, err := runData(t, nil, args...)

	require.NoError(t, err)
	assert.EqualValues(t, 1, hits.Load(), "one request for one symbol")
	assert.Contains(t, out, "SPY: downloaded 62 bytes from "+srv.URL+"/q/d/l/?i=d&s=spy.us at ")
	assert.Contains(t, out, "SPY: snapshot sha256:")
	assert.Contains(t, out, "archived at "+filepath.Join(root, "stooq/snapshots/SPY")+"/")
	assert.Contains(t, out, "SPY: no previous snapshot on disk")
	assert.Contains(t, out, "SPY: against the series on disk: bars changed 0, added 1, removed 0\n")
	assert.Contains(t, out, "SPY: months built 1, unchanged 0, replaced 0; good bars 1, bad records 0")
	assert.Contains(t, out, "SPY: behind, last bar 2024-03-04, latest expected ", "the fixture is old")

	body = "Date,Open,High,Low,Close,Volume\r\n2024-03-04,10,11,9,10.25,100\r\n2024-03-05,10,11,9,10.5,100\r\n" // re-adjusted
	again, _, err := runData(t, nil, args...)

	require.NoError(t, err)
	assert.Contains(t, again, "SPY: previous snapshot sha256:")
	assert.Contains(t, again, "still archived under "+filepath.Join(root, "stooq/snapshots/SPY"))
	assert.Contains(t, again, "bars changed 1, added 1, removed 0")
	assert.Contains(t, again, "months built 0, unchanged 0, replaced 1")
	snapshots, err := store.List("stooq/snapshots/SPY")
	require.NoError(t, err)
	assert.Len(t, snapshots, 4, "both downloads are archived")
}

func TestDataDownloadStooq_AFailedDownloadPublishesNothingAndFails(t *testing.T) {
	root := storetest.Root(t)
	body := "<!DOCTYPE html><html><body>verify your browser</body></html>"
	srv, _ := fakeStooqHost(t, "text/html; charset=utf-8", &body)

	out, _, err := runData(t, nil, stooqDownloadArgs(t, root, srv.URL, "--instrument", "SPY")...)

	require.ErrorIs(t, err, service.ErrRefreshFailed)
	assert.Contains(t, out, "SPY: FAILED, nothing published, the series on disk is unchanged: download: stooq: download failed")
	assert.Contains(t, out, "an HTML page, not CSV data")
	_, err = store.List("stooq")
	assert.ErrorIs(t, err, fs.ErrNotExist, "nothing was written")
}

func TestDataDownloadStooq_Refusals(t *testing.T) {
	root := storetest.Root(t)
	body := ""
	srv, hits := fakeStooqHost(t, "text/csv", &body)
	unsupported := `EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1, not "DIA"`
	for want, args := range map[string][]string{
		"--from and --to do not apply":             stooqDownloadArgs(t, root, srv.URL, "--from", "2024-01-01"),
		"has only the d1 interval":                 stooqDownloadArgs(t, root, srv.URL, "--interval", "h1"),
		unsupported:                                stooqDownloadArgs(t, root, srv.URL, "--instrument", "DIA"),
		"not an absolute http":                     stooqDownloadArgs(t, root, "stooq.com"),
		"is not oanda, stooq, alpaca or composite": {"data", "download", "--source", "bogus"},
	} {
		t.Run(want, func(t *testing.T) {
			_, _, err := runData(t, nil, args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
		})
	}
	assert.Zero(t, hits.Load(), "no refusal made a request")
	_, err := store.List("stooq")
	assert.ErrorIs(t, err, fs.ErrNotExist, "no refusal wrote anything")
}
