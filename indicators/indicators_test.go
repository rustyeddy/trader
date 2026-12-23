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
// marks, one number that changes when any sample in the value's window changes (the
// witness for a reach) and every output of Value.
type probe struct {
	update func(b bar) error
	note   func()
	gaps   func() GapSpan
	ready  func() bool
	value  func() float64        // the witness
	all    func() []float64      // every result of Value, and Ready
	raw    func(x float64) error // the sample entry of a single-sample type, which rejects some
	clone  func() probe          // a copy of the indicator by value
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
	NoteGap()
	Gaps() GapSpan
	Ready() bool
}

func closeOf(b bar) float64 { return float64(b.c) / 100000 }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func single[T any, P interface {
	*T
	sampleIndicator
}](x P, witness func(P) float64, all func(P) []float64) probe {
	return probe{
		update: func(b bar) error { return x.Update(closeOf(b)) },
		note:   x.NoteGap, gaps: x.Gaps, ready: x.Ready,
		value: func() float64 { return witness(x) },
		all:   func() []float64 { return append(all(x), b2f(x.Ready())) },
		raw:   x.Update,
		clone: func() probe { c := *x; return single[T, P](&c, witness, all) },
	}
}

type barIndicator interface {
	Update(h, l, c num.Price) error
	NoteGap()
	Gaps() GapSpan
	Ready() bool
	Value() float64
}

func barred[T any, P interface {
	*T
	barIndicator
}](x P) probe {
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
		note: x.NoteGap, gaps: x.Gaps, ready: x.Ready, value: x.Value,
		all:   func() []float64 { return []float64{x.Value(), b2f(x.Ready())} },
		clone: func() probe { c := *x; return barred[T, P](&c) }}
}

func oneValue[P interface{ Value() float64 }](x P) []float64 { return []float64{x.Value()} }

func mustBuild[T any](x T, err error) T {
	if err != nil {
		panic(err)
	}
	return x
}

var gapKinds = []gapKind{
	{name: "SMA", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe {
			return single[SMA](mustBuild(NewSMA(p)), (*SMA).Value, oneValue[*SMA])
		}},
	{name: "RollingStdDev", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe {
			return single[RollingStdDev](mustBuild(NewRollingStdDev(p)), (*RollingStdDev).Value, oneValue[*RollingStdDev])
		}},
	{name: "ZScore", finite: true, reach: func(p int) int { return p - 1 }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe {
			return single[ZScore](mustBuild(NewZScore(p)),
				func(z *ZScore) float64 { s, _ := z.Value(); return s },
				func(z *ZScore) []float64 { s, ok := z.Value(); return []float64{s, b2f(ok)} })
		}},
	{name: "Efficiency (log)", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe {
			return single[Efficiency](mustBuild(NewLogEfficiency(p)), (*Efficiency).Path, allEfficiency)
		}},
	{name: "Efficiency (price)", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe {
			return single[Efficiency](mustBuild(NewPriceEfficiency(p)), (*Efficiency).Path, allEfficiency)
		}},
	{name: "ATR", finite: true, reach: func(p int) int { return p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { return barred[ATR](mustBuild(NewATR(p))) }},
	{name: "EMA", reach: func(p int) int { return 3 * p }, ready: func(p int) int { return p - 1 },
		build: func(t *testing.T, p int) probe {
			return single[EMA](mustBuild(NewEMA(p)), (*EMA).Value, oneValue[*EMA])
		}},
	{name: "RSI", reach: func(p int) int { return 5 * p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe {
			return single[RSI](mustBuild(NewRSI(p)), (*RSI).Value, oneValue[*RSI])
		}},
	{name: "WilderATR", reach: func(p int) int { return 5 * p }, ready: func(p int) int { return p },
		build: func(t *testing.T, p int) probe { return barred[WilderATR](mustBuild(NewWilderATR(p))) }},
	{name: "ADX", reach: func(p int) int { return 7 * p }, ready: func(p int) int { return 2*p - 1 },
		build: func(t *testing.T, p int) probe { return barred[ADX](mustBuild(NewADX(p))) }},
}

// allEfficiency is every number Efficiency gives, both results of Value included.
func allEfficiency(e *Efficiency) []float64 {
	ratio, ok := e.Value()
	signed, sok := e.Signed()
	return []float64{ratio, b2f(ok), signed, b2f(sok), e.Net(), e.Path()}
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
//   - the marks: Spans exactly for reach Updates, then none, and Since;
//   - for a finite window, independently of the marks, that changing only the bars from
//     before the gap changes the witness value for exactly reach Updates and no
//     longer after (window membership, up to rounding);
//   - that a run without NoteGap gives every result of Value, and Ready, to the last bit.
//
// A recursive type retains influence, so only its marks are checked here.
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
				a.note()
				b.note()
				assert.Equal(t, GapSpan{Since: -1}, a.gaps(), "%s(%d): the gap does not mark the value computed before it", kind.name, period)
			}
			require.NoError(t, a.update(bars[i]))
			require.NoError(t, b.update(other[i]))
			require.NoError(t, plain.update(bars[i]))
			assert.Equal(t, plain.all(), a.all(), "%s(%d) update %d: NoteGap changes nothing", kind.name, period, i)
			if i < at {
				assert.Equal(t, GapSpan{Since: -1}, a.gaps())
				continue
			}
			k := i - at
			assert.Equal(t, GapSpan{Spans: k < reach, Since: k}, a.gaps(), "%s(%d): %d Updates after the closing sample", kind.name, period, k)
			if kind.finite {
				assert.Equal(t, k < reach, differs(a.value(), b.value()),
					"%s(%d): %d Updates after the closing sample, the bars before the gap change the value only while marked", kind.name, period, k)
			}
		}
	}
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
		p.note()
		p.note()
		assert.Equal(t, GapSpan{Since: -1}, p.gaps())
		feedAll(t, p, walkBars(1, 60, 0))
		assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "it never marks anything, however long after")
	})
}

// Notes before one sample are one gap, and the note shows only once the sample that
// closes it is accepted.
func TestGaps_SeveralNotesBeforeOneUpdateAreOneGap(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		p := k.build(t, 5)
		bars := walkBars(2, 80, 0)
		feedAll(t, p, bars[:40])
		p.note()
		p.note()
		assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "the value was computed before the gap")
		require.NoError(t, p.update(bars[41]))
		assert.Equal(t, GapSpan{Spans: k.reach(5) > 0, Since: 0}, p.gaps())
		require.NoError(t, p.update(bars[42]))
		assert.Equal(t, 1, p.gaps().Since, "one gap, not two")
	})
}

// A sample that Update rejects does not close the gap: the next accepted one does,
// and the rejected one leaves the marks as they were.
func TestGaps_ARejectedSampleDoesNotCloseAGap(t *testing.T) {
	forEachKind(t, func(t *testing.T, k gapKind) {
		p := k.build(t, 5)
		if p.raw == nil {
			t.Skip("takes bars: ATR's rejection is tested in atr_test.go")
		}
		bars := walkBars(3, 60, 0)
		feedAll(t, p, bars[:40])
		before := p.all()
		p.note()
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			require.ErrorIs(t, p.raw(bad), ErrNonFiniteSample)
			assert.Equal(t, GapSpan{Since: -1}, p.gaps(), "a rejected sample closes nothing")
			assert.Equal(t, before, p.all())
		}
		require.NoError(t, p.update(bars[40]))
		assert.Equal(t, GapSpan{Spans: k.reach(5) > 0, Since: 0}, p.gaps(), "the accepted sample closes the gap")
	})
}

// Every gap has the reach of its type, so the marks follow the latest one: a gap
// closing while an older one is marked extends the mark, and the older one leaves
// with it.
func TestGaps_OverlappingAndConsecutiveGapsFollowTheLatest(t *testing.T) {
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
				if i == at1 || i == at2 {
					p.note()
				}
				require.NoError(t, p.update(bars[i]))
				want := GapSpan{Since: -1}
				switch {
				case i >= at2:
					want = GapSpan{Spans: i-at2 < reach, Since: i - at2}
				case i >= at1:
					want = GapSpan{Spans: i-at1 < reach, Since: i - at1}
				}
				assert.Equal(t, want, p.gaps(), "gaps %d apart, update %d", d, i)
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
						p.note()
					}
					require.NoError(t, p.update(b))
					if first < 0 && p.ready() {
						first = i
						assert.Equal(t, k.ready(period), i, "the type is first ready at the documented update")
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
		p.note()
		for i, b := range bars[3:] {
			require.NoError(t, p.update(b))
			assert.Equal(t, GapSpan{Since: i}, p.gaps(), "%s(1)", name)
		}
	}
	for _, name := range []string{"ATR", "Efficiency (log)", "Efficiency (price)"} {
		p := kindNamed(t, name).build(t, 1)
		bars := walkBars(7, 10, 0)
		feedAll(t, p, bars[:3])
		p.note()
		require.NoError(t, p.update(bars[3]))
		assert.Equal(t, GapSpan{Spans: true, Since: 0}, p.gaps(), "%s(1) is marked for the one change that crosses the gap", name)
		require.NoError(t, p.update(bars[4]))
		assert.Equal(t, GapSpan{Since: 1}, p.gaps())
	}
}

// A horizon is a multiple of the period, and the period can be any int: the product
// saturates instead of wrapping to a small or negative reach, which would mark a gap
// for no Updates or never.
func TestGaps_AHorizonThatOverflowsSaturates(t *testing.T) {
	for _, name := range []string{"EMA", "RSI", "WilderATR", "ADX"} {
		p := kindNamed(t, name).build(t, math.MaxInt/2)
		bars := walkBars(8, 20, 0)
		feedAll(t, p, bars[:5])
		p.note()
		feedAll(t, p, bars[5:])
		assert.Equal(t, GapSpan{Spans: true, Since: 14}, p.gaps(), name)
	}
	assert.Equal(t, math.MaxInt, mustBuild(NewEMA(math.MaxInt)).gaps.reach)
}

// A copy of an indicator is independent of it: a gap noted or closed on one does not
// show on the other, either way round. The recursive types hold only values.
func TestGaps_ACopyOfARecursiveIndicatorIsIndependent(t *testing.T) {
	for _, name := range []string{"EMA", "RSI", "WilderATR", "ADX"} {
		t.Run(name, func(t *testing.T) {
			a := kindNamed(t, name).build(t, 2)
			bars := walkBars(10, 60, 0)
			feedAll(t, a, bars[:10])
			a.note()
			require.NoError(t, a.update(bars[10]))
			b := a.clone()
			require.Equal(t, GapSpan{Spans: true, Since: 0}, b.gaps())

			a.note()
			require.NoError(t, a.update(bars[11]))
			assert.Equal(t, GapSpan{Spans: true, Since: 0}, a.gaps())
			assert.Equal(t, GapSpan{Spans: true, Since: 0}, b.gaps(), "a's new gap is not b's")
			for i := range 3 {
				require.NoError(t, b.update(bars[11+i]))
			}
			assert.Equal(t, GapSpan{Spans: true, Since: 3}, b.gaps())
			assert.Equal(t, GapSpan{Spans: true, Since: 0}, a.gaps(), "b's updates do not age a's gap")

			b.note()
			require.NoError(t, b.update(bars[14]))
			assert.Equal(t, GapSpan{Spans: true, Since: 0}, a.gaps(), "b's gap is not a's")
			require.NoError(t, a.update(bars[12]))
			assert.Equal(t, GapSpan{Spans: true, Since: 1}, a.gaps())
			assert.Equal(t, GapSpan{Spans: true, Since: 0}, b.gaps())
		})
	}
}

// Update does not allocate, with gaps or without.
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
		withGaps := testing.AllocsPerRun(100, func() { p.note(); _ = p.update(bars[900+i%100]); i++; _ = p.gaps() })
		assert.Zero(t, withGaps, "a gap before every Update")
	})
}
