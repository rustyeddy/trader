package service

import (
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// MissingTail is the bars a range expects after the last observed one and does
// not have (#773). It is not a Gap: a gap lies between two observed bars.
type MissingTail struct {
	// LastBar is when the last observed bar opens, UTC; null when the range has
	// none.
	LastBar *time.Time `json:"last_bar"`
	// Bars counts the expected bars that are missing, never a weekend, closure,
	// known provider hole or a bar not yet available.
	Bars int `json:"bars"`
}

// missingTail is the tail of one series over [from, to) as of asOf, or nil when
// nothing is missing. months are the load's: with none read there is no series to
// judge, and the months themselves say what is missing.
func missingTail(req mdservice.MissingTailRequest, months []MonthStatus) (*MissingTail, error) {
	read := false
	for _, m := range months {
		read = read || m.State == MonthLoaded || m.State == MonthBad
	}
	if !read {
		return nil, nil
	}
	n, err := mdservice.MissingTail(req)
	if err != nil || n == 0 {
		return nil, err
	}
	return &MissingTail{LastBar: timeOrNil(req.LastBar), Bars: n}, nil
}
