package service

import (
	"fmt"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// The suspect-observation vocabulary of marketdata/service, so that the transport
// formats it without importing a domain service (ADR-091). The rule, its labels and
// its limits are defined there and in ADR-090 section 12.
// SuspectBar and SuspectReport are aliased as well as the labels because the
// transport cannot otherwise name them: AuditSuspect embeds SuspectReport, and a
// literal of it (in the renderer's tests) or a list of bars needs the type names.
type (
	SuspectReason        = mdservice.SuspectReason
	SuspectContext       = mdservice.SuspectContext
	SuspectBar           = mdservice.SuspectBar
	SuspectReport        = mdservice.SuspectReport
	SuspectReasonCounts  = mdservice.SuspectReasonCounts
	SuspectContextCounts = mdservice.SuspectContextCounts
)

// The reasons and contexts of a suspect bar.
const (
	SuspectFewQuotes      = mdservice.SuspectFewQuotes
	SuspectFlatBidAsk     = mdservice.SuspectFlatBidAsk
	SuspectRepeatedBidAsk = mdservice.SuspectRepeatedBidAsk

	SuspectRegular   = mdservice.SuspectRegular
	SuspectWeekOpen  = mdservice.SuspectWeekOpen
	SuspectWeekClose = mdservice.SuspectWeekClose
	SuspectYearEnd   = mdservice.SuspectYearEnd
)

// AuditSuspectLimit is how many suspect bars an instrument's audit report lists, in
// the order marketdata/service.Suspects gives (regular first, then week edges, then
// year-end). The counts are exact whatever it is, and Omitted says how many were
// left out. It is fixed: a bound on the report, not an option.
const AuditSuspectLimit = 100

// AuditSuspect is the suspect observations of one instrument's audit: the report of
// marketdata/service.Suspects for the bars the audit loaded (its counts are of those
// checked bars, not of the requested range, and there may be none), and how many
// canonical months were allowed to be bad or missing. It is a heuristic for review,
// not proof of a bad price, and nothing in it changes a bar, the audit's verdict or
// its exit code.
type AuditSuspect struct {
	SuspectReport
	// PartialMonths counts the canonical months of the range that were allowed to be
	// bad (--allow-bad: only their good bars were judged) or missing (--allow-missing:
	// no file). It counts partitions, nothing more: zero does not say that the range
	// is covered. Gaps inside the series, a missing tail, known holes and time before
	// the first data are not in it; the instrument's coverage state, gaps and missing
	// tail say those.
	PartialMonths int `json:"partial_months"`
}

// AuditSuspectSummary counts the suspect observations over every instrument of an
// audit that judged them.
type AuditSuspectSummary struct {
	// Judged counts the instruments whose loaded quote bars the check ran on (there
	// may have been none in the range); NotJudged those it did not run on.
	Judged    int `json:"instruments_judged"`
	NotJudged int `json:"instruments_not_judged"`
	// Checked, Flagged and Unjudged add up the instruments' counts (see
	// SuspectReport); PartialMonths adds up AuditSuspect.PartialMonths.
	Checked       int                  `json:"checked"`
	Flagged       int                  `json:"flagged"`
	Unjudged      int                  `json:"unjudged"`
	PartialMonths int                  `json:"partial_months"`
	ByReason      SuspectReasonCounts  `json:"by_reason"`
	ByContext     SuspectContextCounts `json:"by_context"`
}

// suspectSkipped says why an audit of source does not judge suspect observations,
// or is "" when it does: they are judged for OANDA quote series only, where
// Bar.Volume is OANDA's activity count. A trade-price series (stooq, alpaca,
// composite or databento) has no bid, ask or quote count.
func suspectSkipped(source string) string {
	if source == SourceOANDA {
		return ""
	}
	return "suspect observations are judged for OANDA quote series only; the " + source + " series has trade prices, not quotes"
}

// auditSuspects judges one OANDA instrument's loaded bars and records the result in
// ia and sum. It never fails the audit: an instrument whose series was not loaded,
// whose loaded data has trade prices (a trade partition stored under an OANDA
// instrument, even when none of its bars is in the range or all are cut), or whose
// check failed (the domain's guard against a trade price in a bar it judges), is shown
// as not judged with the reason, and its other findings stay.
func auditSuspects(interval string, r SeriesResult, ia *InstrumentAudit, sum *AuditSuspectSummary) {
	notJudged := func(reason string) {
		ia.SuspectNotJudged = reason
		sum.NotJudged++
	}
	if r.Err != nil {
		notJudged("the series was not loaded")
		return
	}
	if r.Data != nil { // a trade-price schema, even if its bars were all cut or none lies in the range
		notJudged("the loaded data has trade prices")
		return
	}
	rep, err := mdservice.Suspects(interval, r.Series.Bars, AuditSuspectLimit)
	if err != nil {
		notJudged(fmt.Sprintf("the check failed: %v", err))
		return
	}
	as := &AuditSuspect{SuspectReport: rep}
	for _, m := range r.Months {
		if m.State != MonthLoaded {
			as.PartialMonths++
		}
	}
	ia.Suspect = as
	sum.Judged++
	sum.Checked += rep.Checked
	sum.Flagged += rep.Flagged
	sum.Unjudged += rep.Unjudged
	sum.PartialMonths += as.PartialMonths
	sum.ByReason.FewQuotes += rep.ByReason.FewQuotes
	sum.ByReason.FlatBidAsk += rep.ByReason.FlatBidAsk
	sum.ByReason.RepeatedBidAsk += rep.ByReason.RepeatedBidAsk
	sum.ByContext.Regular += rep.ByContext.Regular
	sum.ByContext.WeekOpen += rep.ByContext.WeekOpen
	sum.ByContext.WeekClose += rep.ByContext.WeekClose
	sum.ByContext.YearEnd += rep.ByContext.YearEnd
}
