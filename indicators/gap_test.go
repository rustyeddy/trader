package indicators

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSatMul(t *testing.T) {
	assert.Equal(t, 15, satMul(5, 3))
	assert.Equal(t, math.MaxInt, satMul(math.MaxInt/2, 3))
	assert.Equal(t, math.MaxInt, satMul(math.MaxInt, 7))
	assert.Equal(t, math.MaxInt/7*7, satMul(math.MaxInt/7, 7), "the largest exact product is not saturated")
}

func TestGapTrack_AGapIsMarkedForReachUpdatesFromItsClosingSample(t *testing.T) {
	g := gapTrack{reach: 3}
	assert.Equal(t, GapSpan{Since: -1}, g.span())
	g.advance()
	g.note()
	assert.Equal(t, GapSpan{Since: -1}, g.span(), "a pending gap is not shown")
	for k := range 6 {
		g.advance()
		assert.Equal(t, GapSpan{Spans: k < 3, Since: k}, g.span())
	}
	g.note()
	g.advance()
	assert.Equal(t, GapSpan{Spans: true, Since: 0}, g.span(), "a later gap restarts the count")
}

func TestGapTrack_ANoteBeforeTheFirstSampleIsIgnored(t *testing.T) {
	g := gapTrack{reach: 3}
	g.note()
	g.advance()
	assert.Equal(t, GapSpan{Since: -1}, g.span())
}

func TestGapTrack_AZeroReachMarksNothingButCountsSince(t *testing.T) {
	g := gapTrack{}
	g.advance()
	g.note()
	g.advance()
	g.advance()
	assert.Equal(t, GapSpan{Since: 1}, g.span())
}

func TestGapTrack_SinceStopsAtTheLargestInt(t *testing.T) {
	g := gapTrack{reach: math.MaxInt, started: true, closed: true, since: math.MaxInt - 1}
	g.advance()
	assert.Equal(t, math.MaxInt, g.span().Since)
	g.advance()
	assert.Equal(t, math.MaxInt, g.span().Since, "it does not wrap")
	assert.False(t, g.span().Spans, "a gap is marked for fewer Updates than the largest reach")
}
