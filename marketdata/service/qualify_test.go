package service

import (
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
)

// 2024-01-09 is a Tuesday: every hour of it is expected.
func tuesday(h int) time.Time { return time.Date(2024, 1, 9, h, 0, 0, 0, time.UTC) }

func qualifyReq(from, to time.Time) QualifyRequest {
	return QualifyRequest{Source: "oanda", Instrument: "EURUSD", Interval: "h1", From: from, To: to, AsOf: tuesday(23)}
}

func month(y int, m time.Month, state MonthState) MonthStatus {
	return MonthStatus{Year: y, Month: m, State: state}
}

// loaded is January 2024 read, with bars observed from first to last.
func loaded(first, last time.Time, gaps ...Gap) LoadResult {
	return LoadResult{Months: []MonthStatus{month(2024, 1, Loaded)}, FirstBar: first, LastBar: last, Gaps: gaps}
}

func TestQualify_States(t *testing.T) {
	gap := func(kind GapKind) Gap { return Gap{Kind: kind, Start: tuesday(2), End: tuesday(4), Bars: 2} }
	whole := qualifyReq(tuesday(0), tuesday(6))
	unreadable := month(2024, 1, Stale)
	unreadable.Unreadable = true
	tests := []struct {
		name string
		req  QualifyRequest
		got  LoadResult
		want marketdata.Qualification
	}{
		{"every expected bar", whole, loaded(tuesday(0), tuesday(5)),
			marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"a closure is not missing", whole, loaded(tuesday(0), tuesday(5), gap(KnownClosure)),
			marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"a known hole", whole, loaded(tuesday(0), tuesday(5), gap(KnownHole)),
			marketdata.Qualification{State: marketdata.CoverageQualified, KnownHoleBars: 2}},
		{"an unexplained gap", whole, loaded(tuesday(0), tuesday(5), gap(Unexplained)),
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 2}},
		{"missing before the first bar", whole, loaded(tuesday(2), tuesday(5)),
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 2}},
		{"missing after the last bar", whole, loaded(tuesday(0), tuesday(2)),
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 3}},
		{"nothing after as of is expected", func() QualifyRequest { r := whole; r.AsOf = tuesday(3); return r }(),
			loaded(tuesday(0), tuesday(2)), marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"observed only does not judge the ends", func() QualifyRequest { r := whole; r.ObservedOnly = true; return r }(),
			loaded(tuesday(2), tuesday(3)), marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"a gap before the first selected bar is counted once", whole,
			loaded(tuesday(3), tuesday(5), Gap{Kind: Unexplained, Start: tuesday(1), End: tuesday(3), Bars: 2}),
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 3}},
		{"a month read with no bar in the range", whole, loaded(time.Time{}, time.Time{}),
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnexplainedBars: 6}},
		{"no bar observed, observed only", func() QualifyRequest { r := whole; r.ObservedOnly = true; return r }(),
			loaded(time.Time{}, time.Time{}), marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
		{"a weekend expects nothing", qualifyReq(time.Date(2024, 1, 6, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 7, 0, 0, 0, 0, time.UTC)),
			loaded(time.Time{}, time.Time{}), marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"a bad month", whole, LoadResult{Months: []MonthStatus{month(2024, 1, Bad)}, FirstBar: tuesday(0), LastBar: tuesday(5)},
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}},
		{"invalid over unexplained", whole, LoadResult{Months: []MonthStatus{month(2024, 1, Bad)}, FirstBar: tuesday(0), LastBar: tuesday(2)},
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1, UnexplainedBars: 3}},
		{"only a stale month", whole, LoadResult{Months: []MonthStatus{month(2024, 1, Stale)}},
			marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
		{"only an unreadable month", whole, LoadResult{Months: []MonthStatus{unreadable}},
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}},
		{"a stale month with bad records", whole, LoadResult{Months: []MonthStatus{{Year: 2024, Month: 1, State: Stale, Bad: 1}}},
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}},
		{"only bad records, observed only", func() QualifyRequest { r := whole; r.ObservedOnly = true; return r }(),
			LoadResult{Months: []MonthStatus{month(2024, 1, Bad)}},
			marketdata.Qualification{State: marketdata.CoverageInvalid, InvalidMonths: 1}},
		{"no month held", whole, LoadResult{Months: []MonthStatus{month(2024, 1, Missing)}},
			marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
		{"nothing examined", whole, LoadResult{},
			marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Qualify(tt.req, tt.got))
		})
	}
}

// A stale month's bars are not judged missing; bars missing outside it still are.
func TestQualify_AStaleMonthIsUnknownNotMissing(t *testing.T) {
	feb := func(h int) time.Time { return time.Date(2024, 2, 1, h, 0, 0, 0, time.UTC) }
	jan31 := func(h int) time.Time { return time.Date(2024, 1, 31, h, 0, 0, 0, time.UTC) }
	req := qualifyReq(jan31(20), feb(3))
	req.AsOf = feb(12)
	months := []MonthStatus{month(2024, 1, Loaded), month(2024, 2, Stale)}

	all := Qualify(req, LoadResult{Months: months, FirstBar: jan31(20), LastBar: jan31(23)})
	short := Qualify(req, LoadResult{Months: months, FirstBar: jan31(20), LastBar: jan31(21)})

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, all)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, UnknownMonths: 1, UnexplainedBars: 2}, short)

	// A gap that spans the stale month and bars on both sides of it.
	req = qualifyReq(jan31(22), time.Date(2024, 3, 1, 2, 0, 0, 0, time.UTC))
	req.ObservedOnly = true
	req.AsOf = time.Date(2024, 3, 12, 0, 0, 0, 0, time.UTC)
	mar := time.Date(2024, 3, 1, 1, 0, 0, 0, time.UTC)
	got := Qualify(req, LoadResult{
		Months:   []MonthStatus{month(2024, 1, Loaded), month(2024, 2, Stale), month(2024, 3, Loaded)},
		FirstBar: jan31(22), LastBar: mar,
		Gaps: []Gap{{Kind: Unexplained, Start: jan31(23), End: mar, Bars: 500}},
	})
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, UnknownMonths: 1, UnexplainedBars: 2}, got,
		"January 31 23:00 and March 1 00:00")
}

// Known holes outside the observed bars are counted, and are not unexplained.
func TestQualify_KnownHolesBeforeAndAfterTheObservedBars(t *testing.T) {
	// EURUSD h1 2007-01-08 23:00 to 2007-01-09 21:00 is on the list.
	at := func(d, h int) time.Time { return time.Date(2007, 1, d, h, 0, 0, 0, time.UTC) }
	months := []MonthStatus{month(2007, 1, Loaded)}
	req := qualifyReq(at(8, 22), at(9, 21))
	req.AsOf = at(20, 0)

	tail := Qualify(req, LoadResult{Months: months, FirstBar: at(8, 22), LastBar: at(8, 22)})
	req.To = at(9, 22)
	head := Qualify(req, LoadResult{Months: months, FirstBar: at(9, 21), LastBar: at(9, 21)})

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageQualified, KnownHoleBars: 22}, tail)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageIncomplete, KnownHoleBars: 22, UnexplainedBars: 1}, head,
		"22:00 on the 8th is expected; the holes are not")
}

// A known hole counts once its bar would be available, as an unexplained bar does:
// the bar opening at 23:00 is due at midnight.
func TestQualify_AKnownHoleCountsOnlyOnceItIsDue(t *testing.T) {
	at := func(d, h, m int) time.Time { return time.Date(2007, 1, d, h, m, 0, 0, time.UTC) }
	got := LoadResult{Months: []MonthStatus{month(2007, 1, Loaded)}, FirstBar: at(8, 22, 0), LastBar: at(8, 22, 0)}
	req := qualifyReq(at(8, 22, 0), at(9, 0, 0))

	req.AsOf = at(8, 23, 59)
	before := Qualify(req, got)
	req.AsOf = at(9, 0, 0)
	due := Qualify(req, got)

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageComplete}, before)
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageQualified, KnownHoleBars: 1}, due)
}

// No known hole is counted inside a stale month, at an end of the selection or
// between bars; the rest of a gap reaching into one still is.
func TestQualify_KnownHolesInAStaleMonthAreNotCounted(t *testing.T) {
	at := func(m time.Month, d, h int) time.Time { return time.Date(2007, m, d, h, 0, 0, 0, time.UTC) }
	stale := []MonthStatus{month(2007, 1, Stale), month(2007, 2, Loaded)}
	req := qualifyReq(at(1, 8, 23), at(2, 1, 1))
	req.AsOf = at(3, 1, 0)

	head := Qualify(req, LoadResult{Months: stale, FirstBar: at(2, 1, 0), LastBar: at(2, 1, 0)})

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, head)

	req = qualifyReq(at(1, 31, 22), at(3, 1, 1))
	req.AsOf = at(4, 1, 0)
	between := Qualify(req, LoadResult{Months: []MonthStatus{month(2007, 1, Loaded), month(2007, 2, Stale), month(2007, 3, Loaded)},
		FirstBar: at(1, 31, 22), LastBar: at(3, 1, 0),
		Gaps: []Gap{{Kind: KnownHole, Start: at(2, 1, 0), End: at(2, 2, 0), Bars: 24}}})

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, between)
}

// What the calendar does not cover is unknown, one count per month, and does not
// hide what is missing where it can judge, on either side of its edges.
func TestQualify_ADateTheCalendarDoesNotCoverIsUnknown(t *testing.T) {
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, time.UTC) }
	jan4 := at(1999, 1, 4, 14, 30) // the first session the calendar covers
	last := at(2028, 12, 29, 14, 30)
	for _, tt := range []struct {
		name        string
		from, to    time.Time
		first, last time.Time
		months      []MonthStatus
		want        marketdata.Qualification
	}{
		{"head only", at(1998, 11, 15, 0, 0), jan4.Add(time.Hour), jan4, jan4, []MonthStatus{month(1999, 1, Loaded)},
			marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 2}},
		{"head, and a session missing after the last bar", at(1998, 11, 15, 0, 0), at(1999, 1, 6, 0, 0), jan4, jan4, []MonthStatus{month(1999, 1, Loaded)},
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnknownMonths: 2, UnexplainedBars: 1}},
		{"exactly the first covered date", at(1999, 1, 1, 0, 0), jan4.Add(time.Hour), jan4, jan4, []MonthStatus{month(1999, 1, Loaded)},
			marketdata.Qualification{State: marketdata.CoverageComplete}},
		{"tail, and a session missing before the first bar", at(2028, 12, 28, 0, 0), at(2029, 2, 2, 0, 0), last, last, []MonthStatus{month(2028, 12, Loaded)},
			marketdata.Qualification{State: marketdata.CoverageIncomplete, UnknownMonths: 2, UnexplainedBars: 1}},
		{"a stale month outside is counted once", at(1998, 11, 15, 0, 0), jan4.Add(time.Hour), jan4, jan4,
			[]MonthStatus{month(1998, 11, Missing), month(1998, 12, Stale), month(1999, 1, Loaded)},
			marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := LoadResult{Months: tt.months, FirstBar: tt.first, LastBar: tt.last, Data: &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}}
			req := QualifyRequest{Source: "stooq", Instrument: "SPY", Interval: "d1", From: tt.from, To: tt.to, AsOf: at(2030, 1, 1, 0, 0)}

			assert.Equal(t, tt.want, Qualify(req, got))
		})
	}
}

// A month is unknown only when a session could open in the part of it selected,
// by the rule MissingTail follows.
func TestQualify_AnUncoveredMonthNeedsAPossibleOpening(t *testing.T) {
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, time.UTC) }
	complete := marketdata.Qualification{State: marketdata.CoverageComplete}
	unknown := marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}
	jan4, dec29 := at(1999, 1, 4, 14, 30), at(2028, 12, 29, 14, 30)
	never := at(2030, 1, 1, 0, 0)
	for _, tt := range []struct {
		name           string
		bar            time.Time
		from, to, asOf time.Time
		want           marketdata.Qualification
	}{
		{"to at the opening", dec29, dec29, at(2029, 1, 1, 14, 30), never, complete},
		{"to just after it", dec29, dec29, at(2029, 1, 1, 14, 30).Add(time.Nanosecond), never, unknown},
		{"as of at the opening", dec29, dec29, at(2029, 2, 1, 0, 0), at(2029, 1, 1, 14, 30), complete},
		{"from at the last uncovered opening", jan4, at(1998, 12, 31, 14, 30), jan4.Add(time.Hour), never, unknown},
		{"from just after it", jan4, at(1998, 12, 31, 14, 30).Add(time.Nanosecond), jan4.Add(time.Hour), never, complete},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}
			got := LoadResult{Months: []MonthStatus{month(tt.bar.Year(), tt.bar.Month(), Loaded)}, FirstBar: tt.bar, LastBar: tt.bar, Data: data}

			q := Qualify(QualifyRequest{Source: "stooq", Instrument: "SPY", Interval: "d1", From: tt.from, To: tt.to, AsOf: tt.asOf}, got)

			assert.Equal(t, tt.want, q)
		})
	}
}

// In a replay a gap between observed bars counts only the bars available by AsOf,
// from the instant each is (#848): for h1 quotes, d1 quotes and a trade series.
func TestQualify_AReplayCountsAGapsBarsOnlyOnceAvailable(t *testing.T) {
	at := func(m time.Month, d, h int) time.Time { return time.Date(2024, m, d, h, 0, 0, 0, time.UTC) }
	trade := &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}
	for _, tt := range []struct {
		name, source, instrument, interval string
		data                               *DataInfo
		first, last                        time.Time
		gap                                Gap
		due                                []time.Time // when each missing bar is available
	}{
		{"h1", "oanda", "EURUSD", "h1", nil, at(1, 9, 0), at(1, 9, 5),
			Gap{Kind: Unexplained, Start: at(1, 9, 2), End: at(1, 9, 4), Bars: 2},
			[]time.Time{at(1, 9, 3), at(1, 9, 4)}},
		{"d1", "oanda", "EURUSD", "d1", nil, at(1, 8, 22), at(1, 11, 22),
			Gap{Kind: Unexplained, Start: at(1, 9, 22), End: at(1, 11, 22), Bars: 2},
			[]time.Time{at(1, 10, 22), at(1, 11, 22)}},
		{"trade", "stooq", "SPY", "d1", trade, at(3, 25, 13), at(3, 28, 13),
			Gap{Kind: Unexplained, Start: time.Date(2024, 3, 26, 13, 30, 0, 0, time.UTC), End: time.Date(2024, 3, 28, 13, 30, 0, 0, time.UTC), Bars: 2},
			[]time.Time{at(3, 26, 20), at(3, 27, 20)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := LoadResult{Months: []MonthStatus{month(2024, tt.first.Month(), Loaded)}, FirstBar: tt.first, LastBar: tt.last,
				Gaps: []Gap{tt.gap}, Data: tt.data}
			req := QualifyRequest{Source: tt.source, Instrument: tt.instrument, Interval: tt.interval,
				From: tt.first, To: tt.last.Add(time.Hour), Replay: true}
			count := func(asOf time.Time) int {
				req.AsOf = asOf
				return Qualify(req, got).UnexplainedBars
			}

			for i, due := range tt.due {
				assert.Equal(t, i, count(due.Add(-time.Nanosecond)), "just before bar %d is available", i)
				assert.Equal(t, i+1, count(due), "at the instant bar %d is available", i)
			}

			// Without Replay the whole gap counts, whatever AsOf.
			req.Replay = false
			assert.Equal(t, len(tt.due), count(tt.first))
		})
	}
}

// A known hole between observed bars follows the same rule.
func TestQualify_AReplayCountsAGapsKnownHoleBarsOnlyOnceAvailable(t *testing.T) {
	at := func(d, h int) time.Time { return time.Date(2007, 1, d, h, 0, 0, 0, time.UTC) }
	req := qualifyReq(at(8, 22), at(9, 22))
	got := LoadResult{Months: []MonthStatus{month(2007, 1, Loaded)}, FirstBar: at(8, 22), LastBar: at(9, 21),
		Gaps: []Gap{{Kind: KnownHole, Start: at(8, 23), End: at(9, 21), Bars: 22}}}
	req.Replay, req.AsOf = true, at(9, 0)

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageQualified, KnownHoleBars: 1}, Qualify(req, got))
}

// A replay leaves out every month that starts after AsOf, whatever its state; one
// that starts at or before it counts (#848).
func TestQualify_AReplayIgnoresMonthsStartingAfterAsOf(t *testing.T) {
	feb := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	unreadable := month(2024, 2, Stale)
	unreadable.Unreadable = true
	for name, later := range map[string]MonthStatus{
		"bad": month(2024, 2, Bad), "stale": month(2024, 2, Stale), "unreadable": unreadable,
		"missing": month(2024, 2, Missing),
	} {
		t.Run(name, func(t *testing.T) {
			got := loaded(tuesday(0), tuesday(5))
			got.Months = append(got.Months, later)
			months := slices.Clone(got.Months)
			req := qualifyReq(tuesday(0), feb.AddDate(0, 1, 0))
			req.Replay, req.AsOf = true, tuesday(6)

			assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageComplete}, Qualify(req, got))
			assert.False(t, req.Ignores(got.Months[0]), "the month containing AsOf")
			assert.True(t, req.Ignores(later))
			assert.Equal(t, months, got.Months, "the caller's load is not changed")

			req.AsOf = feb.Add(-time.Nanosecond)
			assert.True(t, req.Ignores(later))
			req.AsOf = feb
			assert.False(t, req.Ignores(later), "a month starting at AsOf does not start after it")
			req.AsOf, req.Replay = tuesday(6), false
			assert.False(t, req.Ignores(later))
		})
	}
}

// With no month starting by AsOf nothing was examined.
func TestQualify_AReplayOfASelectionStartingInALaterMonthIsUnknown(t *testing.T) {
	req := qualifyReq(time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC))
	req.Replay, req.AsOf = true, tuesday(6)

	got := Qualify(req, LoadResult{Months: []MonthStatus{month(2024, 2, Bad)}})

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, got)
}
