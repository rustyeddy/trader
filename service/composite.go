package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// The identity and the checks of a composed series (ADR-100), so a transport can
// show them without importing the domain service.
type (
	Composition      = mdservice.Composition
	CompositionInput = mdservice.CompositionInput
	CompositionCheck = mdservice.CompositionCheck
	Discrepancy      = mdservice.Discrepancy
)

// ErrComposition reports two published series that cannot be composed; nothing
// was archived or published.
var ErrComposition = mdservice.ErrComposition

// CompositeBuildRequest asks for one composed series to be built from the current
// published versions of its inputs.
type CompositeBuildRequest struct {
	Instrument string
	// BuiltAt is provenance only and names the new version; zero means now.
	BuiltAt time.Time
}

// CompositeBuild is what one BuildComposite came to.
type CompositeBuild struct {
	// Composition is the composed series' identity and Check what was verified;
	// both are zero when the inputs could not be composed.
	Composition Composition
	Check       CompositionCheck
	// Discrepancies are those before the cutover, largest first, which the earlier
	// input supplies; BeforeBars and FromBars count the bars each input supplies.
	Discrepancies        []Discrepancy
	BeforeBars, FromBars int
	// Fingerprint, SnapshotAsOf and SnapshotPath identify the composed snapshot
	// and where it is archived, relative to the data root.
	Fingerprint, SnapshotAsOf, SnapshotPath string
	// Changes compares the composed bars with the series on disk.
	Changes mdservice.Changes
	// Version is the series' version after the build and PreviousVersion the one
	// it replaced, which is kept; empty when nothing was published.
	Version, PreviousVersion string
}

// BuildComposite composes one series from the current published versions of its
// two inputs (mdservice.Compose: the cutover verified, the earlier input
// rebased) and publishes it as a new version of the composite source, through the
// same versioned publication as every trade-price series. Once the series is
// published every later build is strict (mdservice.Snapshot.Strict): it keeps
// every bar and adds no gap, or nothing is published and the previous version
// stays current. Inputs that cannot be composed are ErrComposition, and nothing
// is archived. report, when not nil, gets each month published. log may be nil.
func BuildComposite(ctx context.Context, log *slog.Logger, req CompositeBuildRequest, report func(PartitionResult)) (CompositeBuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !mdservice.Composes(SourceComposite, req.Instrument, "d1") {
		return CompositeBuild{}, fmt.Errorf("build: composite has only %s d1, not %q", supportedList(SourceComposite), req.Instrument)
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	composed, err := mdservice.Compose(ctx, req.Instrument, "d1")
	if err != nil {
		return CompositeBuild{}, fmt.Errorf("build: %w", err)
	}
	out := CompositeBuild{Composition: composed.Composition, Check: composed.Check, Discrepancies: composed.Discrepancies,
		BeforeBars: composed.BeforeBars, FromBars: composed.FromBars}
	// A nightly refresh shows nothing else of them.
	if n := len(composed.Check.Recorded); n > 0 {
		log.Info("differences after the cutover recorded", "instrument", req.Instrument, "sessions", n,
			"largest", composed.Check.Recorded[0].Session)
	}
	built, err := mdservice.BuildSeries(ctx, composed.Snapshot, builtAt)
	for _, m := range built.Months {
		log.Info("partition done", "path", m.Path, "action", string(m.Action), "good", m.Good)
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	out.Fingerprint, out.SnapshotAsOf, out.SnapshotPath = built.Fingerprint, built.AsOf, built.SnapshotPath
	out.Changes, out.Version, out.PreviousVersion = built.Changes, built.Version, built.PreviousVersion
	if err != nil {
		return out, fmt.Errorf("build: %w", err)
	}
	return out, nil
}

// CompositeRefreshRequest asks for one composed series to be brought up to date.
type CompositeRefreshRequest struct {
	Instrument string
	// Now is the retrieval and build time, and when freshness is judged; zero
	// means now.
	Now time.Time
}

// CompositeRefresh is what one RefreshComposite came to: each step that ran, in
// order, and the composed series' freshness afterwards.
type CompositeRefresh struct {
	Download AlpacaDownload
	Alpaca   AlpacaBuild
	Build    CompositeBuild
	// Series is the composed series as Inventory judges it at Now, after the
	// refresh, whether or not the refresh published.
	Series mdservice.SeriesInventory
}

// DownloadComposite is RefreshComposite over the Alpaca client that cfg
// describes: the use case the transport calls.
func DownloadComposite(ctx context.Context, log *slog.Logger, cfg AlpacaConfig, req CompositeRefreshRequest, report func(AlpacaRawMonth)) (CompositeRefresh, error) {
	if cfg.Credential == nil {
		return CompositeRefresh{}, errors.New("download: no credential")
	}
	client, err := alpacaClient(cfg)
	if err != nil {
		return CompositeRefresh{}, err
	}
	return RefreshComposite(ctx, log, client, req, report)
}

// RefreshComposite brings a composed series through the latest session final on
// its later input's feed, in one call (ADR-100): it downloads the later input,
// Alpaca's SIP history (DownloadAlpacaRaw), builds it strictly (BuildAlpaca),
// and composes the series again from the current published versions
// (BuildComposite). The earlier input, Stooq's archived history, is reused as
// published: it is refreshed, if ever, on its own (RefreshStooq). It stops at the
// first step that fails, and each step leaves what it publishes complete or
// unchanged, so the previous composed series stays current and readable. The
// series' freshness at Now is judged whatever happened. report (may be nil) gets
// each raw month downloaded. log may be nil.
func RefreshComposite(ctx context.Context, log *slog.Logger, f AlpacaFetcher, req CompositeRefreshRequest, report func(AlpacaRawMonth)) (CompositeRefresh, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !mdservice.Composes(SourceComposite, req.Instrument, "d1") {
		return CompositeRefresh{}, fmt.Errorf("refresh: composite has only %s d1, not %q", supportedList(SourceComposite), req.Instrument)
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	var out CompositeRefresh
	err := func() error {
		var err error
		if out.Download, err = DownloadAlpacaRaw(ctx, log, f, AlpacaDownloadRequest{Instrument: req.Instrument, Now: now}, report); err != nil {
			return fmt.Errorf("refresh: alpaca %w", err)
		}
		if out.Alpaca, err = BuildAlpaca(ctx, log, AlpacaBuildRequest{Instrument: req.Instrument, BuiltAt: now}, nil); err != nil {
			return fmt.Errorf("refresh: alpaca %w", err)
		}
		if out.Build, err = BuildComposite(ctx, log, CompositeBuildRequest{Instrument: req.Instrument, BuiltAt: now}, nil); err != nil {
			return fmt.Errorf("refresh: composite %w", err)
		}
		return nil
	}()
	if cerr := ctx.Err(); cerr != nil {
		return out, cerr
	}
	series, ierr := mdservice.InventorySeries(ctx, SourceComposite, req.Instrument, "d1", now)
	out.Series = series
	return out, errors.Join(err, ierr)
}
