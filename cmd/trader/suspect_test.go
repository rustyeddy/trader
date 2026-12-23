package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/service"
	"github.com/stretchr/testify/assert"
)

func render(r service.AuditReport) string {
	var out strings.Builder
	writeAuditText(func(f string, a ...any) { fmt.Fprintf(&out, f, a...) }, r)
	return out.String()
}

func suspectBars(n int, ctx service.SuspectContext, at time.Time) []service.SuspectBar {
	var bs []service.SuspectBar
	for i := 0; i < n; i++ {
		bs = append(bs, service.SuspectBar{Time: at.Add(time.Duration(i) * time.Hour), Quotes: 1, Reasons: []service.SuspectReason{service.SuspectFewQuotes, service.SuspectFlatBidAsk}, Context: ctx})
	}
	return bs
}

func judged(name string, s service.AuditSuspect) service.InstrumentAudit {
	return service.InstrumentAudit{SeriesStatus: service.SeriesStatus{Instrument: name, Bars: 100}, OK: true, Suspect: &s}
}

func oneReport(ia ...service.InstrumentAudit) service.AuditReport {
	sum := &service.AuditSuspectSummary{}
	for _, i := range ia {
		if i.SuspectNotJudged != "" {
			sum.NotJudged++
		}
		if s := i.Suspect; s != nil {
			sum.Judged++
			sum.Checked += s.Checked
			sum.Flagged += s.Flagged
			sum.Unjudged += s.Unjudged
			sum.PartialMonths += s.PartialMonths
			sum.ByContext.Regular += s.ByContext.Regular
			sum.ByContext.WeekOpen += s.ByContext.WeekOpen
			sum.ByContext.WeekClose += s.ByContext.WeekClose
			sum.ByContext.YearEnd += s.ByContext.YearEnd
		}
	}
	return service.AuditReport{OK: true, Instruments: ia, Summary: service.AuditSummary{Suspect: sum}}
}

func TestWriteSuspectText_OneInstrumentListsItsBarsRegularFirstAndSaysWhatTheyAre(t *testing.T) {
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 136785, Flagged: 3,
		ByReason:  service.SuspectReasonCounts{FewQuotes: 3, FlatBidAsk: 2, RepeatedBidAsk: 1},
		ByContext: service.SuspectContextCounts{Regular: 1, WeekOpen: 1, YearEnd: 1},
		Bars: []service.SuspectBar{
			{Time: utc(2019, 10, 21, 0), Quotes: 2, Reasons: []service.SuspectReason{service.SuspectFewQuotes, service.SuspectFlatBidAsk, service.SuspectRepeatedBidAsk}, Context: service.SuspectRegular},
			{Time: utc(2024, 1, 14, 22), Quotes: 1, Reasons: []service.SuspectReason{service.SuspectFewQuotes}, Context: service.SuspectWeekOpen},
			{Time: utc(2005, 12, 26, 14), Quotes: 2, Reasons: []service.SuspectReason{service.SuspectFewQuotes}, Context: service.SuspectYearEnd}}}}

	out := render(oneReport(judged("GBPUSD", s)))

	assert.Contains(t, out, "  suspect observations: 3 of 136785 checked bars flagged (regular 1, week edge 1, year end 1); few quotes 3, flat bid and ask 2, repeated bid and ask 1\n")
	assert.Contains(t, out, "    2019-10-21T00:00:00Z  2 quotes  few quotes, flat bid and ask, same bid and ask as the previous bar\n")
	assert.Contains(t, out, "    2024-01-14T22:00:00Z  1 quote  few quotes  [week open]\n")
	assert.Contains(t, out, "    2005-12-26T14:00:00Z  2 quotes  few quotes  [year-end window]\n")
	assert.Less(t, strings.Index(out, "2019-10-21"), strings.Index(out, "2005-12-26"), "regular before the quiet-hour ones")
	assert.Contains(t, out, "suspect observations: 3 of 136785 checked bars flagged in 1 instrument (regular 1, week edge 1, year end 1)\n")
	assert.Contains(t, out, "note: suspect observations are heuristics for review, not proof of a bad price; they change no bar, verdict or exit code\n")
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "suspect") || strings.HasPrefix(l, "    20") {
			assert.NotContains(t, l, "stale")
		}
	}
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"), "the verdict is the audit's own")
}

func TestWriteSuspectText_SeveralInstrumentsGiveALineEachAndNoRows(t *testing.T) {
	a := judged("EURUSD", service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 100, Flagged: 5, ByContext: service.SuspectContextCounts{Regular: 2, YearEnd: 3},
		ByReason: service.SuspectReasonCounts{FewQuotes: 5}, Bars: suspectBars(5, service.SuspectRegular, utc(2024, 1, 9, 0))}})
	b := judged("GBPUSD", service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 100}})
	c := judged("USDJPY", service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 100, Flagged: 1, ByContext: service.SuspectContextCounts{WeekClose: 1},
		ByReason: service.SuspectReasonCounts{FewQuotes: 1}, Bars: suspectBars(1, service.SuspectWeekClose, utc(2024, 1, 12, 21))}})

	out := render(oneReport(a, b, c))

	assert.Contains(t, out, "  suspect observations: 5 of 100 checked bars flagged (regular 2, week edge 0, year end 3); few quotes 5, flat bid and ask 0, repeated bid and ask 0\n")
	assert.Contains(t, out, "  suspect observations: 1 of 100 checked bars flagged (regular 0, week edge 1, year end 0)")
	assert.NotContains(t, out, "    2024-01-09T00:00:00Z", "no bar rows for several instruments")
	assert.Equal(t, 2, strings.Count(out, "  suspect observations: "), "a clean, complete instrument has no line")
	assert.Contains(t, out, "suspect observations: 6 of 300 checked bars flagged in 3 instruments (regular 2, week edge 1, year end 3); audit one instrument to list its bars\n")
}

func TestWriteSuspectText_ListsTenAndSaysHowManyMore(t *testing.T) {
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 5000, Flagged: 130, ByContext: service.SuspectContextCounts{Regular: 130},
		ByReason: service.SuspectReasonCounts{FewQuotes: 130}, Bars: suspectBars(service.AuditSuspectLimit, service.SuspectRegular, utc(2024, 1, 8, 0)), Omitted: 30}}

	out := render(oneReport(judged("EURUSD", s)))

	assert.Equal(t, suspectRowsShown, strings.Count(out, "    2024-01-"), "ten rows")
	assert.Contains(t, out, "    and 120 more not shown (--format json lists up to 100)\n")
	assert.Contains(t, out, "130 of 5000 checked bars flagged")
}

func TestWriteSuspectText_AnIncompleteReportIsNeverShownAsClean(t *testing.T) {
	// Nothing flagged, but 2 bars had no bid or ask and a month was not loaded in full.
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 40, Unjudged: 2}, PartialMonths: 1}

	out := render(oneReport(judged("EURUSD", s)))

	assert.Contains(t, out, "  suspect observations: 0 of 40 checked bars flagged (regular 0, week edge 0, year end 0); 2 bars with a bid or ask missing, their prices not judged; 1 month not loaded in full, so not all judged\n")
	assert.Contains(t, out, "suspect observations: 0 of 40 checked bars flagged in 1 instrument (regular 0, week edge 0, year end 0); 2 bars with a bid or ask missing, their prices not judged; 1 month not loaded in full, so not all judged\n")
}

func TestWriteSuspectText_AnInstrumentNotJudgedSaysWhy(t *testing.T) {
	bad := service.InstrumentAudit{SeriesStatus: service.SeriesStatus{Instrument: "EURUSD"}, OK: true, SuspectNotJudged: "the check failed: a trade price"}
	good := judged("GBPUSD", service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 10}})

	out := render(oneReport(bad, good))

	assert.Contains(t, out, "  suspect observations: not judged: the check failed: a trade price\n")
	assert.Contains(t, out, "suspect observations: 0 of 10 checked bars flagged in 1 instrument (regular 0, week edge 0, year end 0); 1 instrument not judged\n")
	assert.True(t, strings.HasSuffix(out, "audit: OK\n"))
}

func TestWriteSuspectText_ASourceThatIsNotJudgedIsNotShownAsZero(t *testing.T) {
	r := service.AuditReport{OK: true, SuspectSkipped: "suspect observations are judged for OANDA quote series only; the stooq series has trade prices, not quotes",
		Instruments: []service.InstrumentAudit{{SeriesStatus: service.SeriesStatus{Instrument: "SPY", Bars: 2}, OK: true}}}

	out := render(r)

	assert.Contains(t, out, "note: suspect observations not judged: suspect observations are judged for OANDA quote series only")
	assert.NotContains(t, out, "bars flagged")
}

func TestWriteSuspectText_NoCheckedBarsIsNeverShownAsClean(t *testing.T) {
	// A loaded range with no regular-session bar: nothing was judged, and 0 of 0 would look clean.
	empty := judged("EURUSD", service.AuditSuspect{})
	partial := judged("GBPUSD", service.AuditSuspect{PartialMonths: 2})
	good := judged("USDJPY", service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 10}})

	one := render(oneReport(empty))
	assert.Contains(t, one, "  suspect observations: no regular-session bars checked\n")
	assert.Contains(t, one, "\nsuspect observations: no regular-session bars checked in 1 instrument\n")
	assert.NotContains(t, one, "0 of 0")

	two := render(oneReport(partial, good))
	assert.Contains(t, two, "  suspect observations: no regular-session bars checked; 2 months not loaded in full, so not all judged\n")
	assert.Contains(t, two, "suspect observations: 0 of 10 checked bars flagged in 2 instruments")
	assert.Equal(t, 1, strings.Count(two, "  suspect observations: "), "a clean instrument has no line of its own")
}

func TestWriteSuspectText_OneBarSaysBarNotBars(t *testing.T) {
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 1, Flagged: 1, ByContext: service.SuspectContextCounts{Regular: 1},
		ByReason: service.SuspectReasonCounts{FewQuotes: 1}, Bars: suspectBars(1, service.SuspectRegular, utc(2024, 1, 9, 10))}}

	out := render(oneReport(judged("EURUSD", s)))

	assert.Contains(t, out, "  suspect observations: 1 of 1 checked bar flagged (")
	assert.Contains(t, out, "suspect observations: 1 of 1 checked bar flagged in 1 instrument")
	assert.NotContains(t, out, "1 checked bars")
}

func TestWriteSuspectText_OneMissingSideIsSingular(t *testing.T) {
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 5, Unjudged: 1}}

	out := render(oneReport(judged("EURUSD", s)))

	assert.Contains(t, out, "; 1 bar with a bid or ask missing, their prices not judged")
}

func TestWriteSuspectText_ElevenFlagsListTenAndOneMore(t *testing.T) {
	s := service.AuditSuspect{SuspectReport: service.SuspectReport{Checked: 500, Flagged: 11, ByContext: service.SuspectContextCounts{Regular: 11},
		Bars: suspectBars(11, service.SuspectRegular, utc(2024, 1, 8, 0))}}

	out := render(oneReport(judged("EURUSD", s)))

	assert.Equal(t, 10, strings.Count(out, "    2024-01-"))
	assert.Contains(t, out, "    and 1 more not shown (--format json lists up to 100)\n")
}

func TestWriteSuspectText_NothingJudgedIsNotShownAsNothingChecked(t *testing.T) {
	bad := service.InstrumentAudit{SeriesStatus: service.SeriesStatus{Instrument: "EURUSD"}, OK: true, SuspectNotJudged: "the loaded data has trade prices"}

	out := render(oneReport(bad))

	assert.Contains(t, out, "suspect observations: 1 instrument not judged\n")
	assert.NotContains(t, out, "no regular-session bars checked")
	assert.NotContains(t, out, "0 instruments")
}
