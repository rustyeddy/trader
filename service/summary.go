package service

import (
	"context"
	"log/slog"
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// SeriesState is what the local evidence says about one series (an instrument at
// an interval) a source holds, as the market-data domain service defines it.
type SeriesState = mdservice.SeriesState

// The series states: every series is in exactly one.
const (
	SeriesCurrent        = mdservice.Current
	SeriesBehind         = mdservice.Behind
	SeriesNeedsAttention = mdservice.NeedsAttention
	SeriesRawOnly        = mdservice.RawOnly
	SeriesUnknown        = mdservice.Unknown
)

// SummaryRow counts the series of one source at one interval by state. Each
// instrument is counted once, in Instruments and in exactly one state.
type SummaryRow struct {
	Source string `json:"source"`
	// Interval is the lower-case token, or empty for raw files that are not bar
	// partitions (tick files, say).
	Interval       string `json:"interval"`
	Instruments    int    `json:"instruments"`
	Current        int    `json:"current"`
	Behind         int    `json:"behind"`
	NeedsAttention int    `json:"needs_attention"`
	RawOnly        int    `json:"raw_only"`
	Unknown        int    `json:"unknown"`
}

// DataSummary is the inventory of the local market data at one instant.
type DataSummary struct {
	// AsOf is the instant freshness was judged at.
	AsOf time.Time `json:"as_of"`
	// Rows has one row per source and interval, sorted by source, then interval
	// (shortest first, an empty one last). It is empty, never nil, for an empty store.
	Rows []SummaryRow `json:"rows"`
}

// SummarizeData counts what the data root holds, per source and interval, by the
// state the domain service gives each series at now (mdservice.Inventory): it
// reads only headers and file names, needs no credential and makes no network
// call. Each series is logged at debug level, and at info level with its reason
// when it needs attention or is unknown. log may be nil.
func SummarizeData(ctx context.Context, log *slog.Logger, now time.Time) (DataSummary, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now = now.UTC()
	series, err := mdservice.Inventory(ctx, now)
	if err != nil {
		return DataSummary{}, err
	}
	summary := DataSummary{AsOf: now, Rows: []SummaryRow{}}
	for _, s := range series {
		attrs := []any{"source", s.Source, "instrument", s.Instrument, "interval", s.Interval, "state", string(s.State)}
		if s.Reason != "" {
			log.Info("series", append(attrs, "reason", s.Reason)...)
		} else {
			log.Debug("series", append(attrs, "months", s.Months, "last_bar", s.LastBar, "expected", s.Expected)...)
		}
		n := len(summary.Rows) - 1
		if n < 0 || summary.Rows[n].Source != s.Source || summary.Rows[n].Interval != s.Interval {
			summary.Rows = append(summary.Rows, SummaryRow{Source: s.Source, Interval: s.Interval})
			n++
		}
		row := &summary.Rows[n]
		row.Instruments++
		switch s.State {
		case SeriesCurrent:
			row.Current++
		case SeriesBehind:
			row.Behind++
		case SeriesNeedsAttention:
			row.NeedsAttention++
		case SeriesRawOnly:
			row.RawOnly++
		default:
			row.Unknown++
		}
	}
	return summary, nil
}
