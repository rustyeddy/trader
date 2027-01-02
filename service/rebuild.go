package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/alpaca"
	"github.com/rustyeddy/trader/provider/databento"
	"github.com/rustyeddy/trader/provider/stooq"
)

// RebuildRequest asks for a published trade-price series to be rebuilt from the
// archived input it was built from (ADR-098).
type RebuildRequest struct {
	// Source is SourceStooq, SourceAlpaca, SourceComposite or SourceDatabento,
	// and Instrument a series it has (d1; for databento h1 only, since its d1
	// series is derived from h1 and built again, not rebuilt).
	Source, Instrument string
	// Snapshot pins the input: the fingerprint of an archived snapshot of the
	// series, "sha256:<hex>" or the hex alone. It must be the one every month of
	// the published series records.
	Snapshot string
	// BuiltAt is provenance only and names the new version; zero means now.
	BuiltAt time.Time
}

// Rebuild is what one RebuildSeries came to.
type Rebuild struct {
	// Fingerprint and SnapshotAsOf identify the input; SnapshotPath is where it
	// is archived, relative to the data root.
	Fingerprint, SnapshotAsOf, SnapshotPath string
	// Changes compares the rebuilt bars with the months on disk that could
	// still be read; Unreadable counts those that could not.
	Changes mdservice.Changes
	// Version is the series' version after the rebuild and PreviousVersion the
	// one it replaced, which is kept; empty for none.
	Version, PreviousVersion string
}

// RebuildSeries rebuilds a published Stooq, Alpaca, Databento or composed series from its pinned,
// archived input under the builder, calendar and availability policy in force,
// and publishes it as a new version, keeping the previous one
// (mdservice.Snapshot.Rebuild). It is the way back after an upgrade has made the
// published months unreadable, which a strict refresh refuses to compare with:
// the refresh stays fail-closed, and nothing here accepts input that was not
// already archived for the series. The input is verified against its
// fingerprint and parsed by its provider (a composed snapshot by
// mdservice.ParseComposite), as when it was first built. A refusal
// is mdservice.ErrNotPublished and leaves the series as it was. report, when not
// nil, is called for each month of the new version. log may be nil.
func RebuildSeries(ctx context.Context, log *slog.Logger, req RebuildRequest, report func(PartitionResult)) (Rebuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !tradeSource(req.Source) {
		return Rebuild{}, fmt.Errorf("rebuild: source %q (%s, %s, %s or %s)", req.Source, SourceStooq, SourceAlpaca, SourceDatabento, SourceComposite)
	}
	interval := "d1"
	if req.Source == SourceDatabento {
		interval = "h1" // its d1 series is derived, and not rebuilt
	}
	if !mdservice.SupportsSeries(req.Source, req.Instrument, interval) {
		has := "h1, for ES and MES contracts, such as ESH2024"
		if req.Source != SourceDatabento {
			has = supportedList(req.Source) + " d1"
		}
		return Rebuild{}, fmt.Errorf("rebuild: %s has only %s, not %q", req.Source, has, req.Instrument)
	}
	if req.Snapshot == "" {
		return Rebuild{}, fmt.Errorf("rebuild: no snapshot: name the archived input to rebuild from")
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	data, path, err := mdservice.ArchivedSnapshot(req.Source, req.Instrument, req.Snapshot)
	if err != nil {
		return Rebuild{}, fmt.Errorf("rebuild: %w", err)
	}
	snapshot := mdservice.Snapshot{Data: data, Rebuild: true}
	switch req.Source {
	case SourceStooq:
		snapshot.Partitions, err = stooq.Parse(req.Instrument, data)
	case SourceAlpaca:
		var h alpaca.Header
		h, snapshot.Partitions, err = alpaca.Parse(req.Instrument, data)
		snapshot.Feed = h.Feed
	case SourceDatabento:
		var c marketdata.FuturesContract
		if c, err = marketdata.ParseFuturesContract(req.Instrument); err == nil {
			_, snapshot.Partitions, err = databento.Parse(c, data)
		}
	case SourceComposite:
		snapshot.Composition, snapshot.Partitions, err = mdservice.ParseComposite(req.Instrument, data)
	}
	if err != nil {
		return Rebuild{}, fmt.Errorf("rebuild: %s: %w", path, err)
	}
	built, err := mdservice.BuildSeries(ctx, snapshot, builtAt)
	for _, m := range built.Months {
		log.Info("partition rebuilt", "path", m.Path, "action", string(m.Action), "good", m.Good, "bad", m.Bad)
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	out := Rebuild{Fingerprint: built.Fingerprint, SnapshotAsOf: built.AsOf, SnapshotPath: path, Changes: built.Changes,
		Version: built.Version, PreviousVersion: built.PreviousVersion}
	if err != nil {
		return out, fmt.Errorf("rebuild: %w", err)
	}
	return out, nil
}
