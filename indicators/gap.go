package indicators

import "math"

// GapSpan says whether an indicator's current value is marked as affected by known
// missing observations, and by how many. It is read with the indicator's Gaps
// method after NoteGap was told of a gap (#843).
//
// A gap is noted between two samples: some observations are missing between the last
// Update and the next. The next accepted sample is the gap's closing sample. A gap is
// marked for a number of Updates counted from its closing sample (the reach of the
// type, in its Gaps documentation): the closing sample is the first of them.
type GapSpan struct {
	// Spans is true while the current value is marked by at least one gap.
	Spans bool
	// Missing is the number of missing observations in the gaps the value is
	// marked for: a gap that is no longer marked is not counted. It is the sum of
	// the counts given to NoteGap, saturating at the largest int.
	Missing int
	// Since is the number of Updates since the closing sample of the latest gap
	// noted, marked or not: 0 for the Update that closed it. It is -1 when no gap
	// was ever applied. A caller that wants a threshold of its own reads it here.
	Since int
}

// gapTrack is the gap bookkeeping every indicator holds, unexplained to the type
// that holds it: the type says how many Updates a gap stays marked (reach), calls
// note for NoteGap and advance after each accepted sample, and reads span for Gaps.
// It stores only what is marked, one entry per closing sample, so its memory is
// bounded by reach and it grows only while gaps are live.
//
// A type holds one gapTrack, and a type made of others (WilderATR and ADX contain
// smoothing averages) notes a gap once, here, never in the parts: there is no double
// counting. It does not change what an indicator computes.
type gapTrack struct {
	reach   int    // Updates, from the closing sample, a gap is marked for
	n       uint64 // samples accepted so far
	pending int    // missing observations noted since the last accepted sample

	live  []gapEntry // marked gaps, oldest first, as a ring
	head  int
	count int

	lastAt  uint64 // update number of the latest applied closing sample
	hasLast bool
}

// gapEntry is one marked gap: the update number of its closing sample and how many
// observations it lacks.
type gapEntry struct {
	at      uint64
	missing int
}

// satAdd is a+b for non-negative a and b, limited to the largest int.
func satAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// satMul is a*b for positive a and b, limited to the largest int. The horizons of
// the recursive types are multiples of a period, and a period can be any int.
func satMul(a, b int) int {
	if a > math.MaxInt/b {
		return math.MaxInt
	}
	return a * b
}

// note records that missing observations lie before the next sample. A count that is
// not positive notes nothing, and so does a call before the first sample, which has
// no earlier sample for a gap to follow. Notes before one sample join into one gap.
func (g *gapTrack) note(missing int) {
	if missing <= 0 || g.n == 0 {
		return
	}
	g.pending = satAdd(g.pending, missing)
}

// advance is called after a sample is accepted, and never for one that is rejected,
// so a gap noted before a rejected sample waits for the next accepted one. It makes
// the pending gap, if any, the one this sample closes, and lets the gaps whose reach
// has passed go.
func (g *gapTrack) advance() {
	u := g.n // this sample's number
	g.n++
	if g.pending > 0 {
		g.lastAt, g.hasLast = u, true
		if g.reach > 0 {
			g.push(gapEntry{at: u, missing: g.pending})
		}
		g.pending = 0
	}
	for g.count > 0 && u-g.live[g.head].at >= uint64(g.reach) {
		g.head = (g.head + 1) % len(g.live)
		g.count--
	}
}

func (g *gapTrack) push(e gapEntry) {
	if g.count == len(g.live) {
		grown := make([]gapEntry, max(4, 2*len(g.live)))
		for i := range g.count {
			grown[i] = g.live[(g.head+i)%len(g.live)]
		}
		g.live, g.head = grown, 0
	}
	g.live[(g.head+g.count)%len(g.live)] = e
	g.count++
}

// span is the current value's marks. The gap noted since the last sample is not in
// it: the value was computed before that gap.
func (g *gapTrack) span() GapSpan {
	s := GapSpan{Spans: g.count > 0, Since: -1}
	for i := range g.count {
		s.Missing = satAdd(s.Missing, g.live[(g.head+i)%len(g.live)].missing)
	}
	if g.hasLast {
		s.Since = int(min(g.n-1-g.lastAt, math.MaxInt))
	}
	return s
}
