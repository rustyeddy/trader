package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// movingRec is an hourly record whose prices move and differ from every other
// k, with the given quote count: nothing about it is suspect unless quotes are few.
func movingRec(at time.Time, k int, quotes int64) oanda.Record {
	n := 10000 + (k%900)*7
	p := func(d int) num.Price { return num.MustParsePrice(fmt.Sprintf("1.%05d", n+d)) }
	return oanda.Record{Time: at, BidOpen: p(0), BidHigh: p(30), BidLow: p(-5), BidClose: p(10),
		AskOpen: p(10), AskHigh: p(40), AskLow: p(5), AskClose: p(20), Volume: quotes, Complete: true}
}

// regularHours returns n consecutive hours from start, leaving out the weekly close
// (winter: Friday from 22:00 UTC to Sunday 21:00 UTC) so the series has no gap.
func regularHours(start time.Time, n int) []time.Time {
	var out []time.Time
	for at := start; len(out) < n; at = at.Add(time.Hour) {
		if wd := at.Weekday(); wd == time.Saturday || (wd == time.Friday && at.Hour() >= 22) || (wd == time.Sunday && at.Hour() < 22) {
			continue
		}
		out = append(out, at)
	}
	return out
}

// buildSeries publishes records of one symbol (January 2024) as raw and canonical.
func buildSeries(t *testing.T, symbol string, recs []oanda.Record) {
	t.Helper()
	putRaw(t, symbol, 2024, time.January, recs...)
	require.NoError(t, BuildCanonical(context.Background(), nil, janToMar(symbol), nil))
}

// weekFixture is Friday 2024-01-12 12:00 UTC to Monday 06:00 UTC across a weekend;
// quotes decides how many quotes each hour has. The bars are moving, so a bar is
// suspect only when its quotes are few.
func weekFixture(quotes func(at time.Time) int64) []oanda.Record {
	var recs []oanda.Record
	for i, at := range regularHours(utc(2024, 1, 12, 12), 10+8) {
		recs = append(recs, movingRec(at, i, quotes(at)))
	}
	return recs
}

func janAudit(instruments ...string) AuditRequest {
	return AuditRequest{Instruments: instruments, Interval: "h1", From: utc(2024, 1, 12, 12), To: utc(2024, 1, 15, 6)}
}

func thinEdges(at time.Time) int64 {
	switch at {
	case utc(2024, 1, 12, 21), utc(2024, 1, 14, 22): // the scheduled Friday 16:00 and Sunday 17:00 New York hours
		return 2
	case utc(2024, 1, 15, 3):
		return 3
	}
	return 500
}

func TestAudit_SuspectObservationsAreListedRegularFirstAndNeverChangeTheVerdict(t *testing.T) {
	storetest.Root(t)
	buildSeries(t, "EURUSD", weekFixture(thinEdges))
	buildSeries(t, "GBPUSD", weekFixture(func(time.Time) int64 { return 500 })) // the same prices and nothing thin

	got, err := Audit(context.Background(), nil, janAudit("EURUSD", "GBPUSD"))

	require.NoError(t, err)
	eur, gbp := got.Instruments[0], got.Instruments[1]
	require.NotNil(t, eur.Suspect)
	s := eur.Suspect
	assert.Equal(t, 18, s.Checked)
	assert.Equal(t, 3, s.Flagged)
	assert.Equal(t, SuspectReasonCounts{FewQuotes: 3}, s.ByReason)
	assert.Equal(t, SuspectContextCounts{Regular: 1, WeekOpen: 1, WeekClose: 1}, s.ByContext)
	require.Len(t, s.Bars, 3)
	assert.Equal(t, []SuspectContext{SuspectRegular, SuspectWeekClose, SuspectWeekOpen}, []SuspectContext{s.Bars[0].Context, s.Bars[1].Context, s.Bars[2].Context},
		"the regular bar first, then the week edges in time order")
	assert.Equal(t, utc(2024, 1, 15, 3), s.Bars[0].Time)
	assert.Equal(t, int64(3), s.Bars[0].Quotes)
	assert.Zero(t, s.Unjudged)
	assert.Zero(t, s.PartialMonths)

	// The same prices with nothing thin: flags are the only difference. Verdict, state and
	// everything else of the audit agree.
	require.NotNil(t, gbp.Suspect)
	assert.Zero(t, gbp.Suspect.Flagged)
	assert.True(t, got.OK)
	assert.Equal(t, gbp.OK, eur.OK)
	assert.Equal(t, counts(gbp.Qualification), counts(eur.Qualification))
	assert.Equal(t, gbp.Gaps, eur.Gaps)
	assert.Equal(t, gbp.MissingTail, eur.MissingTail)
	require.Len(t, eur.Months, 1)
	assert.Equal(t, gbp.Months[0].State, eur.Months[0].State)
	assert.Equal(t, gbp.Months[0].Good, eur.Months[0].Good)
	assert.Equal(t, 3, got.Summary.Suspect.Flagged)
	assert.Equal(t, 2, got.Summary.Suspect.Judged)
	assert.Equal(t, AuditSuspectSummary{Judged: 2, Checked: 36, Flagged: 3, ByReason: SuspectReasonCounts{FewQuotes: 3},
		ByContext: SuspectContextCounts{Regular: 1, WeekOpen: 1, WeekClose: 1}}, *got.Summary.Suspect)
}

func TestAudit_AQuietMarketIsNotFlaggedButIsStillReportedAsJudged(t *testing.T) {
	storetest.Root(t)
	// Eight quotes an hour, moving prices: a thin market that no rule flags (4 is already more than 3).
	buildSeries(t, "EURUSD", weekFixture(func(time.Time) int64 { return 8 }))

	got, err := Audit(context.Background(), nil, janAudit("EURUSD"))

	require.NoError(t, err)
	ia := got.Instruments[0]
	require.NotNil(t, ia.Suspect)
	assert.Equal(t, 18, ia.Suspect.Checked)
	assert.Zero(t, ia.Suspect.Flagged)
	assert.Empty(t, ia.Suspect.Bars)
	assert.NotNil(t, ia.Suspect.Bars, "an empty list, not a missing one")
	assert.Empty(t, ia.SuspectNotJudged)
	data, err := json.Marshal(ia)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"suspect_observations":{"few_quotes_max":3,"checked":18,"flagged":0,"unjudged":0,`)
}

func TestAudit_ATradeSeriesAndTheManifestAreNotJudgedAtAll(t *testing.T) {
	storetest.Root(t)
	buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))
	req := AuditRequest{Source: SourceStooq, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 4, 2, 0)}

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	assert.Contains(t, got.SuspectSkipped, "OANDA quote series only")
	assert.Contains(t, got.SuspectSkipped, "stooq")
	assert.Nil(t, got.Summary.Suspect, "not zero: not judged")
	assert.Nil(t, got.Instruments[0].Suspect)
	assert.Empty(t, got.Instruments[0].SuspectNotJudged)

	// The manifest audits observed data only: nothing is judged and nothing is claimed.
	buildSeries(t, "EURUSD", weekFixture(thinEdges))
	obs := janAudit("EURUSD")
	obs.observedOnly = true
	got, err = Audit(context.Background(), nil, obs)
	require.NoError(t, err)
	assert.Nil(t, got.Instruments[0].Suspect)
	assert.Nil(t, got.Summary.Suspect)
	assert.Empty(t, got.SuspectSkipped)
}

func TestAudit_ASeriesThatDidNotLoadIsNotJudgedAndKeepsItsOtherFindings(t *testing.T) {
	storetest.Root(t)
	// A gap the calendar does not explain fails a strict load.
	recs := weekFixture(thinEdges)
	buildSeries(t, "EURUSD", append(recs[:5:5], recs[8:]...))
	buildSeries(t, "GBPUSD", weekFixture(thinEdges))

	got, err := Audit(context.Background(), nil, janAudit("EURUSD", "GBPUSD"))

	require.ErrorIs(t, err, ErrAuditFailed)
	eur, gbp := got.Instruments[0], got.Instruments[1]
	assert.False(t, eur.OK)
	assert.NotEmpty(t, eur.LoadError)
	assert.NotEmpty(t, eur.Gaps)
	assert.Nil(t, eur.Suspect)
	assert.Equal(t, "the series was not loaded", eur.SuspectNotJudged)
	assert.True(t, gbp.OK)
	require.NotNil(t, gbp.Suspect)
	assert.Equal(t, 3, gbp.Suspect.Flagged)
	assert.Equal(t, 1, got.Summary.Suspect.NotJudged)
	assert.Equal(t, 1, got.Summary.Suspect.Judged)
	assert.Equal(t, 1, got.Summary.InstrumentsFailing, "only the gap fails the audit")
}

// relabelTrade stores the canonical Stooq SPY month of month (built from rows) under
// oanda/EURUSD: a wrongly labelled file that loads as a series with trade prices.
func relabelTrade(t *testing.T, month time.Time, rows ...string) {
	t.Helper()
	buildSPY(t, rows...)
	file, err := store.Read(currentPath(t, SourceStooq, "SPY", month))
	require.NoError(t, err)
	file = bytes.Replace(file, []byte("provider=stooq symbol=SPY"), []byte("provider=oanda symbol=EURUSD"), 1)
	path := fmt.Sprintf("oanda/canonical/EURUSD/%04d/%02d/EURUSD-%04d-%02d-d1.csv", month.Year(), int(month.Month()), month.Year(), int(month.Month()))
	require.NoError(t, store.Write(context.Background(), path, file))
}

// buildNeighbour publishes three good d1 bars of GBPUSD, at 22:00 UTC on the given
// days of month, as raw and canonical.
func buildNeighbour(t *testing.T, month time.Time, days ...int) {
	t.Helper()
	var good []oanda.Record
	for i, d := range days {
		good = append(good, movingRec(utc(month.Year(), month.Month(), d, 22), i, 500))
	}
	key := oanda.PartitionKey{Symbol: "GBPUSD", Interval: oanda.RawD1, Year: month.Year(), Month: month.Month()}
	require.NoError(t, oanda.WritePartition(context.Background(), key, good, true))
	req := BuildRequest{Instruments: []string{"GBPUSD"}, Interval: "d1", From: month, To: month.AddDate(0, 1, 0), BuiltAt: utc(2026, 11, 15, 12)}
	require.NoError(t, BuildCanonical(context.Background(), nil, req, nil))
}

// A trade partition stored under an OANDA instrument is a wrongly labelled file. It
// is refused as an unsupported series whatever its bars (a Friday bar, or no row in
// the requested range at all), so that instrument is not judged, and the other one
// in the same audit is judged normally.
func TestAudit_ATradePartitionUnderAnOANDAInstrumentIsNotJudgedWhateverItsBars(t *testing.T) {
	cases := []struct {
		name     string
		rows     []string
		month    time.Time
		days     []int
		from, to time.Time
	}{
		{"a thursday bar", []string{stooqRow("20240328", "10"), stooqRow("20240401", "20")}, utc(2024, 3, 1, 0), []int{5, 6, 7}, utc(2024, 3, 1, 0), utc(2024, 3, 29, 0)},
		{"a friday bar", []string{stooqRow("20240112", "10")}, utc(2024, 1, 1, 0), []int{9, 10, 11}, utc(2024, 1, 8, 0), utc(2024, 1, 14, 0)},
		{"no row in the range", []string{stooqRow("20240328", "10")}, utc(2024, 3, 1, 0), []int{5, 6, 7}, utc(2024, 3, 5, 0), utc(2024, 3, 8, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			relabelTrade(t, tc.month, tc.rows...)
			buildNeighbour(t, tc.month, tc.days...)
			req := AuditRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "d1", From: tc.from, To: tc.to, AllowMissing: true}

			got, aerr := Audit(context.Background(), nil, req)

			require.ErrorIs(t, aerr, ErrAuditFailed)
			require.Len(t, got.Instruments, 2)
			eur, gbp := got.Instruments[0], got.Instruments[1]
			assert.False(t, eur.OK)
			assert.Nil(t, eur.Suspect, "a series with trade prices is never counted as judged")
			assert.Equal(t, "the series was not loaded", eur.SuspectNotJudged)
			assert.Contains(t, eur.LoadError, mdservice.ErrUnsupportedSeries.Error())
			assert.Empty(t, gbp.LoadError)
			assert.True(t, gbp.OK)
			require.NotNil(t, gbp.Suspect, "the other instrument is judged")
			assert.Equal(t, 3, gbp.Suspect.Checked)
			assert.Empty(t, gbp.SuspectNotJudged)
			assert.Equal(t, 1, got.Summary.Suspect.Judged)
			assert.Equal(t, 1, got.Summary.Suspect.NotJudged)
			assert.Equal(t, 3, got.Summary.Suspect.Checked)
		})
	}
}

// There is no default calendar: trade data of a series with no profile is an error
// in a load and in an audit, with one bar or several, whether or not missing data
// is allowed.
func TestAudit_TradeDataOfAnUnprofiledSeriesIsUnsupported(t *testing.T) {
	cases := []struct {
		name string
		rows []string
	}{
		{"one bar", []string{stooqRow("20240328", "10")}},
		{"two bars", []string{stooqRow("20240327", "10"), stooqRow("20240328", "10")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storetest.Root(t)
			relabelTrade(t, utc(2024, 3, 1, 0), tc.rows...)
			from, to := utc(2024, 3, 1, 0), utc(2024, 3, 29, 0)

			for _, allowMissing := range []bool{false, true} {
				_, lerr := mdservice.Load(context.Background(), mdservice.LoadRequest{Source: "oanda", Instrument: "EURUSD", Interval: "d1",
					From: from, To: to, AllowMissing: allowMissing})
				assert.ErrorIs(t, lerr, mdservice.ErrUnsupportedSeries, "AllowMissing %t", allowMissing)

				got, aerr := Audit(context.Background(), nil, AuditRequest{Instruments: []string{"EURUSD"}, Interval: "d1",
					From: from, To: to, AllowMissing: allowMissing})

				require.ErrorIs(t, aerr, ErrAuditFailed, "AllowMissing %t", allowMissing)
				require.Len(t, got.Instruments, 1)
				assert.False(t, got.Instruments[0].OK, "AllowMissing %t", allowMissing)
				assert.Contains(t, got.Instruments[0].LoadError, mdservice.ErrUnsupportedSeries.Error(), "AllowMissing %t", allowMissing)
			}
		})
	}
}

// The domain guard stays for bad input: the check refuses a regular-session bar
// with a trade price, and that instrument alone is "the check failed".
func TestAuditSuspects_ARefusedCheckIsNotJudgedAndNotAVerdict(t *testing.T) {
	trade := num.MustParsePrice("1.10000")
	res := SeriesResult{Instrument: "EURUSD", Series: marketdata.Series{Bars: []marketdata.Bar{
		{Time: utc(2024, 1, 9, 22), AvailableAt: utc(2024, 1, 10, 22), Volume: 1000, Trade: marketdata.OHLC{Open: trade, High: trade, Low: trade, Close: trade}}}}}
	var ia InstrumentAudit
	var sum AuditSuspectSummary

	auditSuspects("d1", res, &ia, &sum)

	assert.Nil(t, ia.Suspect)
	assert.Contains(t, ia.SuspectNotJudged, "the check failed: ")
	assert.Contains(t, ia.SuspectNotJudged, "trade price")
	assert.Equal(t, AuditSuspectSummary{NotJudged: 1}, sum)
	assert.True(t, ia.OK == false, "auditSuspects does not touch the verdict")
}

func TestAuditSuspects_BarsWithoutBothSidesAreCountedEvenWhenNothingIsFlagged(t *testing.T) {
	at := utc(2024, 1, 9, 10)
	bar := func(h int, bid, ask bool) marketdata.Bar {
		r := movingRec(at.Add(time.Duration(h)*time.Hour), h, 500)
		b := marketdata.Bar{Time: r.Time, AvailableAt: r.Time.Add(time.Hour), Volume: 500}
		b.Bid = marketdata.OHLC{Open: r.BidOpen, High: r.BidHigh, Low: r.BidLow, Close: r.BidClose}
		b.Ask = marketdata.OHLC{Open: r.AskOpen, High: r.AskHigh, Low: r.AskLow, Close: r.AskClose}
		if !bid {
			b.Bid = marketdata.OHLC{}
		}
		if !ask {
			b.Ask = marketdata.OHLC{}
		}
		return b
	}
	res := SeriesResult{Instrument: "EURUSD", Series: marketdata.Series{Bars: []marketdata.Bar{bar(0, true, true), bar(1, true, false), bar(2, false, true), bar(3, true, true)}},
		Months: []MonthStatus{{Year: 2024, Month: time.January, State: MonthLoaded}}}
	var ia InstrumentAudit
	var sum AuditSuspectSummary

	auditSuspects("h1", res, &ia, &sum)

	require.NotNil(t, ia.Suspect)
	assert.Zero(t, ia.Suspect.Flagged)
	assert.Equal(t, 2, ia.Suspect.Unjudged)
	assert.Equal(t, 4, ia.Suspect.Checked)
	assert.Equal(t, 2, sum.Unjudged)
	data, err := json.Marshal(ia.Suspect)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"unjudged":2`)
}

func TestAudit_MonthsNotLoadedInFullAreCountedNextToTheReport(t *testing.T) {
	storetest.Root(t)
	// January has a bar the provider had not closed: a bad record. February and March have no file.
	recs := weekFixture(thinEdges)
	recs = append(recs, rec(utc(2024, 1, 16, 0), false))
	buildSeries(t, "EURUSD", recs)
	req := janAudit("EURUSD")
	req.To = utc(2024, 3, 15, 0)
	req.AllowBad, req.AllowMissing = true, true

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	ia := got.Instruments[0]
	require.NotNil(t, ia.Suspect)
	assert.Equal(t, 3, ia.Suspect.PartialMonths, "January with a bad record, February and March missing")
	assert.Equal(t, 3, got.Summary.Suspect.PartialMonths)
	assert.Equal(t, 3, ia.Suspect.Flagged, "the bars that did load are judged")
}

func TestAudit_TheListIsBoundedAndTheCountsAreExact(t *testing.T) {
	storetest.Root(t)
	var recs []oanda.Record
	for i, at := range regularHours(utc(2024, 1, 8, 0), 130) {
		recs = append(recs, movingRec(at, i, 1))
	}
	buildSeries(t, "EURUSD", recs)
	req := janAudit("EURUSD")
	hours := regularHours(utc(2024, 1, 8, 0), 130)
	req.From, req.To = utc(2024, 1, 8, 0), hours[len(hours)-1].Add(time.Hour)

	got, err := Audit(context.Background(), nil, req)

	require.NoError(t, err)
	s := got.Instruments[0].Suspect
	require.NotNil(t, s)
	assert.Equal(t, 130, s.Flagged)
	assert.Equal(t, 130, s.ByReason.FewQuotes)
	assert.Len(t, s.Bars, AuditSuspectLimit)
	assert.Equal(t, 30, s.Omitted)
	assert.Equal(t, 130, got.Summary.Suspect.Flagged)
}

// New fields are appended: the ones that were there keep their names and order.
func TestAudit_TheJSONOnlyGainsFieldsAtTheEnd(t *testing.T) {
	storetest.Root(t)
	buildSeries(t, "EURUSD", weekFixture(thinEdges))
	got, err := Audit(context.Background(), nil, janAudit("EURUSD"))
	require.NoError(t, err)
	data, err := json.Marshal(got)
	require.NoError(t, err)

	top := keysInOrder(t, data)
	assert.Equal(t, []string{"source", "interval", "from", "to", "allow_bad", "allow_missing", "sample", "instruments", "summary", "ok"}, top[:10])
	var raw struct {
		Instruments []json.RawMessage `json:"instruments"`
		Summary     json.RawMessage   `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(data, &raw))
	inst := keysInOrder(t, raw.Instruments[0])
	assert.Equal(t, []string{"instrument", "months", "bars", "first_bar", "last_bar", "gaps", "qualification", "raw", "ok", "suspect_observations"}, inst)
	sum := keysInOrder(t, raw.Summary)
	assert.Equal(t, "suspect_observations", sum[len(sum)-1])
	assert.Equal(t, "instruments_failing", sum[len(sum)-2])
	var one map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw.Instruments[0], &one))
	assert.Equal(t, []string{"few_quotes_max", "checked", "flagged", "unjudged", "by_reason", "by_context", "observations", "omitted", "partial_months"}, keysInOrder(t, one["suspect_observations"]))

	again, err := json.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, data, again, "deterministic")
	assert.False(t, strings.Contains(string(one["suspect_observations"]), "stale"), "never the stale-build word")
}

// keysInOrder returns the keys of one JSON object in the order they are written.
func keysInOrder(t *testing.T, obj []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(obj))
	tok, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), tok)
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		require.NoError(t, err)
		keys = append(keys, k.(string))
		var skip json.RawMessage
		require.NoError(t, dec.Decode(&skip))
	}
	return keys
}

// quoteBar is an h1 bar with both sides, quotes quotes, and OHLC from k: flat when
// flat is set (open, high, low and close equal), otherwise moving.
func quoteBar(at time.Time, k int, quotes int64, flat bool) marketdata.Bar {
	r := movingRec(at, k, quotes)
	b := marketdata.Bar{Time: at, AvailableAt: at.Add(time.Hour), Volume: quotes}
	b.Bid = marketdata.OHLC{Open: r.BidOpen, High: r.BidHigh, Low: r.BidLow, Close: r.BidClose}
	b.Ask = marketdata.OHLC{Open: r.AskOpen, High: r.AskHigh, Low: r.AskLow, Close: r.AskClose}
	if flat {
		b.Bid = marketdata.OHLC{Open: r.BidOpen, High: r.BidOpen, Low: r.BidOpen, Close: r.BidOpen}
		b.Ask = marketdata.OHLC{Open: r.AskOpen, High: r.AskOpen, Low: r.AskOpen, Close: r.AskOpen}
	}
	return b
}

// Every reason and every context crosses from the instrument's report into the
// summary: one fixture with each of the three reasons and each of the four contexts,
// and a total that is each field added up, nothing dropped.
func TestAuditSuspects_EveryReasonAndContextReachesTheSummary(t *testing.T) {
	bars := []marketdata.Bar{
		quoteBar(utc(2024, 1, 9, 10), 1, 500, true),   // regular: flat
		quoteBar(utc(2024, 1, 9, 11), 1, 500, true),   // regular: flat, the same prices as the hour before
		quoteBar(utc(2024, 1, 9, 13), 2, 2, false),    // regular: few quotes
		quoteBar(utc(2024, 1, 12, 21), 3, 1, false),   // week close (Friday 16:00 New York): few quotes
		quoteBar(utc(2024, 1, 14, 22), 4, 3, false),   // week open (Sunday 17:00 New York): few quotes
		quoteBar(utc(2024, 12, 26, 14), 5, 500, true), // year end: flat
		quoteBar(utc(2024, 12, 26, 15), 5, 500, true), // year end: flat, repeated
	}
	res := SeriesResult{Instrument: "EURUSD", Series: marketdata.Series{Bars: bars}}
	var ia InstrumentAudit
	var sum AuditSuspectSummary

	auditSuspects("h1", res, &ia, &sum)

	require.NotNil(t, ia.Suspect)
	wantReason := SuspectReasonCounts{FewQuotes: 3, FlatBidAsk: 4, RepeatedBidAsk: 2}
	wantContext := SuspectContextCounts{Regular: 3, WeekOpen: 1, WeekClose: 1, YearEnd: 2}
	assert.Equal(t, wantReason, ia.Suspect.ByReason)
	assert.Equal(t, wantContext, ia.Suspect.ByContext)
	assert.Equal(t, AuditSuspectSummary{Judged: 1, Checked: 7, Flagged: 7, ByReason: wantReason, ByContext: wantContext}, sum)

	// A second instrument adds to it: every field, not just the first.
	auditSuspects("h1", res, &InstrumentAudit{}, &sum)
	assert.Equal(t, SuspectReasonCounts{FewQuotes: 6, FlatBidAsk: 8, RepeatedBidAsk: 4}, sum.ByReason)
	assert.Equal(t, SuspectContextCounts{Regular: 6, WeekOpen: 2, WeekClose: 2, YearEnd: 4}, sum.ByContext)
	assert.Equal(t, 14, sum.Flagged)
	assert.Equal(t, 2, sum.Judged)
}
