package main

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/provider/oanda"
)

// summaryNow is a Wednesday noon: the latest h1 bar expected opens at 11:00.
var summaryNow = utc(2024, 1, 10, 12)

// summaryStore holds one current, one behind and one unreadable EURUSD-family h1
// series, raw-only m1 and h1 holdings, and Dukascopy ticks.
func summaryStore(t *testing.T, root string) {
	t.Helper()
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 10, 10), true), rawRec(utc(2024, 1, 10, 11), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	putRawMonth(t, "EURUSD", oanda.RawM1, 2024, time.January, rawRec(utc(2024, 1, 10, 10), true))
	putRawMonth(t, "GBPUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 10, 10), true))
	for _, p := range []string{
		"oanda/canonical/USDJPY/2024/01/USDJPY-2024-01-h1.csv",
		"dukascopy/raw/EURUSD/2024/01/10/00h_ticks.bi5",
	} {
		require.NoError(t, store.Write(context.Background(), p, []byte("x")))
	}
}

// runSummary runs trader data summary at summaryNow, with the data root from the
// environment, as an operator's normal setup would give it.
func runSummary(t *testing.T, root string, extra ...string) (string, error) {
	t.Helper()
	a := testApp(map[string]string{envDataRoot: root})
	a.now = func() time.Time { return summaryNow }
	out, _, err := runApp(t, a, append([]string{"data", "summary", "--config", writeConfig(t, "")}, extra...)...)
	return out, err
}

func TestDataSummary_PrintsOneRowPerSourceAndIntervalWithoutAToken(t *testing.T) {
	root := storetest.Root(t)
	summaryStore(t, root)

	out, err := runSummary(t, root)

	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		"Source     Interval  Instruments  Current  Behind  Needs attention  Raw only  Unknown",
		"dukascopy  -         1            0        0       0                1         0",
		"oanda      m1        1            0        0       0                1         0",
		"oanda      h1        3            1        0       1                1         0",
		"",
	}, "\n"), out)

	later := testApp(map[string]string{envDataRoot: root})
	later.now = func() time.Time { return summaryNow.Add(time.Hour) }
	out, _, err = runApp(t, later, "data", "summary", "--config", writeConfig(t, ""))
	require.NoError(t, err)
	assert.Contains(t, out, "oanda      h1        3            0        1       1                1         0",
		"an hour later EURUSD is behind")
}

func TestDataSummary_JSONHasTheSameRows(t *testing.T) {
	root := storetest.Root(t)
	summaryStore(t, root)

	out, err := runSummary(t, root, "--format", "json")

	require.NoError(t, err)
	var got struct {
		Root string           `json:"root"`
		AsOf time.Time        `json:"as_of"`
		Rows []map[string]any `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, root, got.Root)
	assert.Equal(t, summaryNow, got.AsOf)
	require.Len(t, got.Rows, 3)
	assert.Equal(t, map[string]any{"source": "dukascopy", "interval": "", "instruments": 1.0, "current": 0.0, "behind": 0.0,
		"needs_attention": 0.0, "raw_only": 1.0, "unknown": 0.0}, got.Rows[0])
	assert.Equal(t, map[string]any{"source": "oanda", "interval": "h1", "instruments": 3.0, "current": 1.0, "behind": 0.0,
		"needs_attention": 1.0, "raw_only": 1.0, "unknown": 0.0}, got.Rows[2])
}

func TestDataSummary_AnEmptyStoreSaysSo(t *testing.T) {
	root := storetest.Root(t)

	out, err := runSummary(t, root)
	require.NoError(t, err)
	assert.Equal(t, "no market data under "+root+"\n", out)

	out, err = runSummary(t, root, "--format", "json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"root":`+strconv.Quote(root)+`,"as_of":"2024-01-10T12:00:00Z","rows":[]}`, out)
}

func TestDataSummary_RefusesAnUnknownFormatAndABadConfig(t *testing.T) {
	root := storetest.Root(t)

	_, err := runSummary(t, root, "--format", "csv")
	assert.ErrorContains(t, err, `--format "csv"`)

	_, _, err = runData(t, nil, "data", "summary", "--config", writeConfig(t, "nonsense: 1\n"), "--data-root", root)
	assert.Error(t, err)
}

// TestSummaryCommand_IsTransportOnly keeps the command thin, as status's:
// summary.go imports the application service, the store and logging, never a
// provider or a market-data package.
func TestSummaryCommand_IsTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "summary.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "summary.go imports %s: the command may import only the application service, the store and logging", path)
		}
	}
}
