package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

// The made-up roll of March 2024: R is Monday 03-11, whose session opens Sunday
// 03-10 22:00 UTC; R-1 is Friday 03-08, whose last expected hour opens at 21:00.
var (
	rollFrom   = time.Date(2024, 3, 6, 23, 0, 0, 0, time.UTC)
	rollTo     = time.Date(2024, 3, 12, 21, 0, 0, 0, time.UTC)
	rollSwitch = time.Date(2024, 3, 10, 22, 0, 0, 0, time.UTC)
	rollLast   = time.Date(2024, 3, 8, 21, 0, 0, 0, time.UTC)
	rollAsOf   = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
)

// expectedHours are the hours of the contract in [from, to).
func expectedHours(t *testing.T, symbol string, from, to time.Time) []time.Time {
	t.Helper()
	c, err := marketdata.ParseFuturesContract(symbol)
	require.NoError(t, err)
	due, err := dueBars(cmeContract(c), canonical.H1, from, to, rollAsOf)
	require.NoError(t, err)
	var out []time.Time
	for _, d := range due {
		out = append(out, d.open)
	}
	return out
}

// publishRollHours publishes an h1 series of the contract. The close of the hour at h
// is base plus a quarter point for each day of the month and hour, so each hour
// has its own.
func publishRollHours(t *testing.T, symbol string, base int, hours []time.Time) {
	t.Helper()
	s := Snapshot{Data: []byte(fmt.Sprint(symbol, base, hours)), AsOf: "2024-12-01", File: symbol}
	for i, h := range hours {
		if n := len(s.Partitions); n == 0 || s.Partitions[n-1].Month != h.Month() {
			s.Partitions = append(s.Partitions, marketdata.SourcePartition{Source: "databento", Instrument: symbol, Interval: "h1",
				Year: h.Year(), Month: h.Month(), Fingerprint: fmt.Sprint("sha256:", symbol, base, len(hours), h.Month())})
		}
		price := hourPrice(base, h)
		p := &s.Partitions[len(s.Partitions)-1]
		p.Rows = append(p.Rows, marketdata.SourceRow{Row: i + 1, Complete: true, Bar: marketdata.Bar{Instrument: symbol, Time: h, Volume: 10,
			Trade: marketdata.OHLC{Open: price, High: price, Low: price, Close: price}}})
	}
	_, err := BuildSeries(context.Background(), s, rollAsOf)
	require.NoError(t, err)
}

func hourPrice(base int, h time.Time) num.Price {
	quarters := base*4 + h.Day()*24 + h.Hour()
	return num.MustParsePrice(fmt.Sprintf("%d.%02d", quarters/4, quarters%4*25))
}

func without(hours []time.Time, gone ...time.Time) []time.Time {
	return slices.DeleteFunc(slices.Clone(hours), func(h time.Time) bool {
		return slices.ContainsFunc(gone, h.Equal)
	})
}

// publishRoll publishes both contracts over the whole window: ESH2024 near 5100
// and ESM2024 60 points above it.
func publishRoll(t *testing.T) {
	t.Helper()
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	publishRollHours(t, "ESM2024", 5160, expectedHours(t, "ESM2024", rollFrom, rollTo))
}

func readRoll(t *testing.T, change func(*ContinuousRequest)) ContinuousResult {
	t.Helper()
	got, err := tryRoll(change)
	require.NoError(t, err)
	return got
}

func tryRoll(change func(*ContinuousRequest)) (ContinuousResult, error) {
	req := ContinuousRequest{Root: "ES", Interval: "h1", From: rollFrom, To: rollTo, AsOf: rollAsOf}
	if change != nil {
		change(&req)
	}
	return LoadContinuous(context.Background(), req)
}

func TestLoadContinuous_SwitchesOnTheMondayOfExpiryWeekWithWholeDatedBars(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)

	got := readRoll(t, nil)

	require.NotEmpty(t, got.Bars)
	for _, b := range got.Bars {
		want, base := "ESH2024", 5100
		if !b.Time.Before(rollSwitch) {
			want, base = "ESM2024", 5160
		}
		require.Equal(t, want, b.Instrument, b.Time)
		require.Equal(t, hourPrice(base, b.Time), b.Trade.Close, "the price is the contract's own")
		adjusted, err := got.Continuity.Adjust(b)
		require.NoError(t, err)
		require.Equal(t, hourPrice(5100, b.Time), adjusted.Close, "the 60 points are taken off")
	}
	assert.Len(t, got.Bars, len(expectedHours(t, "ESH2024", rollFrom, rollSwitch))+len(expectedHours(t, "ESM2024", rollSwitch, rollTo)))
	assert.True(t, got.Complete)
	assert.Equal(t, marketdata.CoverageComplete, got.Qualification.State)
	assert.Empty(t, got.Gaps)
	assert.Empty(t, got.Months)

	c := got.Continuity
	assert.Equal(t, marketdata.SwitchExpiryWeekMondayV1, c.Switch)
	assert.Equal(t, marketdata.AdjustForwardAdditiveV1, c.Adjustment)
	assert.Equal(t, "ESH2024", c.FirstContract)
	require.Len(t, c.Rolls, 1)
	roll := c.Rolls[0]
	assert.Equal(t, []string{"2024-03-11", "ESH2024", "ESM2024"}, []string{roll.TradeDate, roll.From, roll.To})
	assert.Equal(t, rollSwitch, roll.SwitchAt)
	require.NotNil(t, roll.Offset)
	assert.Equal(t, rollLast, roll.Offset.MeasuredAt)
	assert.Equal(t, rollLast.Add(time.Hour), roll.Offset.AvailableAt)
	assert.Equal(t, hourPrice(5100, rollLast), roll.Offset.FromClose)
	assert.Equal(t, hourPrice(5160, rollLast), roll.Offset.ToClose)
	assert.Equal(t, "60", roll.Offset.Difference.String())
	require.Len(t, c.Contracts, 2)
	for i, want := range []string{"0", "60"} {
		assert.NotEmpty(t, c.Contracts[i].Version)
		assert.Equal(t, c.Contracts[i].Version, c.Contracts[i].HourlyVersion)
		assert.NotEmpty(t, c.Contracts[i].SnapshotFingerprint)
		assert.Equal(t, want, c.Contracts[i].Cumulative.String())
	}
	assert.NotEmpty(t, c.Fingerprint)
	require.NotNil(t, got.Data)
	assert.Equal(t, c.Fingerprint, got.Data.SnapshotFingerprint)
	assert.Equal(t, "unadjusted", got.Data.Adjustment, "the bars hold actual prices")

	named := readRoll(t, func(r *ContinuousRequest) {
		r.Switch, r.Adjustment = marketdata.SwitchExpiryWeekMondayV1, marketdata.AdjustForwardAdditiveV1
	})
	assert.Equal(t, got, named, "naming the defaults reads the same")
}

func TestLoadContinuous_TheAdjustmentIsChosenApartFromTheBars(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)
	forward := readRoll(t, nil)

	got := readRoll(t, func(r *ContinuousRequest) { r.Adjustment = marketdata.AdjustNone })

	assert.Equal(t, forward.Bars, got.Bars)
	assert.Equal(t, marketdata.SwitchExpiryWeekMondayV1, got.Continuity.Switch)
	assert.Empty(t, got.Continuity.FirstContract)
	require.Len(t, got.Continuity.Rolls, 1)
	assert.Nil(t, got.Continuity.Rolls[0].Offset)
	assert.NotEqual(t, forward.Continuity.Fingerprint, got.Continuity.Fingerprint)
	last := got.Bars[len(got.Bars)-1]
	adjusted, err := got.Continuity.Adjust(last)
	require.NoError(t, err)
	assert.Equal(t, last.Trade, adjusted)
	assert.Equal(t, forward, readRoll(t, nil), "one read changes nothing for the next")
}

func TestLoadContinuous_AReplaySeesNothingBeforeItIsAvailable(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)
	full := readRoll(t, nil)
	available := rollLast.Add(time.Hour)

	for _, asOf := range []time.Time{available.Add(-time.Second), available, rollSwitch, rollSwitch.Add(time.Hour), rollSwitch.Add(5 * time.Hour)} {
		got := readRoll(t, func(r *ContinuousRequest) { r.AsOf = asOf })

		require.LessOrEqual(t, len(got.Bars), len(full.Bars))
		assert.Equal(t, full.Bars[:len(got.Bars)], got.Bars, asOf)
		for _, b := range got.Bars {
			assert.False(t, b.AvailableAt.After(asOf))
			want, err := full.Continuity.Adjust(b)
			require.NoError(t, err)
			adjusted, err := got.Continuity.Adjust(b)
			require.NoError(t, err)
			assert.Equal(t, want, adjusted, "forward adjustment never changes a value once given")
		}
		require.Len(t, got.Continuity.Rolls, 1, "the switch is known in advance")
		assert.Equal(t, !asOf.Before(available), got.Continuity.Rolls[0].Offset != nil, asOf)
		assert.True(t, got.Complete, "nothing later is judged missing at %s", asOf)
	}
}

func TestLoadContinuous_TheOffsetIsTheLatestCommonHourAndWaitsForTheLastExpectedOne(t *testing.T) {
	storetest.Root(t)
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	publishRollHours(t, "ESM2024", 5160, without(expectedHours(t, "ESM2024", rollFrom, rollTo), rollLast))

	got := readRoll(t, nil)

	require.NotNil(t, got.Continuity.Rolls[0].Offset)
	assert.Equal(t, rollLast.Add(-time.Hour), got.Continuity.Rolls[0].Offset.MeasuredAt)
	assert.Equal(t, rollLast.Add(time.Hour), got.Continuity.Rolls[0].Offset.AvailableAt)
	early := readRoll(t, func(r *ContinuousRequest) { r.AsOf = rollLast })
	assert.Nil(t, early.Continuity.Rolls[0].Offset, "that no later common hour will come is not yet known")
	assert.True(t, got.Complete, "the hour is missing from the contract that was not yet active")
}

func TestLoadContinuous_RefusesAForwardReadWithNoCommonHourBeforeTheSwitch(t *testing.T) {
	storetest.Root(t)
	session := expectedHours(t, "ESM2024", time.Date(2024, 3, 7, 23, 0, 0, 0, time.UTC), rollLast.Add(time.Hour))
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	publishRollHours(t, "ESM2024", 5160, without(expectedHours(t, "ESM2024", rollFrom, rollTo), session...))

	_, err := tryRoll(nil)

	require.ErrorIs(t, err, ErrNoRollOffset)
	assert.ErrorContains(t, err, "ESH2024 to ESM2024 on 2024-03-11")
	none := readRoll(t, func(r *ContinuousRequest) { r.Adjustment = marketdata.AdjustNone })
	assert.NotEmpty(t, none.Bars)
	before := readRoll(t, func(r *ContinuousRequest) { r.To = rollSwitch })
	assert.NotEmpty(t, before.Bars)
	replay := readRoll(t, func(r *ContinuousRequest) { r.AsOf = rollSwitch })
	assert.Nil(t, replay.Continuity.Rolls[0].Offset, "no bar of the new contract needs it yet")
}

func TestLoadContinuous_JudgesEachContractOnlyWhileItIsActive(t *testing.T) {
	storetest.Root(t)
	oldGap := time.Date(2024, 3, 7, 15, 0, 0, 0, time.UTC)
	newGap := time.Date(2024, 3, 11, 15, 0, 0, 0, time.UTC)
	// Each contract also lacks an hour while the other is active.
	publishRollHours(t, "ESH2024", 5100, without(expectedHours(t, "ESH2024", rollFrom, rollTo), oldGap, newGap))
	publishRollHours(t, "ESM2024", 5160, without(expectedHours(t, "ESM2024", rollFrom, rollTo), oldGap.Add(time.Hour), newGap.Add(time.Hour)))

	got := readRoll(t, nil)

	assert.Equal(t, []Gap{
		{Instrument: "ESH2024", Kind: Unexplained, Start: oldGap, End: oldGap.Add(time.Hour), Bars: 1},
		{Instrument: "ESM2024", Kind: Unexplained, Start: newGap.Add(time.Hour), End: newGap.Add(2 * time.Hour), Bars: 1},
	}, got.Gaps)
	assert.False(t, got.Complete)
	assert.Equal(t, marketdata.CoverageIncomplete, got.Qualification.State)
	assert.Equal(t, 2, got.Qualification.UnexplainedBars)
	for _, b := range got.Bars {
		assert.NotEqual(t, oldGap, b.Time, "a gap is never filled from the other contract")
	}
}

func TestLoadContinuous_AContractNotHeldIsMissingAndTheOldOneIsNotKeptOn(t *testing.T) {
	storetest.Root(t)
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))

	got := readRoll(t, nil)

	for _, b := range got.Bars {
		assert.Equal(t, "ESH2024", b.Instrument)
		assert.True(t, b.Time.Before(rollSwitch))
	}
	require.Len(t, got.Gaps, 1)
	assert.Equal(t, Gap{Instrument: "ESM2024", Kind: Unexplained, Start: rollSwitch, End: rollTo,
		Bars: len(expectedHours(t, "ESM2024", rollSwitch, rollTo))}, got.Gaps[0])
	require.Len(t, got.Months, 1)
	assert.Equal(t, "ESM2024", got.Months[0].Instrument)
	assert.Equal(t, Missing, got.Months[0].State)
	assert.False(t, got.Complete)
}

func TestLoadContinuous_LevelsCountFromTheFirstContractOfTheSeries(t *testing.T) {
	storetest.Root(t)
	// The second roll is the other way round: ESU2024 trades below ESM2024.
	juneFrom := time.Date(2024, 6, 12, 22, 0, 0, 0, time.UTC)
	juneSwitch := time.Date(2024, 6, 16, 22, 0, 0, 0, time.UTC)
	juneTo := time.Date(2024, 6, 18, 21, 0, 0, 0, time.UTC)
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	publishRollHours(t, "ESM2024", 5160, append(expectedHours(t, "ESM2024", rollFrom, rollTo), expectedHours(t, "ESM2024", juneFrom, juneTo)...))
	publishRollHours(t, "ESU2024", 5140, expectedHours(t, "ESU2024", juneFrom, juneTo))

	got := readRoll(t, func(r *ContinuousRequest) { r.From, r.To = juneSwitch, juneTo })

	require.NotEmpty(t, got.Bars)
	assert.True(t, got.Complete)
	require.Len(t, got.Continuity.Rolls, 2, "the March roll sets the level of a June window")
	assert.Equal(t, "60", got.Continuity.Rolls[0].Offset.Difference.String())
	assert.Equal(t, "-20", got.Continuity.Rolls[1].Offset.Difference.String())
	last := got.Bars[len(got.Bars)-1]
	assert.Equal(t, "ESU2024", last.Instrument)
	adjusted, err := got.Continuity.Adjust(last)
	require.NoError(t, err)
	assert.Equal(t, hourPrice(5100, last.Time), adjusted.Close, "5140 minus a cumulative 40")
}

func TestLoadContinuous_RefusesAChainWithAContractMissingFromIt(t *testing.T) {
	storetest.Root(t)
	juneFrom := time.Date(2024, 6, 12, 22, 0, 0, 0, time.UTC)
	juneTo := time.Date(2024, 6, 18, 21, 0, 0, 0, time.UTC)
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	publishRollHours(t, "ESU2024", 5140, expectedHours(t, "ESU2024", juneFrom, juneTo))

	_, err := tryRoll(func(r *ContinuousRequest) { r.From, r.To = juneFrom, juneTo })

	assert.ErrorIs(t, err, ErrNoRollOffset)
}

func TestLoadContinuous_DailyBarsAreThoseOfTheActiveContract(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)
	for _, symbol := range []string{"ESH2024", "ESM2024"} {
		_, err := BuildDaily(context.Background(), symbol, rollAsOf)
		require.NoError(t, err)
	}

	got := readRoll(t, func(r *ContinuousRequest) { r.Interval = "d1" })

	var bars []string
	for _, b := range got.Bars {
		bars = append(bars, b.Instrument+" "+b.Time.Format("01-02T15"))
	}
	assert.Equal(t, []string{"ESH2024 03-06T23", "ESH2024 03-07T23", "ESM2024 03-10T22", "ESM2024 03-11T22"}, bars)
	assert.True(t, got.Complete, got.Gaps)
	assert.Equal(t, "60", got.Continuity.Rolls[0].Offset.Difference.String())
	for _, c := range got.Continuity.Contracts {
		for interval, got := range map[canonical.Interval]string{canonical.D1: c.Version, canonical.H1: c.HourlyVersion} {
			series, err := canonical.Current("databento", c.Symbol, interval)
			require.NoError(t, err)
			assert.Equal(t, series.Version, got, "%s %s", c.Symbol, interval)
		}
	}
	early := readRoll(t, func(r *ContinuousRequest) { r.Interval, r.AsOf = "d1", got.Bars[0].AvailableAt })
	assert.Equal(t, got.Bars[:1], early.Bars)
}

func TestLoadContinuous_LaterCoverageAndTheCalendarsEnds(t *testing.T) {
	storetest.Root(t)
	gap := time.Date(2024, 3, 7, 15, 0, 0, 0, time.UTC)
	publishRollHours(t, "ESH2024", 5100, without(expectedHours(t, "ESH2024", rollFrom, rollTo), gap))
	publishRollHours(t, "ESM2024", 5160, expectedHours(t, "ESM2024", rollFrom, rollTo))

	later := readRoll(t, func(r *ContinuousRequest) { r.CoverFrom = rollSwitch })

	assert.True(t, later.Complete, "the gap is before the page")
	assert.Equal(t, readRoll(t, nil).Continuity, later.Continuity, "provenance is the whole read's")

	outside := readRoll(t, func(r *ContinuousRequest) {
		r.From, r.To = time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
		r.AsOf = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	})
	assert.Equal(t, marketdata.CoverageUnknown, outside.Qualification.State)
	assert.False(t, outside.Complete)
	assert.Nil(t, outside.Data)
}

func TestLoadContinuous_RefusesWhatItCannotDo(t *testing.T) {
	storetest.Root(t)
	for name, c := range map[string]struct {
		change func(*ContinuousRequest)
		want   error
	}{
		"root":       {func(r *ContinuousRequest) { r.Root = "NQ" }, ErrInvalidRequest},
		"contract":   {func(r *ContinuousRequest) { r.Root = "ESH2024" }, ErrInvalidRequest},
		"interval":   {func(r *ContinuousRequest) { r.Interval = "m1" }, ErrUnsupportedInterval},
		"range":      {func(r *ContinuousRequest) { r.To = r.From }, ErrInvalidRequest},
		"as of":      {func(r *ContinuousRequest) { r.AsOf = time.Time{} }, ErrInvalidRequest},
		"switch":     {func(r *ContinuousRequest) { r.Switch = "volume" }, ErrInvalidRequest},
		"adjustment": {func(r *ContinuousRequest) { r.Adjustment = "back-additive-v1" }, ErrInvalidRequest},
	} {
		_, err := tryRoll(c.change)
		assert.ErrorIs(t, err, c.want, name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := LoadContinuous(ctx, ContinuousRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLoadContinuous_ABadMonthAnOffsetComesFromIsNotCompleteData(t *testing.T) {
	storetest.Root(t)
	saturday := time.Date(2024, 3, 9, 12, 0, 0, 0, time.UTC)
	old := append(expectedHours(t, "ESH2024", rollFrom, rollSwitch), saturday)
	publishRollHours(t, "ESH2024", 5100, old)
	publishRollHours(t, "ESM2024", 5160, expectedHours(t, "ESM2024", rollFrom, rollTo))
	after := func(r *ContinuousRequest) { r.From = rollSwitch }

	got := readRoll(t, after)

	require.NotNil(t, got.Continuity.Rolls[0].Offset)
	assert.False(t, got.Complete, "ESH2024 is not active, but the offset comes from it")
	assert.Equal(t, marketdata.CoverageInvalid, got.Qualification.State)
	assert.Equal(t, 1, got.Qualification.InvalidMonths)
	require.Len(t, got.Months, 1)
	assert.Equal(t, "ESH2024", got.Months[0].Instrument)
	assert.Equal(t, Bad, got.Months[0].State)

	both := readRoll(t, nil)
	assert.Equal(t, 1, both.Qualification.InvalidMonths, "a month is counted once")

	none := readRoll(t, func(r *ContinuousRequest) { after(r); r.Adjustment = marketdata.AdjustNone })
	assert.True(t, none.Complete, "no offset is used")
}

func TestLoadContinuous_DailyBarsAndOffsetsSeeOneHourlyVersion(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)
	for _, symbol := range []string{"ESH2024", "ESM2024"} {
		_, err := BuildDaily(context.Background(), symbol, rollAsOf)
		require.NoError(t, err)
	}
	before, err := canonical.Current("databento", "ESM2024", canonical.H1)
	require.NoError(t, err)
	published := false
	read := readMonth
	t.Cleanup(func() { readMonth = read })
	readMonth = func(ctx context.Context, s canonical.Series, k canonical.Key) (canonical.File, error) {
		if !published && k.Symbol == "ESM2024" && k.Interval == canonical.D1 {
			published = true // the hourly series changes while the daily one is read
			publishRollHours(t, "ESM2024", 5170, expectedHours(t, "ESM2024", rollFrom, rollTo))
		}
		return read(ctx, s, k)
	}

	got := readRoll(t, func(r *ContinuousRequest) { r.Interval = "d1" })

	require.True(t, published)
	assert.True(t, got.Complete, got.Months)
	assert.Equal(t, "60", got.Continuity.Rolls[0].Offset.Difference.String())
	assert.Equal(t, before.Version, got.Continuity.Contracts[1].HourlyVersion)
}

// An older holding must neither move the levels nor apply a roll that was never
// checked against data.
func TestLoadContinuous_AnEarlierContractHeldChangesNothing(t *testing.T) {
	storetest.Root(t)
	publishRoll(t)
	decFrom := time.Date(2023, 12, 6, 23, 0, 0, 0, time.UTC)
	decSwitch := time.Date(2023, 12, 10, 23, 0, 0, 0, time.UTC)
	decTo := time.Date(2023, 12, 12, 22, 0, 0, 0, time.UTC)
	early := func(r *ContinuousRequest) { r.From, r.To = decFrom, decTo }
	march := readRoll(t, nil)
	_, errBefore := tryRoll(early)
	require.NoError(t, errBefore)

	publishRollHours(t, "ESZ2023", 5040, expectedHours(t, "ESZ2023", decFrom, decTo))

	assert.Equal(t, march, readRoll(t, nil))
	for _, adjustment := range []marketdata.PriceAdjustment{marketdata.AdjustForwardAdditiveV1, marketdata.AdjustNone} {
		got := readRoll(t, func(r *ContinuousRequest) { early(r); r.Adjustment = adjustment })
		assert.Empty(t, got.Bars, "ESH2024 is not held here, and ESZ2023 is not read")
		assert.Empty(t, got.Continuity.Rolls, "no roll before the first contract")
		for _, c := range got.Continuity.Contracts {
			assert.NotEqual(t, "ESZ2023", c.Symbol)
		}
		assert.False(t, got.Complete)
		assert.Equal(t, 1, got.Qualification.UnknownMonths, "the time before the series is not judged")
		for _, g := range got.Gaps {
			assert.False(t, g.Start.Before(decSwitch))
		}
	}
}

func TestLoadContinuous_AContractNotYetDueChangesNoEarlierReplay(t *testing.T) {
	storetest.Root(t)
	publishRollHours(t, "ESH2024", 5100, expectedHours(t, "ESH2024", rollFrom, rollTo))
	asOf := rollLast.Add(-time.Hour) // Friday, before the offset is available
	replay := func(r *ContinuousRequest) { r.AsOf = asOf }
	before := readRoll(t, replay)
	require.True(t, before.Complete)

	// A Saturday row in March makes the month of the next contract bad.
	publishRollHours(t, "ESM2024", 5160, append(expectedHours(t, "ESM2024", rollFrom, rollTo), time.Date(2024, 3, 16, 12, 0, 0, 0, time.UTC)))

	got := readRoll(t, replay)
	assert.Equal(t, before, got)
	require.Len(t, got.Continuity.Contracts, 1)
	assert.Equal(t, "ESH2024", got.Continuity.Contracts[0].Symbol)
	assert.False(t, readRoll(t, nil).Complete, "once it is in use the whole month counts")

	known := readRoll(t, func(r *ContinuousRequest) { r.AsOf = rollLast.Add(time.Hour) })
	require.Len(t, known.Continuity.Contracts, 2, "an available offset names both its inputs")
	assert.Empty(t, known.Continuity.Contracts[1].Version, "and reads no bar of the next contract")

	first := readRoll(t, func(r *ContinuousRequest) { r.AsOf = rollFrom })
	assert.Empty(t, first.Bars)
	assert.True(t, first.NotYetDue)
	assert.True(t, first.Complete)
}

func TestLoadContinuous_ATrailingGapEndsWhereWhatIsDueEnds(t *testing.T) {
	storetest.Root(t)
	missing := time.Date(2024, 3, 7, 0, 0, 0, 0, time.UTC)
	publishRollHours(t, "ESH2024", 5100, without(expectedHours(t, "ESH2024", rollFrom, rollTo), missing))
	publishRollHours(t, "ESM2024", 5160, expectedHours(t, "ESM2024", rollFrom, rollTo))

	got := readRoll(t, func(r *ContinuousRequest) { r.AsOf = missing.Add(time.Hour) })

	assert.Equal(t, []Gap{{Instrument: "ESH2024", Kind: Unexplained, Start: missing, End: missing.Add(time.Hour), Bars: 1}}, got.Gaps)
	// A range that ends inside what is due keeps its own end.
	end := missing.Add(30 * time.Minute)
	whole := readRoll(t, func(r *ContinuousRequest) { r.To = end })
	require.Len(t, whole.Gaps, 1)
	assert.Equal(t, end, whole.Gaps[0].End)

	// A daily bar's gap ends when it would have been available.
	daily := readRoll(t, func(r *ContinuousRequest) {
		r.Interval, r.AsOf = "d1", time.Date(2024, 3, 7, 22, 0, 0, 0, time.UTC)
	})
	require.Len(t, daily.Gaps, 1)
	assert.Equal(t, time.Date(2024, 3, 7, 22, 0, 0, 0, time.UTC), daily.Gaps[0].End)
}
