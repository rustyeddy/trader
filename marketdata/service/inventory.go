package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// SeriesState is what the local evidence says about one series a source holds:
// one instrument at one interval.
type SeriesState string

// The series states. Every series is in exactly one.
const (
	// Current: the canonical months are all clean and from the build in force, and
	// they reach the latest bar the market calendar expects to be available.
	Current SeriesState = "current"
	// Behind: as Current, but the last canonical bar opens before the latest bar
	// the calendar expects to be available.
	Behind SeriesState = "behind"
	// NeedsAttention: a canonical month is stale, unreadable or has bad records,
	// a month is missing between the first and the last, bars are missing between
	// one month's last bar and the next month's first that neither the calendar nor
	// the known provider holes explain, or the months are not one series.
	NeedsAttention SeriesState = "needs_attention"
	// RawOnly: raw files are present and no canonical month is published.
	RawOnly SeriesState = "raw_only"
	// Unknown: the canonical months are sound, but the evidence cannot say which
	// bar should be the latest: an interval canonical does not support, or a date
	// the calendar does not cover.
	Unknown SeriesState = "unknown"
)

// SeriesInventory is what one series held locally came to.
type SeriesInventory struct {
	Source, Instrument string
	// Interval is the lower-case token, or empty for raw files that are not bar
	// partitions (tick files, say), which name their instrument but no interval.
	Interval string
	State    SeriesState
	// Months counts the canonical months on disk.
	Months int
	// FirstMonth and LastMonth are the first instants of the earliest and the
	// latest canonical month on disk, readable or not; zero when there is none.
	FirstMonth, LastMonth time.Time
	// FirstBar and LastBar are when the earliest and the latest canonical bar
	// open, as the readable files declare it; zero when there is none.
	FirstBar, LastBar time.Time
	// Expected is when the latest bar the calendar expects to be available opens;
	// zero when it is not known. It is judged for a series that needs attention
	// too, whenever its files say which calendar applies, so its freshness can
	// be told apart from its soundness.
	Expected time.Time
	// Reason says why a series needs attention or is unknown.
	Reason string
}

// Inventory lists every series under the data root and what the local evidence
// says about it at now, sorted by source, interval (shortest first, an empty one
// last) and instrument. It reads only: no provider, no network, no file's rows.
//
// A source is a directory of the root with a raw, unzipped or canonical stage. A
// series is an instrument and interval with a partition file
// (<source>/<stage>/<instrument>/<YYYY>/<MM>/<instrument>-<YYYY>-<MM>-<interval>.csv)
// in any stage; an instrument directory of the raw or unzipped stage holding other
// files and no partition is one series with no interval. Files outside an
// instrument directory (a provider's bundle, say) name no instrument and are not
// listed.
//
// A series with no canonical month is RawOnly. For the others only the header of
// each canonical month is read (canonical.ReadHeader): the build it records, its
// bad-record count and its first and last bar. The seam between months, from one
// month's last bar to the next one's first, is checked against the calendar as Load
// checks a series. That is the evidence the build left, not an audit: rows, gaps
// inside a month and the raw cross-check are trader data audit's.
// The latest bar expected comes from the calendar of the files' schema: the FX
// calendar (ClosureAt, with the known provider holes) for quote data, and the
// calendar of the series' profile for trade data. Bars still forming and bars in a closure are not
// expected. Cancellation stops it at once.
func Inventory(ctx context.Context, now time.Time) ([]SeriesInventory, error) {
	sources, err := store.Subdirs("")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SeriesInventory
	for _, source := range sources {
		held, err := holdings(source)
		if err != nil {
			return nil, err
		}
		for _, h := range held {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			s := SeriesInventory{Source: source, Instrument: h.instrument, Interval: h.interval, State: RawOnly}
			if h.canonical {
				if s, err = seriesState(ctx, s, now); err != nil {
					return nil, err
				}
			}
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b SeriesInventory) int {
		return CompareSeries(SeriesKey{Source: a.Source, Instrument: a.Instrument, Interval: a.Interval},
			SeriesKey{Source: b.Source, Instrument: b.Instrument, Interval: b.Interval})
	})
	return out, nil
}

// InventorySeries judges one series as Inventory does, from the headers of its
// canonical months at now. A series with no canonical month is Unknown.
func InventorySeries(ctx context.Context, source, instrument, interval string, now time.Time) (SeriesInventory, error) {
	return seriesState(ctx, SeriesInventory{Source: source, Instrument: instrument, Interval: interval}, now)
}

// holding is one series a source has files for, and whether any is canonical.
type holding struct {
	instrument, interval string
	canonical            bool
}

// holdings finds the series one source has files for, in its raw, unzipped and
// canonical stages. A directory that cannot be a source has none.
func holdings(source string) ([]holding, error) {
	type id struct{ instrument, interval string }
	found := map[id]*holding{}
	unlabeled := map[string]bool{} // instruments with raw files that are not partitions
	for _, stage := range []layout.Stage{layout.Raw, layout.Unzipped, layout.Canonical} {
		dir, err := layout.StageDir(source, stage)
		if err != nil {
			return nil, nil // a dot directory or other non-source
		}
		parts, others, err := canonical.Partitions(dir)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p.Source != source || p.Stage != stage {
				continue
			}
			k := id{p.Instrument, p.Interval}
			if found[k] == nil {
				found[k] = &holding{instrument: p.Instrument, interval: p.Interval}
			}
			found[k].canonical = found[k].canonical || stage == layout.Canonical
		}
		if stage == layout.Canonical {
			continue
		}
		for _, file := range others {
			rel := strings.TrimPrefix(filepath.ToSlash(file), filepath.ToSlash(dir)+"/")
			if instrument, _, ok := strings.Cut(rel, "/"); ok {
				unlabeled[instrument] = true // in an instrument directory
			}
		}
	}
	// A series published as versions (ADR-098) is canonical wherever it is.
	versioned, err := canonical.Versioned(source)
	if err != nil {
		return nil, err
	}
	for _, v := range versioned {
		k := id{v[0], v[1]}
		if found[k] == nil {
			found[k] = &holding{instrument: v[0], interval: v[1]}
		}
		found[k].canonical = true
	}
	for instrument := range unlabeled {
		partitioned := false
		for k := range found {
			partitioned = partitioned || k.instrument == instrument
		}
		if !partitioned {
			found[id{instrument, ""}] = &holding{instrument: instrument}
		}
	}
	out := make([]holding, 0, len(found))
	for _, h := range found {
		out = append(out, *h)
	}
	return out, nil
}

// seriesState judges a series that has canonical months from their headers.
func seriesState(ctx context.Context, s SeriesInventory, now time.Time) (SeriesInventory, error) {
	interval := canonical.Interval(s.Interval)
	if !interval.Valid() {
		s.State, s.Reason = Unknown, fmt.Sprintf("canonical supports h1 and d1, not %q", s.Interval)
		return s, nil
	}
	series, err := canonical.Current(s.Source, s.Instrument, interval)
	if err != nil {
		return s, err
	}
	keys, err := series.Months()
	if err != nil {
		return s, err
	}
	s.Months = len(keys)
	if n := len(keys); n > 0 {
		s.FirstMonth = time.Date(keys[0].Year, keys[0].Month, 1, 0, 0, 0, 0, time.UTC)
		s.LastMonth = time.Date(keys[n-1].Year, keys[n-1].Month, 1, 0, 0, 0, 0, time.UTC)
	}
	attention := func(format string, args ...any) {
		if s.Reason == "" {
			s.State, s.Reason = NeedsAttention, fmt.Sprintf(format, args...)
		}
	}
	var first *canonical.Header
	derived := derivedCheck{source: s.Source, instrument: s.Instrument}
	for n, k := range keys {
		name := fmt.Sprintf("%04d-%02d", k.Year, int(k.Month))
		if n > 0 {
			prev := keys[n-1]
			if want := time.Date(prev.Year, prev.Month+1, 1, 0, 0, 0, 0, time.UTC); want.Year() != k.Year || want.Month() != k.Month {
				attention("%04d-%02d missing", want.Year(), int(want.Month()))
			}
		}
		h, err := series.ReadHeader(ctx, k)
		switch {
		case errors.Is(err, canonical.ErrMalformedData):
			attention("%s stale: not readable: %s", name, firstLine(err))
			continue
		case err != nil:
			return s, err
		}
		if !s.LastBar.IsZero() && !h.FirstBar.IsZero() {
			// The bars between the last of the months before and the first of
			// this one: each month's interior is audit's, the seam is here.
			seam := []marketdata.Bar{{Time: s.LastBar}, {Time: h.FirstBar}}
			gaps, gerr := interiorGaps(s.Source, s.Instrument, interval, h.Meta.Trade != nil, seam)
			if gerr != nil {
				attention("%s: first bar %s: %s", name, h.FirstBar.Format(time.RFC3339), firstLine(gerr))
			}
			for _, g := range gaps {
				if g.Closure == canonical.Open {
					attention("%s: unexplained gap before its first bar: %d bars from %s", name, g.Bars, g.Start.UTC().Format(time.RFC3339))
				}
			}
		}
		if h.LastBar.After(s.LastBar) {
			s.LastBar = h.LastBar
		}
		if !h.FirstBar.IsZero() && (s.FirstBar.IsZero() || h.FirstBar.Before(s.FirstBar)) {
			s.FirstBar = h.FirstBar
		}
		if first == nil {
			first = &h
		} else if diff := seriesDifference(first.Meta, h.Meta); diff != "" {
			attention("%s differs from %04d-%02d in %s", name, first.Key.Year, int(first.Key.Month), diff)
		}
		if reason := staleReason(k, h.Meta); reason != "" {
			attention("%s stale: %s", name, reason)
		}
		reason, err := derived.reason(h.Meta)
		if err != nil {
			return s, err
		}
		if reason != "" {
			attention("%s stale: %s", name, reason)
		}
		if h.Bad > 0 {
			attention("%s bad: %d bad records", name, h.Bad)
		}
	}
	if first == nil {
		if s.State != NeedsAttention { // the series' files were removed while it was listed
			s.State, s.Reason = Unknown, "no canonical month"
		}
		return s, nil
	}
	expected, reason, err := latestExpected(s.Source, s.Instrument, interval, first.Meta, now)
	if s.State == NeedsAttention {
		// Its files may name a calendar or policy no longer in force: then the
		// latest bar expected is simply not known, and the state says why.
		if err == nil && reason == "" {
			s.Expected = expected
		}
		return s, nil
	}
	s.Expected, s.Reason = expected, reason
	switch {
	case err != nil:
		return s, err
	case s.Reason != "":
		s.State = Unknown
	case s.LastBar.Before(s.Expected):
		s.State = Behind
	default:
		s.State = Current
	}
	return s, nil
}

// latestExpected is when the latest bar expected to be available at now opens,
// under the calendar of the files' schema, or the reason it is not known.
func latestExpected(source, instrument string, interval canonical.Interval, m canonical.Meta, now time.Time) (time.Time, string, error) {
	if m.Trade == nil {
		t, err := canonical.LatestExpected(interval, now, func(open time.Time) (bool, error) {
			return canonical.InKnownHole(source, instrument, interval, open)
		})
		return t, "", err
	}
	// The calendar is the series' profile's, which a file in force records
	// (staleReason). The file's policy says when a session's bar is available.
	calendar, err := tradeCalendar(source, instrument, string(interval))
	if err != nil {
		return time.Time{}, firstLine(err), nil
	}
	session, err := canonical.LatestTradeSession(calendar, instrument, interval, m.AvailabilityPolicy, now)
	if errors.Is(err, canonical.ErrOutsideCalendar) {
		return time.Time{}, firstLine(err), nil
	}
	return session.Open, "", err
}

// compareIntervals orders interval tokens by length, shortest first (m1, h1, h4,
// d1), then by spelling; a token that is not a count of minutes, hours, days or
// weeks comes after those, and the empty token last.
func compareIntervals(a, b string) int {
	if a == "" || b == "" {
		return strings.Compare(b, a) // "" sorts after anything
	}
	la, oka := intervalMinutes(a)
	lb, okb := intervalMinutes(b)
	switch {
	case oka && okb && la != lb:
		return la - lb
	case oka != okb:
		if oka {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// intervalMinutes reads a token such as m1, h4 or d1 as minutes.
func intervalMinutes(s string) (int, bool) {
	unit := map[byte]int{'m': 1, 'h': 60, 'd': 24 * 60, 'w': 7 * 24 * 60}[s[0]]
	n, err := strconv.Atoi(s[1:])
	if unit == 0 || err != nil || n <= 0 {
		return 0, false
	}
	return unit * n, true
}
