package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/internal/clock"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// ErrNoRollOffset is mdservice.ErrNoRollOffset: a forward-adjusted continuous
// read whose offset cannot be taken (ADR-104).
var ErrNoRollOffset = mdservice.ErrNoRollOffset

// readContinuous is ReadBars for a continuous futures series. req has been
// checked and limit resolved.
func readContinuous(ctx context.Context, log *slog.Logger, req BarsRequest, limit int) (BarsPage, error) {
	from, to := req.From.UTC(), req.To.UTC()
	asOf := clock.Clock().UTC()
	if !req.AsOf.IsZero() && req.AsOf.Before(asOf) {
		asOf = req.AsOf.UTC()
	}
	ask := mdservice.ContinuousRequest{Root: req.Instrument, Interval: req.Interval, From: from, To: to, AsOf: asOf,
		Switch: req.Switch, Adjustment: req.Adjustment}
	if !req.After.IsZero() {
		ask.CoverFrom = req.After.UTC().Add(1)
	}
	got, err := mdservice.LoadContinuous(ctx, ask)
	if cerr := ctx.Err(); cerr != nil {
		return BarsPage{}, cerr
	}
	switch {
	case errors.Is(err, mdservice.ErrInvalidRequest), errors.Is(err, mdservice.ErrUnsupportedInterval):
		return BarsPage{}, fmt.Errorf("%w: %w", ErrInvalidBarsRequest, err)
	case errors.Is(err, mdservice.ErrMixedSeries):
		return BarsPage{Source: SourceDatabento, Instrument: req.Instrument, Interval: req.Interval, From: from, To: to, AsOf: req.AsOf.UTC(),
			Session:  SessionSelection(req.AsRecorded),
			Coverage: BarsCoverage{From: from, Qualification: marketdata.Qualification{State: marketdata.CoverageInvalid}},
		}, fmt.Errorf("%w: %w", ErrBarsMixed, err)
	case err != nil:
		return BarsPage{}, err
	}

	bars := got.Bars
	for len(bars) > 0 && !req.After.IsZero() && !bars[0].Time.After(req.After.UTC()) {
		bars = bars[1:]
	}
	page := BarsPage{Source: SourceDatabento, Instrument: req.Instrument, Interval: req.Interval, From: from, To: to, AsOf: req.AsOf.UTC(),
		Data: got.Data, Continuity: &got.Continuity, Session: SessionSelection(req.AsRecorded)}
	end := to // the window of this page is [lo, end)
	if len(bars) > limit {
		page.NextAfter = bars[limit-1].Time
		end = bars[limit].Time
		bars = bars[:limit]
	}
	page.Bars = append([]marketdata.Bar(nil), bars...)
	// As for a single series: a later page's window starts at its first bar.
	lo := from
	switch {
	case len(page.Bars) > 0 && !req.After.IsZero():
		lo = page.Bars[0].Time
	case !req.After.IsZero():
		lo = req.After.UTC().Add(1)
	}

	c := BarsCoverage{From: lo, Qualification: got.Qualification, Complete: got.Complete,
		Summary: CoverageSummary{Months: got.Judged, Loaded: got.Loaded}}
	for _, m := range got.Months {
		switch m.State {
		case MonthBad:
			c.Summary.Bad++
		case MonthMissing:
			c.Summary.Missing++
		case MonthStale:
			c.Summary.Stale++
		}
		if time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC).Before(end) {
			c.Months = append(c.Months, m)
		}
	}
	for _, g := range got.Gaps {
		switch g.Kind {
		case GapKnownHole:
			c.Summary.GapsKnownHole++
		default:
			c.Summary.GapsUnexplained++
		}
		if !g.Start.Before(lo) && g.Start.Before(end) {
			c.Gaps = append(c.Gaps, g)
		}
	}
	page.Coverage = c

	switch {
	case got.Data == nil && !got.NotYetDue && (len(got.Months) == 0 || onlyMissingMonths(got.Months)):
		// Files that are there and cannot be used are an incomplete read, not no data.
		return page, fmt.Errorf("%w: no contract of %s has %s data from %s to %s", ErrNoData, req.Instrument, req.Interval,
			from.Format("2006-01-02T15:04Z"), to.Format("2006-01-02T15:04Z"))
	case req.Strict && !c.Complete:
		return page, fmt.Errorf("%w: %s %s: %d bad, %d missing and %d stale months, %d unexplained bars",
			ErrBarsIncomplete, req.Instrument, req.Interval, c.Summary.Bad, c.Summary.Missing, c.Summary.Stale,
			got.Qualification.UnexplainedBars)
	}
	log.Info("continuous bars read", "symbol", req.Instrument, "interval", req.Interval, "bars", len(page.Bars),
		"switch", got.Continuity.Switch, "adjustment", got.Continuity.Adjustment, "complete", c.Complete)
	return page, nil
}
