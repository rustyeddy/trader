package marketdata

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQualificationClassify_EveryStateAndPrecedence(t *testing.T) {
	tests := []struct {
		name string
		in   Qualification
		want CoverageState
	}{
		{"nothing missing", Qualification{}, CoverageComplete},
		{"known holes", Qualification{KnownHoleBars: 1}, CoverageQualified},
		{"unknown", Qualification{UnknownMonths: 1}, CoverageUnknown},
		{"unexplained", Qualification{UnexplainedBars: 1}, CoverageIncomplete},
		{"invalid", Qualification{InvalidMonths: 1}, CoverageInvalid},
		{"unknown over known holes", Qualification{UnknownMonths: 1, KnownHoleBars: 1}, CoverageUnknown},
		{"unexplained over unknown", Qualification{UnexplainedBars: 1, UnknownMonths: 1, KnownHoleBars: 1}, CoverageIncomplete},
		{"invalid over all", Qualification{InvalidMonths: 1, UnexplainedBars: 1, UnknownMonths: 1, KnownHoleBars: 1}, CoverageInvalid},
		{"the state given is replaced", Qualification{State: CoverageInvalid}, CoverageComplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.in.Classify()

			assert.Equal(t, tt.want, got.State)
			tt.in.State = got.State
			assert.Equal(t, tt.in, got, "the counts are kept")
		})
	}
}

func TestCoverageState_ValidAndSupersedes(t *testing.T) {
	ordered := []CoverageState{CoverageComplete, CoverageQualified, CoverageUnknown, CoverageIncomplete, CoverageInvalid}
	for i, s := range ordered {
		assert.True(t, s.Valid(), s)
		assert.True(t, s.Supersedes(""), s)
		assert.False(t, CoverageState("").Supersedes(s), s)
		for j, other := range ordered {
			assert.Equal(t, i > j, s.Supersedes(other), "%s over %s", s, other)
		}
	}
	assert.False(t, CoverageState("").Valid())
	assert.False(t, CoverageState("partial").Valid())
}

func TestQualification_JSONNamesEveryCount(t *testing.T) {
	b, err := json.Marshal(Qualification{State: CoverageComplete})

	require.NoError(t, err)
	assert.JSONEq(t, `{"state":"complete","invalid_months":0,"unexplained_bars":0,"unknown_months":0,"known_hole_bars":0}`, string(b))
}
