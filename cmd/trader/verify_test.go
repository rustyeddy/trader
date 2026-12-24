package main

import (
	"context"
	"go/parser"
	"go/token"
	"os"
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

func verifyArgs(t *testing.T, root, to string, extra ...string) []string {
	t.Helper()
	return append([]string{"data", "verify", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2024-01-01", "--to", to}, extra...)
}

func TestDataVerify_ACleanBuildVerifiesAndCountsTheExpectedDifferences(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 2), false))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)

	out, _, err := runData(t, map[string]string{}, verifyArgs(t, root, "2024-02-01")...)

	require.NoError(t, err, "nothing is fetched, so no token")
	assert.Contains(t, out, filepath.Join(root, "oanda", "canonical", "EURUSD", "2024", "01")+"/EURUSD-2024-01-h1.csv: verified, raw rows 3, bars 2, bad 1 (explained: incomplete 1)")
	assert.Contains(t, out, "total: verified 1, failed 0, no raw 0, no canonical 0; raw rows 3, findings 0 (explained: incomplete 1)")
}

func TestDataVerify_ADisagreementIsPrintedAndFailsTheCommand(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	require.NoError(t, oanda.WritePartition(context.Background(), key,
		[]oanda.Record{rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 2), true)}, false))

	out, _, err := runData(t, nil, verifyArgs(t, root, "2024-02-01")...)

	require.ErrorIs(t, err, service.ErrVerifyFailed)
	assert.Contains(t, out, ": FAILED, raw rows 3, bars 2, bad 0, 2 findings")
	assert.Contains(t, out, "  fingerprint: built from ")
	assert.Contains(t, out, "  unaccounted 2024-01-09T02:00Z row 3: the raw row is neither a bar nor a bad record")
	assert.Contains(t, out, "total: verified 0, failed 1, no raw 0, no canonical 0; raw rows 3, findings 2")
}

func TestDataVerify_MissingRawAndMissingCanonicalAreReportedNotFailed(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))

	out, _, err := runData(t, nil, verifyArgs(t, root, "2024-03-01")...)

	require.NoError(t, err)
	assert.Contains(t, out, "EURUSD 2024-01: raw rows 1, no canonical file")
	assert.Contains(t, out, "EURUSD 2024-02: no raw partition")
	assert.Contains(t, out, "no raw 1, no canonical 1")
}

func TestDataVerify_SampleChecksFewerMonths(t *testing.T) {
	root := storetest.Root(t)
	for _, m := range []time.Month{time.January, time.February, time.March} {
		putRawMonth(t, "EURUSD", oanda.RawH1, 2024, m, rawRec(utc(2024, m, 9, 0), true))
	}
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-04-01")...)
	require.NoError(t, err)

	out, _, err := runData(t, nil, verifyArgs(t, root, "2024-04-01", "--sample", "2")...)

	require.NoError(t, err)
	assert.Contains(t, out, "EURUSD-2024-01-h1.csv: verified")
	assert.NotContains(t, out, "EURUSD-2024-02-h1.csv")
	assert.Contains(t, out, "EURUSD-2024-03-h1.csv: verified")
}

func TestDataVerify_RefusesWhatCannotRunAndWritesNothing(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	before, err := store.List("")
	require.NoError(t, err)

	_, _, negative := runData(t, nil, verifyArgs(t, root, "2024-02-01", "--sample", "-1")...)
	_, _, reversed := runData(t, nil, append(verifyArgs(t, root, "2023-01-01"), "--sample", "0")...)

	assert.Error(t, negative)
	assert.Error(t, reversed)
	after, err := store.List("")
	require.NoError(t, err)
	assert.Equal(t, before, after, "verify only reads")
}

func TestExplainedText(t *testing.T) {
	assert.Equal(t, "", explainedText(nil))
	assert.Equal(t, " (explained: crossed 1, incomplete 3)", explainedText(map[string]int{"incomplete": 3, "crossed": 1}), "sorted by reason")
}

// TestVerifyCommand_IsTransportOnly keeps verify.go thin, as build.go and
// status.go are: the application service, the store and logging only.
func TestVerifyCommand_IsTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "verify.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "verify.go imports %s", path)
		}
	}
}

// The sweep validates what is held, records it, skips it the next time, and
// needs no range and no token (#846).
func TestDataVerifySweep_ValidatesRecordsAndSkips(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	putRawMonth(t, "GBPUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	require.NoError(t, os.RemoveAll(filepath.Join(root, "oanda", "validation", "EURUSD")))
	sweep := []string{"data", "verify", "--sweep", "--config", writeConfig(t, ""), "--data-root", root}

	first, _, err := runData(t, nil, sweep...)
	require.NoError(t, err)
	second, _, err := runData(t, nil, sweep...)
	require.NoError(t, err)
	full, _, err := runData(t, nil, append(sweep, "--full", "--instrument", "EURUSD", "--interval", "H1",
		"--from", "2024-01-01", "--to", "2024-02-01")...)
	require.NoError(t, err)

	assert.Equal(t, "EURUSD h1 2024-01: verified\nGBPUSD h1 2024-01: no canonical\n"+
		"total: months 2, checked 2, unchanged 0, not checked 0; verified 1, failed 0, no raw 0, no canonical 1\n", first)
	assert.Equal(t, "total: months 2, checked 0, unchanged 2, not checked 0; verified 1, failed 0, no raw 0, no canonical 1\n", second)
	assert.Contains(t, full, "total: months 1, checked 1, unchanged 0, not checked 0; verified 1,")
}

func TestDataVerifySweep_AFailedMonthFailsItAndStaysReported(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	require.NoError(t, oanda.WritePartition(context.Background(),
		oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January},
		[]oanda.Record{rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true)}, false))
	sweep := []string{"data", "verify", "--sweep", "--config", writeConfig(t, ""), "--data-root", root}

	first, _, err := runData(t, nil, sweep...)
	require.ErrorIs(t, err, service.ErrVerifyFailed)
	second, _, err := runData(t, nil, sweep...)
	require.ErrorIs(t, err, service.ErrVerifyFailed)

	assert.Contains(t, first, "EURUSD h1 2024-01: FAILED, raw rows 2, bars 1, bad 0, ")
	assert.Contains(t, first, "failed 1,")
	assert.Contains(t, second, "EURUSD h1 2024-01: FAILED (on record since ")
	assert.Contains(t, second, "checked 0, unchanged 1, not checked 0; verified 0, failed 1,")
}

// A month the sweep could not start to check is neither checked nor failed in the
// totals, and still fails the command.
func TestDataVerifySweep_AMonthItCannotCheckIsCountedApart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes regardless of permissions")
	}
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	dir := filepath.Join(root, "oanda", "validation", "EURUSD")
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })

	out, _, err := runData(t, nil, "data", "verify", "--sweep", "--full", "--config", writeConfig(t, ""), "--data-root", root)

	require.ErrorIs(t, err, service.ErrVerifyFailed)
	assert.Contains(t, out, "EURUSD h1 2024-01: NOT CHECKED: ")
	assert.Contains(t, out, "total: months 1, checked 0, unchanged 0, not checked 1; verified 0, failed 0,")
}

// Without --sweep, verify records nothing.
func TestDataVerify_WithoutSweepOnlyReads(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, rawRec(utc(2024, 1, 9, 0), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(root, "oanda", "validation")))

	_, _, err = runData(t, nil, "data", "verify", "--config", writeConfig(t, ""), "--data-root", root,
		"--instrument", "EURUSD", "--interval", "h1", "--from", "2024-01-01", "--to", "2024-02-01")

	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(root, "oanda", "validation"))
}

func TestDataVerifySweep_Refusals(t *testing.T) {
	root := storetest.Root(t)
	base := []string{"data", "verify", "--config", writeConfig(t, ""), "--data-root", root}
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"full without sweep": {[]string{"--full"}, "--full applies only with --sweep"},
		"sample":             {[]string{"--sweep", "--sample", "1"}, "--sample does not apply"},
		"bad from":           {[]string{"--sweep", "--from", "soon"}, "--from"},
		"bad to":             {[]string{"--sweep", "--to", "soon"}, "--to"},
		"reversed":           {[]string{"--sweep", "--from", "2024-02-01", "--to", "2024-01-01"}, "--to must be after"},
		"interval":           {[]string{"--sweep", "--interval", "m1"}, "interval"},
	} {
		out, _, err := runData(t, nil, append(append([]string{}, base...), tt.args...)...)
		assert.ErrorContains(t, err, tt.want, name)
		assert.Empty(t, out, name)
	}
}
