// Package service is the market-data domain service (ADR-091). Its capabilities
// are Build, BuildSeries, Load, Verify and Inventory. BuildSeries turns one whole-history
// snapshot of a trade-price daily series into canonical-trade-v1 files (ADR-095).
// Build turns a provider's raw partition, handed over as
// a marketdata.SourcePartition, into a canonical-v2 file and publishes it under
// the store's data root (ADR-090); Load reads canonical files back as a series
// and checks it against the market calendar; Verify checks a canonical file against
// the raw partition it should have been built from; Inventory lists the series under
// the data root and judges each from its canonical months' headers.
//
// It owns every domain rule the provider must not: which rows are bad and why,
// the alignment and availability of a bar, the mid price, the build versions, and
// the decision to build, leave alone or replace a file. It imports the public
// marketdata package and the internal canonical implementation, never a provider
// and never another domain service; an application service in the module's
// service package coordinates it with a provider.
package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// Versions of the conversion. BuilderVersion changes when the output of a
// conversion changes; ValidatorVersion when the accept and reject rules change.
// Either one makes every file built under the old value stale, so the next build
// replaces it.
const (
	BuilderVersion   = "builder-v1"
	ValidatorVersion = "validator-v1"
)

// ErrUnsupportedInterval reports an interval other than h1 or d1.
var ErrUnsupportedInterval = errors.New("service: unsupported interval")

// Action says what a build did to a partition's canonical file.
type Action string

// The actions of Build.
const (
	// Built: there was no canonical file, and one was written.
	Built Action = "built"
	// Unchanged: a canonical file from the same build was already there.
	Unchanged Action = "unchanged"
	// Replaced: the file was from another build, or unreadable, and was replaced.
	Replaced Action = "replaced"
)

// Result is what one Build came to.
type Result struct {
	Source     string
	Instrument string
	Interval   string
	Year       int
	Month      time.Month
	// Path is the canonical file's path relative to the data root.
	Path   string
	Action Action
	// Good is the number of bars in the file and Bad the number of rejected
	// records kept in it. A partition with Bad > 0 is not complete data.
	Good, Bad int
}

// Build converts p to a canonical file and publishes it (ADR-090). Every row is
// classified: a complete, aligned, well-formed, new, in-order row becomes a bar
// (with its availability time and its mid price set here, not by the provider);
// any other row is kept in the file as a bad record with its reason and raw row
// number, so a bad partition is never mistaken for a quiet one. A row that is
// not even inside the partition's month means the raw file itself is damaged:
// the build fails and writes nothing.
//
// builtAt is recorded as provenance only; it never decides whether a file is
// rebuilt. The file is written atomically, and not at all when the build on disk
// is the same.
func Build(ctx context.Context, p marketdata.SourcePartition, builtAt time.Time) (Result, error) {
	f, res, err := prepare(ctx, p, builtAt)
	if err != nil {
		return Result{}, err
	}
	return publish(ctx, f, res)
}

var (
	// ErrBadRecords reports that BuildStaged published nothing because a month
	// had bad records.
	ErrBadRecords = errors.New("service: bad records; nothing published")
	// ErrUnexplainedGap reports that BuildStaged published nothing because bars
	// are missing in the new span that neither the calendar nor the known provider
	// holes explain.
	ErrUnexplainedGap = errors.New("service: unexplained gap; nothing published")
)

// BuildStaged converts every partition first and publishes them only when all
// convert and none has a bad record; otherwise it publishes nothing and the
// series on disk is unchanged (ErrBadRecords, or the conversion's error). It is
// the refresh's build (ADR-101): an update either extends the published series
// cleanly or leaves it as it was. Bars missing from newFrom on that neither the
// calendar nor the known provider holes explain fail it too (ErrUnexplainedGap):
// a refresh advances its watermark past what it publishes, so a skipped bar would
// never be fetched again. Gaps that end before newFrom are in data already
// published and are not this update's to judge. The months are then published in
// order, each atomically; if a write fails, every month already published is
// restored to the bytes it had (or removed if it was new). That restore is best
// effort: when it fails too, its errors are joined to the write's and the series
// may be left partly updated, as after a crash during publication; either way
// each month on disk is whole and clean. The results come in the partitions'
// order, which must be ascending.
func BuildStaged(ctx context.Context, parts []marketdata.SourcePartition, builtAt, newFrom time.Time) ([]Result, error) {
	files := make([]canonical.File, len(parts))
	results := make([]Result, len(parts))
	for i, p := range parts {
		f, res, err := prepare(ctx, p, builtAt)
		if err != nil {
			return nil, fmt.Errorf("%s %04d-%02d: %w", p.Instrument, p.Year, int(p.Month), err)
		}
		if res.Bad > 0 {
			return nil, fmt.Errorf("%w: %s %04d-%02d has %d", ErrBadRecords, p.Instrument, p.Year, int(p.Month), res.Bad)
		}
		files[i], results[i] = f, res
	}
	if err := checkNewSpan(files, newFrom); err != nil {
		return nil, err
	}
	// What each target holds now, to restore if a later write fails.
	prev := make([][]byte, len(files))
	for i := range files {
		data, err := store.Read(results[i].Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			prev[i] = data
		}
	}
	for i := range files {
		res, err := publish(ctx, files[i], results[i])
		if err != nil {
			err = fmt.Errorf("publish %s: %w", results[i].Path, err)
			return nil, errors.Join(err, restore(ctx, results[:i+1], prev))
		}
		results[i] = res
	}
	return results, nil
}

// checkNewSpan fails when the staged months, joined, miss bars from newFrom on
// that the calendar and the known provider holes do not explain.
func checkNewSpan(files []canonical.File, newFrom time.Time) error {
	if len(files) == 0 {
		return nil
	}
	var bars []marketdata.Bar
	for _, f := range files {
		bars = append(bars, f.Bars...)
	}
	k := files[0].Key
	gaps, err := interiorGaps(k.Source, k.Symbol, k.Interval, false, bars)
	if err != nil {
		return err
	}
	for _, g := range gaps {
		if g.Closure == canonical.Open && g.End.After(newFrom) {
			return fmt.Errorf("%w: %s %s: %d bars missing from %s to %s", ErrUnexplainedGap, k.Symbol, k.Interval,
				g.Bars, g.Start.UTC().Format(time.RFC3339), g.End.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// restore puts each published month back as it was before BuildStaged: its old
// bytes, or no file when it was new.
func restore(ctx context.Context, done []Result, prev [][]byte) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for i, r := range done {
		var err error
		if prev[i] == nil {
			err = store.Remove(ctx, r.Path)
			if errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		} else {
			err = store.Write(ctx, r.Path, prev[i])
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", r.Path, err))
		}
	}
	return errors.Join(errs...)
}

// prepare converts one partition into the canonical file to publish, without
// writing anything.
func prepare(ctx context.Context, p marketdata.SourcePartition, builtAt time.Time) (canonical.File, Result, error) {
	if err := ctx.Err(); err != nil {
		return canonical.File{}, Result{}, err
	}
	if err := p.Validate(); err != nil {
		return canonical.File{}, Result{}, err
	}
	interval := canonical.Interval(p.Interval)
	if !interval.Valid() {
		return canonical.File{}, Result{}, fmt.Errorf("%w: %q (h1 and d1 only)", ErrUnsupportedInterval, p.Interval)
	}
	key := canonical.Key{Source: p.Source, Symbol: p.Instrument, Interval: interval, Year: p.Year, Month: p.Month}
	bars, bad, err := convert(ctx, key, p)
	if err != nil {
		return canonical.File{}, Result{}, err
	}
	path, err := key.Path()
	if err != nil {
		return canonical.File{}, Result{}, err
	}
	f := canonical.File{
		Key: key,
		Meta: canonical.Meta{
			RawFingerprint: p.Fingerprint, BuilderVersion: BuilderVersion, ValidatorVersion: ValidatorVersion,
			AvailabilityPolicy: canonical.PolicyScheduledCloseV1, BuiltAt: builtAt.UTC(),
		},
		Bars: bars,
		Bad:  bad,
	}
	return f, Result{Source: p.Source, Instrument: p.Instrument, Interval: p.Interval, Year: p.Year, Month: p.Month,
		Path: path, Good: len(bars), Bad: len(bad)}, nil
}

// publish writes a prepared file and records what the store did with it.
func publish(ctx context.Context, f canonical.File, res Result) (Result, error) {
	outcome, err := canonical.Publish(ctx, f)
	if err != nil {
		return Result{}, err
	}
	res.Action = Action(outcome)
	return res, nil
}

// convert classifies p's rows, in raw order, into bars and bad records.
func convert(ctx context.Context, key canonical.Key, p marketdata.SourcePartition) ([]marketdata.Bar, []canonical.BadRecord, error) {
	var (
		bars    []marketdata.Bar
		bad     []canonical.BadRecord
		seen    = make(map[int64]bool, len(p.Rows))
		prev    time.Time
		hasPrev bool
	)
	for _, r := range p.Rows {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		t := r.Bar.Time.UTC()
		if t.Year() != p.Year || t.Month() != p.Month {
			return nil, nil, fmt.Errorf("%w: row %d opens at %s, outside %04d-%02d",
				marketdata.ErrInvalidSource, r.Row, t.Format(time.RFC3339), p.Year, int(p.Month))
		}
		bar, reason, err := classify(key, r, t)
		if err != nil {
			return nil, nil, err
		}
		if reason == "" {
			switch {
			case seen[t.UnixNano()]:
				reason = canonical.ReasonDuplicate
			case hasPrev && t.Before(prev):
				reason = canonical.ReasonOutOfOrder
			}
		}
		prev, hasPrev = t, true
		if reason != "" {
			bad = append(bad, canonical.BadRecord{Time: t, Reason: reason, RawRow: r.Row})
			continue
		}
		seen[t.UnixNano()] = true
		bars = append(bars, bar)
	}
	return bars, bad, nil
}

// classify decides one row on its own merits, before any comparison with its
// neighbours. It returns the finished bar and no reason, or a reason. The first
// reason that applies wins, in this order: incomplete, misaligned, invalid
// (a missing side, an overflow computing the mid, or a bar that fails
// marketdata.Bar.Validate), crossed.
func classify(key canonical.Key, r marketdata.SourceRow, t time.Time) (marketdata.Bar, canonical.Reason, error) {
	if !r.Complete {
		return marketdata.Bar{}, canonical.ReasonIncomplete, nil
	}
	ok, err := canonical.Aligned(key.Interval, t)
	if err != nil {
		return marketdata.Bar{}, "", err
	}
	if !ok {
		return marketdata.Bar{}, canonical.ReasonMisaligned, nil
	}
	avail, err := canonical.AvailableAt(key.Interval, t)
	if err != nil {
		return marketdata.Bar{}, "", err
	}
	b := r.Bar
	b.Instrument, b.Time, b.AvailableAt = key.Symbol, t, avail
	if b.Bid.IsZero() || b.Ask.IsZero() {
		return marketdata.Bar{}, canonical.ReasonInvalid, nil
	}
	mid, err := marketdata.MidOf(b.Bid, b.Ask)
	if err != nil {
		return marketdata.Bar{}, canonical.ReasonInvalid, nil
	}
	b.Mid = mid
	switch err := b.Validate(); {
	case errors.Is(err, marketdata.ErrCrossed):
		return marketdata.Bar{}, canonical.ReasonCrossed, nil
	case err != nil:
		return marketdata.Bar{}, canonical.ReasonInvalid, nil
	}
	return b, "", nil
}
