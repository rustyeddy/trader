package main

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/rustyeddy/trader/num"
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
		bars    []time.Time
		to      string
		missing int // expected bars after the last one; zero is a complete range
	}{
		"ends exactly at the last bar":  {tuesday, "2024-01-09T05:00:00Z", 0},
		"ends hours after the last bar": {tuesday, "2024-01-09T10:00:00Z", 5}, // 05:00 to 09:00
		// 89 hours to Friday's close, two weeks of 120, and 74 to the end of January.
		"the final month stops part way":      {tuesday, "2024-02-01", 403},
		"only the weekly close follows":       {friday, "2024-01-14T22:00:00Z", 0},
		"bars expected after the weekly open": {friday, "2024-01-15T03:00:00Z", 5}, // Sunday 22:00 to Monday 02:00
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
			jsonOut, _, jerr := runData(t, nil, auditArgs(t, root, tc.to, "--format", "json")...)

			assertAuditTail(t, out, err, jsonOut, jerr, tc.missing, tc.bars[len(tc.bars)-1])
		})
	}
}

// assertAuditTail checks the verdict and the published tail of a one-instrument
// audit, in its text and JSON forms; missing zero is a complete range.
func assertAuditTail(t *testing.T, out string, err error, jsonOut string, jerr error, missing int, last time.Time) {
	t.Helper()
	var got service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got), jsonOut)
	require.Len(t, got.Instruments, 1)
	if missing == 0 {
		require.NoError(t, err, out)
		require.NoError(t, jerr, jsonOut)
		assert.True(t, strings.HasSuffix(out, "audit: OK\n"), out)
		assert.NotContains(t, out, "missing tail")
		assert.NotContains(t, jsonOut, "missing_tail")
		assert.True(t, got.OK)
		return
	}
	assert.ErrorIs(t, err, service.ErrAuditFailed, out)
	assert.ErrorIs(t, jerr, service.ErrAuditFailed, jsonOut)
	assert.True(t, strings.HasSuffix(out, "audit: FAILED\n"), out)
	assert.Contains(t, out, "  missing tail: "+strconv.Itoa(missing)+" expected bars, last bar "+last.Format(time.RFC3339)+"\n")
	assert.False(t, got.OK)
	tail := got.Instruments[0].MissingTail
	require.NotNil(t, tail, jsonOut)
	assert.Equal(t, missing, tail.Bars)
	require.NotNil(t, tail.LastBar, jsonOut)
	assert.Equal(t, last, *tail.LastBar)
}

func TestDataAudit_AStooqRangeRunningPastTheLastSessionIsNotComplete(t *testing.T) {
	// Every range stays inside September 2026, whose file exists, so no case can
	// fail merely as a missing month. throughFriday ends on the 4th, before a
	// weekend and Labor Day; septemberSPY ends on Thursday the 10th.
	throughFriday, _, found := strings.Cut(septemberSPY, "SPY.US,D,20260908")
	require.True(t, found)

	thursday10 := time.Date(2026, 9, 10, 13, 30, 0, 0, time.UTC)
	friday4 := time.Date(2026, 9, 4, 13, 30, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		rows    string
		to      string
		missing int // expected sessions after the last bar; zero is a complete range
		last    time.Time
	}{
		"ends the day after the last bar": {septemberSPY, "2026-09-11", 0, thursday10},
		"a session follows without a bar": {septemberSPY, "2026-09-12", 1, thursday10},
		// 11, 14 to 18, 21 to 25 and 28 to 30 September.
		"the final month stops part way":   {septemberSPY, "2026-10-01", 14, thursday10},
		"only closures follow":             {throughFriday, "2026-09-08", 0, friday4},
		"a session follows after closures": {throughFriday, "2026-09-09", 1, friday4}, // the 8th, not Labor Day
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			buildSPY(t, root, tc.rows)

			out, _, err := runData(t, nil, septemberArgs(t, root, "audit", "2026-09-01", tc.to)...)
			jsonOut, _, jerr := runData(t, nil, septemberArgs(t, root, "audit", "2026-09-01", tc.to, "--format", "json")...)

			assertAuditTail(t, out, err, jsonOut, jerr, tc.missing, tc.last)
		})
	}
}

func TestDataAudit_OANDAReportsItsCoverage(t *testing.T) {
	root := storetest.Root(t)
	buildMonths(t, root, time.January)

	out, _, err := runData(t, nil, auditArgs(t, root, "2024-01-02T02:00:00Z")...)

	require.NoError(t, err)
	assert.Contains(t, out, "  coverage: first bar 2024-01-02T00:00:00Z, last bar 2024-01-02T01:00:00Z\n")
	assert.Contains(t, out, "  OK: 2 bars\n")
}

// A spread shift is a warning line in the text, and does not change the verdict (#834).
func TestWriteAuditText_ASpreadShiftIsAWarningLineAndTheAuditStaysOK(t *testing.T) {
	r := service.AuditReport{OK: true, Instruments: []service.InstrumentAudit{{
		SeriesStatus: service.SeriesStatus{Instrument: "EURUSD", Bars: 10}, OK: true,
		SpreadShifts: []service.SpreadShiftInfo{{Time: utc(2026, 12, 6, 23), Before: 0.000146, After: 0.00000909, Ratio: 0.0625}}}}}
	var out strings.Builder

	writeAuditText(func(f string, a ...any) { fmt.Fprintf(&out, f, a...) }, r)

	assert.Contains(t, out.String(), "  warning: spread narrowed from 2026-12-06T23:00:00Z: median 0.000146 to 9.09e-06 of the price (x0.062)\n")
	assert.Contains(t, out.String(), "  OK: 10 bars\n")
	assert.True(t, strings.HasSuffix(out.String(), "audit: OK\n"))
}

// The audit and the manifest print the same coverage state, in text and in JSON,
// and --allow-missing does not change it (#840).
func TestDataAuditAndManifest_ShowTheSameCoverageState(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2024, time.January,
		rawRec(utc(2024, 1, 9, 0), true), rawRec(utc(2024, 1, 9, 2), true))
	_, _, err := runData(t, nil, buildArgs(t, root, "2024-02-01")...)
	require.NoError(t, err)
	args := []string{"data", "audit", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD",
		"--interval", "h1", "--from", "2024-01-09T00:00:00Z", "--to", "2024-01-09T03:00:00Z", "--allow-missing"}
	want := service.Qualification{State: "incomplete", UnexplainedBars: 1}

	text, _, err := runData(t, nil, args...)
	require.NoError(t, err)
	auditJSON, _, err := runData(t, nil, append(args, "--format", "json")...)
	require.NoError(t, err)
	manifestJSON, err := runManifest(t, root, "--format", "json")
	require.NoError(t, err)

	assert.Contains(t, text, "  coverage state: incomplete, 1 unexplained bars, validated ")
	var audit service.AuditReport
	require.NoError(t, json.Unmarshal([]byte(auditJSON), &audit))
	at := audit.Instruments[0].Qualification.ValidatedAt
	require.False(t, at.IsZero(), "the build recorded the validation")
	want.ValidatedAt = at
	assert.Equal(t, want, audit.Instruments[0].Qualification)
	assert.True(t, audit.OK, "accepted missing data passes the audit and is still incomplete")
	var manifest service.Manifest
	require.NoError(t, json.Unmarshal([]byte(manifestJSON), &manifest))
	require.Len(t, manifest.Datasets, 1)
	assert.Equal(t, want, manifest.Datasets[0].Qualification)
}

// movingRaw is an hourly raw record whose prices move and differ from other k.
func movingRaw(at time.Time, k int, quotes int64) oanda.Record {
	r := rawRec(at, true)
	n := 10000 + k*7
	p := func(d int) num.Price { return num.MustParsePrice(fmt.Sprintf("1.%05d", n+d)) }
	r.BidOpen, r.BidHigh, r.BidLow, r.BidClose = p(0), p(30), p(-5), p(10)
	r.AskOpen, r.AskHigh, r.AskLow, r.AskClose = p(10), p(40), p(5), p(20)
	r.Volume = quotes
	return r
}

// buildHoursOf builds the hours of Tuesday 2024-01-09 from 10:00 for symbol, with
// the given quote count at 13:00 (all others 500).
func buildHoursOf(t *testing.T, root string, symbols []string, thin int64) {
	t.Helper()
	for _, sym := range symbols {
		var recs []oanda.Record
		for i := 0; i < 6; i++ {
			q := int64(500)
			if i == 3 {
				q = thin
			}
			recs = append(recs, movingRaw(utc(2024, 1, 9, 10+i), i, q))
		}
		putRawMonth(t, sym, oanda.RawH1, 2024, time.January, recs...)
	}
	args := buildArgs(t, root, "2024-02-01")
	args[7] = strings.Join(symbols, ",")
	_, _, err := runData(t, nil, args...)
	require.NoError(t, err)
}

func suspectAuditArgs(t *testing.T, root string, symbols []string, extra ...string) []string {
	t.Helper()
	return append([]string{"data", "audit", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", strings.Join(symbols, ","),
		"--interval", "h1", "--from", "2024-01-09T10:00:00Z", "--to", "2024-01-09T16:00:00Z"}, extra...)
}

func TestDataAudit_SuspectObservationsAreShownAndTheVerdictAndExitCodeAreTheSame(t *testing.T) {
	root := storetest.Root(t)
	buildHoursOf(t, root, []string{"EURUSD"}, 1) // one bar with a single quote
	flagged, _, ferr := runData(t, nil, suspectAuditArgs(t, root, []string{"EURUSD"})...)
	root2 := storetest.Root(t)
	buildHoursOf(t, root2, []string{"EURUSD"}, 500) // the same prices, nothing thin
	clean, _, cerr := runData(t, nil, suspectAuditArgs(t, root2, []string{"EURUSD"})...)

	require.NoError(t, ferr)
	require.NoError(t, cerr, "the same exit code")
	assert.Contains(t, flagged, "  suspect observations: 1 of 6 checked bars flagged (regular 1, week edge 0, year end 0); few quotes 1, flat bid and ask 0, repeated bid and ask 0\n")
	assert.Contains(t, flagged, "    2024-01-09T13:00:00Z  1 quote  few quotes\n")
	assert.Contains(t, flagged, "suspect observations: 1 of 6 checked bars flagged in 1 instrument")
	assert.True(t, strings.HasSuffix(flagged, "audit: OK\n"))
	assert.True(t, strings.HasSuffix(clean, "audit: OK\n"))

	// Old text is unchanged apart from the two added lines: the report without
	// them is the clean audit's output, line for line.
	strip := func(out string) string {
		var keep []string
		for _, l := range strings.SplitAfter(out, "\n") {
			if !strings.HasPrefix(l, "suspect observations:") && !strings.HasPrefix(l, "note: suspect observations") && !strings.HasPrefix(l, "  suspect observations:") && !strings.HasPrefix(l, "    2024-01-09T13:00:00Z") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "")
	}
	assert.Equal(t, strip(clean), strip(flagged))
	var added []string
	for _, l := range strings.SplitAfter(clean, "\n") {
		if strings.Contains(l, "suspect observations") {
			added = append(added, l)
		}
	}
	assert.Len(t, added, 2, "a clean, complete audit gains exactly the total line and the note")
}

func TestDataAudit_SeveralInstrumentsGiveALineEachAndJSONCarriesTheBars(t *testing.T) {
	root := storetest.Root(t)
	symbols := []string{"EURUSD", "GBPUSD"}
	buildHoursOf(t, root, symbols, 2)

	text, _, err := runData(t, nil, suspectAuditArgs(t, root, symbols)...)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(text, "  suspect observations: 1 of 6 checked bars flagged"))
	assert.NotContains(t, text, "    2024-01-09T13:00:00Z", "rows only for one instrument")
	assert.Contains(t, text, "suspect observations: 2 of 12 checked bars flagged in 2 instruments (regular 2, week edge 0, year end 0); audit one instrument to list its bars\n")

	js, _, err := runData(t, nil, suspectAuditArgs(t, root, symbols, "--format", "json")...)
	require.NoError(t, err)
	assert.Contains(t, js, `"suspect_observations": {`)
	assert.Contains(t, js, `"time": "2024-01-09T13:00:00Z"`)
	assert.Contains(t, js, `"reasons": [`)
	assert.Contains(t, js, `"instruments_judged": 2`)
	assert.NotContains(t, js, "suspect_not_judged")
	assert.NotContains(t, js, "suspect_skipped")
}

func TestDataAudit_AStooqSeriesSaysSuspectObservationsAreNotJudged(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)

	out, _, err := runData(t, nil, spyStatusArgs(t, root, "audit", "2024-04-02")...)
	require.NoError(t, err)
	assert.Contains(t, out, "note: suspect observations not judged: suspect observations are judged for OANDA quote series only; the stooq series has trade prices, not quotes\n")
	assert.NotContains(t, out, "bars flagged")

	js, _, err := runData(t, nil, spyStatusArgs(t, root, "audit", "2024-04-02", "--format", "json")...)
	require.NoError(t, err)
	assert.Contains(t, js, `"suspect_skipped"`)
	assert.NotContains(t, js, `"suspect_observations"`, "not judged, not zero")
}
