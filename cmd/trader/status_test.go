package main

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/rustyeddy/trader/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func statusArgs(t *testing.T, root, to string, extra ...string) []string {
	t.Helper()
	return append([]string{"data", "status", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2024-01-01", "--to", to}, extra...)
}

// buildMonths puts raw months in the store and builds them, so there is canonical
// data to look at. It takes one month or two adjacent ones: a single month has two
// bars on the 2nd; two months have the last two hours of the first and the first
// two of the second, so the bars run on without a gap.
func buildMonths(t *testing.T, root string, months ...time.Month) {
	t.Helper()
	require.LessOrEqual(t, len(months), 2)
	for i, m := range months {
		first := utc(2024, m, 2, 0)
		switch {
		case len(months) == 2 && i == 0:
			first = utc(2024, m+1, 1, 0).Add(-2 * time.Hour)
		case len(months) == 2:
			first = utc(2024, m, 1, 0)
		}
		putRawMonth(t, "EURUSD", oanda.RawH1, 2024, m, rawRec(first, true), rawRec(first.Add(time.Hour), true))
	}
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-04-01")...)
	require.NoError(t, err)
}

func TestDataStatus_ReportsEachMonthAndATotalWithoutAToken(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January, time.February)

	out, logs, err := runData(t, map[string]string{}, statusArgs(t, root, "2024-03-01")...)

	require.NoError(t, err, "nothing is fetched, so no token")
	assert.Contains(t, out, "EURUSD 2024-01: loaded, good 2")
	assert.Contains(t, out, "EURUSD 2024-02: loaded, good 2")
	assert.Contains(t, out, "EURUSD: 4 bars")
	assert.Contains(t, out, "total: loaded 2, bad 0, missing 0, stale 0; bars 4; gaps: 0 unexplained, 0 known closures, 0 known holes")
	assert.NotEmpty(t, logs)
}

func TestDataStatus_FailsOnAMissingMonthUnlessAllowed(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, statusArgs(t, root, "2024-03-01")...)
	allowedOut, _, allowedErr := runData(t, nil, statusArgs(t, root, "2024-03-01", "--allow-missing")...)

	require.ErrorIs(t, err, service.ErrNotLoadable)
	assert.Contains(t, out, "EURUSD 2024-02: missing")
	assert.Contains(t, out, "EURUSD: not loadable")
	assert.Contains(t, out, "total: loaded 1, bad 0, missing 1, stale 0; bars 0", "a refused instrument contributes no bars")
	require.NoError(t, allowedErr)
	assert.Contains(t, allowedOut, "EURUSD: 2 bars")
	assert.Contains(t, allowedOut, "EURUSD 2024-02: missing")
}

func TestDataStatus_ABadMonthIsReportedAndFailsUnlessAllowed(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 2, 0), true), rawRec(utc(2024, 1, 2, 1), false))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)

	out, _, strictErr := runData(t, nil, statusArgs(t, root, "2024-02-01")...)
	allowedOut, _, allowedErr := runData(t, nil, statusArgs(t, root, "2024-02-01", "--allow-bad")...)

	require.ErrorIs(t, strictErr, service.ErrNotLoadable)
	assert.Contains(t, out, "EURUSD 2024-01: bad, good 1, bad 1")
	require.NoError(t, allowedErr)
	assert.Contains(t, allowedOut, "EURUSD 2024-01: bad, good 1, bad 1", "still reported as bad when allowed")
	assert.Contains(t, allowedOut, "EURUSD: 1 bars")
}

func TestDataStatus_AStaleMonthIsNeverAccepted(t *testing.T) {
	root := storetest.Root(t)
	path := "oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv"
	require.NoError(t, store.Write(context.Background(), path, []byte("# schema=canonical-v1\nold,format\n")))

	out, _, err := runData(t, nil, statusArgs(t, root, "2024-02-01", "--allow-bad", "--allow-missing")...)

	require.ErrorIs(t, err, service.ErrNotLoadable)
	assert.Contains(t, out, "EURUSD 2024-01: stale: not readable as canonical-v2")
	assert.Contains(t, out, "stale 1")
}

func TestDataStatus_WritesNothing(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)
	before, err := store.List("")
	require.NoError(t, err)

	_, _, err = runData(t, nil, statusArgs(t, root, "2024-03-01", "--allow-missing")...)

	require.NoError(t, err)
	after, err := store.List("")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestDataStatus_WithNoConfiguredRootUsesTheStoresRoot(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, "data", "status", "--config", writeConfig(t, ""), "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2024-01-01", "--to", "2024-02-01")

	require.NoError(t, err)
	assert.Contains(t, out, "EURUSD 2024-01: loaded")
	assert.True(t, strings.HasPrefix(root, "/"), root)
	assert.FileExists(t, filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv"))
}

func TestDataStatus_RejectsBadOptionsBeforeDoingAnything(t *testing.T) {
	root := storetest.Root(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no instrument": {[]string{"data", "status", "--config", writeConfig(t, ""), "--data-root", root, "--interval", "h1", "--from", "2024-01-01", "--to", "2024-02-01"}, "no instrument"},
		"no interval":   {[]string{"data", "status", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD", "--from", "2024-01-01", "--to", "2024-02-01"}, "no interval"},
		"no range":      {[]string{"data", "status", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD", "--interval", "h1"}, "--from and --to"},
		"reversed":      {statusArgs(t, root, "2023-12-01"), "--to must be after --from"},
	} {
		t.Run(name, func(t *testing.T) {
			out, _, err := runData(t, nil, tc.args...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, out, "total:", "nothing ran")
		})
	}
}

// TestStatusCommand_IsTransportOnly keeps the command thin, as build's: status.go
// imports the application service, the store and logging, never a provider or a
// market-data package.
func TestStatusCommand_IsTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "status.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "status.go imports %s: the command may import only the application service, the store and logging", path)
		}
	}
}

func TestDataStatus_ReportsAGapTheCalendarDoesNotExplainAndFailsUnlessAllowed(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 5), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)

	out, _, strictErr := runData(t, nil, statusArgs(t, root, "2024-02-01")...)
	allowedOut, _, allowedErr := runData(t, nil, statusArgs(t, root, "2024-02-01", "--allow-missing")...)

	require.ErrorIs(t, strictErr, service.ErrNotLoadable)
	assert.Contains(t, out, "EURUSD: gap unexplained 2024-01-09T02:00Z 2024-01-09T05:00Z, 3 bars")
	assert.Contains(t, out, "EURUSD: not loadable")
	assert.Contains(t, out, "gaps: 1 unexplained, 0 known closures, 0 known holes")
	require.NoError(t, allowedErr)
	assert.Contains(t, allowedOut, "EURUSD: gap unexplained 2024-01-09T02:00Z", "an allowed gap is still shown")
	assert.Contains(t, allowedOut, "EURUSD: 3 bars")
}

func TestDataStatus_AKnownProviderHoleIsShownAndCountedAndDoesNotFail(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2007, time.January, rawRec(utc(2007, 1, 8, 22), true), rawRec(utc(2007, 1, 9, 21), true))
	_, _, err := runData(t, nil, "data", "build", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2007-01-01", "--to", "2007-02-01")
	require.NoError(t, err)

	out, _, err := runData(t, nil, "data", "status", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2007-01-01", "--to", "2007-02-01")

	require.NoError(t, err, "a listed hole is not an error")
	assert.Contains(t, out, "EURUSD: gap known_hole 2007-01-08T23:00Z 2007-01-09T21:00Z, 22 bars")
	assert.Contains(t, out, "gaps: 0 unexplained, 0 known closures, 1 known holes")
}

// buildSPY builds a Stooq SPY daily history from the given input rows, with a
// config file that describes the OANDA data.
func buildSPY(t *testing.T, root, rows string) {
	t.Helper()
	putStooqInput(t, rows)
	_, _, err := runData(t, nil, stooqArgs(t, root, "--instrument", "SPY", "--input", stooqInput, "--snapshot-as-of", "2026-09-10")...)
	if err != nil {
		require.ErrorIs(t, err, errBadRecords, "only bad records may fail the build: they are published")
	}
}

// spyStatusArgs asks for SPY from Stooq over March and April 2024, with a config
// file whose instruments and interval describe the OANDA data and must not be used.
func spyStatusArgs(t *testing.T, root, command, to string, extra ...string) []string {
	t.Helper()
	config := writeConfig(t, "marketdata:\n  instruments: [EURUSD]\n  interval: h1\n")
	return append([]string{"data", command, "--config", config, "--data-root", root, "--source", "stooq",
		"--instrument", "SPY", "--from", "2024-03-01", "--to", to}, extra...)
}

// Thursday 28 March 2024, Good Friday the 29th and a weekend, then Monday 1 April.
const spyAroundEaster = "SPY.US,D,20240328,000000,10,11,9,10.5,100,0\nSPY.US,D,20240401,000000,10,11,9,10.5,200,0\n"

func TestDataStatus_AStooqSeriesUsesTheEquityCalendarAndNamesItsSnapshot(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)

	out, _, err := runData(t, map[string]string{}, spyStatusArgs(t, root, "status", "2024-05-01")...)

	require.NoError(t, err, "Good Friday and the weekend are not gaps; the interval is d1, not the config file's h1")
	assert.Regexp(t, `^SPY: data: trade prices in USD, adjustment total-return \(observed\), calendar us-equity-calendar-v3; snapshot sha256:[0-9a-f]{64} as of 2026-09-10, version \d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}\n`, out)
	assert.Contains(t, out, "SPY 2024-03: loaded, good 1\n")
	assert.Contains(t, out, "SPY 2024-04: loaded, good 1\n")
	assert.NotContains(t, out, "SPY: gap")
	assert.Contains(t, out, "SPY: 2 bars\n")
	assert.Contains(t, out, "total: loaded 2, bad 0, missing 0, stale 0; bars 2; gaps: 0 unexplained, 0 known closures, 0 known holes\n")
}

func TestDataStatus_AStooqMissingSessionAndDuplicateDateAreShown(t *testing.T) {
	root := storetest.Root(t)
	// Tuesday 26 March twice, then Thursday the 28th: Wednesday the 27th is missing.
	buildSPY(t, root, "SPY.US,D,20240326,000000,10,11,9,10.5,100,0\nSPY.US,D,20240326,000000,10,11,9,10.5,100,0\nSPY.US,D,20240328,000000,10,11,9,10.5,100,0\n")

	strict, _, err := runData(t, nil, spyStatusArgs(t, root, "status", "2024-04-01")...)
	allowed, _, aerr := runData(t, nil, spyStatusArgs(t, root, "status", "2024-04-01", "--allow-bad", "--allow-missing")...)

	require.ErrorIs(t, err, service.ErrNotLoadable)
	assert.Contains(t, strict, "SPY 2024-03: bad, good 2, bad 1 (duplicate 1)\n")
	assert.Contains(t, strict, "SPY: not loadable\n")
	require.NoError(t, aerr)
	assert.Contains(t, allowed, "SPY: gap unexplained 2024-03-27T13:30Z 2024-03-28T13:30Z, 1 bars\n")
	assert.Contains(t, allowed, "SPY: 2 bars\n")
}

func TestDataStatus_JSONIsOneObjectForToolsAndIsPrintedWhenNotLoadable(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)

	out, _, err := runData(t, nil, spyStatusArgs(t, root, "status", "2024-05-01", "--format", "json")...)
	failed, _, ferr := runData(t, nil, spyStatusArgs(t, root, "status", "2024-06-01", "--format", "json")...) // May is missing

	require.NoError(t, err)
	var got service.StatusReport
	require.NoError(t, json.Unmarshal([]byte(out), &got), "the output is exactly one JSON document")
	assert.True(t, got.OK)
	assert.Equal(t, "stooq", got.Source)
	assert.Equal(t, "d1", got.Interval)
	require.Len(t, got.Instruments, 1)
	require.NotNil(t, got.Instruments[0].Data)
	assert.Equal(t, "total-return", got.Instruments[0].Data.Adjustment)
	assert.Equal(t, "2026-09-10", got.Instruments[0].Data.SnapshotAsOf)
	assert.Equal(t, 2, got.Summary.Bars)
	require.ErrorIs(t, ferr, service.ErrNotLoadable, "a non-zero exit")
	var back service.StatusReport
	require.NoError(t, json.Unmarshal([]byte(failed), &back))
	assert.False(t, back.OK)
	assert.Equal(t, 1, back.Summary.MonthsMissing)
}

func TestDataStatus_OANDAJSONHasNoDataDescription(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, statusArgs(t, root, "2024-02-01", "--format", "json")...)

	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "oanda", got["source"])
	inst := got["instruments"].([]any)[0].(map[string]any)
	assert.NotContains(t, inst, "data")
	assert.Equal(t, float64(2), inst["bars"])
}

func TestDataStatus_RefusesABadSourceOrFormatBeforeReading(t *testing.T) {
	root := storetest.Root(t)
	noInstrument := []string{"data", "status", "--config", writeConfig(t, "marketdata:\n  instruments: [SPY]\n"), "--data-root", root,
		"--source", "stooq", "--from", "2024-03-01", "--to", "2024-04-01"}
	for want, args := range map[string][]string{
		`--format "yaml"`: statusArgs(t, root, "2024-02-01", "--format", "yaml"),
		`source "bogus" (oanda, stooq, alpaca, databento or composite)`:                                                   statusArgs(t, root, "2024-02-01", "--source", "bogus"),
		"stooq has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1": statusArgs(t, root, "2024-02-01", "--source", "stooq"),
		"--source stooq needs --instrument":                                                                               noInstrument,
	} {
		t.Run(want, func(t *testing.T) {
			out, _, err := runData(t, nil, args...)

			require.ErrorContains(t, err, want)
			assert.Empty(t, out)
		})
	}
}

func TestBadReasonsText(t *testing.T) {
	assert.Equal(t, "", badReasonsText(nil))
	assert.Equal(t, " (duplicate 2)", badReasonsText(map[string]int{"duplicate": 2}))
	assert.Equal(t, " (duplicate 1, incomplete 3, non-session 1)", badReasonsText(map[string]int{"non-session": 1, "incomplete": 3, "duplicate": 1}),
		"in reason order, so the output is deterministic")
}

// septemberSPY is SPY from Friday 28 August 2026 to Thursday 10 September, the
// snapshot's last bar; Monday 7 September is Labor Day.
const septemberSPY = "SPY.US,D,20260828,000000,10,11,9,10.5,100,0\nSPY.US,D,20260831,000000,10,11,9,10.5,100,0\n" +
	"SPY.US,D,20260901,000000,10,11,9,10.5,100,0\nSPY.US,D,20260902,000000,10,11,9,10.5,100,0\n" +
	"SPY.US,D,20260903,000000,10,11,9,10.5,100,0\nSPY.US,D,20260904,000000,10,11,9,10.5,100,0\n" +
	"SPY.US,D,20260908,000000,10,11,9,10.5,100,0\nSPY.US,D,20260909,000000,10,11,9,10.5,100,0\n" +
	"SPY.US,D,20260910,000000,10,11,9,10.5,100,0\n"

// septemberArgs asks command for SPY from Stooq over from to to.
func septemberArgs(t *testing.T, root, command, from, to string, extra ...string) []string {
	t.Helper()
	return append([]string{"data", command, "--config", writeConfig(t, ""), "--data-root", root, "--source", "stooq",
		"--instrument", "SPY", "--from", from, "--to", to}, extra...)
}

func TestDataStatus_ASeptemberRequestReportsTheLastBarObserved(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, septemberSPY)

	out, _, err := runData(t, nil, septemberArgs(t, root, "status", "2026-09-01", "2026-10-01")...)
	jsonOut, _, jerr := runData(t, nil, septemberArgs(t, root, "status", "2026-09-01", "2026-10-01", "--format", "json")...)

	require.NoError(t, err)
	assert.Contains(t, out, "SPY: coverage: first bar 2026-09-01T13:30Z, last bar 2026-09-10T13:30Z\n")
	assert.Contains(t, out, "SPY: 7 bars\n")
	require.NoError(t, jerr)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	spy := got["instruments"].([]any)[0].(map[string]any)
	assert.Equal(t, "2026-09-01T13:30:00Z", spy["first_bar"])
	assert.Equal(t, "2026-09-10T13:30:00Z", spy["last_bar"])
}

func TestDataStatus_EmptyCoverageIsExplicitInTextAndJSON(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, septemberSPY)

	out, _, err := runData(t, nil, septemberArgs(t, root, "status", "2026-10-01", "2026-11-01")...)
	jsonOut, _, jerr := runData(t, nil, septemberArgs(t, root, "status", "2026-10-01", "2026-11-01", "--format", "json")...)

	require.ErrorIs(t, err, service.ErrNotLoadable, "October is missing")
	assert.Contains(t, out, "SPY: coverage: none\n")
	require.ErrorIs(t, jerr, service.ErrNotLoadable)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	spy := got["instruments"].([]any)[0].(map[string]any)
	assert.Contains(t, spy, "first_bar", "present, and null")
	assert.Nil(t, spy["first_bar"])
	assert.Contains(t, spy, "last_bar")
	assert.Nil(t, spy["last_bar"])
}

func TestDataStatus_OANDAReportsItsCoverageToo(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January) // two bars, on 2 January at 00:00 and 01:00

	out, _, err := runData(t, nil, statusArgs(t, root, "2024-02-01")...)
	jsonOut, _, jerr := runData(t, nil, statusArgs(t, root, "2024-02-01", "--format", "json")...)

	require.NoError(t, err)
	assert.Contains(t, out, "EURUSD: coverage: first bar 2024-01-02T00:00Z, last bar 2024-01-02T01:00Z\nEURUSD: 2 bars\n")
	require.NoError(t, jerr)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	inst := got["instruments"].([]any)[0].(map[string]any)
	assert.Equal(t, "2024-01-02T00:00:00Z", inst["first_bar"])
	assert.Equal(t, "2024-01-02T01:00:00Z", inst["last_bar"])
}

// With no --source an instrument reads from its default (#821): SPY's is the
// composite, so a root holding only Stooq SPY has no default SPY data, and EURUSD
// reads OANDA; a pair and an equity together have no one default.
func TestDataStatus_NoSourceReadsTheInstrumentsDefault(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)
	config := writeConfig(t, "marketdata:\n  instruments: [EURUSD]\n  interval: h1\n")
	args := func(instruments string) []string {
		return []string{"data", "status", "--config", config, "--data-root", root, "--instrument", instruments,
			"--from", "2024-03-01", "--to", "2024-05-01", "--format", "json"}
	}

	out, _, err := runData(t, nil, args("SPY")...)

	require.ErrorIs(t, err, service.ErrNotLoadable, "no composite SPY is held")
	var got service.StatusReport
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "composite", got.Source)
	assert.Equal(t, "d1", got.Interval, "an equity's interval defaults to d1")

	_, _, err = runData(t, nil, args("EURUSD,SPY")...)
	assert.ErrorContains(t, err, "EURUSD reads from oanda and SPY from composite; name a source")

	// The interval is read in lower case, as the range is: D1 is d1 (review of #825).
	for _, interval := range []string{"d1", "D1"} {
		out, _, err := runData(t, nil, append(args("SPY"), "--interval", interval)...)
		require.ErrorIs(t, err, service.ErrNotLoadable, interval)
		var got service.StatusReport
		require.NoError(t, json.Unmarshal([]byte(out), &got), interval)
		assert.Equal(t, "composite", got.Source, interval)
		assert.Equal(t, "d1", got.Interval, interval)
	}
}

// With no --source, a fund with nothing in its default source says which source
// that was (#875); a named source needs no such line.
func TestDataStatus_NothingFoundNamesTheDefaultSource(t *testing.T) {
	root := storetest.Root(t)
	args := []string{"data", "status", "--config", writeConfig(t, ""), "--data-root", root,
		"--instrument", "QQQ", "--from", "2024-03-01", "--to", "2024-04-01"}

	out, _, err := runData(t, nil, args...)

	assert.Error(t, err)
	assert.Contains(t, out, "QQQ: nothing found in source composite, the default; name another with --source")
	out, _, err = runData(t, nil, append(args, "--source", "alpaca")...)
	assert.Error(t, err)
	assert.Contains(t, out, "QQQ 2024-03: missing")
	assert.NotContains(t, out, "nothing found")
}
