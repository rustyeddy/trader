package marketdata

import "time"

// CoverageState says how qualified the data of a selection is (#840). It is a
// claim about completeness and validity only: how recent the data is (freshness)
// and quality warnings such as spread shifts are reported separately and never
// change it.
type CoverageState string

// The coverage states. When the evidence supports more than one, the state is the
// first that applies in the precedence invalid, incomplete, unknown, qualified,
// complete: a proven defect is stated even when other parts of the selection
// cannot be judged, and what cannot be judged prevents any positive claim.
const (
	// CoverageInvalid: data of the selection fails validity requirements (a month
	// with bad records, an unreadable file, a disagreement with its raw, or months
	// that are not one series).
	CoverageInvalid CoverageState = "invalid"
	// CoverageIncomplete: expected observations are missing and nothing explains
	// them.
	CoverageIncomplete CoverageState = "incomplete"
	// CoverageUnknown: the evidence is insufficient to judge, such as no data held,
	// a stale month, or a date the calendar does not cover.
	CoverageUnknown CoverageState = "unknown"
	// CoverageQualified: the only expected observations missing are known holes,
	// ones the provider is known not to have.
	CoverageQualified CoverageState = "qualified"
	// CoverageComplete: every expected observation of the selection is present.
	// Weekends, holiday closures and observations a selection leaves out by policy
	// (such as the regular session) are not expected.
	CoverageComplete CoverageState = "complete"
)

// coverageRank orders the states by precedence: the higher wins.
var coverageRank = map[CoverageState]int{
	CoverageComplete: 1, CoverageQualified: 2, CoverageUnknown: 3, CoverageIncomplete: 4, CoverageInvalid: 5,
}

// Valid reports whether s is one of the coverage states.
func (s CoverageState) Valid() bool { return coverageRank[s] > 0 }

// Supersedes reports whether s takes precedence over t. A state that is not valid
// supersedes nothing and is superseded by every valid one.
func (s CoverageState) Supersedes(t CoverageState) bool { return coverageRank[s] > coverageRank[t] }

// Qualification is the coverage state of a selection and the evidence it rests on.
type Qualification struct {
	State CoverageState `json:"state"`
	// InvalidMonths counts the UTC months of the selection whose data fails
	// validity requirements.
	InvalidMonths int `json:"invalid_months"`
	// UnexplainedBars counts the expected bars that are missing and unexplained,
	// before the first observed bar, between bars and after the last.
	UnexplainedBars int `json:"unexplained_bars"`
	// UnknownMonths counts the UTC months of the selection that cannot be judged.
	UnknownMonths int `json:"unknown_months"`
	// KnownHoleBars counts the expected bars that are missing and on the list of
	// known provider holes.
	KnownHoleBars int `json:"known_hole_bars"`
	// ValidatedAt is when the raw evidence behind the state was recorded (#846):
	// the oldest validation time over the months of quote data that were judged
	// against raw. Zero, and absent from JSON, when there is no such month, or any
	// of them has no validation of the file that was read.
	ValidatedAt time.Time `json:"validated_at,omitzero"`
}

// Classify returns q with State set from its counts, by the precedence of the
// coverage states. A selection for which nothing at all was examined has no
// counts, so a caller must count it as unknown rather than leave it empty.
func (q Qualification) Classify() Qualification {
	switch {
	case q.InvalidMonths > 0:
		q.State = CoverageInvalid
	case q.UnexplainedBars > 0:
		q.State = CoverageIncomplete
	case q.UnknownMonths > 0:
		q.State = CoverageUnknown
	case q.KnownHoleBars > 0:
		q.State = CoverageQualified
	default:
		q.State = CoverageComplete
	}
	return q
}
