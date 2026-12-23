package indicators

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probe is one indicator seen through what the gap tests need, the same for all nine
// types: it is fed bars (a single-sample type takes the close), and reports its
// marks and one number that changes when any sample in the value's window changes.
type probe struct {
	update func(b bar) error
	note   func(missing int)
	gaps   func() GapSpan
	ready  func() bool
	value  func() float64
	raw    func(x float64) error // the sample entry of a single-sample type, which rejects some
}

// gapKind is a type under test and its documented reach, in Updates from the closing
// sample.
type gapKind struct {
	name   string
	build  func(t *testing.T, period int) probe
	reach  func(period int) int
	finite bool                 // the value forgets a sample outside its window
	ready  func(period int) int // the index (from 0) of the Update that makes it ready
}

type sampleIndicator interface {
	Update(float64) error
	NoteGap(int)
	Gaps() GapSpan
	Ready() bool
}

func closeOf(b bar) float64 { return float64(b.c) / 100000 }

func single(x sampleIndicator, value func() float64) probe {
	return probe{update: func(b bar) error { return x.Update(closeOf(b)) }, note: x.NoteGap, gaps: x.Gaps, ready: x.Ready, value: value, raw: x.Update}
}

type barIndicator interface {
	Update(h, l, c num.Price) error
	NoteGap(int)
	Gaps() GapSpan
	Ready() bool
	Value() float64
}

func barred(x barIndicator) probe {
	// px formats a string, so each price is made once and a test that counts
	// allocations sees the indicator's own.
	made := map[int64]num.Price{}
	price := func(points int64) num.Price {
		if p, ok := made[points]; ok {
			return p
		}
		made[points] = px(points)
		return made[points]
	}
	return probe{update: func(b bar) error { return x.Update(price(b.h), price(b.l), price(b.c)) },
		note: x.NoteGap, gaps: x.Gaps, ready: x.Ready, value: x.Value}
}

func mustBuild[T any](x T, err error) T {
	if err != nil {
		panic(err)
	}
	return x
}

var gapKinds = []gapKind{
	{name: "SMA", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewSMA(p)); return single(x, x.Value) }},
	{name: "RollingStdDev", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewRollingStdDev(p)); return single(x, x.Value) }},
	{name: "ZScore", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe {
			x := mustBuild(NewZScore(p))
			return single(x, func() float64 { z, _ := x.Value(); return z })
		}},
	{name: "Efficiency (log)", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewLogEfficiency(p)); return single(x, x.Path) }},
	{name: "Efficiency (price)", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewPriceEfficiency(p)); return single(x, x.Path) }},
	{name: "ATR", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { return barred(mustBuild(NewATR(p))) }},
	{name: "EMA", reach: func(p int) int { return 3 * p }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewEMA(p)); return single(x, x.Value) }},
	{name: "RSI", reach: func(p int) int { return 5 * p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { x := mustBuild(NewRSI(p)); return single(x, x.Value) }},
	{name: "WilderATR", reach: func(p int) int { return 5 * p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { return barred(mustBuild(NewWilderATR(p))) }},
	{name: "ADX", reach: func(p int) int { return 7 * p }, ready: func(p int) int { return 2*p - 1 },
		build: func(t *testing.T, p int) probe { return barred(mustBuild(NewADX(p))) }},
}

func kindNamed(t *testing.T, name string) gapKind {
	t.Helper()
	for _, k := range gapKinds {
		if k.name == name {
			return k
		}
	}
	t.Fatalf("no gap kind %q", name)
	return gapKind{}
}

// walkBars is n bars of a random walk near 1.5, from seed; shift moves every bar by
// that many points.
func walkBars(seed uint64, n int, shift int64) []bar {
	r := rand.New(rand.NewPCG(seed, 843))
	out := make([]bar, n)
	c := int64(150000)
	for i := range out {
		step := int64(1 + r.IntN(200))
		if r.IntN(2) == 0 {
			step = -step
		}
		c += step
		out[i] = bar{h: c + shift + int64(r.IntN(150)), l: c + shift - int64(r.IntN(150)), c: c + shift}
	}
	return out
}

// twoHistories gives two runs of n bars that share every bar from index at on and
// differ at every bar before it, by a different walk shifted by 5000 points.
func twoHistories(seed uint64, n, at int) (a, b []bar) {
	a = walkBars(seed, n, 0)
	b = append(walkBars(seed+7919, at, 5000), a[at:]...)
	return a, b
}

func feedAll(t *testing.T, p probe, bars []bar) {
	t.Helper()
	for _, b := range bars {
		require.NoError(t, p.update(b))
	}
}

// differs reports whether two values differ by more than floating-point residue of a
// running sum.
func differs(a, b float64) bool { return math.Abs(a-b) > 1e-9*(1+math.Abs(a)) }

// checkReach feeds two histories that share every bar from the gap's closing sample
// on, with a gap noted before it in both, and checks for each Update from the closing
// sample on:
//   - the marks: Spans exactly for reach Updates, then none, Missing and Since;
//   - for a finite window, independently of the marks, that changing only the bars from
//     before the gap changes the value for exactly reach Updates and no longer after;
//   - that a run without NoteGap gives the same values to the last bit.
//
// A recursive type never forgets, so only its marks are checked here.
func checkReach(t *testing.T, kind gapKind, periods ...int) {
	t.Helper()
	for _, period := range periods {
		reach := kind.reach(period)
		at := kind.ready(period) + period + 6 // well after the first value
		n := at + reach + 8
		bars, other := twoHistories(uint64(period), n, at)
		a, b, plain := kind.build(t, period), kind.build(t, period), kind.build(t, period)
		for i := range n {
			if i == at {
				a.note(7)
				b.note(7)
				assert.Equal(t, GapSpan{Since: -1}, a.gaps(), "%s(%d): the gap does not mark the value computed before it", kind.name, period)
			}
			require.NoError(t, a.update(bars[i]))
			require.NoError(t, b.update(other[i]))
			require.NoError(t, plain.update(bars[i]))
			assert.Equal(t, plain.value(), a.value(), "%s(%d) update %d: NoteGap changes nothing", kind.name, period, i)
			assert.Equal(t, plain.ready(), a.ready())
			if i < at {
				assert.Equal(t, GapSpan{Since: -1}, a.gaps())
				continue
			}
			k := i - at
			want := GapSpan{Since: k}
			if k < reach {
				want.Spans, want.Missing = true, 7
			}
			assert.Equal(t, want, a.gaps(), "%s(%d): %d Updates after the closing sample", kind.name, period, k)
			if kind.finite {
				assert.Equal(t, k < reach, differs(a.value(), b.value()),
					"%s(%d): %d Updates after the closing sample, the bars before the gap change the value only while marked", kind.name, period, k)
			}
		}
	}
}

// modeBars is n bars from start in one of five regimes: a random walk, a steady rise,
// a steady fall, a chop (alternating steps) and a random walk with three times the
// ranges.
func modeBars(r *rand.Rand, n int, start int64, mode int) []bar {
	out := make([]bar, n)
	c := start
	for i := range out {
		step, rng := int64(1+r.IntN(200)), int64(r.IntN(150))
		switch mode {
		case 0:
			if r.IntN(2) == 0 {
				step = -step
			}
		case 2:
			step = -step
		case 3:
			if i%2 == 0 {
				step = -step
			}
		case 4:
			if r.IntN(2) == 0 {
				step = -step
			}
			step, rng = 3*step, 3*rng
		}
		c += step
		out[i] = bar{h: c + rng, l: c - rng, c: c}
	}
	return out
}

// regimeEffect runs two histories of different regimes (ma and mb) up to a gap closing
// at index at, where both stand on the same close so that the closing bar is the same,
// then the same bars of a third regime (ms). It returns how far apart the two values
// are just before the gap and at the first unmarked Update after it. It is the
// influence of the history before the gap on a value that is not a linear function of
// it (a ratio of smoothed moves), in the units of the value.
func regimeEffect(t *testing.T, kind gapKind, period, at int, seed uint64, ma, mb, ms int) (before, atHorizon float64) {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 1))
	reach := kind.reach(period)
	pa, pb := modeBars(r, at, 150000, ma), modeBars(r, at, 150000, mb)
	d := pa[at-1].c - pb[at-1].c
	for i := range pb {
		pb[i] = bar{h: pb[i].h + d, l: pb[i].l + d, c: pb[i].c + d}
	}
	a, b := kind.build(t, period), kind.build(t, period)
	for i := range at {
		require.NoError(t, a.update(pa[i]))
		require.NoError(t, b.update(pb[i]))
	}
	before = math.Abs(a.value() - b.value())
	for i, s := range modeBars(r, reach+1, pa[at-1].c, ms) {
		require.NoError(t, a.update(s))
		require.NoError(t, b.update(s))
		if i == reach {
			atHorizon = math.Abs(a.value() - b.value())
		}
	}
	return before, atHorizon
}

// worstRegimeEffect is the largest atHorizon over gaps in the seed and after it and
// over every pair of regimes before the gap and every regime after it, and the
// largest atHorizon/before among the cases whose values were at least minBefore apart
// before the gap (a ratio of two small differences says nothing).
func worstRegimeEffect(t *testing.T, kind gapKind, periods []int, minBefore float64) (points, ratio float64) {
	t.Helper()
	for _, period := range periods {
		var ats []int
		for at := 1; at <= kind.ready(period)+2; at += max(1, period/3) {
			ats = append(ats, at)
		}
		for at := kind.ready(period) + period; at < kind.ready(period)+2*period+3; at += max(3, period) {
			ats = append(ats, at)
		}
		for _, at := range ats {
			for seed := uint64(1); seed <= 2; seed++ {
				for ma := range 5 {
					for mb := range 5 {
						for ms := range 5 {
							if ma == mb {
								continue
							}
							before, atHorizon := regimeEffect(t, kind, period, at, seed, ma, mb, ms)
							points = max(points, atHorizon)
							if before >= minBefore {
								ratio = max(ratio, atHorizon/before)
							}
						}
					}
				}
			}
		}
	}
	return points, ratio
}

func forEachKind(t *testing.T, f func(t *testing.T, k gapKind)) {
	for _, k := range gapKinds {
		t.Run(k.name, func(t *testing.T) { f(t, k) })
	}
}

// A gap before the first sample has no sample before it to follow: it is ignored.
func TestGaps_ANoteBeforeTheFirstSampleIsIgnored(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		p := k.build(t, 5)
		p.note(9)
		assert.Equal(t, GapSpan{Since: -1}, p.gaps())
		feedAll(t, p, walkBars(1, 60, 0))
		assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "it never marks anything, however long after")
	})
}

// Notes before one sample are one gap and their counts add; a count that is not
// positive notes nothing.
func TestGaps_SeveralNotesBeforeOneUpdateAreOneGapAndANonPositiveCountIsNothing(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		p := k.build(t, 5)
		bars := walkBars(2, 80, 0)
		feedAll(t, p, bars[:40])
		for _, n := range []int{0, -3, math.MinInt} {
			p.note(n)
		}
		require.NoError(t, p.update(bars[40]))
		assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "zero and negative counts note nothing")

		p.note(3)
		p.note(0)
		p.note(4)
		assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "the value was computed before the gap")
		require.NoError(t, p.update(bars[41]))
		assert.Equal(t, GapSpan{Spans: k.reach(5) > 0, Missing: map[bool]int{true: 7}[k.reach(5) > 0], Since: 0}, p.gaps())
	})
}

// A sample that Update rejects does not close the gap: the next accepted one does,
// and the rejected one leaves the marks as they were.
func TestGaps_ARejectedSampleDoesNotCloseAGap(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		p := k.build(t, 5)
		if p.raw == nil {
			t.Skip("takes bars, which it cannot reject")
		}
		bars := walkBars(3, 60, 0)
		feedAll(t, p, bars[:40])
		before := p.value()
		p.note(6)
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			require.ErrorIs(t, p.raw(bad), ErrNonFiniteSample)
			assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "a rejected sample closes nothing")
			assert.Equal(t, before, p.value())
		}
		p.note(2)
		require.NoError(t, p.update(bars[40]))
		assert.Equal(t, GapSpan{Spans: true, Missing: 8, Since: 0}, p.gaps(), "both notes are the gap the accepted sample closes")
	})
}

// A gap noted while an older one is marked leaves the older one marked, and the
// marks stay what the value is computed from: Missing counts the gaps still marked
// and an older one that has left is not in the sum.
func TestGaps_OverlappingAndConsecutiveGapsAreCountedWhileTheyAreMarked(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		const period = 5
		reach := k.reach(period)
		for _, d := range []int{1, 2, reach - 1, reach, reach + 1} {
			if d < 1 {
				continue
			}
			p := k.build(t, period)
			bars := walkBars(4, 400, 0)
			at1 := k.ready(period) + 10
			at2 := at1 + d
			for i := range at2 + reach + 3 {
				switch i {
				case at1:
					p.note(3)
				case at2:
					p.note(40)
				}
				require.NoError(t, p.update(bars[i]))
				missing := 0
				if i >= at1 && i-at1 < reach {
					missing += 3
				}
				if i >= at2 && i-at2 < reach {
					missing += 40
				}
				since := -1
				if i >= at2 {
					since = i - at2
				} else if i >= at1 {
					since = i - at1
				}
				assert.Equal(t, GapSpan{Spans: missing > 0, Missing: missing, Since: since}, p.gaps(), "gaps %d apart, update %d", d, i)
			}
		}
	})
}

// A gap in the warm-up is on the first ready value: every position of the closing
// sample from the second to the one that makes the value ready.
func TestGaps_AGapInTheWarmupMarksTheFirstReadyValue(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		for _, period := range []int{2, 3, 5, 14} {
			for at := 1; at <= k.ready(period)+1; at++ {
				p := k.build(t, period)
				bars := walkBars(5, 4*period+20, 0)
				first := -1
				for i, b := range bars {
					if i == at {
						p.note(1)
					}
					require.NoError(t, p.update(b))
					if first < 0 && p.ready() {
						first = i
						assert.Equal(t, i == k.ready(period), true, "the type is first ready at the documented update")
						assert.Equal(t, at <= first, p.gaps().Spans, "%s(%d), gap closing at %d, first ready value at %d", k.name, period, at, first)
					}
				}
			}
		}
	})
}

// With Period 1 a window is one sample and never spans a gap; ATR and Efficiency
// still see the change across it.
func TestGaps_PeriodOneFiniteWindows(t *testing.T) {
	for _, name := range []string{"SMA", "RollingStdDev", "ZScore"} {
		p := kindNamed(t, name).build(t, 1)
		bars := walkBars(6, 10, 0)
		feedAll(t, p, bars[:3])
		p.note(5)
		for i, b := range bars[3:] {
			require.NoError(t, p.update(b))
			assert.Equal(t, GapSpan{Since: i}, p.gaps(), "%s(1)", name)
		}
	}
	for _, name := range []string{"ATR", "Efficiency (log)", "Efficiency (price)"} {
		p := kindNamed(t, name).build(t, 1)
		bars := walkBars(7, 10, 0)
		feedAll(t, p, bars[:3])
		p.note(5)
		require.NoError(t, p.update(bars[3]))
		assert.Equal(t, GapSpan{Spans: true, Missing: 5, Since: 0}, p.gaps(), "%s(1) is marked for the one change that crosses the gap", name)
		require.NoError(t, p.update(bars[4]))
		assert.Equal(t, GapSpan{Since: 1}, p.gaps())
	}
}

// A horizon is a multiple of the period, and the period can be any int: the product
// saturates instead of wrapping to a small or negative reach, which would mark a gap
// for no Updates or never.
func TestGaps_AHorizonThatOverflowsSaturates(t *testing.T) {
	for _, name := range []string{"EMA", "RSI", "WilderATR", "ADX"} {
		k := kindNamed(t, name)
		p := k.build(t, math.MaxInt/2)
		bars := walkBars(8, 20, 0)
		feedAll(t, p, bars[:5])
		p.note(2)
		feedAll(t, p, bars[5:])
		assert.Equal(t, GapSpan{Spans: true, Missing: 2, Since: 14}, p.gaps(), name)
	}
	e := mustBuild(NewEMA(math.MaxInt))
	assert.Equal(t, math.MaxInt, e.gaps.reach)
}

// Update does not allocate, with gaps or without, once the gap list has grown to the
// size it needs.
func TestGaps_UpdateDoesNotAllocate(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		const period = 14
		p := k.build(t, period)
		bars := walkBars(9, 1000, 0)
		feedAll(t, p, bars[:900])
		i := 0
		for range 100 { // makes each price a bar of the loop below needs
			_ = p.update(bars[900+i%100])
			i++
		}
		plain := testing.AllocsPerRun(100, func() { _ = p.update(bars[900+i%100]); i++ })
		assert.Zero(t, plain, "no gap")
		// A gap before every update fills the list to its largest size first.
		for i := range 20 * k.reach(period) {
			p.note(1)
			_ = p.update(bars[i%1000])
		}
		withGaps := testing.AllocsPerRun(100, func() { p.note(1); _ = p.update(bars[900+i%100]); i++ })
		assert.Zero(t, withGaps, "a gap before every Update")
	})
}
