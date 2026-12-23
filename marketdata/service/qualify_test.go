package service

import (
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

func TestQualify_ADateTheCalendarDoesNotCoverIsUnknown(t *testing.T) {
	open := time.Date(2024, 1, 9, 14, 30, 0, 0, time.UTC)
	req := QualifyRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		From: time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), To: open.AddDate(0, 0, 1), AsOf: open.AddDate(0, 0, 2)}
	got := loaded(open, open)
	got.Data = &DataInfo{AvailabilityPolicy: "us-equity-close-v2"}

	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, Qualify(req, got))
}
