package marketdata_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quote is a two-sided bar of a price near 1.1 whose close spread is spread, in
// units of 0.00001.
func quote(t time.Time, spread int64) marketdata.Bar {
	bid := num.MustParsePrice("1.10000")
	v := 110000 + spread
	ask := num.MustParsePrice(fmt.Sprintf("%d.%05d", v/100000, v%100000))
	o := func(p num.Price) marketdata.OHLC { return marketdata.OHLC{Open: p, High: p, Low: p, Close: p} }
	mid, err := marketdata.MidOf(o(bid), o(ask))
	if err != nil {
		panic(err)
	}
	return marketdata.Bar{Time: t, AvailableAt: t.Add(time.Hour), Bid: o(bid), Ask: o(ask), Mid: mid}
}

// hourly makes h1 bars for the given number of days from start, skipping the
// weekend as the market does (Friday 21:00 to Sunday 22:00 UTC). spread gives the
// close spread of the bar at t.
func hourly(start time.Time, days int, spread func(t time.Time) int64) []marketdata.Bar {
	var bars []marketdata.Bar
	for t := start; t.Before(start.AddDate(0, 0, days)); t = t.Add(time.Hour) {
		if wd := t.Weekday(); wd == time.Saturday || (wd == time.Friday && t.Hour() >= 21) || (wd == time.Sunday && t.Hour() < 22) {
			continue
		}
		bars = append(bars, quote(t, spread(t)))
	}
	return bars
}

// profile is a spread that varies strongly by hour: wide at the rollover (21:00
// to 23:00 UTC) and wide at the Sunday open, narrow by day, scaled by k.
func profile(k int64) func(time.Time) int64 {
	return func(t time.Time) int64 {
		switch {
		case t.Hour() >= 21 && t.Hour() <= 22:
			return 8 * k * 3
		case t.Hour() <= 6:
			return 2 * k * 2
		}
		return 2 * k
	}
}

var monday = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

func TestSpreadShifts_NarrowingIsReportedOnceAtTheBarItBegan(t *testing.T) {
	at := time.Date(2026, 2, 8, 23, 0, 0, 0, time.UTC) // a Sunday, as on 2026-12-06
	bars := hourly(monday, 60, func(t time.Time) int64 {
		if t.Before(at) {
			return profile(8)(t)
		}
		return profile(8)(t) / 8
	})
	got := marketdata.SpreadShifts(bars)
	require.Len(t, got, 1, "one lasting shift is one warning, not one per week")
	assert.Equal(t, at, got[0].Time)
	assert.Less(t, got[0].Ratio, 0.25)
	assert.Greater(t, got[0].Before, got[0].After)
}

func TestSpreadShifts_WideningIsReported(t *testing.T) {
	at := time.Date(2026, 2, 10, 9, 0, 0, 0, time.UTC)
	bars := hourly(monday, 60, func(t time.Time) int64 {
		if t.Before(at) {
			return profile(1)(t)
		}
		return profile(1)(t) * 5
	})
	got := marketdata.SpreadShifts(bars)
	require.Len(t, got, 1)
	assert.Equal(t, at, got[0].Time)
	assert.Greater(t, got[0].Ratio, 3.0)
}

func TestSpreadShifts_AShiftBackIsASecondShift(t *testing.T) {
	down, up := monday.AddDate(0, 0, 35), monday.AddDate(0, 0, 70)
	bars := hourly(monday, 110, func(t time.Time) int64 {
		if !t.Before(down) && t.Before(up) {
			return profile(8)(t) / 8
		}
		return profile(8)(t)
	})
	got := marketdata.SpreadShifts(bars)
	require.Len(t, got, 2)
	assert.Less(t, got[0].Ratio, 1.0)
	assert.Greater(t, got[1].Ratio, 1.0)
}

func TestSpreadShifts_HourlyVariationAndWeekendOpensAreNotShifts(t *testing.T) {
	// The spread is 12 times wider at the rollover than by day, every day, and
	// the Sunday open is wider still; nothing changes.
	bars := hourly(monday, 120, func(t time.Time) int64 {
		if t.Weekday() == time.Sunday {
			return 100
		}
		return profile(2)(t)
	})
	assert.Empty(t, marketdata.SpreadShifts(bars))
}

func TestSpreadShifts_ABriefSpikeIsNotAShift(t *testing.T) {
	spike := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
	bars := hourly(monday, 60, func(t time.Time) int64 {
		if !t.Before(spike) && t.Before(spike.AddDate(0, 0, 2)) {
			return profile(10)(t)
		}
		return profile(1)(t)
	})
	assert.Empty(t, marketdata.SpreadShifts(bars))
}

func TestSpreadShifts_AChangeInPriceLevelIsNotAShift(t *testing.T) {
	// The spread doubles in price units while the price does: the same relative
	// spread.
	bars := hourly(monday, 60, profile(2))
	for i := len(bars) / 2; i < len(bars); i++ {
		b := bars[i]
		scale := func(o marketdata.OHLC) marketdata.OHLC {
			f := func(p num.Price) num.Price { r, _ := p.MulRate(num.MustParseRate("2")); return r }
			return marketdata.OHLC{Open: f(o.Open), High: f(o.High), Low: f(o.Low), Close: f(o.Close)}
		}
		b.Bid, b.Ask, b.Mid = scale(b.Bid), scale(b.Ask), scale(b.Mid)
		bars[i] = b
	}
	assert.Empty(t, marketdata.SpreadShifts(bars))
}

func TestSpreadShifts_TooLittleHistoryJudgesNothing(t *testing.T) {
	at := monday.AddDate(0, 0, 3)
	bars := hourly(monday, 10, func(t time.Time) int64 {
		if t.Before(at) {
			return profile(8)(t)
		}
		return 0
	})
	assert.Empty(t, marketdata.SpreadShifts(bars), "less than the baseline and the run of days")
	assert.Empty(t, marketdata.SpreadShifts(nil))
	assert.Empty(t, marketdata.SpreadShifts(bars[:1]))
}

func TestSpreadShifts_TradeOnlyBarsAreSkipped(t *testing.T) {
	var bars []marketdata.Bar
	for _, b := range hourly(monday, 60, profile(2)) {
		p := b.Mid
		bars = append(bars, marketdata.Bar{Time: b.Time, AvailableAt: b.AvailableAt, Trade: p})
	}
	assert.Empty(t, marketdata.SpreadShifts(bars))
	// And one-sided quote bars are not read as a spread of nothing.
	for i := range bars {
		bars[i].Bid = bars[i].Trade
	}
	assert.Empty(t, marketdata.SpreadShifts(bars))
}

func TestSpreadShifts_DailyBars(t *testing.T) {
	at := monday.AddDate(0, 0, 7*20)
	var bars []marketdata.Bar
	for t := monday; t.Before(monday.AddDate(0, 0, 7*40)); t = t.AddDate(0, 0, 1) {
		if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
			continue
		}
		s := int64(20)
		if !t.Before(at) {
			s = 2
		}
		bars = append(bars, quote(t.Add(21*time.Hour), s))
	}
	got := marketdata.SpreadShifts(bars)
	require.Len(t, got, 1)
	assert.Equal(t, at.Add(21*time.Hour), got[0].Time)
	assert.InDelta(t, 0.1, got[0].Ratio, 0.001)
}

func TestSpreadShifts_AZeroSpreadCanWidenAgain(t *testing.T) {
	at := monday.AddDate(0, 0, 40)
	bars := hourly(monday, 80, func(t time.Time) int64 {
		if t.Before(at) {
			return 0
		}
		return 15
	})
	got := marketdata.SpreadShifts(bars)
	require.Len(t, got, 1)
	assert.Greater(t, got[0].Ratio, 3.0)
}

func TestSpreadShifts_DoesNotChangeTheBars(t *testing.T) {
	bars := hourly(monday, 60, profile(2))
	want := append([]marketdata.Bar(nil), bars...)
	marketdata.SpreadShifts(bars)
	assert.Equal(t, want, bars)
}
