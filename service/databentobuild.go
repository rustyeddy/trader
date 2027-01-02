package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/databento"
)

// DatabentoBuildRequest asks for one futures contract's canonical series to be
// built from its raw bar months.
type DatabentoBuildRequest struct {
	// Instrument is the contract, such as ESH2024.
	Instrument string
	// BuiltAt is provenance only; zero means now.
	BuiltAt time.Time
}

// DatabentoBuild is what one BuildDatabento came to.
type DatabentoBuild struct {
	// Fingerprint identifies the snapshot (the raw months joined), archived at
	// SnapshotPath; SnapshotAsOf is its retrieval date, UTC.
	Fingerprint, SnapshotAsOf, SnapshotPath string
	// Version is the series' version after the build and PreviousVersion the one
	// it replaced, which is kept (ADR-098); empty when there was none.
	Version, PreviousVersion string
	// Bad counts the bad records of the published series. Missing counts the
	// expected hours between its first and last bar that have no good bar, so an
	// open hour whose row is bad counts in both.
	Bad, Missing int
}

// MissingDay is a trade date with no daily bar, as the domain service defines it.
type MissingDay = mdservice.MissingDay

// DatabentoDailyBuild is what one BuildDatabentoDaily came to.
type DatabentoDailyBuild struct {
	// HourlyVersion is the version of the h1 series the bars were computed from.
	HourlyVersion string
	// Version is the d1 series' version after the build and PreviousVersion the one
	// before, which is kept (ADR-098); equal when nothing changed, and empty when
	// nothing was published.
	Version, PreviousVersion string
	// Missing are the trade dates with no bar because hours are missing.
	Missing []MissingDay
}

// BuildDatabentoDaily builds the contract's daily bars from its published h1
// series and publishes them (mdservice.BuildDaily, ADR-103). A trade date with a
// missing hour gets no bar and is returned in Missing; that is no error. Nothing
// is published (mdservice.ErrNotPublished) without a usable h1 series. report
// (may be nil) gets each month published. log may be nil.
func BuildDatabentoDaily(ctx context.Context, log *slog.Logger, req DatabentoBuildRequest, report func(PartitionResult)) (DatabentoDailyBuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	contract, err := marketdata.ParseFuturesContract(req.Instrument)
	if err != nil {
		return DatabentoDailyBuild{}, fmt.Errorf("build: %w", err)
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	built, err := mdservice.BuildDaily(ctx, contract.Symbol(), builtAt)
	out := DatabentoDailyBuild{HourlyVersion: built.HourlyVersion, Version: built.Version,
		PreviousVersion: built.PreviousVersion, Missing: built.Missing}
	if err != nil {
		return out, fmt.Errorf("build: %w", err)
	}
	for _, m := range built.Months {
		log.Info("partition done", "path", m.Path, "action", string(m.Action), "good", m.Good, "bad", m.Bad)
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	if len(out.Missing) > 0 {
		log.Warn("the series is not complete data", "symbol", contract.Symbol(), "missing_days", len(out.Missing))
	}
	return out, nil
}

// BuildDatabento builds the contract's canonical h1 trade bars from its raw bar
// months (ADR-103). The raw months must be one download; the snapshot is
// archived; and the whole series is published at once with what is good: a
// missing hour stays a gap and a bad row a bad record with its reason, and
// neither is filled. Nothing is published, and the last good series stays, when
// the snapshot lacks bars the series on disk has (mdservice.ErrNotPublished).
// A row's hour the CME calendar does not cover fails before anything is written.
// report (may be nil) gets each month published. log may be nil.
func BuildDatabento(ctx context.Context, log *slog.Logger, req DatabentoBuildRequest, report func(PartitionResult)) (DatabentoBuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	contract, err := marketdata.ParseFuturesContract(req.Instrument)
	if err != nil {
		return DatabentoBuild{}, fmt.Errorf("build: %w", err)
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	data, err := databento.ReadRaw(ctx, contract)
	if err != nil {
		return DatabentoBuild{}, fmt.Errorf("build: %w", err)
	}
	h, parts, err := databento.Parse(contract, data)
	if err != nil {
		return DatabentoBuild{}, fmt.Errorf("build: %w", err)
	}
	built, err := mdservice.BuildSeries(ctx, mdservice.Snapshot{
		Data: data, AsOf: h.Retrieved.UTC().Format(time.DateOnly),
		File:       fmt.Sprintf("%s-YYYY-MM-h1.csv, %d months", contract.Symbol(), len(parts)),
		Partitions: parts, Strict: true, AllowIncomplete: true,
	}, builtAt)
	out := DatabentoBuild{Fingerprint: built.Fingerprint, SnapshotAsOf: built.AsOf, SnapshotPath: built.SnapshotPath,
		Version: built.Version, PreviousVersion: built.PreviousVersion,
		Missing: built.Changes.NewGaps + built.Changes.KeptGaps}
	for _, m := range built.Months {
		out.Bad += m.Bad
		log.Info("partition done", "path", m.Path, "action", string(m.Action), "good", m.Good, "bad", m.Bad)
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	if err != nil {
		return out, fmt.Errorf("build: %w", err)
	}
	if out.Bad > 0 || out.Missing > 0 {
		log.Warn("the series is not complete data", "symbol", contract.Symbol(), "bad", out.Bad, "missing", out.Missing)
	}
	return out, nil
}
