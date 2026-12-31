package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func auditReq(instruments ...string) AuditRequest {
	return AuditRequest{Instruments: instruments, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}
}

func TestAudit_SoundDataPassesAndIsCounted(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 5)
	req := auditReq("EURUSD")
	req.To = utc(2024, 1, 9, 5)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.OK)
	require.Len(t, got.Instruments, 1)
	ia := got.Instruments[0]
	assert.True(t, ia.OK)
	assert.Equal(t, 5, ia.Bars)
	assert.Empty(t, ia.Gaps)
	require.Len(t, ia.Months, 1)
	assert.Equal(t, "loaded", ia.Months[0].State)
	require.Len(t, ia.Raw, 1)
	assert.Equal(t, "verified", ia.Raw[0].State)
	require.NotNil(t, got.Summary.Suspect, "an OANDA audit judges suspect observations (#841)")
	assert.Equal(t, 5, got.Summary.Suspect.Checked)
	counts := got.Summary
	counts.Suspect = nil
	assert.Equal(t, AuditSummary{StatusSummary: StatusSummary{Months: 1, MonthsLoaded: 1, Bars: 5}, RawVerified: 1, RawChecked: 1}, counts)
}

func TestAudit_AnUnexplainedGapFailsUnlessAllowedAndIsStillReported(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 1), true), rec(utc(2024, 1, 9, 5), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))

	strict, err := Audit(context.Background(), nil, auditReq("EURUSD"))
	allowedReq := auditReq("EURUSD")
	allowedReq.AllowMissing = true
	allowed, aerr := Audit(context.Background(), nil, allowedReq)

	require.ErrorIs(t, err, ErrAuditFailed)
	assert.False(t, strict.OK)
	assert.NotEmpty(t, strict.Instruments[0].LoadError)
	assert.Equal(t, 1, strict.Summary.GapsUnexplained)
	assert.Equal(t, []AuditGap{{Kind: "unexplained", Start: utc(2024, 1, 9, 2), End: utc(2024, 1, 9, 5), Bars: 3}}, strict.Instruments[0].Gaps)
	assert.Equal(t, 1, strict.Summary.RawVerified, "the raw cross-check still ran and passed")
	require.NoError(t, aerr)
	assert.True(t, allowed.OK)
	assert.Equal(t, strict.Instruments[0].Gaps, allowed.Instruments[0].Gaps, "an allowed gap is still shown")
}

func TestAudit_AYearEndHolidayIsReportedAsAClosureAndPasses(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.December,
		rec(utc(2024, 12, 24, 20), true), rec(utc(2024, 12, 24, 21), true), rec(utc(2024, 12, 25, 22), true), rec(utc(2024, 12, 25, 23), true))
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 12, 1, 0), To: utc(2025, 1, 1, 0)}, nil))
	req := auditReq("EURUSD")
	req.From, req.To = utc(2024, 12, 1, 0), utc(2024, 12, 26, 0)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, 1, got.Summary.GapsClosure)
	assert.Equal(t, 0, got.Summary.GapsUnexplained)
	assert.Equal(t, "closure", got.Instruments[0].Gaps[0].Kind)
}

func TestAudit_ADisagreementWithRawFailsAndNamesTheFinding(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 1), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	require.NoError(t, oanda.WritePartition(context.Background(), key,
		[]oanda.Record{rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 1), true), rec(utc(2024, 1, 9, 2), true)}, false))

	got, err := Audit(context.Background(), nil, auditReq("EURUSD"))

	require.ErrorIs(t, err, ErrAuditFailed)
	assert.Equal(t, 1, got.Summary.RawFailed)
	assert.Equal(t, 1, got.Summary.InstrumentsFailing)
	require.Len(t, got.Instruments[0].Raw, 1)
	var kinds []string
	for _, f := range got.Instruments[0].Raw[0].Findings {
		kinds = append(kinds, f.Kind)
	}
	assert.Equal(t, []string{"fingerprint", "unaccounted"}, kinds)
	assert.Equal(t, 2, got.Summary.RawFindings)
}

func TestAudit_AMissingMonthFailsUnlessAllowedAndABadMonthToo(t *testing.T) {
	storetest.Root(t)
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 1), false))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("EURUSD"), nil))
	req := auditReq("EURUSD")
	req.To = utc(2024, 3, 1, 0) // February has nothing

	strict, err := Audit(context.Background(), nil, req)
	req.AllowBad, req.AllowMissing = true, true
	allowed, aerr := Audit(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrAuditFailed)
	assert.Equal(t, 1, strict.Summary.MonthsBad)
	assert.Equal(t, 1, strict.Summary.MonthsMissing)
	require.NoError(t, aerr)
	assert.True(t, allowed.OK)
	assert.Equal(t, 1, allowed.Summary.MonthsBad, "still reported as bad when allowed")
	assert.Equal(t, 1, allowed.Summary.RawNoRaw, "February has no raw")
}

func TestAudit_OneFailingInstrumentDoesNotHideTheOthers(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 6)
	putRaw(t, "GBPUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true), rec(utc(2024, 1, 9, 5), true))
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar("GBPUSD"), nil))
	req := auditReq("EURUSD", "GBPUSD")
	req.To = utc(2024, 1, 9, 6)

	got, err := Audit(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrAuditFailed)
	require.Len(t, got.Instruments, 2)
	assert.True(t, got.Instruments[0].OK)
	assert.False(t, got.Instruments[1].OK)
	assert.Equal(t, 1, got.Summary.InstrumentsFailing)
}

func TestAudit_SampleLimitsTheRawCrossCheckOnly(t *testing.T) {
	storetest.Root(t)
	for _, m := range []time.Month{time.January, time.February, time.March} {
		putRaw(t, "EURUSD", 2024, m, rec(utc(2024, m, 9, 0), true))
	}
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 4, 1, 0)}, nil))
	req := auditReq("EURUSD")
	req.To = utc(2024, 4, 1, 0)
	req.AllowMissing = true // the bars are days apart
	req.Sample = 2

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Len(t, got.Instruments[0].Months, 3, "every month is still classified")
	assert.Len(t, got.Instruments[0].Raw, 2, "two are cross-checked against raw")
	assert.Equal(t, 2, got.Sample)
}

func TestAudit_TheReportIsMachineReadable(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 2)
	req := auditReq("EURUSD")
	req.To = utc(2024, 1, 9, 2)
	got, err := Audit(context.Background(), nil, req)
	require.NoError(t, err)

	data, err := json.Marshal(got)

	require.NoError(t, err)
	var back map[string]any
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, true, back["ok"])
	assert.Equal(t, "oanda", back["source"])
	assert.Equal(t, "2024-01-01T00:00:00Z", back["from"])
	inst := back["instruments"].([]any)[0].(map[string]any)
	assert.Equal(t, "EURUSD", inst["instrument"])
	assert.Equal(t, []any{}, inst["gaps"], "an empty list, never null")
	assert.Contains(t, back["summary"], "months_loaded")
	assert.NotContains(t, back, "raw_skipped", "an OANDA audit cross-checks raw")
	assert.NotContains(t, inst, "data", "quote data has no data description")
}

func TestAudit_AStooqSeriesIsJudgedOnTheEquityCalendarAndSkipsTheRawCrossCheck(t *testing.T) {
	storetest.Root(t)
	fingerprint := buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 4, 2, 0), Sample: 1}

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.OK)
	assert.Equal(t, SourceStooq, got.Source)
	assert.Contains(t, got.RawSkipped, "built from one snapshot")
	require.Len(t, got.Instruments, 1)
	spy := got.Instruments[0]
	assert.True(t, spy.OK)
	assert.Empty(t, spy.Gaps, "Good Friday and the weekend are closures")
	assert.Equal(t, []AuditPartition{}, spy.Raw)
	require.NotNil(t, spy.Data)
	assert.Equal(t, fingerprint, spy.Data.SnapshotFingerprint)
	assert.Equal(t, "total-return", spy.Data.Adjustment)
	assert.Equal(t, AuditSummary{StatusSummary: StatusSummary{Months: 2, MonthsLoaded: 2, Bars: 2}}, got.Summary,
		"nothing is cross-checked against raw")
}

func TestAudit_AStooqSeriesWithAMissingSessionOrADuplicateDateFails(t *testing.T) {
	for name, rows := range map[string]string{
		"missing session": stooqRow("20240326", "10") + stooqRow("20240328", "20"),
		"duplicate date":  stooqRow("20240328", "10") + stooqRow("20240328", "20"),
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			buildSPY(t, rows)
			req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 4, 1, 0)}

			got, err := Audit(context.Background(), nil, req)

			require.ErrorIs(t, err, ErrAuditFailed)
			assert.False(t, got.Instruments[0].OK)
			assert.Equal(t, 1, got.Summary.InstrumentsFailing)
			assert.Equal(t, 1, got.Summary.GapsUnexplained+got.Summary.MonthsBad, "the gap or the bad month is what failed it")
		})
	}
}

func TestAudit_AStrictStooqAuditFailsWhenTheRangeExpectsASessionAndHasNoBars(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, septemberSPY...) // ends on September 10, inside a loaded month
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2026, 9, 14, 0), To: utc(2026, 9, 18, 0)}

	got, err := Audit(context.Background(), nil, req)

	require.ErrorIs(t, err, ErrAuditFailed)
	assert.False(t, got.OK)
	spy := got.Instruments[0]
	assert.False(t, spy.OK)
	assert.Nil(t, spy.FirstBar, "the coverage stays empty")
	assert.Nil(t, spy.LastBar)
	assert.Contains(t, spy.LoadError, "2026-09-14T13:30:00Z", "the first expected session is named")
	assert.Equal(t, 1, got.Summary.InstrumentsFailing)

	// A short window holding the 13:30Z open and ending before noon New York.
	short := req
	short.From, short.To = utc(2026, 9, 14, 13), utc(2026, 9, 14, 15)
	got, err = Audit(context.Background(), nil, short)
	require.ErrorIs(t, err, ErrAuditFailed, "the session opening inside a short window is expected too")
	assert.Contains(t, got.Instruments[0].LoadError, "2026-09-14T13:30:00Z")

	req.AllowMissing = true
	allowed, err := Audit(context.Background(), nil, req)
	require.NoError(t, err, "missing data the request allows is not a failure")
	assert.True(t, allowed.OK)
}

func TestAudit_ARangeOfOnlyAWeekendAndAHolidayExpectsNoSession(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, septemberSPY...)
	// Saturday the 5th to Labor Day the 7th: the market is closed throughout.
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2026, 9, 5, 0), To: utc(2026, 9, 8, 0)}

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.OK)
	assert.Nil(t, got.Instruments[0].FirstBar)
	assert.Empty(t, got.Instruments[0].LoadError)
}

func TestAudit_RefusesWhatItCannotRun(t *testing.T) {
	storetest.Root(t)
	reversed := auditReq("EURUSD")
	reversed.From, reversed.To = reversed.To, reversed.From
	negative := auditReq("EURUSD")
	negative.Sample = -1
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, noInstrument := Audit(context.Background(), nil, auditReq())
	_, errReversed := Audit(context.Background(), nil, reversed)
	_, errNegative := Audit(context.Background(), nil, negative)
	_, errCancelled := Audit(cancelled, nil, auditReq("EURUSD"))
	otherSource := auditReq("EURUSD")
	otherSource.Source = "bogus"
	_, errSource := Audit(context.Background(), nil, otherSource)
	notStooq := auditReq("EURUSD")
	notStooq.Source = SourceStooq
	_, errNotStooq := Audit(context.Background(), nil, notStooq)

	assert.Error(t, noInstrument)
	assert.Error(t, errReversed)
	assert.Error(t, errNegative)
	assert.ErrorIs(t, errCancelled, context.Canceled)
	assert.ErrorContains(t, errSource, `source "bogus"`)
	assert.ErrorContains(t, errNotStooq, "stooq has only EFA, GLD, IWM, NVDA, PSQ, QQQ, SH, SHY, SPY, TLT, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY d1")
}

func TestAudit_ACanonicalMonthWhoseRawIsGoneCannotBeCertified(t *testing.T) {
	root := storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 3)
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January}
	rawPath, err := key.Path()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, rawPath)))

	got, aerr := Audit(context.Background(), nil, auditReq("EURUSD"))

	require.ErrorIs(t, aerr, ErrAuditFailed, "strict by default: a healthy-looking month is not certified without its raw")
	assert.False(t, got.OK)
	assert.Equal(t, AuditUnverifiable, got.Instruments[0].Raw[0].State)
	assert.Equal(t, 1, got.Summary.RawUnverifiable)
	assert.Zero(t, got.Summary.RawNoRaw, "it is not the harmless no-raw of a month with no canonical file either")
	assert.Empty(t, got.Instruments[0].Gaps)
	assert.Equal(t, 3, got.Instruments[0].Bars, "the series itself loaded")
}

func TestAudit_ASampleCountsTheMonthsItCheckedAgainstRaw(t *testing.T) {
	storetest.Root(t)
	for _, m := range []time.Month{time.January, time.February, time.March} {
		putRaw(t, "EURUSD", 2024, m, rec(utc(2024, m, 9, 0), true))
	}
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 4, 1, 0)}, nil))
	req := auditReq("EURUSD")
	req.To, req.AllowMissing, req.Sample = utc(2024, 4, 1, 0), true, 1

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Equal(t, 3, got.Summary.Months)
	assert.Equal(t, 1, got.Summary.RawChecked)
}

func TestAudit_AKnownProviderHoleIsCountedAndTheAuditPasses(t *testing.T) {
	storetest.Root(t)
	// EURUSD h1 2007-01-08 23:00 to 2007-01-09 21:00 is on the reviewed list of holes
	// the provider does not have.
	putRaw(t, "EURUSD", 2007, time.January, rec(utc(2007, 1, 8, 22), true), rec(utc(2007, 1, 9, 21), true))
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2007, 1, 1, 0), To: utc(2007, 2, 1, 0)}, nil))
	req := auditReq("EURUSD")
	req.From, req.To = utc(2007, 1, 1, 0), utc(2007, 1, 9, 22)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.OK)
	assert.Equal(t, 1, got.Summary.GapsKnownHole)
	assert.Zero(t, got.Summary.GapsUnexplained)
	assert.Equal(t, []AuditGap{{Kind: "known_hole", Start: utc(2007, 1, 8, 23), End: utc(2007, 1, 9, 21), Bars: 22}}, got.Instruments[0].Gaps)
}

// The session Stooq does not have on 2011-02-17 is a known provider hole (#822):
// the audit passes and reports it as one.
func TestAudit_AStooqSessionOnTheKnownHolesListIsAKnownHoleNotAFailure(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, stooqRow("20110216", "10"), stooqRow("20110218", "20"))
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2011, 2, 16, 0), To: utc(2011, 2, 19, 0)}

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.Instruments[0].OK)
	assert.Equal(t, 0, got.Summary.GapsUnexplained)
	assert.Equal(t, 1, got.Summary.GapsKnownHole)
}

// A lasting change of the spread is a warning of the audit, not a failure (#834).
func TestAudit_ASpreadShiftIsAWarningAndTheAuditStillPasses(t *testing.T) {
	storetest.Root(t)
	buildSpreadWeeks(t, "EURUSD", narrowing)
	req := auditReq("EURUSD")
	req.To = utc(2024, 3, 1, 0)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.True(t, got.OK)
	assert.True(t, got.Instruments[0].OK)
	require.Len(t, got.Instruments[0].SpreadShifts, 1)
	sh := got.Instruments[0].SpreadShifts[0]
	assert.Equal(t, narrowedFrom, sh.Time)
	assert.Less(t, sh.Ratio, 0.2)
	data, err := json.Marshal(got.Instruments[0])
	require.NoError(t, err)
	assert.Contains(t, string(data), `"spread_shifts":[{"time":"2024-02-19T00:00:00Z"`)
}

func TestAudit_SteadySpreadsHaveNoSpreadShifts(t *testing.T) {
	storetest.Root(t)
	buildSpreadWeeks(t, "EURUSD", func(at time.Time) int64 { return narrowing(narrowedFrom.Add(-time.Hour)) })
	req := auditReq("EURUSD")
	req.To = utc(2024, 3, 1, 0)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Empty(t, got.Instruments[0].SpreadShifts)
	data, err := json.Marshal(got.Instruments[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "spread_shifts", "the report is unchanged when there is none")
}

// mixSPY publishes SPY sessions of March 28 and April 1 2024 as two months of
// different snapshots.
func mixSPY(t *testing.T) {
	t.Helper()
	root := storetest.Root(t)
	ctx := context.Background()
	buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))
	months := map[string][]byte{}
	for _, m := range []string{"03", "04"} {
		month := utc(2024, 3, 1, 0)
		if m == "04" {
			month = utc(2024, 4, 1, 0)
		}
		file, err := store.Read(currentPath(t, SourceStooq, "SPY", month))
		require.NoError(t, err)
		months["stooq/canonical/SPY/2024/"+m+"/SPY-2024-"+m+"-d1.csv"] = file
	}
	require.NoError(t, os.RemoveAll(filepath.Join(root, "stooq", "versions")))
	asOf := regexp.MustCompile(`"snapshot_as_of":"[0-9-]+"`)
	for path, file := range months {
		if strings.Contains(path, "/04/") {
			require.Regexp(t, asOf, string(file))
			file = asOf.ReplaceAll(file, []byte(`"snapshot_as_of":"2030-01-01"`))
		}
		require.NoError(t, store.Write(ctx, path, file))
	}
}

// Months that are not one series fail validity: the audit cannot load them and
// the data is invalid, not merely unjudged (#840). Only a series read where it
// was before versions can mix them.
func TestAudit_AMixedSeriesIsInvalid(t *testing.T) {
	mixSPY(t)
	ctx := context.Background()
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 3, 28, 0), To: utc(2024, 4, 2, 0)}

	got, err := Audit(ctx, nil, req)

	require.ErrorIs(t, err, ErrAuditFailed)
	assert.Contains(t, got.Instruments[0].LoadError, "not one series")
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageInvalid}, got.Instruments[0].Qualification)
}

// A failed audit load that cannot be read again is unknown; cancellation is an
// error, never a state.
func TestQualifyAudit_WhatCannotBeReadIsUnknown(t *testing.T) {
	storetest.Root(t)
	failed := SeriesResult{Instrument: "EURUSD", Err: errors.New("read failed")}
	req := auditReq("EURUSD")
	req.Interval = "m1" // no load reads it
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	got, err := qualifyAudit(context.Background(), nil, req, SourceOANDA, failed, mdservice.Validations{})
	_, cerr := qualifyAudit(cancelled, nil, auditReq("EURUSD"), SourceOANDA, failed, mdservice.Validations{})

	require.NoError(t, err)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown}, got)
	assert.ErrorIs(t, cerr, context.Canceled)
}
