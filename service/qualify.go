package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// qualify is the coverage state of a selection (#840), the one every report and
// read gives: that of the canonical data (mdservice.Qualify) with the raw
// cross-check of each loaded OANDA month. A month that disagrees with its raw, or
// whose raw cannot be read, is invalid, and one with no raw to check it against is
// unknown. A trade-price series has no raw partitions.
//
// A check counts only for the very file that was loaded (MonthStatus.Digest): when
// the month was published again in between, the bars in got were never checked,
// and the month is unknown.
//
// checked are the months the caller has already cross-checked; every other loaded
// month, and one checked in another publication, is checked here (VerifyCanonical), so the state does not depend on how
// much the caller checked. A raw problem is part of the state and never an error:
// only a check that could not run, or cancellation, is one.
func qualify(ctx context.Context, log *slog.Logger, req mdservice.QualifyRequest, got mdservice.LoadResult, checked []AuditPartition) (marketdata.Qualification, error) {
	q := mdservice.Qualify(req, got)
	if req.Source != SourceOANDA {
		return q, nil
	}
	parts := make(map[[2]int]AuditPartition, len(checked))
	for _, p := range checked {
		parts[[2]int{p.Year, p.Month}] = p
	}
	for _, m := range got.Months {
		if m.State != MonthLoaded || req.Ignores(m) { // a bad or stale month is counted already
			continue
		}
		p, ok := parts[[2]int{m.Year, int(m.Month)}]
		if !ok || !judges(p, m) {
			start := time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC)
			err := VerifyCanonical(ctx, log, VerifyRequest{Instruments: []string{req.Instrument}, Interval: req.Interval,
				From: start, To: start.AddDate(0, 1, 0)}, func(v PartitionVerification) { p = auditPartition(v) })
			if err != nil && !errors.Is(err, ErrVerifyFailed) {
				return marketdata.Qualification{}, err
			}
		}
		switch {
		case !judges(p, m): // published again since it was loaded, or not readable again
			q.UnknownMonths++
		case p.State == VerifyOK:
		case p.State == VerifyBad:
			q.InvalidMonths++
		default: // no raw partition to check against
			q.UnknownMonths++
		}
	}
	return q.Classify(), nil
}

// judges reports whether the check p says something about the file loaded as m: it
// read that file, or it found the raw absent or unreadable, whatever the file. A
// check that could not read the canonical file says nothing about the one loaded.
func judges(p AuditPartition, m MonthStatus) bool {
	return p.rawUnreadable || p.State == VerifyNoRaw || p.State == AuditUnverifiable || (p.digest != "" && p.digest == m.Digest)
}
