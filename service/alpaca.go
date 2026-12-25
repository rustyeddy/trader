package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/alpaca"
)

// ErrNotPublished reports a strict build that archived its snapshot but published
// nothing: the series on disk is unchanged.
var ErrNotPublished = mdservice.ErrNotPublished

// AlpacaCredential supplies Alpaca's key pair for each request. The transport
// implements it over the environment, so the service and the client never hold
// the keys.
type AlpacaCredential interface {
	Keys(ctx context.Context) (keyID, secretKey string, err error)
}

// AlpacaConfig is what the transport decides about reaching Alpaca.
type AlpacaConfig struct {
	// BaseURL is Alpaca's market data host; empty means alpaca.DefaultBaseURL.
	BaseURL string
	// Credential supplies the keys. Required.
	Credential AlpacaCredential
}

// AlpacaDownloadRequest asks for one symbol's whole SIP daily history, as of Now.
type AlpacaDownloadRequest struct {
	Instrument string
	// Now is the retrieval time. The request asks for the bars final by then:
	// stamped up to alpaca.FinalAfter before it, which is also far more than the
	// alpaca.MinRequestAge the free plan requires.
	Now time.Time
}

// AlpacaRawMonth is what a download did to one raw month: "added", "changed"
// (its bars differ, as after a dividend) or "same" (only the retrieval time was
// rewritten).
type AlpacaRawMonth struct {
	Year   int
	Month  time.Month
	Path   string
	Bars   int
	Action string
}

// AlpacaDownload is what one download came to.
type AlpacaDownload struct {
	// Feed and Adjustment are what was asked for and recorded.
	Feed, Adjustment string
	// Retrieved is the retrieval time every raw month records; End is the last
	// stamp asked for.
	Retrieved, End time.Time
	// Bars is how many were stored; First and Last are their session dates.
	Bars        int
	First, Last time.Time
}

// AlpacaFetcher is what DownloadAlpacaRaw needs from Alpaca's client.
type AlpacaFetcher interface {
	FetchDaily(ctx context.Context, req alpaca.DailyRequest) ([]alpaca.Bar, error)
}

// DownloadAlpaca is DownloadAlpacaRaw over the client cfg describes.
func DownloadAlpaca(ctx context.Context, log *slog.Logger, cfg AlpacaConfig, req AlpacaDownloadRequest, report func(AlpacaRawMonth)) (AlpacaDownload, error) {
	if cfg.Credential == nil {
		return AlpacaDownload{}, errors.New("download: no credential")
	}
	client, err := alpacaClient(cfg)
	if err != nil {
		return AlpacaDownload{}, err
	}
	return DownloadAlpacaRaw(ctx, log, client, req, report)
}

// alpacaClient is the Alpaca client cfg describes.
func alpacaClient(cfg AlpacaConfig) (*alpaca.Client, error) {
	base := cfg.BaseURL
	if base == "" {
		base = alpaca.DefaultBaseURL
	}
	return alpaca.NewClient(alpaca.ClientConfig{BaseURL: base, Credential: cfg.Credential})
}

// DownloadAlpacaRaw fetches the symbol's whole history of SIP daily bars,
// adjusted for splits and dividends, from alpaca.HistoryStart to the latest bar
// final at req.Now, and keeps it as the symbol's raw months
// (alpaca.WriteRaw): every month is rewritten, so the raw files are one download,
// on one adjustment basis. Only the supported d1 series are fetched. report
// (may be nil) is called for each month written. Nothing is built; see
// BuildAlpaca. log may be nil.
func DownloadAlpacaRaw(ctx context.Context, log *slog.Logger, f AlpacaFetcher, req AlpacaDownloadRequest, report func(AlpacaRawMonth)) (AlpacaDownload, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !mdservice.SupportsSeries(alpaca.Source, req.Instrument, "d1") {
		return AlpacaDownload{}, fmt.Errorf("download: alpaca supports only %s d1, not %q", supportedList(alpaca.Source), req.Instrument)
	}
	if req.Now.IsZero() {
		return AlpacaDownload{}, errors.New("download: no retrieval time")
	}
	now := req.Now.UTC().Truncate(time.Second)
	out := AlpacaDownload{Feed: alpaca.Feed, Adjustment: alpaca.Adjustment, Retrieved: now, End: now.Add(-alpaca.FinalAfter)}
	bars, err := f.FetchDaily(ctx, alpaca.DailyRequest{Symbol: req.Instrument, End: out.End})
	if err != nil {
		return out, fmt.Errorf("download: %w", err)
	}
	if len(bars) == 0 {
		return out, fmt.Errorf("download: alpaca returned no %s bars through %s", req.Instrument, out.End.Format(time.RFC3339))
	}
	months, err := alpaca.WriteRaw(ctx, req.Instrument, now, bars)
	for _, m := range months {
		log.Info("raw month written", "path", m.Path, "action", string(m.Action), "bars", m.Bars)
		if report != nil {
			report(AlpacaRawMonth{Year: m.Year, Month: m.Month, Path: m.Path, Bars: m.Bars, Action: string(m.Action)})
		}
	}
	if err != nil {
		return out, fmt.Errorf("download: %w", err)
	}
	out.Bars = len(bars)
	out.First, _, _ = alpaca.SessionDate(bars[0].T)
	out.Last, _, _ = alpaca.SessionDate(bars[len(bars)-1].T)
	return out, nil
}

// AlpacaBuildRequest asks for one symbol's canonical series to be built from its
// raw SIP months.
type AlpacaBuildRequest struct {
	Instrument string
	// BuiltAt is provenance only; zero means now.
	BuiltAt time.Time
}

// AlpacaBuild is what one BuildAlpaca came to.
type AlpacaBuild struct {
	// Fingerprint identifies the snapshot (the raw months joined), archived at
	// SnapshotPath; SnapshotAsOf is its retrieval date, UTC.
	Fingerprint, SnapshotAsOf, SnapshotPath string
	Feed, Adjustment                        string
	// Version is the series' version after the build and PreviousVersion the one
	// it replaced, which is kept (ADR-098); empty when there was none.
	Version, PreviousVersion string
}

// BuildAlpaca builds the symbol's canonical d1 trade bars from its raw SIP
// months (ADR-098), strictly: the raw months must be one download; the snapshot
// is archived; and the whole series is published at once only when it has no bad
// records, keeps every bar on disk and adds no unexplained gap, otherwise nothing
// is published and the last good series stays (mdservice.ErrNotPublished). A date
// the US equity calendar does not cover fails before anything is written. report
// (may be nil) gets each month published. log may be nil.
func BuildAlpaca(ctx context.Context, log *slog.Logger, req AlpacaBuildRequest, report func(PartitionResult)) (AlpacaBuild, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if !mdservice.SupportsSeries(alpaca.Source, req.Instrument, "d1") {
		return AlpacaBuild{}, fmt.Errorf("build: alpaca supports only %s d1, not %q", supportedList(alpaca.Source), req.Instrument)
	}
	builtAt := req.BuiltAt
	if builtAt.IsZero() {
		builtAt = time.Now().UTC()
	}
	data, err := alpaca.ReadRaw(ctx, req.Instrument)
	if err != nil {
		return AlpacaBuild{}, fmt.Errorf("build: %w", err)
	}
	h, parts, err := alpaca.Parse(req.Instrument, data)
	if err != nil {
		return AlpacaBuild{}, fmt.Errorf("build: %w", err)
	}
	built, err := mdservice.BuildSeries(ctx, mdservice.Snapshot{
		Data: data, AsOf: h.Retrieved.UTC().Format(time.DateOnly),
		File: fmt.Sprintf("%s-YYYY-MM-d1-%s.csv, %d months", req.Instrument, alpaca.Variant, len(parts)),
		Feed: h.Feed, Partitions: parts, Strict: true,
	}, builtAt)
	for _, m := range built.Months {
		log.Info("partition done", "path", m.Path, "action", string(m.Action), "good", m.Good)
		if report != nil {
			report(PartitionResult{Instrument: m.Instrument, Year: m.Year, Month: m.Month, Path: m.Path,
				Action: Action(m.Action), Good: m.Good, Bad: m.Bad})
		}
	}
	out := AlpacaBuild{Fingerprint: built.Fingerprint, SnapshotAsOf: built.AsOf, SnapshotPath: built.SnapshotPath,
		Feed: h.Feed, Adjustment: h.Adjustment,
		Version: built.Version, PreviousVersion: built.PreviousVersion}
	if err != nil {
		return out, fmt.Errorf("build: %w", err)
	}
	return out, nil
}
