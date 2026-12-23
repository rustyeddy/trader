package indicators

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSatAddAndSatMul(t *testing.T) {
	assert.Equal(t, 7, satAdd(3, 4))
	assert.Equal(t, math.MaxInt, satAdd(math.MaxInt, 1))
	assert.Equal(t, math.MaxInt, satAdd(1, math.MaxInt))
	assert.Equal(t, math.MaxInt, satAdd(math.MaxInt, math.MaxInt))
	assert.Equal(t, 15, satMul(5, 3))
	assert.Equal(t, math.MaxInt, satMul(math.MaxInt/2, 3))
	assert.Equal(t, math.MaxInt, satMul(math.MaxInt, 7))
	assert.Equal(t, math.MaxInt/7*7, satMul(math.MaxInt/7, 7), "the largest exact product is not saturated")
}

// feedTrack advances g by n accepted samples, noting a gap before each one in at.
func feedTrack(g *gapTrack, n int, at map[int]int) {
	for i := range n {
		g.note(at[i])
		g.advance()
	}
}

func TestGapTrack_AGapIsMarkedForReachUpdatesAndTheListGrowsOnlyAsNeeded(t *testing.T) {
	g := gapTrack{reach: 3}
	g.advance() // the first sample
	for i := 1; i <= 40; i++ {
		g.note(i)
		g.advance() // a gap before every sample: three are marked at a time
		want := i
		if i > 1 {
			want += i - 1
		}
		if i > 2 {
			want += i - 2
		}
		assert.Equal(t, GapSpan{Spans: true, Missing: want, Since: 0}, g.span(), "update %d", i)
	}
	assert.LessOrEqual(t, len(g.live), 4, "the list holds the marked gaps only")
	for k := 1; k <= 4; k++ {
		g.advance()
		assert.Equal(t, k < 3, g.span().Spans, "%d Updates after the last", k)
		assert.Equal(t, k, g.span().Since)
	}
	assert.Zero(t, g.span().Missing)
}

// The ring is full, has moved its head, and must grow: the oldest entries stay first.
func TestGapTrack_TheListGrowsWithItsHeadInTheMiddle(t *testing.T) {
	g := gapTrack{reach: 6}
	g.advance()
	for range 5 {
		g.note(1)
		g.advance()
	}
	for range 3 { // lets the first two out and moves the head on
		g.advance()
	}
	for i := range 6 { // a gap before each of the next samples, until the list must grow
		g.note(10 + i)
		g.advance()
	}
	assert.Equal(t, GapSpan{Spans: true, Missing: 10 + 11 + 12 + 13 + 14 + 15, Since: 0}, g.span(), "the old ones have left")
	g.advance()
	assert.Equal(t, 11+12+13+14+15, g.span().Missing, "the oldest of those leaves first")
}

func TestGapTrack_MissingSaturatesAndSinceIsClamped(t *testing.T) {
	g := gapTrack{reach: 10}
	g.advance()
	g.note(math.MaxInt)
	g.note(5)
	g.advance()
	g.note(9)
	g.advance()
	assert.Equal(t, math.MaxInt, g.span().Missing)
	assert.Equal(t, 0, g.span().Since)

	h := gapTrack{reach: 0}
	h.advance()
	h.note(2)
	h.advance()
	h.n = math.MaxUint64
	assert.Equal(t, GapSpan{Since: math.MaxInt}, h.span(), "a reach of zero marks nothing; Since still counts")
}

func TestGapTrack_AZeroReachKeepsNoGapsButRemembersTheLatest(t *testing.T) {
	g := gapTrack{}
	feedTrack(&g, 5, map[int]int{2: 3})
	assert.Equal(t, GapSpan{Since: 2}, g.span())
	assert.Empty(t, g.live)
}
