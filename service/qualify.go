package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// qualify is the coverage state of a selection (#840), the one every report and
// read gives: that of the canonical data (mdservice.Qualify) with the recorded
// validation of each loaded OANDA month against its raw (#846). A month recorded
// as disagreeing with its raw, or whose raw could not be read, is invalid, and
// one with no raw to check it against is unknown. A trade-price series has no raw
// partitions. No raw file is opened.
//
// A record counts only for the very file that was loaded (MonthStatus.Digest): a
// month never validated, or published again since it was, is unknown.
//
// records are the series' (recorded), read once by the caller so that everything
// it reports of them agrees.
//
// The months judged against raw are those that loaded clean (MonthLoaded) and
// that req does not ignore (as_of). Qualification.ValidatedAt is the oldest
// validation of those, and zero when any of them has none. A bad, stale or
// missing month is stated from the canonical data alone: it neither gives a time
// nor takes one away. Only cancellation is an error.
func qualify(ctx context.Context, log *slog.Logger, req mdservice.QualifyRequest, got mdservice.LoadResult,
	records mdservice.Validations) (marketdata.Qualification, error) {
	q := mdservice.Qualify(req, got)
	if req.Source != SourceOANDA {
		return q, nil
	}
	if err := ctx.Err(); err != nil {
		return marketdata.Qualification{}, err
	}
	var oldest time.Time
	unvalidated := false
	for _, m := range got.Months {
		if m.State != MonthLoaded || req.Ignores(m) { // a bad or stale month is counted already
			continue
		}
		v, ok := records.Month(m.Year, m.Month)
		if !ok || !recordOf(v, m.Digest) {
			q.UnknownMonths++
			unvalidated = true
			continue
		}
		switch v.Result {
		case mdservice.ValidationVerified:
		case mdservice.ValidationFailed:
			q.InvalidMonths++
		default: // no raw partition to check against
			q.UnknownMonths++
		}
		if oldest.IsZero() || v.ValidatedAt.Before(oldest) {
			oldest = v.ValidatedAt
		}
	}
	if !unvalidated {
		q.ValidatedAt = oldest.UTC()
	}
	return q.Classify(), nil
}

// recordOf reports whether v is a validation of the canonical file digest.
func recordOf(v mdservice.Validation, digest string) bool {
	return digest != "" && v.CanonicalFingerprint == digest && !v.ValidatedAt.IsZero()
}

// recorded is a series' recorded validation; a series of a source with no raw
// partitions has none. A record that cannot be read is logged and is no record.
func recorded(log *slog.Logger, source, instrument, interval string) mdservice.Validations {
	if source != SourceOANDA {
		return mdservice.Validations{}
	}
	records, err := readValidations(source, instrument, interval)
	if err != nil && log != nil {
		log.Warn("validation record unusable", "symbol", instrument, "interval", interval, "error", err)
	}
	return records
}
