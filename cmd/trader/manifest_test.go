package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/service"
)

// runManifest runs trader data manifest at summaryNow, with the data root from the
// environment.
func runManifest(t *testing.T, root string, extra ...string) (string, error) {
	t.Helper()
	a := testApp(map[string]string{envDataRoot: root})
	a.now = func() time.Time { return summaryNow }
	out, _, err := runApp(t, a, append([]string{"data", "manifest", "--config", writeConfig(t, "")}, extra...)...)
	return out, err
}

func TestDataManifest_PrintsOneRowPerDatasetWithoutAToken(t *testing.T) {
	root := storetest.Root(t)
	summaryStore(t, root)

	asJSON, err := runManifest(t, root, "--format", "json")
	require.NoError(t, err)
	var m service.Manifest
	require.NoError(t, json.Unmarshal([]byte(asJSON), &m))
	require.Equal(t, "h1", m.Datasets[2].Interval)
	validated := stamp(m.Datasets[2].Qualification.ValidatedAt) // the build recorded it

	out, err := runManifest(t, root)

	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		"manifest v1 as of 2024-01-10T12:00:00Z, data root " + root,
		"Source     Feed  Instrument  Interval  State            Freshness  First bar          Last bar           Latest expected    Bars  Unexplained gaps  Bad records  Audit  Enrollment    Last refresh  Coverage state  Validated at",
		"dukascopy  -     EURUSD      -         raw_only         unknown    -                  -                  -                  -     -                 -            -      not_enrolled  -             unknown         -",
		"oanda      -     EURUSD      m1        raw_only         unknown    -                  -                  -                  -     -                 -            -      not_enrolled  -             unknown         -",
		"oanda      -     EURUSD      h1        current          current    2024-01-10T10:00Z  2024-01-10T11:00Z  2024-01-10T11:00Z  2     0                 0            OK     not_enrolled  -             complete        " + validated,
		"oanda      -     GBPUSD      h1        raw_only         unknown    -                  -                  -                  -     -                 -            -      not_enrolled  -             unknown         -",
		"oanda      -     USDJPY      h1        needs_attention  unknown    -                  -                  -                  -     -                 -            -      not_enrolled  -             invalid         -",
		"",
	}, "\n"), out)
}

func TestDataManifest_JSONIsTheManifest(t *testing.T) {
	root := storetest.Root(t)
	summaryStore(t, root)

	out, err := runManifest(t, root, "--format", "json")

	require.NoError(t, err)
	var m service.Manifest
	require.NoError(t, json.Unmarshal([]byte(out), &m))
	assert.Equal(t, service.ManifestVersion, m.Version)
	assert.Equal(t, summaryNow, m.AsOf)
	require.Len(t, m.Datasets, 5)
	eur := m.Datasets[2]
	assert.Equal(t, "EURUSD", eur.Instrument)
	assert.Equal(t, service.FreshCurrent, eur.Freshness.State)
	require.NotNil(t, eur.Validation)
	assert.True(t, eur.Validation.OK)
	assert.Contains(t, out, `"manifest_version": 1`)
}

func TestDataManifest_AnEmptyRootAndABadFormat(t *testing.T) {
	root := storetest.Root(t)

	out, err := runManifest(t, root)
	require.NoError(t, err)
	assert.Equal(t, "no market data under "+root+"\n", out)

	out, err = runManifest(t, root, "--format", "json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"manifest_version":1,"as_of":"2024-01-10T12:00:00Z","datasets":[]}`, out)

	_, err = runManifest(t, root, "--format", "yaml")
	assert.ErrorContains(t, err, `--format "yaml"`)
}
