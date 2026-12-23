package indicators

import "math"

// EMA is a streaming exponential moving average.
// It accepts one new sample at a time via Update; there is no batch
// entry point, since the EMA crossover strategy this package exists
// for consumes bars one at a time as they replay.
//
// EMA uses conventional SMA seeding (the experiment definition's own
// choice, docs/research/ema-01-experiment-definition.org): its first
// Period samples are averaged arithmetically to produce the initial
// EMA value, and only the standard exponential recurrence is applied
// from the following sample onward. Ready reports false until that
// seeding is complete, so a caller cannot mistake a partially-warmed
// average for a real EMA value — see the package doc comment for why
// this matters to the strategy that consumes it.
//
// The zero value is not usable; construct an EMA with NewEMA.
type EMA struct {
	period int
	alpha  float64 // 2/(period+1)

	seedSum   float64
	seedCount int

	value float64
	ready bool

	gaps gapTrack // reach 3*Period: see NoteGap
}

// NewEMA returns an EMA of the given period. period must be positive;
// NewEMA returns ErrInvalidPeriod otherwise.
func NewEMA(period int) (*EMA, error) {
	if period <= 0 {
		return nil, ErrInvalidPeriod
	}
	return &EMA{
		period: period,
		alpha:  2.0 / (float64(period) + 1),
		gaps:   gapTrack{reach: satMul(period, 3)},
	}, nil
}

// Period returns the period this EMA was constructed with.
func (e *EMA) Period() int {
	return e.period
}

// Update advances e by one new sample. Before Ready, Update
// accumulates sample into the SMA seed; once exactly Period samples
// have been supplied, Ready becomes true and every Update from then on
// applies the standard EMA recurrence
// (value += alpha * (sample - value), alpha = 2/(period+1)) to the
// already-seeded value. Calling Update again after Ready never
// re-seeds: seeding happens exactly once, on the Period-th call.
//
// Update rejects a non-finite sample (NaN, +Inf, -Inf) with
// ErrNonFiniteSample and leaves e's state unchanged, whether e is
// still seeding or already Ready. Silently accepting one would
// permanently poison seedSum/value with a non-finite value — Ready
// could still become true, every later crossover comparison against
// that poisoned value would be false, and the strategy consuming this
// EMA would silently stop producing signals instead of failing at the
// bad input (PR #259 review).
func (e *EMA) Update(sample float64) error {
	if math.IsNaN(sample) || math.IsInf(sample, 0) {
		return ErrNonFiniteSample
	}

	defer e.gaps.advance()
	if !e.ready {
		e.seedSum += sample
		e.seedCount++
		if e.seedCount == e.period {
			e.value = e.seedSum / float64(e.period)
			e.ready = true
		}
		return nil
	}
	e.value += e.alpha * (sample - e.value)
	return nil
}

// Ready reports whether e has received enough samples (Period) to
// produce a meaningful value. Strategy logic must check Ready before
// trusting Value — see the package doc comment.
func (e *EMA) Ready() bool {
	return e.ready
}

// Value returns e's current EMA value. It is meaningful only once
// Ready reports true; before then it returns 0, which is otherwise
// indistinguishable from a genuine zero-valued average — callers must
// consult Ready, not infer readiness from Value.
func (e *EMA) Value() float64 {
	return e.value
}

// NoteGap tells an EMA that missing observations lie between the last Update and
// the next, so the next accepted sample closes a gap. It changes no value, never
// resets the indicator and invents no sample: Update, Ready and Value give the same
// results whether or not a gap was noted.
//
// A gap stays marked for 3*Period Updates from its closing sample. A recursive
// average never forgets a sample entirely: the weight of the values from before the
// gap is (1-alpha)^n after n Updates from the closing sample, alpha = 2/(Period+1),
// and 3*Period is where it is a quarter of one percent or less (a third of one
// percent, measured, for a gap inside the seed, whose samples then decay for fewer
// Updates). A gap in the seed is marked on the first ready value. The mark means
// "still noticeably affected", and its absence means "mostly clean", never
// "unaffected". Gaps.Since gives the exact distance for a threshold of your own.
//
// A call before the first sample, and a missing that is not positive, note nothing.
// Several calls before one Update are one gap, and their counts add. A sample that
// Update rejects does not close the gap: it waits for the next accepted one. The
// gap does not mark the current value, which was computed before it, but the value
// from the next Update on. Nothing calls NoteGap in a backtest yet (#843).
func (e *EMA) NoteGap(missing int) {
	e.gaps.note(missing)
}

// Gaps says whether the current value is marked by the gaps noted with NoteGap; see
// GapSpan. A gap stays marked for 3*Period Updates from its closing sample. A
// recursive average never forgets a sample entirely: the weight of the values from
// before the gap is (1-alpha)^n after n Updates from the closing sample, alpha =
// 2/(Period+1), and 3*Period is where it is a quarter of one percent or less (a
// third of one percent, measured, for a gap inside the seed, whose samples then
// decay for fewer Updates). A gap in the seed is marked on the first ready value.
// The mark means "still noticeably affected", and its absence means "mostly clean",
// never "unaffected". Gaps.Since gives the exact distance for a threshold of your
// own.
func (e *EMA) Gaps() GapSpan {
	return e.gaps.span()
}
