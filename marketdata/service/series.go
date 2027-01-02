package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// Versions of the trade-series conversion, with the meaning of BuilderVersion and
// ValidatorVersion. They are separate, so a change here leaves the quote files
// current.
const (
	TradeBuilderVersion   = "trade-builder-v1"
	TradeValidatorVersion = "trade-validator-v1"
)

var (
	// ErrUnsupportedSeries reports a series BuildSeries has no market rules for.
	ErrUnsupportedSeries = errors.New("service: unsupported series")
	// ErrSnapshotConflict reports a snapshot that cannot replace what is on disk:
	// canonical months exist that it does not cover, and a series is one snapshot.
	ErrSnapshotConflict = errors.New("service: the snapshot does not cover the series on disk")
	// ErrSnapshotDate reports a snapshot date that is missing, malformed or
	// earlier than the data.
	ErrSnapshotDate = errors.New("service: unusable snapshot date")
	// ErrNotPublished reports a strict build that archived its snapshot but
	// published nothing: the snapshot has bad records, or lacks bars the series
	// on disk has.
	ErrNotPublished = errors.New("service: the snapshot was archived but not published")
)

// seriesProfile is what is known about a trade-price series that its rows do not
// say. The builder records it in every file; a reader never infers it.
type seriesProfile struct {
	currency   string
	adjustment canonical.Adjustment
	evidence   canonical.Evidence
	// feed is the provider's data feed, for a source that has more than one; a
	// snapshot must declare the same.
	feed string
	// policy is the availability policy of the series' bars.
	policy string
	// calendar names the trade calendar the series' sessions come from, and
	// volumeUnit what its volume counts.
	calendar, volumeUnit string
}

// sourceDatabento names the source of futures contracts (ADR-103). The domain
// service imports no provider, so it is spelled here.
const sourceDatabento = "databento"

// profileOf is the profile of a series: its entry in profiles, or, for an h1 or
// d1 series of source databento whose instrument is a futures contract, the
// profile every such contract shares (ADR-103), with the currency of its root.
// The two differ only in their availability policy. Contracts have no entries of
// their own: a market adds one every quarter.
func profileOf(id seriesID) (seriesProfile, bool) {
	if p, ok := profiles[id]; ok {
		return p, true
	}
	if id.source != sourceDatabento {
		return seriesProfile{}, false
	}
	var policy string
	switch canonical.Interval(id.interval) {
	case canonical.H1:
		policy = canonical.PolicyScheduledCloseV1
	case canonical.D1:
		policy = canonical.PolicyCMESessionCloseV1
	default:
		return seriesProfile{}, false
	}
	c, err := marketdata.ParseFuturesContract(id.instrument)
	if err != nil {
		return seriesProfile{}, false
	}
	return seriesProfile{currency: c.Root.Currency.String(), adjustment: canonical.AdjustmentUnadjusted,
		evidence: canonical.EvidenceDocumented, policy: policy,
		calendar: canonical.CalendarCMEEquityIndexV1, volumeUnit: canonical.VolumeContracts}, true
}

// tradeCalendar is the calendar of a series' profile. A series with no profile
// is ErrUnsupportedSeries: there is no default calendar.
func tradeCalendar(source, instrument, interval string) (string, error) {
	p, ok := profileOf(seriesID{source, instrument, interval})
	if !ok {
		return "", fmt.Errorf("%w: %s %s %s", ErrUnsupportedSeries, source, instrument, interval)
	}
	return p.calendar, nil
}

// seriesID names a series BuildSeries supports.
type seriesID struct{ source, instrument, interval string }

// usFunds are the US funds, besides SPY, whose daily series are supported from
// Stooq and Alpaca (#875) and composed from the two (#878). SPY is listed apart:
// its composition has a stricter rule (ADR-100).
var usFunds = []string{
	"EFA", "GLD", "IWM", "PSQ", "QQQ", "SH", "SHY", "TLT",
	"XLB", "XLE", "XLF", "XLI", "XLK", "XLP", "XLU", "XLV", "XLY",
}

// usStocks are the US common stocks supported from Stooq and Alpaca and composed
// from the two (#892).
var usStocks = []string{"NVDA"}

// profiles lists the supported series (ADR-095). Stooq's daily history is
// dividend-adjusted, as observed by comparison with unadjusted-for-dividends
// prices of SPY and QQQ (ADR-073, #728, #740); the other funds of usFunds have
// not been measured and are recorded as unverified (ADR-095, amendment of
// #875). That includes the inverse ETFs SH and PSQ (#884): their adjustment, of
// dividends and of splits, has not been checked. A fund's composed series carries
// its Stooq history, so it records the same evidence as that history. Alpaca's is requested from its consolidated (SIP) feed with
// adjustment=split,dividend, which Alpaca documents as split and dividend
// adjusted (ADR-098, #793).
var profiles = seriesProfiles()

func seriesProfiles() map[seriesID]seriesProfile {
	m := map[seriesID]seriesProfile{
		{"stooq", "SPY", "d1"}:  stooqTotalReturn,
		{"alpaca", "SPY", "d1"}: alpacaSIPTotalReturn,
		// Stooq's history before the cutover, rebased onto Alpaca's SIP bars
		// (ADR-100): the adjustment is established by comparing the two over their
		// overlap.
		{SourceComposite, "SPY", "d1"}: compositeTotalReturn,
	}
	for _, symbol := range usFunds {
		stooq, composite := stooqUnverified, compositeUnverified
		if symbol == "QQQ" { // compared, as SPY was
			stooq, composite = stooqTotalReturn, compositeTotalReturn
		}
		m[seriesID{SourceComposite, symbol, "d1"}] = composite
		m[seriesID{"stooq", symbol, "d1"}] = stooq
		m[seriesID{"alpaca", symbol, "d1"}] = alpacaSIPTotalReturn
	}
	for _, symbol := range usStocks {
		m[seriesID{SourceComposite, symbol, "d1"}] = compositeUnverified
		m[seriesID{"stooq", symbol, "d1"}] = stooqUnverified
		m[seriesID{"alpaca", symbol, "d1"}] = alpacaSIPTotalReturn
	}
	return m
}

var (
	stooqTotalReturn = seriesProfile{currency: "USD", adjustment: canonical.AdjustmentTotalReturn,
		evidence: canonical.EvidenceObserved, policy: canonical.PolicyUSEquityCloseV2,
		calendar: canonical.CalendarUSEquityV3, volumeUnit: canonical.VolumeShares}
	stooqUnverified = seriesProfile{currency: "USD", adjustment: canonical.AdjustmentTotalReturn,
		evidence: canonical.EvidenceUnverified, policy: canonical.PolicyUSEquityCloseV2,
		calendar: canonical.CalendarUSEquityV3, volumeUnit: canonical.VolumeShares}
	// Alpaca's SIP feed has an overnight session since 2026-12-06, so its bar is
	// taken as final at 04:15 New York the next day (canonical.PolicyUSEquityOvernightV1).
	alpacaSIPTotalReturn = seriesProfile{currency: "USD", adjustment: canonical.AdjustmentTotalReturn,
		evidence: canonical.EvidenceDocumented, feed: "sip", policy: canonical.PolicyUSEquityOvernightV1,
		calendar: canonical.CalendarUSEquityV3, volumeUnit: canonical.VolumeShares}
	// A composed series takes the later of its inputs' availability, Alpaca's, for
	// every bar: late is safe, early is not (ADR-100).
	compositeTotalReturn = seriesProfile{currency: "USD", adjustment: canonical.AdjustmentTotalReturn,
		evidence: canonical.EvidenceObserved, policy: canonical.PolicyUSEquityOvernightV1,
		calendar: canonical.CalendarUSEquityV3, volumeUnit: canonical.VolumeShares}
	compositeUnverified = seriesProfile{currency: "USD", adjustment: canonical.AdjustmentTotalReturn,
		evidence: canonical.EvidenceUnverified, policy: canonical.PolicyUSEquityOvernightV1,
		calendar: canonical.CalendarUSEquityV3, volumeUnit: canonical.VolumeShares}
)

// SupportsSeries reports whether Trader has the market rules of a series: one
// BuildSeries builds, or a databento d1 series, which BuildDaily derives.
func SupportsSeries(source, instrument, interval string) bool {
	_, ok := profileOf(seriesID{source, instrument, interval})
	return ok
}

// SupportedInstruments lists, in order, the instruments of the source whose
// series at interval Trader has the market rules of and that are listed one
// by one. Futures contracts (source databento) are not: they are known by their
// symbol (SupportsSeries), so that source lists none.
func SupportedInstruments(source, interval string) []string {
	var out []string
	for id := range profiles {
		if id.source == source && id.interval == interval {
			out = append(out, id.instrument)
		}
	}
	slices.Sort(out)
	return out
}

// Snapshot is the whole history of one series from one input, as BuildSeries
// takes it.
type Snapshot struct {
	// Data is the exact input bytes. It is archived unchanged and its hash
	// identifies the series.
	Data []byte
	// AsOf is the date the bytes were obtained, YYYY-MM-DD. It is required the
	// first time the bytes are built; afterwards the recorded date stands and AsOf
	// may be empty.
	AsOf string
	// File is the input's file name; Member and ArchiveSHA256 describe the ZIP the
	// bytes were a member of, empty otherwise.
	File, Member, ArchiveSHA256 string
	// URL and RetrievedAt say where and when the bytes were downloaded; they are
	// empty for a file the operator supplied. Like AsOf, they are recorded the
	// first time the bytes are archived.
	// Feed is the provider's data feed that Data declares, for a source that has
	// more than one ("sip" for alpaca); it must be the series' feed. Empty for
	// stooq.
	Feed        string
	URL         string
	RetrievedAt time.Time
	// Partitions are the provider's reading of Data: one per month, in month
	// order.
	Partitions []marketdata.SourcePartition
	// Strict publishes only a snapshot with no bad records that can be compared
	// with every month on disk, keeps every bar the series on disk has, and leaves
	// no session missing that the series on disk does not already lack (a new
	// gap); any other is archived and ErrNotPublished, and the series on disk
	// stays as it was. AllowIncomplete relaxes the first and the last of these.
	Strict bool
	// AllowIncomplete, valid only with Strict, also publishes a snapshot with bad
	// records or new gaps: what is good is published, and the bad records and the
	// missing bars stay as they are, for a read to report. A snapshot that lacks
	// bars the series on disk has (Changes.Removed), or that cannot be compared
	// with every month on disk (Changes.Unreadable), is still ErrNotPublished.
	AllowIncomplete bool
	// Composition is the identity of a composed series (Compose, ParseComposite),
	// recorded in every file; it is required for such a series and must be zero
	// for any other.
	Composition Composition
	// Rebuild rebuilds the published series from the archived input it was
	// built from, under the builder, calendar and policies in force: the way to
	// republish a series after an upgrade has made its months unreadable, which a
	// Strict build refuses to compare with. Data must be an archived snapshot
	// (ArchivedSnapshot), every month of the series on disk must record that
	// same snapshot (canonical.Series.RecordedSnapshots), and the rebuilt series
	// must have no bad record and keep every bar of the months that can still be
	// read; otherwise it is ErrNotPublished and the series stays as it was. It is
	// published as a new version, keeping the previous one. Not with Strict.
	Rebuild bool
}

// Changes compares a snapshot's bars with the bars on disk it replaces, by the
// session each bar opens.
type Changes struct {
	// Changed counts sessions in both whose prices or volume differ: a
	// re-adjustment rewrites past bars.
	Changed int
	// Added counts sessions only the snapshot has, and Removed those only the
	// disk has.
	Added, Removed int
	// Unreadable counts months on disk that could not be read and so were not
	// compared.
	Unreadable int
	// NewGaps counts the sessions missing between the snapshot's first and last
	// bar that the series on disk did not lack: a missing session after its last
	// bar or before its first, or one it has a bar for. With nothing on disk,
	// every missing session is new.
	NewGaps int
	// KeptGaps counts the sessions missing between the snapshot's bars that the
	// series on disk already lacked between its own bars (SPY's 2011-02-17 in the
	// Stooq history, #791). A refresh keeps such a gap as it found it; how reads
	// report it is the known-hole list's to say, not the refresh's.
	KeptGaps int
}

// String is the comparison as one line: "bars changed C, added A, removed R",
// then the unreadable months and the new and kept missing sessions when there
// are any.
func (c Changes) String() string {
	out := fmt.Sprintf("bars changed %d, added %d, removed %d", c.Changed, c.Added, c.Removed)
	if c.Unreadable > 0 {
		out += fmt.Sprintf(", months not compared (unreadable) %d", c.Unreadable)
	}
	if c.NewGaps > 0 {
		out += fmt.Sprintf(", new missing sessions %d", c.NewGaps)
	}
	if c.KeptGaps > 0 {
		out += fmt.Sprintf(", missing sessions kept %d", c.KeptGaps)
	}
	return out
}

// SeriesBuild is what one BuildSeries came to.
type SeriesBuild struct {
	// Fingerprint and AsOf identify the snapshot, as recorded in every file.
	Fingerprint, AsOf string
	// SnapshotPath is the archived input, relative to the data root.
	SnapshotPath string
	// Previous is the snapshot the series on disk came from, empty when there was
	// none. If an interrupted build left months of more than one, it is the
	// latest month's.
	Previous string
	// Changes compares the snapshot's bars with those on disk before the build.
	Changes Changes
	// LastBar is when the snapshot's latest bar opens; zero when it has none.
	LastBar time.Time
	// Months are the partitions of the version current after the build, in
	// order, with what each came to against the version before. Empty when
	// nothing was published.
	Months []Result
	// Version is the series' version after the build and PreviousVersion the one
	// before (canonical.PublishVersion); empty for none. They are equal when the
	// snapshot was already the current version, and empty when nothing was
	// published.
	Version, PreviousVersion string
}

// BuildSeries converts one snapshot of a trade-price series to
// canonical-trade-v1 files, all months at once (ADR-095): a series is one
// snapshot, so there is no building of a single month or range.
//
// Each row becomes a bar or a bad record kept in its month's file with its reason
// and raw row. A bar of a daily series opens and is available as its session does
// under the calendar of the series' profile (canonical.TradeSession); an hourly
// bar of a futures contract opens on an hour the calendar expects of the contract
// and is available when the hour ends (ADR-103). The reasons are: incomplete,
// non-session (no bar is expected then: a weekend, a listed closure, the daily
// break or after the contract's last trade), invalid (unrepresentable, quoted
// prices where there should be none, or a bar that fails marketdata.Bar.Validate),
// duplicate or out of order, judged over the whole history. A row is out of order
// when it is earlier than the row before it or than the last bar kept, so the
// bars are ascending; rows are never re-sorted, and a row far ahead of its place
// makes the earlier ones after it out of order. A time outside the
// calendar, or a calendar Trader does not know (canonical.ErrUnknownCalendar),
// fails the build. The files record the profile's calendar and volume unit.
//
// Everything is converted and checked before anything is written. Then the bytes
// are archived with their record (never overwritten), and the months are
// published as a new version of the series (canonical.PublishVersion): written
// whole beside the version readers use, then switched in by one atomic rename of
// the series' pointer, so a reader sees the old version or the new one, never a
// mix, and a failure or an exit part way leaves the old one current. When every
// month is already the current version's, from the same build, nothing is
// written. A snapshot that lacks a month the series has is refused
// (ErrSnapshotConflict) and nothing is written. Before publishing, the bars are
// compared with the current version's (SeriesBuild.Changes), and a Strict build
// stops there when the snapshot is not one to publish. builtAt is provenance and
// names the version.
func BuildSeries(ctx context.Context, s Snapshot, builtAt time.Time) (SeriesBuild, error) {
	if err := ctx.Err(); err != nil {
		return SeriesBuild{}, err
	}
	id, profile, err := checkSnapshot(s)
	if err != nil {
		return SeriesBuild{}, err
	}
	fingerprint := canonical.Fingerprint(s.Data)
	asOf, archived, err := canonical.SnapshotDate(id.source, id.instrument, s.Data)
	if err != nil {
		return SeriesBuild{}, err
	}
	if !archived {
		if s.Rebuild {
			return SeriesBuild{Fingerprint: fingerprint}, fmt.Errorf("%w: %s is not an archived snapshot; a rebuild takes only the input a series was built from", ErrNotPublished, fingerprint)
		}
		asOf = s.AsOf
	}
	files, last, err := convertSeries(ctx, id, profile, s.Partitions)
	if err != nil {
		return SeriesBuild{}, err
	}
	day, err := time.Parse(time.DateOnly, asOf)
	if err != nil {
		return SeriesBuild{}, fmt.Errorf("%w: %q: declare the date the input was obtained, as YYYY-MM-DD", ErrSnapshotDate, asOf)
	}
	if day.Before(last) {
		return SeriesBuild{}, fmt.Errorf("%w: %s is before the last row, dated %s", ErrSnapshotDate, asOf, last.Format(time.DateOnly))
	}
	meta := canonical.TradeMeta{
		PriceBasis: canonical.PriceBasisTrade, Currency: profile.currency, VolumeUnit: profile.volumeUnit,
		Adjustment: profile.adjustment, AdjustmentEvidence: profile.evidence,
		SnapshotFingerprint: fingerprint, SnapshotAsOf: asOf, Calendar: profile.calendar, Feed: profile.feed,
		Composition: s.Composition,
	}
	for i := range files {
		trade := meta
		files[i].Meta.Trade, files[i].Meta.BuiltAt = &trade, builtAt.UTC()
		if err := files[i].Validate(); err != nil {
			return SeriesBuild{}, err
		}
	}
	// The series is resolved once: compared, and replaced only if it is still the
	// current version when the new one is switched in.
	from, err := canonical.Current(id.source, id.instrument, canonical.Interval(id.interval))
	if err != nil {
		return SeriesBuild{}, err
	}
	previous, changes, err := compareOnDisk(ctx, profile.calendar, id.instrument, canonical.Interval(id.interval), from, files)
	if err != nil {
		return SeriesBuild{}, err
	}
	if s.Rebuild {
		if err := rebuildRefusal(from, fingerprint, files, changes); err != nil {
			return SeriesBuild{Fingerprint: fingerprint, AsOf: asOf, Previous: previous, Changes: changes, LastBar: lastBar(files)}, err
		}
	}

	rec := canonical.SnapshotRecord{AsOf: asOf, File: s.File, Member: s.Member, ArchiveSHA256: s.ArchiveSHA256, URL: s.URL}
	if !s.RetrievedAt.IsZero() {
		rec.RetrievedAt = s.RetrievedAt.UTC().Format(time.RFC3339Nano)
	}
	rec, path, err := canonical.ArchiveSnapshot(ctx, id.source, id.instrument, s.Data, rec)
	if err != nil {
		return SeriesBuild{}, err
	}
	if rec.AsOf != asOf {
		return SeriesBuild{}, fmt.Errorf("%w: another build recorded %s for these bytes; run the build again", ErrSnapshotDate, rec.AsOf)
	}
	out := SeriesBuild{Fingerprint: fingerprint, AsOf: asOf, SnapshotPath: path, Previous: previous, Changes: changes, LastBar: lastBar(files)}
	if s.Strict {
		bad := 0
		for _, f := range files {
			bad += len(f.Bad)
		}
		switch {
		case bad > 0 && !s.AllowIncomplete:
			return out, fmt.Errorf("%w: it has %d bad records", ErrNotPublished, bad)
		case changes.Unreadable > 0:
			return out, fmt.Errorf("%w: %d months on disk could not be read, so it cannot be shown to keep their bars", ErrNotPublished, changes.Unreadable)
		case changes.Removed > 0:
			return out, fmt.Errorf("%w: it lacks %d bars the series on disk has", ErrNotPublished, changes.Removed)
		case changes.NewGaps > 0 && !s.AllowIncomplete:
			return out, fmt.Errorf("%w: it leaves %d sessions missing that the series on disk does not lack", ErrNotPublished, changes.NewGaps)
		}
	}
	pub, err := canonical.PublishVersion(ctx, from, files, fingerprint, builtAt)
	if err != nil {
		return out, err
	}
	out.Version, out.PreviousVersion = pub.Version, pub.Previous
	for i, f := range files {
		out.Months = append(out.Months, Result{
			Source: id.source, Instrument: id.instrument, Interval: id.interval, Year: f.Key.Year, Month: f.Key.Month,
			Path: pub.Paths[i], Action: Action(pub.Outcomes[i]), Good: len(f.Bars), Bad: len(f.Bad),
		})
	}
	return out, nil
}

// checkSnapshot holds the shape rules of a Snapshot and finds its profile.
func checkSnapshot(s Snapshot) (seriesID, seriesProfile, error) {
	var none seriesID
	if len(s.Data) == 0 || len(s.Partitions) == 0 {
		return none, seriesProfile{}, fmt.Errorf("%w: a snapshot needs its bytes and its partitions", ErrInvalidRequest)
	}
	if s.Rebuild && s.Strict {
		return none, seriesProfile{}, fmt.Errorf("%w: a rebuild has its own checks; it is not also Strict", ErrInvalidRequest)
	}
	if s.AllowIncomplete && !s.Strict {
		return none, seriesProfile{}, fmt.Errorf("%w: AllowIncomplete applies only to a Strict build", ErrInvalidRequest)
	}
	first := s.Partitions[0]
	id := seriesID{first.Source, first.Instrument, first.Interval}
	profile, ok := profileOf(id)
	if !ok {
		return none, seriesProfile{}, fmt.Errorf("%w: %s %s %s", ErrUnsupportedSeries, id.source, id.instrument, id.interval)
	}
	if id.source == sourceDatabento && id.interval == string(canonical.D1) {
		return none, seriesProfile{}, fmt.Errorf("%w: %s %s %s is derived from the h1 series: only BuildDaily builds it",
			ErrUnsupportedSeries, id.source, id.instrument, id.interval)
	}
	if Composes(id.source, id.instrument, id.interval) == s.Composition.IsZero() {
		return none, seriesProfile{}, fmt.Errorf("%w: %s %s %s: a composed series, and only one, records its composition", ErrUnsupportedSeries,
			id.source, id.instrument, id.interval)
	}
	if s.Feed != profile.feed {
		return none, seriesProfile{}, fmt.Errorf("%w: %s %s %s is feed %q, the snapshot declares %q", ErrUnsupportedSeries,
			id.source, id.instrument, id.interval, profile.feed, s.Feed)
	}
	var prev time.Time
	for _, p := range s.Partitions {
		if err := p.Validate(); err != nil {
			return none, seriesProfile{}, err
		}
		if (seriesID{p.Source, p.Instrument, p.Interval}) != id {
			return none, seriesProfile{}, fmt.Errorf("%w: partitions of more than one series", marketdata.ErrInvalidSource)
		}
		month := time.Date(p.Year, p.Month, 1, 0, 0, 0, 0, time.UTC)
		if !month.After(prev) {
			return none, seriesProfile{}, fmt.Errorf("%w: partitions must be one per month, in month order", marketdata.ErrInvalidSource)
		}
		prev = month
	}
	return id, profile, nil
}

// convertSeries classifies every row, in raw-file order across the months, and
// returns one file per partition (without TradeMeta and build time) and the
// latest date of any row, at UTC midnight. A row of a daily series is a date; a
// row of a futures series (the CME calendar) is an hour.
func convertSeries(ctx context.Context, id seriesID, profile seriesProfile, partitions []marketdata.SourcePartition) ([]canonical.File, time.Time, error) {
	type placed struct {
		row   marketdata.SourceRow
		month int // index into files
	}
	files := make([]canonical.File, len(partitions))
	var rows []placed
	for i, p := range partitions {
		files[i] = canonical.File{
			Key: canonical.Key{Source: id.source, Symbol: id.instrument, Interval: canonical.Interval(id.interval), Year: p.Year, Month: p.Month},
			Meta: canonical.Meta{RawFingerprint: p.Fingerprint, BuilderVersion: TradeBuilderVersion,
				ValidatorVersion: TradeValidatorVersion, AvailabilityPolicy: profile.policy},
		}
		for _, r := range p.Rows {
			rows = append(rows, placed{r, i})
		}
	}
	slices.SortStableFunc(rows, func(a, b placed) int { return a.row.Row - b.row.Row })

	// The step a row's time must be a whole number of, and the classification.
	step, unit, classify := 24*time.Hour, "day", classifyTrade
	if profile.calendar == canonical.CalendarCMEEquityIndexV1 {
		step, unit, classify = time.Hour, "hour", classifyFutures
	}

	// prev is the time of the row before, and lastGood that of the last bar kept.
	var prev, lastGood, last time.Time
	seen := make(map[int64]bool, len(rows))
	for n, r := range rows {
		if err := ctx.Err(); err != nil {
			return nil, time.Time{}, err
		}
		if n > 0 && r.row.Row == rows[n-1].row.Row {
			return nil, time.Time{}, fmt.Errorf("%w: raw row %d appears twice", marketdata.ErrInvalidSource, r.row.Row)
		}
		f := &files[r.month]
		date := r.row.Bar.Time.UTC()
		if date.Year() != f.Key.Year || date.Month() != f.Key.Month || !date.Equal(date.Truncate(step)) {
			return nil, time.Time{}, fmt.Errorf("%w: row %d is dated %s, not a %s of %04d-%02d", marketdata.ErrInvalidSource,
				r.row.Row, date.Format(time.RFC3339), unit, f.Key.Year, int(f.Key.Month))
		}
		bar, reason, err := classify(id.instrument, profile, r.row, date)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("row %d: %w", r.row.Row, err)
		}
		if reason == "" {
			switch {
			case seen[date.Unix()]:
				reason = canonical.ReasonDuplicate
			case date.Before(prev) || date.Before(lastGood):
				reason = canonical.ReasonOutOfOrder
			}
		}
		prev = date
		if date.After(last) {
			last = date
		}
		if reason != "" {
			f.Bad = append(f.Bad, canonical.BadRecord{Time: date, Reason: reason, RawRow: r.row.Row})
			continue
		}
		seen[date.Unix()] = true
		lastGood = date
		f.Bars = append(f.Bars, bar)
	}
	// The as-of date is compared with the last row's date, not its hour.
	return files, last.Truncate(24 * time.Hour), nil
}

// classifyTrade decides one row on its own merits: a finished bar and no reason,
// or the first reason that applies (incomplete, non-session, invalid). A date the
// calendar does not cover is an error.
func classifyTrade(symbol string, profile seriesProfile, r marketdata.SourceRow, date time.Time) (marketdata.Bar, canonical.Reason, error) {
	session, err := canonical.TradeSession(profile.calendar, date.Year(), date.Month(), date.Day())
	switch {
	case errors.Is(err, canonical.ErrNonSession):
		if !r.Complete {
			return marketdata.Bar{}, canonical.ReasonIncomplete, nil
		}
		return marketdata.Bar{}, canonical.ReasonNonSession, nil
	case err != nil:
		return marketdata.Bar{}, "", err
	case !r.Complete:
		return marketdata.Bar{}, canonical.ReasonIncomplete, nil
	}
	available, err := canonical.TradeAvailable(profile.policy, session)
	if err != nil {
		return marketdata.Bar{}, "", err
	}
	bar, reason := finishBar(symbol, r, session.Open, available)
	return bar, reason, nil
}

// classifyFutures is classifyTrade for one hourly row of a futures contract,
// which opens at open. An hour the calendar does not cover is an error.
func classifyFutures(symbol string, profile seriesProfile, r marketdata.SourceRow, open time.Time) (marketdata.Bar, canonical.Reason, error) {
	c, err := marketdata.ParseFuturesContract(symbol)
	if err != nil {
		return marketdata.Bar{}, "", err
	}
	expected, err := canonical.CMEEquityIndexExpected(canonical.CMEContract{Year: c.Year, Month: c.Month}, open)
	switch {
	case err != nil:
		return marketdata.Bar{}, "", err
	case !r.Complete:
		return marketdata.Bar{}, canonical.ReasonIncomplete, nil
	case !expected:
		return marketdata.Bar{}, canonical.ReasonNonSession, nil
	}
	available, err := canonical.AvailableAt(canonical.H1, open)
	if err != nil {
		return marketdata.Bar{}, "", err
	}
	bar, reason := finishBar(symbol, r, open, available)
	return bar, reason, nil
}

// finishBar makes the row the bar opening at open and available at available, or
// says it is invalid.
func finishBar(symbol string, r marketdata.SourceRow, open, available time.Time) (marketdata.Bar, canonical.Reason) {
	b := r.Bar
	b.Instrument, b.Time, b.AvailableAt = symbol, open, available
	if r.Unrepresentable || !b.Bid.IsZero() || !b.Ask.IsZero() || !b.Mid.IsZero() || b.Trade.IsZero() || b.Validate() != nil {
		return marketdata.Bar{}, canonical.ReasonInvalid
	}
	return b, ""
}

// compareOnDisk refuses a snapshot that leaves out a month the series has (the
// new version would silently drop it), and compares the
// snapshot's bars, and the sessions missing between them, with those on disk.
// previous is the snapshot of the latest month on disk that could be read.
func compareOnDisk(ctx context.Context, calendar, instrument string, interval canonical.Interval, from canonical.Series, files []canonical.File) (previous string, c Changes, err error) {
	existing, err := from.Months()
	if err != nil {
		return "", Changes{}, err
	}
	have := make(map[canonical.Key]bool, len(files))
	for _, f := range files {
		have[f.Key] = true
	}
	for _, k := range existing {
		if !have[k] {
			return "", Changes{}, fmt.Errorf("%w: it has no rows for %04d-%02d, which has a canonical file", ErrSnapshotConflict, k.Year, int(k.Month))
		}
	}
	old := map[int64]marketdata.Bar{}
	for _, k := range existing {
		f, err := from.Read(ctx, k)
		if err := ctx.Err(); err != nil {
			return "", Changes{}, err
		}
		if err != nil {
			c.Unreadable++
			continue
		}
		if f.Meta.Trade != nil {
			previous = f.Meta.Trade.SnapshotFingerprint
		}
		for _, b := range f.Bars {
			old[b.Time.Unix()] = b
		}
	}
	oldGaps, err := canonical.TradeGapsWith(calendar, instrument, interval, sortedBars(old), nil)
	if err != nil {
		return "", Changes{}, err
	}
	var bars []marketdata.Bar
	for _, f := range files {
		for _, b := range f.Bars {
			bars = append(bars, b)
			prev, ok := old[b.Time.Unix()]
			switch {
			case !ok:
				c.Added++
			case prev.Trade != b.Trade || prev.Volume != b.Volume:
				c.Changed++
			}
			delete(old, b.Time.Unix())
		}
	}
	c.Removed = len(old)
	gaps, err := canonical.TradeGapsWith(calendar, instrument, interval, bars, nil)
	if err != nil {
		return "", Changes{}, err
	}
	for _, g := range gaps {
		// Gaps are maximal runs of missing sessions, so one that lies within a
		// gap of the series on disk lacks only sessions that series lacked.
		kept := slices.ContainsFunc(oldGaps, func(o canonical.Gap) bool {
			return !g.Start.Before(o.Start) && !g.End.After(o.End)
		})
		if kept {
			c.KeptGaps += g.Bars
		} else {
			c.NewGaps += g.Bars
		}
	}
	return previous, c, nil
}

// sortedBars returns the bars of m in time order.
func sortedBars(m map[int64]marketdata.Bar) []marketdata.Bar {
	bars := slices.Collect(maps.Values(m))
	slices.SortFunc(bars, func(a, b marketdata.Bar) int { return a.Time.Compare(b.Time) })
	return bars
}

// lastBar is when the latest bar of files opens, zero when there is none.
func lastBar(files []canonical.File) time.Time {
	var last time.Time
	for _, f := range files {
		if n := len(f.Bars); n > 0 && f.Bars[n-1].Time.After(last) {
			last = f.Bars[n-1].Time
		}
	}
	return last
}

// rebuildRefusal is ErrNotPublished, with the reason, when a Rebuild of archived
// bytes must not publish files: the series on disk is not one
// built from them (or there is none), or the rebuilt months have a bad record or
// lack a bar of a month on disk that can still be read. nil means publish.
func rebuildRefusal(from canonical.Series, fingerprint string, files []canonical.File, c Changes) error {
	recorded, err := from.RecordedSnapshots()
	if err != nil {
		return fmt.Errorf("%w: the series on disk does not say what it was built from: %s", ErrNotPublished, firstLine(err))
	}
	switch {
	case len(recorded) == 0:
		return fmt.Errorf("%w: there is no published series to rebuild; build it", ErrNotPublished)
	case len(recorded) > 1 || recorded[0] != fingerprint:
		return fmt.Errorf("%w: the series on disk was built from %s, not %s", ErrNotPublished, strings.Join(recorded, " and "), fingerprint)
	}
	bad := 0
	for _, f := range files {
		bad += len(f.Bad)
	}
	switch {
	case bad > 0:
		return fmt.Errorf("%w: it has %d bad records", ErrNotPublished, bad)
	case c.Removed > 0:
		return fmt.Errorf("%w: it lacks %d bars the series on disk has", ErrNotPublished, c.Removed)
	}
	return nil
}

// ArchivedSnapshot returns the bytes of the archived snapshot fingerprint
// ("sha256:<hex>") of a source's instrument, verified against the fingerprint,
// and where they are, relative to the data root: the pinned input of a Rebuild.
func ArchivedSnapshot(source, instrument, fingerprint string) ([]byte, string, error) {
	if !strings.HasPrefix(fingerprint, "sha256:") {
		fingerprint = "sha256:" + fingerprint
	}
	data, _, path, err := canonical.ReadSnapshot(source, instrument, fingerprint)
	return data, path, err
}
