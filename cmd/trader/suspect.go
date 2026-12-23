package main

import (
	"fmt"
	"strings"

	"github.com/rustyeddy/trader/service"
)

// suspectRowsShown is how many suspect bars the text lists for an audit of one
// instrument; an audit of several lists none and gives one line each. The JSON
// carries up to service.AuditSuspectLimit per instrument.
const suspectRowsShown = 10

// writeSuspectText prints one instrument's suspect observations: a line that is
// always there when something is not as complete as it looks (a flag, a bar whose
// prices could not be judged, a month allowed to be missing or bad, no bar checked
// at all) or the check did not run, nothing for a clean report of checked bars, and,
// when list is set, the first of the flagged bars, regular ones before the
// quiet-hour ones. The counts are of the checked bars, not of the requested range.
func writeSuspectText(say func(string, ...any), ia service.InstrumentAudit, list bool) {
	if ia.SuspectNotJudged != "" {
		say("  suspect observations: not judged: %s\n", ia.SuspectNotJudged)
		return
	}
	s := ia.Suspect
	if s == nil || (s.Checked > 0 && s.Flagged == 0 && s.Unjudged == 0 && s.PartialMonths == 0) {
		return
	}
	say("  suspect observations: %s\n", suspectCounts(s.Checked, s.Flagged, "", s.ByContext, s.ByReason, s.Unjudged, s.PartialMonths))
	if !list {
		return
	}
	for i, b := range s.Bars {
		if i == suspectRowsShown {
			break
		}
		say("    %s  %s  %s%s\n", b.Time.Format("2006-01-02T15:04:05Z"), plural(b.Quotes, "quote"), suspectReasonsText(b.Reasons), suspectContextText(b.Context))
	}
	if more := s.Flagged - min(len(s.Bars), suspectRowsShown); more > 0 {
		say("    and %d more not shown (--format json lists up to %d)\n", more, service.AuditSuspectLimit)
	}
}

// writeSuspectTotal prints the suspect observations of the whole audit, after the
// total line, and the note that says what they are.
func writeSuspectTotal(say func(string, ...any), r service.AuditReport) {
	if r.SuspectSkipped != "" {
		say("note: suspect observations not judged: %s\n", r.SuspectSkipped)
		return
	}
	s := r.Summary.Suspect
	if s == nil {
		return
	}
	if s.Judged == 0 {
		say("suspect observations: %s not judged\n", plural(s.NotJudged, "instrument"))
		say("note: suspect observations are heuristics for review, not proof of a bad price; they change no bar, verdict or exit code\n")
		return
	}
	line := "suspect observations: " + suspectCounts(s.Checked, s.Flagged, " in "+plural(s.Judged, "instrument"), s.ByContext, service.SuspectReasonCounts{}, s.Unjudged, s.PartialMonths)
	if s.NotJudged > 0 {
		line += fmt.Sprintf("; %s not judged", plural(s.NotJudged, "instrument"))
	}
	if s.Flagged > 0 && len(r.Instruments) > 1 {
		line += "; audit one instrument to list its bars"
	}
	say("%s\n", line)
	say("note: suspect observations are heuristics for review, not proof of a bad price; they change no bar, verdict or exit code\n")
}

// suspectCounts is the text of a suspect line after its label: how many of the
// checked bars are flagged (or that none was checked, which is not a clean result),
// then the context split, the reasons when given, and what was not judged or not
// loaded in full. in names the instruments, for the total.
func suspectCounts(checked, flagged int, in string, c service.SuspectContextCounts, r service.SuspectReasonCounts, unjudged, partial int) string {
	if checked == 0 {
		return "no regular-session bars checked" + in + suspectIncomplete(unjudged, partial)
	}
	s := fmt.Sprintf("%d of %s flagged%s (regular %d, week edge %d, year end %d)", flagged, plural(checked, "checked bar"), in, c.Regular, c.WeekOpen+c.WeekClose, c.YearEnd)
	if r != (service.SuspectReasonCounts{}) {
		s += fmt.Sprintf("; few quotes %d, flat bid and ask %d, repeated bid and ask %d", r.FewQuotes, r.FlatBidAsk, r.RepeatedBidAsk)
	}
	return s + suspectIncomplete(unjudged, partial)
}

// suspectIncomplete says what the counts leave out: bars with a bid or ask missing,
// and canonical months allowed to be bad or missing. It says nothing of gaps, a
// missing tail or known holes; the coverage state does.
func suspectIncomplete(unjudged, partial int) string {
	var s string
	if unjudged > 0 {
		s += fmt.Sprintf("; %s with a bid or ask missing, their prices not judged", plural(unjudged, "bar"))
	}
	if partial > 0 {
		s += fmt.Sprintf("; %s not loaded in full, so not all judged", plural(partial, "month"))
	}
	return s
}

func suspectReasonsText(rs []service.SuspectReason) string {
	words := make([]string, len(rs))
	for i, r := range rs {
		switch r {
		case service.SuspectFewQuotes:
			words[i] = "few quotes"
		case service.SuspectFlatBidAsk:
			words[i] = "flat bid and ask"
		case service.SuspectRepeatedBidAsk:
			words[i] = "same bid and ask as the previous bar"
		default:
			words[i] = string(r)
		}
	}
	return strings.Join(words, ", ")
}

func suspectContextText(c service.SuspectContext) string {
	switch c {
	case service.SuspectRegular, "":
		return ""
	case service.SuspectWeekOpen:
		return "  [week open]"
	case service.SuspectWeekClose:
		return "  [week close]"
	case service.SuspectYearEnd:
		return "  [year-end window]"
	}
	return "  [" + string(c) + "]"
}

func plural[N ~int | ~int64](n N, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
