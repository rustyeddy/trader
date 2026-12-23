package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pxn is 1.<five digits> of n pips-tenths: n = 10000 is 1.10000.
func pxn(n int) num.Price { return px(fmt.Sprintf("1.%05d", n)) }

// moving is an OHLC that moves: open, high, low and close all differ, and an OHLC
// made from a different k shares no price with it.
func moving(k int) marketdata.OHLC {
	n := 10000 + k*7
	return marketdata.OHLC{Open: pxn(n), High: pxn(n + 30), Low: pxn(n - 5), Close: pxn(n + 10)}
}

func flatOf(k int) marketdata.OHLC {
	p := pxn(10000 + k*7)
	return marketdata.OHLC{Open: p, High: p, Low: p, Close: p}
}

func spreadOf(o marketdata.OHLC) marketdata.OHLC {
	w := px("0.00010")
	add := func(p num.Price) num.Price {
		q, err := p.Add(w)
		if err != nil {
			panic(err)
		}
		return q
	}
	return marketdata.OHLC{Open: add(o.Open), High: add(o.High), Low: add(o.Low), Close: add(o.Close)}
}

// quoted is a bar of t with the given quote count whose bid is bid and whose ask
// is a pip above it.
func quoted(t time.Time, quotes int64, bid marketdata.OHLC) marketdata.Bar {
	ask := spreadOf(bid)
	mid, err := marketdata.MidOf(bid, ask)
	if err != nil {
		panic(err)
	}
	return marketdata.Bar{Time: t, AvailableAt: t.Add(time.Hour), Volume: quotes, Bid: bid, Ask: ask, Mid: mid}
}

// plain is a bar with nothing suspect: many quotes and a moving price unlike its neighbours.
func plain(t time.Time, k int) marketdata.Bar { return quoted(t, 500, moving(k)) }

// plainHours is n consecutive hourly bars from start, each plain.
func plainHours(start time.Time, n int) []marketdata.Bar {
	var out []marketdata.Bar
	for i := 0; i < n; i++ {
		out = append(out, plain(start.Add(time.Duration(i)*time.Hour), i))
	}
	return out
}

func find(t *testing.T, r SuspectReport, at time.Time) SuspectBar {
	t.Helper()
	for _, b := range r.Bars {
		if b.Time.Equal(at) {
			return b
		}
	}
	require.Failf(t, "not flagged", "%s is not in %v", at, r.Bars)
	return SuspectBar{}
}

func reasonsOf(r SuspectReport, at time.Time) []SuspectReason {
	for _, b := range r.Bars {
		if b.Time.Equal(at) {
			return b.Reasons
		}
	}
	return nil
}

func TestSuspects_FewQuotesIsThreeOrFewer(t *testing.T) {
	t0 := utc(2024, 1, 9, 10)
	for _, tc := range []struct {
		quotes int64
		flag   bool
	}{{0, true}, {1, true}, {3, true}, {4, false}, {500, false}} {
		r, err := Suspects("h1", []marketdata.Bar{quoted(t0, tc.quotes, moving(1))}, 10)
		require.NoError(t, err)
		assert.Equal(t, tc.flag, r.Flagged == 1, "quotes %d", tc.quotes)
		if tc.flag {
			assert.Equal(t, []SuspectReason{SuspectFewQuotes}, find(t, r, t0).Reasons)
			assert.Equal(t, tc.quotes, find(t, r, t0).Quotes)
		}
	}
	assert.EqualValues(t, 3, suspectMaxQuotes)
	r, _ := Suspects("h1", nil, 1)
	assert.EqualValues(t, 3, r.MaxQuotes)
}

func TestSuspects_FlatNeedsBothSidesFlat(t *testing.T) {
	t0 := utc(2024, 1, 9, 10)
	bidFlat := quoted(t0, 500, flatOf(1))
	bidFlat.Ask = spreadOf(moving(1))
	askFlat := quoted(t0, 500, moving(1))
	askFlat.Ask = spreadOf(flatOf(1))
	both := quoted(t0, 500, flatOf(1))
	one := quoted(t0, 500, moving(1))
	one.Ask = marketdata.OHLC{} // no ask: flat cannot be judged

	for name, tc := range map[string]struct {
		bar  marketdata.Bar
		want []SuspectReason
	}{
		"bid flat only":                  {bidFlat, nil},
		"ask flat only":                  {askFlat, nil},
		"both flat, 500 quotes":          {both, []SuspectReason{SuspectFlatBidAsk}},
		"both flat, 3 quotes":            {quoted(t0, 3, flatOf(1)), []SuspectReason{SuspectFewQuotes, SuspectFlatBidAsk}},
		"one price off the flat (close)": {withBidClose(both, pxn(10099)), nil},
	} {
		r, err := Suspects("h1", []marketdata.Bar{tc.bar}, 10)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, reasonsOf(r, t0), name)
	}
	r, err := Suspects("h1", []marketdata.Bar{one}, 10)
	require.NoError(t, err)
	assert.Zero(t, r.Flagged, "a one-sided bar is never flat")
	assert.Equal(t, 1, r.Unjudged)

	// Each of the four prices of either side that breaks the flatness breaks it.
	flat := flatOf(1)
	for name, bar := range map[string]marketdata.Bar{
		"bid open off":  {Bid: marketdata.OHLC{Open: pxn(10100), High: pxn(10100), Low: flat.Low, Close: flat.Close}, Ask: spreadOf(flat)},
		"bid high off":  {Bid: marketdata.OHLC{Open: flat.Open, High: pxn(10100), Low: flat.Low, Close: flat.Close}, Ask: spreadOf(flat)},
		"bid low off":   {Bid: marketdata.OHLC{Open: flat.Open, High: flat.High, Low: pxn(9900), Close: flat.Close}, Ask: spreadOf(flat)},
		"bid close off": {Bid: marketdata.OHLC{Open: flat.Open, High: pxn(10100), Low: flat.Low, Close: pxn(10100)}, Ask: spreadOf(flat)},
		"ask open off":  {Bid: flat, Ask: marketdata.OHLC{Open: pxn(10200), High: pxn(10200), Low: spreadOf(flat).Low, Close: spreadOf(flat).Close}},
		"ask high off":  {Bid: flat, Ask: marketdata.OHLC{Open: spreadOf(flat).Open, High: pxn(10200), Low: spreadOf(flat).Low, Close: spreadOf(flat).Close}},
		"ask low off":   {Bid: flat, Ask: marketdata.OHLC{Open: spreadOf(flat).Open, High: spreadOf(flat).High, Low: pxn(9900), Close: spreadOf(flat).Close}},
	} {
		bar.Time, bar.AvailableAt, bar.Volume = t0, t0.Add(time.Hour), 500
		r, err := Suspects("h1", []marketdata.Bar{bar}, 10)
		require.NoError(t, err, name)
		assert.Zero(t, r.Flagged, name)
	}
}

func withBidClose(b marketdata.Bar, p num.Price) marketdata.Bar {
	b.Bid.Close = p
	if b.Bid.High.Cmp(p) < 0 {
		b.Bid.High = p
	}
	return b
}

// TestSuspects_EveryCombinationOfReasons builds the last bar of a pair so that it has
// exactly the wanted reasons. All seven combinations can occur.
func TestSuspects_EveryCombinationOfReasons(t *testing.T) {
	t0, t1 := utc(2024, 1, 9, 10), utc(2024, 1, 9, 11)
	few, flat, rep := SuspectFewQuotes, SuspectFlatBidAsk, SuspectRepeatedBidAsk
	for name, tc := range map[string]struct {
		quotes int64
		bid    marketdata.OHLC
		repeat bool
		want   []SuspectReason
	}{
		"few":               {2, moving(2), false, []SuspectReason{few}},
		"flat":              {200, flatOf(2), false, []SuspectReason{flat}},
		"repeated":          {200, moving(2), true, []SuspectReason{rep}},
		"few and flat":      {2, flatOf(2), false, []SuspectReason{few, flat}},
		"few and repeated":  {2, moving(2), true, []SuspectReason{few, rep}},
		"flat and repeated": {200, flatOf(2), true, []SuspectReason{flat, rep}},
		"all three":         {2, flatOf(2), true, []SuspectReason{few, flat, rep}},
	} {
		first := quoted(t0, 500, moving(9)) // nothing suspect
		if tc.repeat {
			first = quoted(t0, 500, tc.bid)
		}
		r, err := Suspects("h1", []marketdata.Bar{first, quoted(t1, tc.quotes, tc.bid)}, 10)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, reasonsOf(r, t1), name)
		var n SuspectReasonCounts
		for _, b := range r.Bars {
			for _, x := range b.Reasons {
				switch x {
				case few:
					n.FewQuotes++
				case flat:
					n.FlatBidAsk++
				case rep:
					n.RepeatedBidAsk++
				}
			}
		}
		assert.Equal(t, n, r.ByReason, "%s: the counts are those of the reasons listed", name)
	}
}

func TestSuspects_RepeatedComparesOnlyTheAdjacentRegularBar(t *testing.T) {
	same := moving(3)
	at := func(y int, m time.Month, d, h int) marketdata.Bar { return quoted(utc(y, m, d, h), 500, same) }
	for name, tc := range map[string]struct {
		bars []marketdata.Bar
		last time.Time
		want bool
	}{
		"adjacent":                        {[]marketdata.Bar{at(2024, 1, 9, 10), at(2024, 1, 9, 11)}, utc(2024, 1, 9, 11), true},
		"a missing bar between":           {[]marketdata.Bar{at(2024, 1, 9, 10), at(2024, 1, 9, 12)}, utc(2024, 1, 9, 12), false},
		"across the weekend":              {[]marketdata.Bar{at(2024, 1, 12, 21), at(2024, 1, 14, 22)}, utc(2024, 1, 14, 22), false},
		"previous is in the weekly close": {[]marketdata.Bar{at(2024, 1, 14, 21), at(2024, 1, 14, 22)}, utc(2024, 1, 14, 22), false},
		"across a year-end window":        {[]marketdata.Bar{at(2024, 12, 24, 16), at(2024, 12, 26, 23)}, utc(2024, 12, 26, 23), false},
		"adjacent inside year-end":        {[]marketdata.Bar{at(2024, 12, 25, 10), at(2024, 12, 25, 11)}, utc(2024, 12, 25, 11), true},
	} {
		r, err := Suspects("h1", tc.bars, 10)
		require.NoError(t, err, name)
		got := false
		for _, x := range reasonsOf(r, tc.last) {
			got = got || x == SuspectRepeatedBidAsk
		}
		assert.Equal(t, tc.want, got, name)
	}

	// One price of the eight differs: not repeated. The quotes may differ: still repeated.
	a, b := quoted(utc(2024, 1, 9, 10), 500, same), quoted(utc(2024, 1, 9, 11), 777, same)
	r, err := Suspects("h1", []marketdata.Bar{a, b}, 10)
	require.NoError(t, err)
	assert.Equal(t, []SuspectReason{SuspectRepeatedBidAsk}, reasonsOf(r, b.Time))
	assert.Equal(t, SuspectReasonCounts{RepeatedBidAsk: 1}, r.ByReason)
	b.Ask.Close = b.Ask.High
	r, err = Suspects("h1", []marketdata.Bar{a, b}, 10)
	require.NoError(t, err)
	assert.Zero(t, r.Flagged)

	// A run of three identical bars flags the second and the third.
	run := []marketdata.Bar{at(2024, 1, 9, 10), at(2024, 1, 9, 11), at(2024, 1, 9, 12)}
	r, err = Suspects("h1", run, 10)
	require.NoError(t, err)
	require.Equal(t, 2, r.Flagged)
	assert.Equal(t, run[1].Time, r.Bars[0].Time)
	assert.Equal(t, run[2].Time, r.Bars[1].Time)
}

func TestSuspects_RepeatedD1(t *testing.T) {
	same := moving(3)
	d := func(y int, m time.Month, day, h int) marketdata.Bar { return quoted(utc(y, m, day, h), 90000, same) }
	for name, tc := range map[string]struct {
		prev, cur marketdata.Bar
		want      bool
	}{
		"Sunday to Monday, both after the spring DST change": {d(2024, 3, 10, 21), d(2024, 3, 11, 21), true},
		"Monday to Tuesday in winter":                        {d(2024, 1, 15, 22), d(2024, 1, 16, 22), true},
		"Thursday to Sunday, the closure between":            {d(2024, 1, 11, 22), d(2024, 1, 14, 22), false},
		"a day missing": {d(2024, 1, 15, 22), d(2024, 1, 17, 22), false},
	} {
		r, err := Suspects("d1", []marketdata.Bar{tc.prev, tc.cur}, 10)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, r.Flagged == 1, name)
	}
}

// edge is a bar with one quote at t: suspect whenever it is judged.
func edge(t time.Time) marketdata.Bar { return quoted(t, 1, moving(int(t.Unix()%1000))) }

func TestSuspects_H1SessionEdges(t *testing.T) {
	// Each row: the last Friday bar, the first closed hour, the last closed hour and the
	// first Sunday bar of a weekend, UTC. New York is UTC-5 in winter and UTC-4 in summer.
	for name, tc := range map[string]struct{ fri, closed1, closedN, sun time.Time }{
		"winter":              {utc(2024, 1, 12, 21), utc(2024, 1, 12, 22), utc(2024, 1, 14, 21), utc(2024, 1, 14, 22)},
		"summer":              {utc(2024, 7, 12, 20), utc(2024, 7, 12, 21), utc(2024, 7, 14, 20), utc(2024, 7, 14, 21)},
		"spring change (Sun)": {utc(2024, 3, 8, 21), utc(2024, 3, 8, 22), utc(2024, 3, 10, 20), utc(2024, 3, 10, 21)},
		"autumn change (Sun)": {utc(2024, 11, 1, 20), utc(2024, 11, 1, 21), utc(2024, 11, 3, 21), utc(2024, 11, 3, 22)},
	} {
		bars := []marketdata.Bar{edge(tc.fri), edge(tc.closed1), edge(tc.closedN), edge(tc.sun)}
		r, err := Suspects("h1", bars, 10)
		require.NoError(t, err, name)
		assert.Equal(t, 2, r.Checked, "%s: only the two edge hours are judged", name)
		require.Equal(t, 2, r.Flagged, name)
		assert.Equal(t, SuspectWeekClose, find(t, r, tc.fri).Context, name)
		assert.Equal(t, SuspectWeekOpen, find(t, r, tc.sun).Context, name)
		assert.Equal(t, SuspectContextCounts{WeekOpen: 1, WeekClose: 1}, r.ByContext, name)
	}
}

func TestSuspects_D1SessionEdges(t *testing.T) {
	// d1 bars open 17:00 New York: Thursday's is the last before the closure, Friday's and
	// Saturday's are in it, Sunday's is the first after it. No week_open or week_close for d1.
	for name, tc := range map[string]struct{ thu, fri, sat, sun time.Time }{
		"winter":        {utc(2024, 1, 11, 22), utc(2024, 1, 12, 22), utc(2024, 1, 13, 22), utc(2024, 1, 14, 22)},
		"spring change": {utc(2024, 3, 7, 22), utc(2024, 3, 8, 22), utc(2024, 3, 9, 22), utc(2024, 3, 10, 21)},
		"autumn change": {utc(2024, 10, 31, 21), utc(2024, 11, 1, 21), utc(2024, 11, 2, 21), utc(2024, 11, 3, 22)},
	} {
		bars := []marketdata.Bar{edge(tc.thu), edge(tc.fri), edge(tc.sat), edge(tc.sun)}
		r, err := Suspects("d1", bars, 10)
		require.NoError(t, err, name)
		assert.Equal(t, 2, r.Checked, name)
		assert.Equal(t, SuspectContextCounts{Regular: 2}, r.ByContext, name)
		assert.Equal(t, []time.Time{tc.thu, tc.sun}, []time.Time{r.Bars[0].Time, r.Bars[1].Time}, name)
	}
}

func TestSuspects_YearEndWindowEdgesAndPrecedence(t *testing.T) {
	// Dec 24 2024 11:00 New York (16:00 UTC) is open; 12:00 (17:00 UTC) is in the window.
	// Dec 26 17:00 New York (22:00 UTC) is the last window hour; 18:00 is open again.
	for _, tc := range []struct {
		at   time.Time
		want SuspectContext
	}{
		{utc(2024, 12, 24, 16), SuspectRegular}, {utc(2024, 12, 24, 17), SuspectYearEnd},
		{utc(2024, 12, 26, 22), SuspectYearEnd}, {utc(2024, 12, 26, 23), SuspectRegular},
		// A week edge inside a window is year_end: the Sunday reopening of 2023-12-31
		// (17:00 New York) and the last hour before the closure on 2021-01-01.
		{utc(2023, 12, 31, 22), SuspectYearEnd}, {utc(2021, 1, 1, 21), SuspectYearEnd},
		// The same edges outside a window keep their own context.
		{utc(2024, 1, 14, 22), SuspectWeekOpen}, {utc(2024, 1, 12, 21), SuspectWeekClose},
	} {
		r, err := Suspects("h1", []marketdata.Bar{edge(tc.at)}, 10)
		require.NoError(t, err, tc.at.String())
		assert.Equal(t, tc.want, find(t, r, tc.at).Context, tc.at.String())
	}
}

func TestSuspects_WeekEdgesComeFromTheCalendarNotFromStoredNeighbours(t *testing.T) {
	// Alone in the slice, with no neighbour stored on either side, the edge bars are still edges...
	for at, want := range map[time.Time]SuspectContext{
		utc(2024, 1, 14, 22): SuspectWeekOpen, utc(2024, 1, 12, 21): SuspectWeekClose,
		// ...and a bar beside a gap, mid-week, is not one.
		utc(2024, 1, 10, 3): SuspectRegular,
		// The second hour after the reopening, and the second before the closure, are not edges.
		utc(2024, 1, 14, 23): SuspectRegular, utc(2024, 1, 12, 20): SuspectRegular,
	} {
		r, err := Suspects("h1", []marketdata.Bar{edge(at)}, 10)
		require.NoError(t, err)
		assert.Equal(t, want, find(t, r, at).Context, at.String())
	}
	// A Sunday bar with its Friday neighbours stored, closure bars absent, is still week_open.
	r, err := Suspects("h1", []marketdata.Bar{plain(utc(2024, 1, 12, 20), 1), plain(utc(2024, 1, 12, 21), 2), edge(utc(2024, 1, 14, 22))}, 10)
	require.NoError(t, err)
	assert.Equal(t, SuspectWeekOpen, find(t, r, utc(2024, 1, 14, 22)).Context)
}

// TestSuspects_QuietButNotSuspect: bars of a legitimately quiet market that no rule flags.
func TestSuspects_QuietBarsAreNotFlagged(t *testing.T) {
	var bars []marketdata.Bar
	// A tight-range pinned pair: 8 quotes an hour, prices moving a tenth of a pip.
	for i := 0; i < 24; i++ {
		bars = append(bars, quoted(utc(2024, 1, 9, 0).Add(time.Duration(i)*time.Hour), 8, moving(i)))
	}
	bars = append(bars,
		quoted(utc(2024, 1, 14, 22), 50, moving(40)),   // the Sunday open, a thin but not tiny hour
		quoted(utc(2024, 12, 25, 12), 120, moving(41)), // Christmas, 120 quotes, moving
		quoted(utc(2024, 1, 10, 3), 4, moving(42)),     // 4 quotes: one over the limit
	)
	slices.SortFunc(bars, func(a, b marketdata.Bar) int { return a.Time.Compare(b.Time) })
	r, err := Suspects("h1", bars, 10)
	require.NoError(t, err)
	assert.Equal(t, len(bars), r.Checked)
	assert.Zero(t, r.Flagged)
	assert.NotNil(t, r.Bars)
	assert.Empty(t, r.Bars)
}

func TestSuspects_LimitOmittedAndOrder(t *testing.T) {
	// In time order: a year-end bar, a week_open bar, then three regular bars; the list puts the regular ones first.
	bars := []marketdata.Bar{
		edge(utc(2023, 12, 26, 3)), // year_end
		edge(utc(2024, 1, 3, 3)),   // regular
		edge(utc(2024, 1, 4, 3)),   // regular
		edge(utc(2024, 1, 5, 3)),   // regular
		edge(utc(2024, 1, 14, 22)), // week_open
	}
	r, err := Suspects("h1", bars, 10)
	require.NoError(t, err)
	var got []time.Time
	for _, b := range r.Bars {
		got = append(got, b.Time)
	}
	assert.Equal(t, []time.Time{bars[1].Time, bars[2].Time, bars[3].Time, bars[4].Time, bars[0].Time}, got)
	assert.Equal(t, 0, r.Omitted)

	r, err = Suspects("h1", bars, 4)
	require.NoError(t, err)
	assert.Len(t, r.Bars, 4)
	assert.Equal(t, 1, r.Omitted)
	assert.Equal(t, bars[4].Time, r.Bars[3].Time, "the year-end bar is the one left out")
	assert.Equal(t, 5, r.Flagged, "counts are exact whatever the limit")
	assert.Equal(t, SuspectContextCounts{Regular: 3, WeekOpen: 1, YearEnd: 1}, r.ByContext)
	assert.Equal(t, SuspectReasonCounts{FewQuotes: 5}, r.ByReason)

	r, err = Suspects("h1", bars, 0)
	require.NoError(t, err)
	assert.Empty(t, r.Bars)
	assert.NotNil(t, r.Bars)
	assert.Equal(t, 5, r.Omitted)
	assert.Equal(t, 5, r.Flagged)

	_, err = Suspects("h1", bars, -1)
	require.ErrorIs(t, err, ErrInvalidRequest)
}

func TestSuspects_JSONIsStable(t *testing.T) {
	bars := []marketdata.Bar{edge(utc(2024, 1, 3, 3))}
	r, err := Suspects("h1", bars, 5)
	require.NoError(t, err)
	b, err := json.Marshal(r)
	require.NoError(t, err)
	assert.JSONEq(t, `{"few_quotes_max":3,"checked":1,"flagged":1,"unjudged":0,
		"by_reason":{"few_quotes":1,"flat_bid_ask":0,"repeated_bid_ask":0},
		"by_context":{"regular":1,"week_open":0,"week_close":0,"year_end":0},
		"observations":[{"time":"2024-01-03T03:00:00Z","quotes":1,"reasons":["few_quotes"],"context":"regular"}],
		"omitted":0}`, string(b))
	empty, err := Suspects("h1", nil, 5)
	require.NoError(t, err)
	b, _ = json.Marshal(empty)
	assert.Contains(t, string(b), `"observations":[]`)
}

func TestSuspects_RefusesWhatItCannotJudge(t *testing.T) {
	at := utc(2024, 1, 9, 10)
	good := plain(at.Add(-time.Hour), 1)
	for name, tc := range map[string]struct {
		interval string
		bars     []marketdata.Bar
		is       error
	}{
		"unsorted":                           {"h1", []marketdata.Bar{plain(at, 1), plain(at.Add(-time.Hour), 2)}, ErrInvalidRequest},
		"duplicate time":                     {"h1", []marketdata.Bar{plain(at, 1), plain(at, 2)}, ErrInvalidRequest},
		"unsupported interval":               {"m1", nil, ErrInvalidRequest},
		"empty interval":                     {"", nil, ErrInvalidRequest},
		"trade-price bar":                    {"d1", []marketdata.Bar{{Time: utc(2024, 1, 9, 22), AvailableAt: utc(2024, 1, 10, 22), Volume: 1000, Trade: moving(1)}}, ErrInvalidRequest},
		"a trade bar after a good":           {"h1", []marketdata.Bar{good, {Time: at, AvailableAt: at.Add(time.Hour), Volume: 9, Trade: moving(1)}}, ErrInvalidRequest},
		"a quote bar that has a trade price": {"h1", []marketdata.Bar{func() marketdata.Bar { b := plain(at, 1); b.Trade = moving(1); return b }()}, ErrInvalidRequest},
	} {
		_, err := Suspects(tc.interval, tc.bars, 5)
		require.ErrorIs(t, err, tc.is, name)
	}
	// A weekly-close bar without prices is skipped: it is not judged at all.
	closed := marketdata.Bar{Time: utc(2024, 1, 13, 12), AvailableAt: utc(2024, 1, 13, 13), Volume: 1}
	r, err := Suspects("h1", []marketdata.Bar{closed}, 5)
	require.NoError(t, err)
	assert.Zero(t, r.Checked)
	assert.Zero(t, r.Unjudged)
	empty, err := Suspects("h1", nil, 5)
	require.NoError(t, err)
	assert.Zero(t, empty.Checked)
	assert.Zero(t, empty.Flagged)
}

func TestSuspects_LeavesTheBarsUnchanged(t *testing.T) {
	bars := append(plainHours(utc(2024, 1, 12, 18), 6), edge(utc(2024, 1, 14, 22)), quoted(utc(2024, 1, 14, 23), 2, flatOf(5)))
	want := append([]marketdata.Bar(nil), bars...)
	_, err := Suspects("h1", bars, 10)
	require.NoError(t, err)
	assert.Equal(t, want, bars)
}

func oneSided(b marketdata.Bar, bidOnly bool) marketdata.Bar {
	if bidOnly {
		b.Ask, b.Mid = marketdata.OHLC{}, marketdata.OHLC{}
	} else {
		b.Bid, b.Mid = marketdata.OHLC{}, marketdata.OHLC{}
	}
	return b
}

// One bar with a missing side does not cost the report: few quotes is judged from the
// quote count alone, flat and repeated need both sides, the bar breaks a repeat
// comparison, and the report counts it as unjudged so it never reads as complete.
func TestSuspects_AOneSidedBarKeepsTheReportAndIsCounted(t *testing.T) {
	t0 := utc(2024, 1, 9, 10)
	same := flatOf(4)
	bars := []marketdata.Bar{
		quoted(t0, 1, same), // few, flat
		oneSided(quoted(t0.Add(1*time.Hour), 2, same), true),         // bid only, 2 quotes: few, unjudged
		quoted(t0.Add(2*time.Hour), 1, same),                         // same prices as the first; the bar before has no ask: not repeated
		oneSided(quoted(t0.Add(3*time.Hour), 500, moving(1)), false), // ask only, many quotes: nothing to say, unjudged
		quoted(t0.Add(4*time.Hour), 500, moving(2)),
		quoted(t0.Add(5*time.Hour), 500, moving(2)), // repeated, after a judged bar
	}
	r, err := Suspects("h1", bars, 10)
	require.NoError(t, err)
	assert.Equal(t, 6, r.Checked)
	assert.Equal(t, 2, r.Unjudged)
	assert.Equal(t, 4, r.Flagged)
	assert.Equal(t, []SuspectReason{SuspectFewQuotes, SuspectFlatBidAsk}, reasonsOf(r, bars[0].Time))
	assert.Equal(t, []SuspectReason{SuspectFewQuotes}, reasonsOf(r, bars[1].Time))
	assert.Equal(t, []SuspectReason{SuspectFewQuotes, SuspectFlatBidAsk}, reasonsOf(r, bars[2].Time))
	assert.Nil(t, reasonsOf(r, bars[3].Time))
	assert.Equal(t, []SuspectReason{SuspectRepeatedBidAsk}, reasonsOf(r, bars[5].Time))

	// A one-sided bar in the weekly close is not judged and not counted.
	r, err = Suspects("h1", []marketdata.Bar{oneSided(edge(utc(2024, 1, 13, 12)), true)}, 10)
	require.NoError(t, err)
	assert.Zero(t, r.Unjudged)
}

// The week edges are ranked together, in time order, after the regular bars.
func TestSuspects_WeekCloseListsBeforeTheNextWeekOpen(t *testing.T) {
	fri, sun := edge(utc(2024, 1, 12, 21)), edge(utc(2024, 1, 14, 22))
	r, err := Suspects("h1", []marketdata.Bar{fri, sun}, 1)
	require.NoError(t, err)
	require.Len(t, r.Bars, 1)
	assert.Equal(t, fri.Time, r.Bars[0].Time)
	assert.Equal(t, SuspectWeekClose, r.Bars[0].Context)
	assert.Equal(t, 1, r.Omitted)
}
