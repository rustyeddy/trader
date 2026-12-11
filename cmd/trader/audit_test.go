package main

import (
	"context"
	"encoding/json"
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

func auditArgs(t *testing.T, root, to string, extra ...string) []string {
	t.Helper()
	return append([]string{"data", "audit", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2024-01-01", "--to", to}, extra...)
}

func TestDataAudit_SoundDataPrintsTextAndExitsZeroWithoutAToken(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, map[string]string{}, auditArgs(t, root, "2024-01-02T02:00:00Z")...)

	require.NoError(t, err)
	assert.Contains(t, out, "EURUSD\n")
	assert.Contains(t, out, "  2024-01: loaded, good 2\n")
	assert.Contains(t, out, "  raw 2024-01: verified, rows 2, bars 2, bad 0\n")
	assert.Contains(t, out, "  OK: 2 bars\n")
	assert.Contains(t, out, "total: months 1 (loaded 1, bad 0, missing 0, stale 0); bars 2; gaps 0 unexplained, 0 known closures, 0 known holes; raw verified 1")
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"))
}

func TestDataAudit_AGapAndADisagreementFailTheCommandAndAreShown(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 5), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	require.NoError(t, oanda.WritePartition(context.Background(), key,
		[]oanda.Record{rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 5), true), rawRec(utc(2024, 1, 9, 6), true)}, false))

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-02-01")...)

	require.ErrorIs(t, err, service.ErrAuditFailed)
	assert.Contains(t, out, "  gap unexplained 2024-01-09T02:00:00Z 2024-01-09T05:00:00Z, 3 bars\n")
	assert.Contains(t, out, "  raw 2024-01: FAILED, rows 4, bars 3, bad 0, 2 findings\n")
	assert.Contains(t, out, "    unaccounted: 2024-01-09T06:00Z row 4: the raw row is neither a bar nor a bad record\n")
	assert.Contains(t, out, "  not loadable: ")
	assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"))
}

func TestDataAudit_AllowMissingAcceptsTheGap(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 1), true), rawRec(utc(2024, 1, 9, 5), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-02-01", "--allow-missing")...)

	require.NoError(t, err)
	assert.Contains(t, out, "  gap unexplained ", "an accepted gap is still shown")
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"))
}

func TestDataAudit_JSONIsOneObjectForTools(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-01-02T02:00:00Z", "--format", "json")...)

	require.NoError(t, err)
	var got service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(out), &got), "the output is exactly one JSON document")
	assert.True(t, got.OK)
	assert.Equal(t, "EURUSD", got.Instruments[0].Instrument)
	assert.Equal(t, 1, got.Summary.RawVerified)
}

func TestDataAudit_JSONIsStillPrintedWhenTheAuditFails(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-03-01", "--format", "json")...) // February is missing

	require.ErrorIs(t, err, service.ErrAuditFailed, "a non-zero exit")
	var got service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.False(t, got.OK)
	assert.Equal(t, 1, got.Summary.MonthsMissing)
}

func TestDataAudit_RefusesWhatCannotRunAndWritesNothing(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)
	before, err := store.List("")
	require.NoError(t, err)

	_, _, badFormat := runData(t, nil, auditArgs(t, root, "2024-02-01", "--format", "yaml")...)
	_, _, negative := runData(t, nil, auditArgs(t, root, "2024-02-01", "--sample", "-1")...)
	_, _, reversed := runData(t, nil, auditArgs(t, root, "2023-01-01")...)

	assert.ErrorContains(t, badFormat, "--format")
	assert.Error(t, negative)
	assert.Error(t, reversed)
	assert.NotErrorIs(t, badFormat, service.ErrAuditFailed)
	after, err := store.List("")
	require.NoError(t, err)
	assert.Equal(t, before, after, "audit only reads")
}

func TestAuditCommand_IsTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "audit.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "audit.go imports %s", path)
		}
	}
}

func TestDataAudit_ARawlessCanonicalMonthIsUnverifiableAndFails(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	rawPath, err := key.Path()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, rawPath)))

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-02-01")...)

	require.ErrorIs(t, err, service.ErrAuditFailed)
	assert.Contains(t, out, "  raw 2024-01: UNVERIFIABLE, a canonical file and no raw partition to check it against\n")
	assert.Contains(t, out, "unverifiable 1")
	assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"))
}

func TestDataAudit_ASampleSaysSoNextToTheVerdict(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January, time.February)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-02-01T02:00:00Z", "--sample", "1")...)

	require.NoError(t, err)
	assert.Contains(t, out, "note: sampled: the raw cross-check covered 1 of 2 months\n")
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"))
	full, _, _ := runData(t, nil, auditArgs(t, root, "2024-02-01T02:00:00Z")...)
	assert.NotContains(t, full, "note: sampled")
}

func TestDataAudit_AStooqSeriesShowsItsDataAndSaysTheRawCrossCheckIsSkipped(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)

	out, _, err := runData(t, map[string]string{}, spyStatusArgs(t, root, "audit", "2024-04-02", "--sample", "1")...)

	require.NoError(t, err)
	assert.Regexp(t, `^SPY\n  data: trade prices in USD, adjustment total-return \(observed\), calendar us-equity-calendar-v3; snapshot sha256:[0-9a-f]{64} as of 2026-09-10, version \d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}\n`, out)
	assert.Contains(t, out, "  2024-03: loaded, good 1\n")
	assert.Contains(t, out, "  2024-04: loaded, good 1\n")
	assert.NotContains(t, out, "  raw ")
	assert.NotContains(t, out, "  gap ")
	assert.Contains(t, out, "  OK: 2 bars\n")
	assert.Contains(t, out, "note: no raw cross-check: the stooq series is built from one snapshot")
	assert.NotContains(t, out, "note: sampled", "there was no cross-check to sample")
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"))
}

func TestDataAudit_AStooqDuplicateDateFailsAndIsCountedByReason(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, "SPY.US,D,20240328,000000,10,11,9,10.5,100,0\nSPY.US,D,20240328,000000,10,11,9,10.5,100,0\n")

	out, _, err := runData(t, nil, spyStatusArgs(t, root, "audit", "2024-04-01")...)
	jsonOut, _, jerr := runData(t, nil, spyStatusArgs(t, root, "audit", "2024-04-01", "--format", "json")...)

	require.ErrorIs(t, err, service.ErrAuditFailed)
	assert.Contains(t, out, "  2024-03: bad, good 1, bad 1 (duplicate 1)\n")
	assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"))
	require.ErrorIs(t, jerr, service.ErrAuditFailed)
	var got service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	assert.Equal(t, "stooq", got.Source)
	assert.NotEmpty(t, got.RawSkipped)
	assert.Equal(t, map[string]int{"duplicate": 1}, got.Instruments[0].Months[0].BadReasons)
	require.NotNil(t, got.Instruments[0].Data)
}

func TestDataAudit_ReportsTheObservedCoverageAndNoneWhenEmpty(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, septemberSPY)

	september, _, err := runData(t, nil, septemberArgs(t, root, "audit", "2026-09-01", "2026-09-11")...)
	jsonOut, _, jerr := runData(t, nil, septemberArgs(t, root, "audit", "2026-09-01", "2026-09-11", "--format", "json")...)
	october, _, oerr := runData(t, nil, septemberArgs(t, root, "audit", "2026-10-01", "2026-11-01", "--allow-missing")...)

	require.NoError(t, err)
	assert.Contains(t, september, "  coverage: first bar 2026-09-01T13:30:00Z, last bar 2026-09-10T13:30:00Z\n")
	require.NoError(t, jerr)
	var got service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	require.NotNil(t, got.Instruments[0].LastBar)
	assert.Equal(t, time.Date(2026, 9, 10, 13, 30, 0, 0, time.UTC), *got.Instruments[0].LastBar)
	require.NoError(t, oerr)
	assert.Contains(t, october, "  coverage: none\n")
}

// A strict audit must not pass a range that expects bars after the last stored
// one (#773). To is exclusive, so a range ending where the last bar ends is whole.
func TestDataAudit_ARangeRunningPastTheLastBarIsNotComplete(t *testing.T) {
	// Tuesday 9 January 2024, 00:00 to 04:00: the last bar ends at 05:00.
	tuesday := []time.Time{utc(2024, 1, 9, 0), utc(2024, 1, 9, 1), utc(2024, 1, 9, 2), utc(2024, 1, 9, 3), utc(2024, 1, 9, 4)}
	// Friday 12 January: the 21:00Z bar is the last before the weekly close at
	// 22:00Z; the market reopens Sunday 14 January at 22:00Z.
	friday := []time.Time{utc(2024, 1, 12, 19), utc(2024, 1, 12, 20), utc(2024, 1, 12, 21)}

	for name, tc := range map[string]struct {
		bars     []time.Time
		to       string
		complete bool
	}{
		"ends exactly at the last bar":        {tuesday, "2024-01-09T05:00:00Z", true},
		"ends hours after the last bar":       {tuesday, "2024-01-09T10:00:00Z", false},
		"the final month stops part way":      {tuesday, "2024-02-01", false},
		"only the weekly close follows":       {friday, "2024-01-14T22:00:00Z", true},
		"bars expected after the weekly open": {friday, "2024-01-15T03:00:00Z", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			var recs []oanda.Record
			for _, at := range tc.bars {
				recs = append(recs, rawRec(at, true))
			}
			putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January, recs...)
			_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
			require.NoError(t, err)

			out, _, err := runData(t, nil, auditArgs(t, root, tc.to)...)

			if tc.complete {
				require.NoError(t, err, out)
				assert.True(t, strings.HasSuffix(out, "audit: OK\n"), out)
				return
			}
			assert.ErrorIs(t, err, service.ErrAuditFailed, out)
			assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"), out)
		})
	}
}

func TestDataAudit_AStooqRangeRunningPastTheLastSessionIsNotComplete(t *testing.T) {
	// Every range stays inside September 2026, whose file exists, so no case can
	// fail merely as a missing month. throughFriday ends on the 4th, before a
	// weekend and Labor Day; septemberSPY ends on Thursday the 10th.
	throughFriday, _, found := strings.Cut(septemberSPY, "SPY.US,D,20260908")
	require.True(t, found)

	for name, tc := range map[string]struct {
		rows     string
		to       string
		complete bool
	}{
		"ends the day after the last bar":  {septemberSPY, "2026-09-11", true},
		"a session follows without a bar":  {septemberSPY, "2026-09-12", false},
		"the final month stops part way":   {septemberSPY, "2026-10-01", false},
		"only closures follow":             {throughFriday, "2026-09-08", true},
		"a session follows after closures": {throughFriday, "2026-09-09", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			buildSPY(t, root, tc.rows)

			out, _, err := runData(t, nil, septemberArgs(t, root, "audit", "2026-09-01", tc.to)...)

			if tc.complete {
				require.NoError(t, err, out)
				assert.True(t, strings.HasSuffix(out, "audit: OK\n"), out)
				return
			}
			assert.ErrorIs(t, err, service.ErrAuditFailed, out)
			assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"), out)
		})
	}
}

func TestDataAudit_OANDAReportsItsCoverage(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-01-02T02:00:00Z")...)

	require.NoError(t, err)
	assert.Contains(t, out, "  coverage: first bar 2024-01-02T00:00:00Z, last bar 2024-01-02T01:00:00Z\n  OK: 2 bars\n")
}
