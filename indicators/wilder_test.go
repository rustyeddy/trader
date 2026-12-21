package indicators

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWilder_SeedsWithTheMeanThenSmooths(t *testing.T) {
	w := wilder{period: 2}
	w.add(1)
	assert.False(t, w.ready())
	w.add(3)
	assert.True(t, w.ready())
	assert.Equal(t, 2.0, w.value, "(1+3)/2")
	w.add(6)
	assert.Equal(t, 4.0, w.value, "(1*2+6)/2")
	w.add(0)
	assert.Equal(t, 2.0, w.value, "(1*4+0)/2")
}
