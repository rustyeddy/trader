package service

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

var spyComposite = seriesID{SourceComposite, "SPY", "d1"}

// cutover2024 is the test rule's cutover: Friday 2024-03-01.
var cutover2024 = day(time.March, 1)

// withRule replaces the SPY composition with a small one for the test: Stooq
// before 2024-03-01 and Alpaca from it, a tolerance of 1 bp and a window of five
// overlapping sessions, and reviewed as given.
func withRule(t *testing.T, reviewed map[string]reviewedDiscrepancy) {
	t.Helper()
	saved := compositions[spyComposite]
	compositions[spyComposite] = compositionRule{before: "stooq", from: "alpaca", cutover: cutover2024,
		tolerance: num.MustParseRate("0.0001"), returnTolerance: num.MustParseRate("0.0001"), window: 5, reviewed: reviewed}
	t.Cleanup(func() { compositions[spyComposite] = saved })
}

// sessions2024 are the US equity sessions of 2024 in [from, to), as midnight UTC.
func sessions2024(t *testing.T, from, to time.Time) []time.Time {
	t.Helper()
	var out []time.Time
	for d := from; d.Before(to); d = d.AddDate(0, 0, 1) {
		if _, err := canonical.USEquitySession(d.Year(), d.Month(), d.Day()); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// price is the fixture's close on the i-th session: between 498 and 502.
func price(i int) num.Price { return px(fmt.Sprintf("%d.%02d", 498+i%5, (i*37)%100)) }

// tradeSeries is a snapshot of one source: a bar per date closing at close(i),
// every price the close, with volume. alpaca gets its feed.
func tradeSeries(t *testing.T, source, name string, volume int64, dates []time.Time, close func(i int, d time.Time) num.Price) Snapshot {
	t.Helper()
	s := Snapshot{Data: []byte(name), AsOf: "2024-06-01", File: name}
	if source == "alpaca" {
		s.Feed = "sip"
	}
	for i, d := range dates {
		c := close(i, d)
		row := marketdata.SourceRow{Row: i + 1, Complete: true, Bar: marketdata.Bar{Instrument: "SPY", Time: d, Volume: volume,
			Trade: marketdata.OHLC{Open: c, High: c, Low: c, Close: c}}}
		if k := len(s.Partitions); k == 0 || s.Partitions[k-1].Month != d.Month() {
			s.Partitions = append(s.Partitions, marketdata.SourcePartition{Source: source, Instrument: "SPY", Interval: "d1",
				Year: d.Year(), Month: d.Month(), Fingerprint: name + d.Month().String()})
		}
		s.Partitions[len(s.Partitions)-1].Rows = append(s.Partitions[len(s.Partitions)-1].Rows, row)
	}
	return s
}

// fixture publishes Stooq from 2024-01-02 and Alpaca from 2024-02-01, both to
// April, Alpaca's closes twice Stooq's (volume 2000 against 1000, to tell the
// bars apart), each close passed through edit (which may drop a date by
// returning a zero price). It returns the two builds.
func fixture(t *testing.T, edit func(source string, d time.Time, c num.Price) num.Price) (stooq, alpaca SeriesBuild) {
	t.Helper()
	ctx := context.Background()
	all := sessions2024(t, day(time.January, 2), day(time.May, 1))
	index := map[time.Time]int{}
	for i, d := range all {
		index[d] = i
	}
	pick := func(source string, from time.Time, factor int64) []time.Time {
		var out []time.Time
		for _, d := range all {
			if !d.Before(from) && !edit(source, d, scaled(price(index[d]), factor)).IsZero() {
				out = append(out, d)
			}
		}
		return out
	}
	stooqDates, alpacaDates := pick("stooq", all[0], 1), pick("alpaca", day(time.February, 1), 2)
	var err error
	stooq, err = BuildSeries(ctx, tradeSeries(t, "stooq", "stooq-input", 1000, stooqDates, func(_ int, d time.Time) num.Price {
		return edit("stooq", d, price(index[d]))
	}), builtAt)
	require.NoError(t, err)
	alpaca, err = BuildSeries(ctx, tradeSeries(t, "alpaca", "alpaca-input", 2000, alpacaDates, func(_ int, d time.Time) num.Price {
		return edit("alpaca", d, scaled(price(index[d]), 2))
	}), builtAt)
	require.NoError(t, err)
	return stooq, alpaca
}

func scaled(p num.Price, factor int64) num.Price {
	out, err := p.MulRate(num.MustParseRate(fmt.Sprint(factor)))
	if err != nil {
		panic(err)
	}
	return out
}

// unchanged is an edit that changes nothing.
func unchanged(_ string, _ time.Time, c num.Price) num.Price { return c }

// composeAndBuild composes the series and publishes it.
func composeAndBuild(t *testing.T, at time.Time) (Composed, SeriesBuild) {
	t.Helper()
	composed, err := Compose(context.Background(), "SPY", "d1")
	require.NoError(t, err)
	built, err := BuildSeries(context.Background(), composed.Snapshot, at)
	require.NoError(t, err)
	return composed, built
}

func loadComposite(t *testing.T, allowMissing bool) (LoadResult, error) {
	t.Helper()
	return Load(context.Background(), LoadRequest{Source: SourceComposite, Instrument: "SPY", Interval: "d1",
		From: day(time.January, 1), To: day(time.May, 1), AllowMissing: allowMissing})
}

// barOn is the bar of series opening on the session of date d.
func barOn(t *testing.T, bars []marketdata.Bar, d time.Time) marketdata.Bar {
	t.Helper()
	s, err := canonical.USEquitySession(d.Year(), d.Month(), d.Day())
	require.NoError(t, err)
	for _, b := range bars {
		if b.Time.Equal(s.Open) {
			return b
		}
	}
	t.Fatalf("no bar on %s", d.Format(time.DateOnly))
	return marketdata.Bar{}
}

// TestCompose_TheLaterInputOwnsTheCutoverOnceAndTheEarlierIsRebased: Stooq
// supplies every session before the cutover, its prices times the factor
// (Alpaca's close over Stooq's on the cutover, here 2), and Alpaca every session
// from the cutover on, unchanged: each session once, the cutover Alpaca's. The
// files record both inputs' snapshots and versions, the cutover and the factor.
func TestCompose_TheLaterInputOwnsTheCutoverOnceAndTheEarlierIsRebased(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	stooq, alpaca := fixture(t, unchanged)

	composed, built := composeAndBuild(t, builtAt.Add(time.Hour))

	got, err := loadComposite(t, false)
	require.NoError(t, err)
	stooqBars := sessions2024(t, day(time.January, 2), cutover2024)
	alpacaBars := sessions2024(t, cutover2024, day(time.May, 1))
	require.Len(t, got.Series.Bars, len(stooqBars)+len(alpacaBars), "every session once")
	assert.Equal(t, len(stooqBars), composed.BeforeBars)
	assert.Equal(t, len(alpacaBars), composed.FromBars)
	at := barOn(t, got.Series.Bars, cutover2024)
	assert.Equal(t, int64(2000), at.Volume, "the cutover session is Alpaca's")
	prev := barOn(t, got.Series.Bars, day(time.February, 29))
	assert.Equal(t, int64(1000), prev.Volume, "the session before it is Stooq's")
	stooqPrev := scaled(price(len(stooqBars)-1), 1)
	assert.Equal(t, scaled(stooqPrev, 2), prev.Trade.Close, "rebased by the factor")
	for i, b := range got.Series.Bars {
		if i > 0 {
			assert.True(t, b.Time.After(got.Series.Bars[i-1].Time))
		}
	}

	want := Composition{Cutover: "2024-03-01",
		Before: CompositionInput{Source: "stooq", Snapshot: stooq.Fingerprint, Version: stooq.Version},
		From:   CompositionInput{Source: "alpaca", Feed: "sip", Snapshot: alpaca.Fingerprint, Version: alpaca.Version},
		Rebase: RebaseCloseRatioV1, Factor: "2"}
	assert.Equal(t, want, composed.Composition)
	assert.Equal(t, want, got.Data.Composition, "every file records the composition")
	assert.Equal(t, built.Fingerprint, got.Data.SnapshotFingerprint)
	assert.Equal(t, "2024-06-01", got.Data.SnapshotAsOf)
	assert.Equal(t, canonical.PolicyUSEquityOvernightV1, got.Data.AvailabilityPolicy, "the later input's availability, for every bar")
	assert.Equal(t, string(canonical.EvidenceObserved), got.Data.AdjustmentEvidence)
	// With no discrepancy, the first verified session is the first with a window
	// of five overlapping sessions before it: Alpaca's sixth, 2024-02-08.
	assert.Equal(t, "2024-02-08", composed.Check.FirstVerified)
}

// TestCompose_TheHandoffIsNotAStep: the composed return into the cutover session
// is Stooq's own, so a buy-and-hold curve has no step where the providers meet.
func TestCompose_TheHandoffIsNotAStep(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, unchanged)
	composeAndBuild(t, builtAt.Add(time.Hour))

	got, err := loadComposite(t, false)
	require.NoError(t, err)
	before, at := barOn(t, got.Series.Bars, day(time.February, 29)), barOn(t, got.Series.Bars, cutover2024)
	composed, err := at.Trade.Close.Div(before.Trade.Close)
	require.NoError(t, err)
	n := len(sessions2024(t, day(time.January, 2), cutover2024))
	own, err := price(n).Div(price(n - 1))
	require.NoError(t, err)
	assert.Equal(t, own, composed)
}

// TestCompose_AnAlpacaGapAfterTheCutoverStaysAGap: Alpaca lacks a session after
// the cutover that Stooq has; Stooq does not fill it, and the composed series
// reports it as a gap, like Stooq's own gap before the cutover.
func TestCompose_AnAlpacaGapAfterTheCutoverStaysAGap(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, func(source string, d time.Time, c num.Price) num.Price {
		if source == "alpaca" && d.Equal(day(time.March, 12)) || source == "stooq" && d.Equal(day(time.January, 17)) {
			return num.Price{}
		}
		return c
	})

	composed, _ := composeAndBuild(t, builtAt.Add(time.Hour))

	assert.Equal(t, []CarriedGap{{Source: "stooq", First: "2024-01-17", Sessions: 1}, {Source: "alpaca", First: "2024-03-12", Sessions: 1}},
		composed.Check.Gaps)
	_, err := loadComposite(t, false)
	require.ErrorIs(t, err, ErrIncomplete, "a gap a strict read refuses")
	assert.ErrorContains(t, err, "gap unexplained 2024-03-12T13:30Z")
	got, err := loadComposite(t, true)
	require.NoError(t, err)
	for _, b := range got.Series.Bars {
		assert.NotEqual(t, "2024-03-12", sessionDate(b.Time), "Stooq does not fill Alpaca's gap")
	}
}

// TestCompose_RefusesALevelStepAtTheHandoff: Stooq is not adjusted for a
// dividend paid in the window before the cutover, so before it Stooq's prices
// are on another basis than after it. The returns from the cutover on agree, and
// the labels match, but the level check refuses, and nothing is archived.
func TestCompose_RefusesALevelStepAtTheHandoff(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, func(source string, d time.Time, c num.Price) num.Price {
		if source == "stooq" && d.Before(day(time.February, 27)) {
			v, err := c.MulRate(num.MustParseRate("1.005"))
			require.NoError(t, err)
			return v
		}
		return c
	})

	_, err := Compose(context.Background(), "SPY", "d1")

	require.ErrorIs(t, err, ErrComposition)
	assert.ErrorContains(t, err, "a level step at the handoff: on 2024-02-23")
	exists, err := store.Exists("composite")
	require.NoError(t, err)
	assert.False(t, exists, "nothing is archived or published")
}

// TestCompose_ADiscrepancyAfterTheCutoverIsRefusedUnlessReviewed: Stooq lacks a
// dividend adjustment on 2024-03-20, after the cutover: its return that day is
// lower than Alpaca's. Unreviewed, the composition is refused; on the reviewed
// list it is composed, with Alpaca's bars unchanged and the session recorded.
func TestCompose_ADiscrepancyAfterTheCutoverIsRefusedUnlessReviewed(t *testing.T) {
	stooqUnadjustedFromMarch20 := func(source string, d time.Time, c num.Price) num.Price {
		if source == "stooq" && !d.Before(day(time.March, 20)) {
			v, err := c.MulRate(num.MustParseRate("0.997"))
			require.NoError(t, err)
			return v
		}
		return c
	}
	t.Run("not reviewed", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, nil)
		fixture(t, stooqUnadjustedFromMarch20)

		_, err := Compose(context.Background(), "SPY", "d1")

		require.ErrorIs(t, err, ErrComposition)
		assert.ErrorContains(t, err, "the reviewed list does not explain it: 2024-03-20 (stooq ")
	})
	// Stooq falls by 0.3% more than Alpaca: Alpaca's return minus Stooq's is
	// 0.003 times the day's ratio, 0.003 within 0.00003 at the fixture's prices.
	reviewed := map[string]reviewedDiscrepancy{"2024-03-20": {difference: num.MustParseRate("0.003"),
		tolerance: num.MustParseRate("0.0001"), reason: "stooq lacks the dividend"}}
	t.Run("reviewed", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, reviewed)
		_, alpaca := fixture(t, stooqUnadjustedFromMarch20)

		composed, _ := composeAndBuild(t, builtAt.Add(time.Hour))

		require.Len(t, composed.Check.Reviewed, 1)
		assert.Equal(t, "2024-03-20", composed.Check.Reviewed[0].Session)
		assert.Equal(t, "stooq lacks the dividend", composed.Check.Reviewed[0].Reason)
		assert.Equal(t, "0.003", composed.Check.Reviewed[0].Expected)
		got, err := loadComposite(t, false)
		require.NoError(t, err)
		want, err := Load(context.Background(), LoadRequest{Source: "alpaca", Instrument: "SPY", Interval: "d1", From: day(time.March, 20), To: day(time.March, 21)})
		require.NoError(t, err)
		assert.Equal(t, want.Series.Bars[0].Trade, barOn(t, got.Series.Bars, day(time.March, 20)).Trade, "Alpaca's bar, not corrected")
		assert.Equal(t, alpaca.Version, composed.Composition.From.Version)
	})
	// The same date with another discrepancy (#801 review): Alpaca also falls by
	// 3% from 2024-03-20. A reviewed date waives only the reviewed difference.
	t.Run("another discrepancy on a reviewed date", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, reviewed)
		fixture(t, func(source string, d time.Time, c num.Price) num.Price {
			c = stooqUnadjustedFromMarch20(source, d, c)
			if source == "alpaca" && !d.Before(day(time.March, 20)) {
				v, err := c.MulRate(num.MustParseRate("0.97"))
				require.NoError(t, err)
				return v
			}
			return c
		})

		_, err := Compose(context.Background(), "SPY", "d1")

		require.ErrorIs(t, err, ErrComposition)
		assert.ErrorContains(t, err, "2024-03-20 (stooq ")
		assert.ErrorContains(t, err, "not the reviewed 0.003)")
	})
}

// TestCompose_RefusesAnInputMissingAMonthItsManifestLists (#801 review): the
// first Stooq month's file is gone while the version's manifest still lists it.
// The composition reads that version and refuses, rather than composing without
// January under a version that names the whole input.
func TestCompose_RefusesAnInputMissingAMonthItsManifestLists(t *testing.T) {
	root := storetest.Root(t)
	withRule(t, nil)
	fixture(t, unchanged)
	s, err := canonical.Current("stooq", "SPY", canonical.D1)
	require.NoError(t, err)
	path, err := s.Path(spyKey(time.January))
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, path)))

	_, err = Compose(context.Background(), "SPY", "d1")

	require.ErrorIs(t, err, ErrComposition)
	assert.ErrorContains(t, err, "stooq SPY d1 version "+s.Version+" lists 2024-01, which is missing")
}

// TestCompose_TheLevelWindowIsFullOnBothSides (#801 review): the window needs
// five overlapping sessions after the cutover as well as before, and the fifth
// is checked.
func TestCompose_TheLevelWindowIsFullOnBothSides(t *testing.T) {
	stooqThrough := func(last time.Time) func(string, time.Time, num.Price) num.Price {
		return func(source string, d time.Time, c num.Price) num.Price {
			if source == "stooq" && d.After(last) {
				return num.Price{}
			}
			return c
		}
	}
	t.Run("five sessions after the cutover", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, nil)
		fixture(t, stooqThrough(day(time.March, 8)))
		_, err := Compose(context.Background(), "SPY", "d1")
		require.NoError(t, err)
	})
	for name, last := range map[string]time.Time{"four": day(time.March, 7), "none": cutover2024} {
		t.Run(name+" after the cutover", func(t *testing.T) {
			storetest.Root(t)
			withRule(t, nil)
			fixture(t, stooqThrough(last))

			_, err := Compose(context.Background(), "SPY", "d1")

			require.ErrorIs(t, err, ErrComposition)
			assert.ErrorContains(t, err, "overlapping sessions after the cutover 2024-03-01, fewer than the 5 the level check needs")
		})
	}
	// Alpaca drifts by 0.6 bp on 03-07 and again on 03-08, the fifth session
	// after the cutover: each return agrees within 1 bp, the level on 03-08 does not.
	t.Run("a level step on the last session of the window", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, nil)
		fixture(t, func(source string, d time.Time, c num.Price) num.Price {
			factor := ""
			switch {
			case source != "alpaca" || d.Before(day(time.March, 7)):
				return c
			case d.Equal(day(time.March, 7)):
				factor = "1.00006"
			default:
				factor = "1.00012"
			}
			v, err := c.MulRate(num.MustParseRate(factor))
			require.NoError(t, err)
			return v
		})

		_, err := Compose(context.Background(), "SPY", "d1")

		require.ErrorIs(t, err, ErrComposition)
		assert.ErrorContains(t, err, "a level step at the handoff: on 2024-03-08")
	})
}

// TestCompose_ADiscrepancyBeforeTheCutoverIsStooqsAndCounted: Alpaca's close of
// 2024-02-08 is wrong. Stooq supplies that session, so the composition stands; the
// two returns it spoils are counted, and the first verified session is the first
// whose level window no longer reaches it.
func TestCompose_ADiscrepancyBeforeTheCutoverIsStooqsAndCounted(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, func(source string, d time.Time, c num.Price) num.Price {
		if source == "alpaca" && d.Equal(day(time.February, 8)) {
			v, err := c.MulRate(num.MustParseRate("1.02"))
			require.NoError(t, err)
			return v
		}
		return c
	})

	composed, _ := composeAndBuild(t, builtAt.Add(time.Hour))

	assert.Equal(t, 2, composed.Check.BeforeCutover)
	require.Len(t, composed.Discrepancies, 2)
	assert.ElementsMatch(t, []string{"2024-02-08", "2024-02-09"}, []string{composed.Discrepancies[0].Session, composed.Discrepancies[1].Session})
	// Alpaca's overlap starts 2024-02-01; 02-08 is its sixth session, so with a
	// window of five the first cutover whose window leaves it out is the 12th
	// overlapping session, 02-16 (02-19 is Presidents' Day).
	assert.Equal(t, "2024-02-16", composed.Check.FirstVerified)
	got, err := loadComposite(t, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), barOn(t, got.Series.Bars, day(time.February, 8)).Volume, "Stooq supplies it")
}

func TestCompose_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(string, time.Time, num.Price) num.Price
		want string
	}{
		"the cutover missing from Alpaca": {func(s string, d time.Time, c num.Price) num.Price {
			if s == "alpaca" && d.Equal(cutover2024) {
				return num.Price{}
			}
			return c
		}, "the cutover 2024-03-01 is not a session both inputs have (the later input has it: false)"},
		"too little overlap before the cutover": {func(s string, d time.Time, c num.Price) num.Price {
			if s == "alpaca" && d.Before(day(time.February, 26)) {
				return num.Price{}
			}
			return c
		}, "4 overlapping sessions before the cutover 2024-03-01, fewer than the 5"},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			withRule(t, nil)
			fixture(t, tc.edit)

			_, err := Compose(context.Background(), "SPY", "d1")

			require.ErrorIs(t, err, ErrComposition)
			assert.ErrorContains(t, err, tc.want)
		})
	}
	t.Run("no published input", func(t *testing.T) {
		storetest.Root(t)
		withRule(t, nil)
		_, err := BuildSeries(context.Background(), tradeSeries(t, "stooq", "s", 1000, sessions2024(t, day(time.January, 2), day(time.May, 1)),
			func(i int, _ time.Time) num.Price { return price(i) }), builtAt)
		require.NoError(t, err)

		_, err = Compose(context.Background(), "SPY", "d1")

		require.ErrorIs(t, err, ErrComposition)
		assert.ErrorContains(t, err, "alpaca SPY d1 has no published version")
	})
	t.Run("an unsupported series", func(t *testing.T) {
		_, err := Compose(context.Background(), "DIA", "d1")
		assert.ErrorIs(t, err, ErrUnsupportedSeries)
	})
}

// TestCompose_ARerunIsTheSameSnapshotAndALaterBuildIsStrict: the same inputs
// compose to the same bytes, so a rerun publishes nothing; once the series is
// published every composition is strict.
func TestCompose_ARerunIsTheSameSnapshotAndALaterBuildIsStrict(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, unchanged)
	first, built := composeAndBuild(t, builtAt.Add(time.Hour))
	assert.False(t, first.Snapshot.Strict, "the first build has nothing to compare with")

	again, rebuilt := composeAndBuild(t, builtAt.Add(2*time.Hour))

	assert.True(t, again.Snapshot.Strict)
	assert.Equal(t, first.Snapshot.Data, again.Snapshot.Data)
	assert.Equal(t, built.Version, rebuilt.Version, "nothing new to publish")
}

// TestParseComposite reads back what Compose wrote and refuses what it did not.
func TestParseComposite(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, unchanged)
	composed, err := Compose(context.Background(), "SPY", "d1")
	require.NoError(t, err)
	data := string(composed.Snapshot.Data)

	c, parts, err := ParseComposite("SPY", composed.Snapshot.Data)

	require.NoError(t, err)
	assert.Equal(t, composed.Composition, c)
	require.Len(t, parts, 4)
	assert.Equal(t, SourceComposite, parts[0].Source)
	assert.Equal(t, 1, parts[0].Rows[0].Row)
	assert.Equal(t, day(time.January, 2), parts[0].Rows[0].Bar.Time, "midnight UTC of the date")

	for name, tc := range map[string]struct{ from, to, want string }{
		"another symbol":             {"symbol=SPY", "symbol=QQQ", "is not a composite-v1 header of SPY"},
		"a row from the wrong input": {"2024-03-01,alpaca", "2024-03-01,stooq", "2024-03-01 comes from stooq, but the cutover 2024-03-01 gives it to alpaca"},
		"an unknown field":           {`"cutover"`, `"x":1,"cutover"`, `unknown field "x"`},
		"a bad factor":               {`"factor":"2"`, `"factor":"-2"`, `factor "-2" is not a positive decimal`},
		"a bad row":                  {"2024-03-01,alpaca,", "2024-03-01,alpaca,x", `price "x`},
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, data, tc.from)
			_, _, err := ParseComposite("SPY", []byte(strings.Replace(data, tc.from, tc.to, 1)))
			require.ErrorIs(t, err, canonical.ErrMalformedData)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// TestBuildSeries_OnlyAComposedSeriesRecordsAComposition: a composite snapshot
// without its composition, and another source's with one, are refused.
func TestBuildSeries_OnlyAComposedSeriesRecordsAComposition(t *testing.T) {
	storetest.Root(t)
	withRule(t, nil)
	fixture(t, unchanged)
	composed, err := Compose(context.Background(), "SPY", "d1")
	require.NoError(t, err)

	bare := composed.Snapshot
	bare.Composition = Composition{}
	_, err = BuildSeries(context.Background(), bare, builtAt)
	assert.ErrorIs(t, err, ErrUnsupportedSeries)

	other := days("x", day(time.March, 1))
	other.Composition = composed.Composition
	_, err = BuildSeries(context.Background(), other, builtAt)
	assert.ErrorIs(t, err, ErrUnsupportedSeries)
}

// TestCompositions_SPY is the owner's reviewed rule for SPY d1 (ADR-100).
func TestCompositions_SPY(t *testing.T) {
	r := compositions[spyComposite]
	assert.Equal(t, "stooq", r.before)
	assert.Equal(t, "alpaca", r.from)
	assert.Equal(t, time.Date(2022, time.July, 5, 0, 0, 0, 0, time.UTC), r.cutover)
	assert.Equal(t, "0.0001", r.tolerance.String())
	assert.Equal(t, "0.0001", r.returnTolerance.String())
	assert.False(t, r.recordLater, "a later difference refuses")
	assert.Equal(t, 20, r.window)
	assert.Equal(t, []string{"2025-06-20", "2025-09-19", "2025-12-19", "2026-03-20", "2026-06-18"}, slices.Sorted(maps.Keys(r.reviewed)))
	assert.True(t, SupportsSeries(SourceComposite, "SPY", "d1"))
}

// TestCompositions_Funds is the owner's rule for the other funds (#878): one
// rule, shared, for each of usFunds, and reused for each of usStocks (#892).
func TestCompositions_Funds(t *testing.T) {
	for _, symbol := range slices.Concat(usFunds, usStocks) {
		r, ok := compositions[seriesID{SourceComposite, symbol, "d1"}]
		require.True(t, ok, symbol)
		assert.Equal(t, "stooq", r.before, symbol)
		assert.Equal(t, "alpaca", r.from, symbol)
		assert.Equal(t, compositions[spyComposite].cutover, r.cutover, symbol)
		assert.Equal(t, "0.0015", r.tolerance.String(), symbol)
		assert.Equal(t, "0.0005", r.returnTolerance.String(), symbol)
		assert.Equal(t, 20, r.window, symbol)
		assert.True(t, r.recordLater, symbol)
		assert.Empty(t, r.reviewed, symbol)
	}
	assert.Len(t, compositions, len(usFunds)+len(usStocks)+1)
}

// publish2022 publishes Stooq from 2022-05-02 and Alpaca from 2022-06-01, both
// through August, for symbol, around the reviewed cutover 2022-07-05. Alpaca's
// closes are twice Stooq's, each Stooq close times edit's factor for its date.
// name distinguishes the Stooq input of one publication from another's.
func publish2022(t *testing.T, symbol, name string, edit func(date string) string) {
	t.Helper()
	all := sessions2024(t, time.Date(2022, 5, 2, 0, 0, 0, 0, time.UTC), time.Date(2022, 9, 1, 0, 0, 0, 0, time.UTC))
	for _, source := range []string{"stooq", "alpaca"} {
		var dates []time.Time
		var closes []num.Price
		for i, d := range all {
			if source == "alpaca" && d.Month() < time.June {
				continue
			}
			c := price(i)
			if source == "alpaca" {
				c = scaled(c, 2)
			} else if f := edit(d.Format(time.DateOnly)); f != "" {
				v, err := c.MulRate(num.MustParseRate(f))
				require.NoError(t, err)
				c = v
			}
			dates, closes = append(dates, d), append(closes, c)
		}
		input := source + "-" + symbol
		if source == "stooq" {
			input += name
		}
		s := tradeSeries(t, source, input, 1000, dates, func(i int, _ time.Time) num.Price { return closes[i] })
		for i := range s.Partitions {
			s.Partitions[i].Instrument = symbol
			for k := range s.Partitions[i].Rows {
				s.Partitions[i].Rows[k].Bar.Instrument = symbol
			}
		}
		_, err := BuildSeries(context.Background(), s, builtAt)
		require.NoError(t, err)
	}
}

// same2022 leaves Stooq's closes as they are.
func same2022(string) string { return "" }

// compose2022 composes symbol and publishes it.
func compose2022(t *testing.T, symbol string, at time.Time) (Composed, SeriesBuild, error) {
	t.Helper()
	composed, err := Compose(context.Background(), symbol, "d1")
	if err != nil {
		return composed, SeriesBuild{}, err
	}
	built, err := BuildSeries(context.Background(), composed.Snapshot, at)
	return composed, built, err
}

func load2022(t *testing.T, source, symbol string) []marketdata.Bar {
	t.Helper()
	from := time.Date(2022, 5, 1, 0, 0, 0, 0, time.UTC)
	if source == "alpaca" {
		from = from.AddDate(0, 1, 0)
	}
	got, err := Load(context.Background(), LoadRequest{Source: source, Instrument: symbol, Interval: "d1",
		From: from, To: time.Date(2022, 9, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	return got.Series.Bars
}

// TestCompose_TheFundRuleComposesAFundWithNoJump composes XLF under the shared
// rule: every composed daily return is Stooq's own up to and into the cutover and
// Alpaca's after it, so there is no step at the handoff.
func TestCompose_TheFundRuleComposesAFundWithNoJump(t *testing.T) {
	storetest.Root(t)
	publish2022(t, "XLF", "", same2022)

	composed, _, err := compose2022(t, "XLF", builtAt.Add(time.Hour))

	require.NoError(t, err)
	assert.Equal(t, "2022-07-05", composed.Composition.Cutover)
	assert.Equal(t, "2", composed.Composition.Factor)
	assert.Equal(t, "0.0015", composed.Check.Tolerance)
	assert.Equal(t, "0.0005", composed.Check.ReturnTolerance)
	assert.Empty(t, composed.Check.Recorded)
	assert.Contains(t, string(composed.Snapshot.Data), `"tolerance":"0.0015","return_tolerance":"0.0005"`)
	assert.Contains(t, string(composed.Snapshot.Data), `"recorded":[]`)

	got := load2022(t, SourceComposite, "XLF")
	stooq, alpaca := load2022(t, "stooq", "XLF"), load2022(t, "alpaca", "XLF")
	require.Len(t, got, len(stooq))
	offset := len(stooq) - len(alpaca)
	cutover := slices.IndexFunc(got, func(b marketdata.Bar) bool { return b.Time.Format(time.DateOnly) == "2022-07-05" })
	require.Positive(t, cutover)
	for i := 1; i < len(got); i++ {
		want := []marketdata.Bar{stooq[i-1], stooq[i]}
		if i > cutover {
			want = []marketdata.Bar{alpaca[i-1-offset], alpaca[i-offset]}
		}
		own, err := want[1].Trade.Close.Div(want[0].Trade.Close)
		require.NoError(t, err)
		composed, err := got[i].Trade.Close.Div(got[i-1].Trade.Close)
		require.NoError(t, err)
		assert.Equal(t, own, composed, got[i].Time.Format(time.DateOnly))
	}
}

// TestCompose_TheFundRuleRefusesALevelStepOver15BP: Stooq is off before
// 2022-06-10, 17 sessions before the cutover. A step of 14 bp passes; 16 bp is
// refused and leaves the published series as it was.
func TestCompose_TheFundRuleRefusesALevelStepOver15BP(t *testing.T) {
	storetest.Root(t)
	stepped := func(factor string) func(string) string {
		return func(date string) string {
			if date < "2022-06-10" {
				return factor
			}
			return ""
		}
	}
	publish2022(t, "QQQ", "", stepped("1.0014"))
	_, built, err := compose2022(t, "QQQ", builtAt.Add(time.Hour))
	require.NoError(t, err, "14 bp is inside the tolerance")

	publish2022(t, "QQQ", "-restated", stepped("1.0016"))
	_, err = Compose(context.Background(), "QQQ", "d1")

	require.ErrorIs(t, err, ErrComposition)
	assert.ErrorContains(t, err, "a level step at the handoff: on 2022-06-03")
	current, err := canonical.Current(SourceComposite, "QQQ", canonical.D1)
	require.NoError(t, err)
	assert.Equal(t, built.Version, current.Version)
}

// TestCompose_ALaterDifferenceIsRecordedForAFundAndRefusedForSPY: Stooq misses a
// dividend from 2022-08-15, past the level window. A fund records it, keeping
// Alpaca's bars; SPY's rule refuses it. A 3 bp difference is not listed.
func TestCompose_ALaterDifferenceIsRecordedForAFundAndRefusedForSPY(t *testing.T) {
	missed := func(date string) string {
		switch {
		case date >= "2022-08-22":
			return "0.9967" // 3 bp more, on the 22nd
		case date >= "2022-08-15":
			return "0.997"
		}
		return ""
	}
	t.Run("a fund", func(t *testing.T) {
		storetest.Root(t)
		publish2022(t, "SHY", "", missed)

		composed, _, err := compose2022(t, "SHY", builtAt.Add(time.Hour))

		require.NoError(t, err)
		require.Len(t, composed.Check.Recorded, 1)
		assert.Equal(t, "2022-08-15", composed.Check.Recorded[0].Session)
		assert.Empty(t, composed.Check.Recorded[0].Expected)
		assert.Empty(t, composed.Check.Reviewed)
		assert.NotEmpty(t, composed.Check.FirstVerified)
		assert.LessOrEqual(t, composed.Check.FirstVerified, "2022-07-05", "a recorded difference does not move it")
		c, _, err := ParseComposite("SHY", composed.Snapshot.Data)
		require.NoError(t, err)
		assert.Equal(t, composed.Composition, c)
		assert.Contains(t, string(composed.Snapshot.Data), `"recorded":[{"session":"2022-08-15",`)
		assert.Equal(t, barOn2022(t, load2022(t, "alpaca", "SHY"), "2022-08-15").Trade,
			barOn2022(t, load2022(t, SourceComposite, "SHY"), "2022-08-15").Trade)
	})
	t.Run("SPY", func(t *testing.T) {
		storetest.Root(t)
		publish2022(t, "SPY", "", missed)

		_, err := Compose(context.Background(), "SPY", "d1")

		require.ErrorIs(t, err, ErrComposition)
		assert.ErrorContains(t, err, "the reviewed list does not explain it: 2022-08-15")
	})
}

func barOn2022(t *testing.T, bars []marketdata.Bar, date string) marketdata.Bar {
	t.Helper()
	i := slices.IndexFunc(bars, func(b marketdata.Bar) bool { return b.Time.Format(time.DateOnly) == date })
	require.GreaterOrEqual(t, i, 0, date)
	return bars[i]
}

// TestCompose_SPYsSnapshotHasNoNewFields: SPY's verification line is as before
// the funds were added, so its composed bytes do not change.
func TestCompose_SPYsSnapshotHasNoNewFields(t *testing.T) {
	storetest.Root(t)
	publish2022(t, "SPY", "", same2022)

	composed, err := Compose(context.Background(), "SPY", "d1")

	require.NoError(t, err)
	assert.Contains(t, string(composed.Snapshot.Data), `# verification {"overlap_first":"2022-06-01","overlap_last":"2022-08-31","sessions":64,"tolerance":"0.0001","window":20,"first_verified":"2022-06-30","discrepancies_before_cutover":0,"reviewed":[],"gaps":[]}`+"\n")
}
