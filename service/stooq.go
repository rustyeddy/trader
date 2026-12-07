package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/stooq"
)

// StooqBuildRequest is what one Stooq build asks for. The values come from the
// transport.
type StooqBuildRequest struct {
	// Instrument and Interval name the series; SPY and QQQ d1 are supported.
	Instrument, Interval string
	// Input is the file to read, relative to the data root: Stooq's daily bundle
	// ZIP, or one symbol's file in the same format.
	Input string
	// Member is the symbol's path inside a ZIP, and empty for another file.
	Member string
	// SnapshotAsOf is the date the input was obtained, YYYY-MM-DD: required the
	// first time these bytes are built.
	SnapshotAsOf string
	// BuiltAt is recorded in each file as provenance; the zero value means now.
	BuiltAt time.Time
}

// StooqBuild is what one Stooq build came to.
type StooqBuild struct {
	// Fingerprint is the hash of the input's bytes and SnapshotAsOf the date in
	// force for them.
	Fingerprint, SnapshotAsOf string
	// SnapshotPath is the archived input, relative to the data root.
	SnapshotPath string
	// Previous is the snapshot the series came from before, which stays
	// archived, and Changes compares the new bars with those that were on disk.
	Previous string
	Changes  mdservice.Changes
	// Version is the series' version after the build and PreviousVersion the one
	// it replaced, which is kept (ADR-098); empty when there was none.
	Version, PreviousVersion string
}

// BuildStooq builds the canonical series of one Stooq daily history, the whole of
// it: it reads the input's bytes through the Stooq provider and hands them to the
// market-data domain service, which archives them and publishes every month
// (ADR-095). report, when not nil, is called for each published month in order,
// including those published before a failure. The input is only read. Nothing
// uses the network. log may be nil.
func BuildStooq(ctx context.Context, log *slog.Logger, req StooqBuildRequest, report func(PartitionResult)) (StooqBuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !mdservice.SupportsSeries(stooq.Source, req.Instrument, req.Interval) {
		return StooqBuild{}, fmt.Errorf("build: stooq supports only SPY and QQQ d1, not %q %q", req.Instrument, req.Interval)
	}
	if req.Input == "" {
		return StooqBuild{}, errors.New("build: no input file")
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	in, err := stooq.ReadSnapshot(ctx, req.Input, req.Member)
	if err != nil {
		return StooqBuild{}, fmt.Errorf("build: %w", err)
	}
	built, err := buildStooqSeries(ctx, log, req.Instrument, req.Input, mdservice.Snapshot{
		Data: in.Data, AsOf: req.SnapshotAsOf, File: in.File, Member: in.Member, ArchiveSHA256: in.ArchiveSHA256,
	}, builtAt)
	for _, m := range built.Months {
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	out := StooqBuild{Fingerprint: built.Fingerprint, SnapshotAsOf: built.AsOf, SnapshotPath: built.SnapshotPath,
		Previous: built.Previous, Changes: built.Changes, Version: built.Version, PreviousVersion: built.PreviousVersion}
	if err != nil {
		return out, fmt.Errorf("build: %w", err)
	}
	return out, nil
}

// buildStooqSeries parses snapshot's bytes as the instrument's Stooq daily
// history and builds the series from them (mdservice.BuildSeries), logging each
// month published. name says where the bytes came from in an error. It is the one path from Stooq bytes to canonical files, for a
// file and for a download.
func buildStooqSeries(ctx context.Context, log *slog.Logger, instrument, name string, snapshot mdservice.Snapshot, builtAt time.Time) (mdservice.SeriesBuild, error) {
	partitions, err := stooq.Parse(instrument, snapshot.Data)
	if err != nil {
		return mdservice.SeriesBuild{}, fmt.Errorf("%s: %w", name, err)
	}
	snapshot.Partitions = partitions
	built, err := mdservice.BuildSeries(ctx, snapshot, builtAt)
	for _, m := range built.Months {
		if m.Bad > 0 {
			log.Warn("partition has bad records and is not complete data", "path", m.Path, "good", m.Good, "bad", m.Bad)
		} else {
			log.Info("partition done", "path", m.Path, "action", string(m.Action), "good", m.Good)
		}
	}
	return built, err
}

// ErrRefreshFailed reports that RefreshStooq finished but one or more symbols
// failed. Each failure was reported through the callback.
var ErrRefreshFailed = errors.New("service: refresh failed")

// StooqConfig is what the transport decides about reaching Stooq. There is no
// credential: Stooq needs none.
type StooqConfig struct {
	// BaseURL is Stooq's host; empty means stooq.DefaultBaseURL.
	BaseURL string
}

// StooqRefreshRequest is what one refresh asks for. The values come from the
// transport.
type StooqRefreshRequest struct {
	// Instruments are the symbols to refresh; empty means every Stooq daily
	// series Trader supports (SPY and QQQ).
	Instruments []string
	// Now is when the refresh runs: each file records it as its build time, and
	// each series is judged current or behind as of it. The zero value means
	// the time the refresh starts.
	Now time.Time
}

// StooqRefresh is what one symbol's refresh came to.
type StooqRefresh struct {
	Instrument string
	// URL is where the history was downloaded from, RetrievedAt when, and Bytes
	// how many bytes came back; zero when the download failed.
	URL         string
	RetrievedAt time.Time
	Bytes       int
	// Fingerprint, SnapshotAsOf and SnapshotPath identify the new snapshot and
	// where its bytes are archived (relative to the data root), and Previous the
	// snapshot the series came from before, which stays archived.
	Fingerprint, SnapshotAsOf, SnapshotPath, Previous string
	// Changes compares the new bars with those that were on disk.
	Changes mdservice.Changes
	// Version is the series' version after the refresh and PreviousVersion the
	// one before, which is kept (ADR-098); empty when there was none.
	Version, PreviousVersion string
	// Built, Unchanged and Replaced count the months published by action; Good
	// counts their bars and Bad their bad records.
	Built, Unchanged, Replaced, Good, Bad int
	// Series is the series as Inventory judges it after the refresh: whether it
	// is current, and its last bar against the latest expected. Its State is
	// empty when the refresh failed before publishing.
	Series mdservice.SeriesInventory
	// Err is why the refresh failed: nothing was published unless Built or
	// Replaced say otherwise, and the series on disk is the last good one.
	Err error
}

// DownloadStooq is RefreshStooq over the Stooq client that cfg describes: the
// use case the transport calls. A bad base URL is refused before any request.
// log may be nil.
func DownloadStooq(ctx context.Context, log *slog.Logger, cfg StooqConfig, req StooqRefreshRequest, report func(StooqRefresh)) error {
	client, err := stooq.NewClient(stooq.ClientConfig{BaseURL: cfg.BaseURL})
	if err != nil {
		return err
	}
	return RefreshStooq(ctx, log, client, req, report)
}

// DailyFetcher is what RefreshStooq needs from the Stooq client.
type DailyFetcher interface {
	FetchDaily(ctx context.Context, symbol string) (stooq.Download, error)
}

// RefreshStooq downloads each symbol's whole daily history, one request per
// symbol, and builds it as a new snapshot of the series (ADR-095), calling
// report (when not nil) after each symbol, in order.
//
// The downloaded bytes are archived unchanged, with the URL and the time they
// were retrieved, under stooq/snapshots/<SYM>/<sha256>.raw; an earlier snapshot is
// never overwritten and stays archived. The snapshot's date is the UTC date of
// its retrieval. The build is strict (mdservice.Snapshot.Strict): a download
// that cannot be read, that has bad records, that cannot be compared with a month
// on disk, that lacks bars the series on disk has or that introduces a missing
// session publishes nothing, and the series stays as it was. This is the
// optional Stooq historical refresh; current equity data is Alpaca's (#789). Stooq re-adjusts its whole history for dividends,
// so the bars that changed, were added or were removed against the series on
// disk are counted. A symbol that fails is reported and the rest carry on; at
// the end ErrRefreshFailed is returned if any failed. An unsupported symbol is
// refused before any request. Cancellation stops the run at once. log may be
// nil.
func RefreshStooq(ctx context.Context, log *slog.Logger, f DailyFetcher, req StooqRefreshRequest, report func(StooqRefresh)) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	symbols := req.Instruments
	if len(symbols) == 0 {
		symbols = mdservice.SupportedInstruments(stooq.Source, "d1")
	}
	for _, symbol := range symbols {
		if !mdservice.SupportsSeries(stooq.Source, symbol, "d1") {
			return fmt.Errorf("refresh: stooq supports only %s d1, not %q",
				strings.Join(mdservice.SupportedInstruments(stooq.Source, "d1"), " and "), symbol)
		}
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	var failed []string
	for _, symbol := range symbols {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := refreshStooq(ctx, log, f, symbol, now)
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.Err != nil {
			log.Error("refresh failed; the series on disk is unchanged unless months were published", "instrument", symbol, "error", r.Err)
			failed = append(failed, symbol)
		}
		if report != nil {
			report(r)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%w: %s", ErrRefreshFailed, strings.Join(failed, ", "))
	}
	return nil
}

// refreshStooq downloads and builds one symbol.
func refreshStooq(ctx context.Context, log *slog.Logger, f DailyFetcher, symbol string, now time.Time) StooqRefresh {
	r := StooqRefresh{Instrument: symbol}
	dl, err := f.FetchDaily(ctx, symbol)
	if err != nil {
		r.Err = fmt.Errorf("download: %w", err)
		return r
	}
	r.URL, r.RetrievedAt, r.Bytes = dl.URL, dl.RetrievedAt, len(dl.Data)
	built, err := buildStooqSeries(ctx, log, symbol, dl.URL, mdservice.Snapshot{
		Data: dl.Data, AsOf: dl.RetrievedAt.UTC().Format(time.DateOnly), File: dl.File,
		URL: dl.URL, RetrievedAt: dl.RetrievedAt, Strict: true,
	}, now)
	r.Fingerprint, r.SnapshotAsOf, r.SnapshotPath = built.Fingerprint, built.AsOf, built.SnapshotPath
	r.Previous, r.Changes = built.Previous, built.Changes
	r.Version, r.PreviousVersion = built.Version, built.PreviousVersion
	for _, m := range built.Months {
		switch Action(m.Action) {
		case Built:
			r.Built++
		case Unchanged:
			r.Unchanged++
		case Replaced:
			r.Replaced++
		}
		r.Good += m.Good
		r.Bad += m.Bad
	}
	if err != nil {
		r.Err = fmt.Errorf("build: %w", err)
		return r
	}
	r.Series, r.Err = mdservice.InventorySeries(ctx, stooq.Source, symbol, "d1", now)
	return r
}
