package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// ErrIncomplete reports that a range cannot be loaded as asked: a month is stale,
// or missing or bad and not allowed, or bars are missing inside the range that the
// market calendar does not explain and the request does not allow. The error is
// an *IncompleteError, which carries the offending months or gaps; the LoadResult
// returned with it still has every month's status, so a caller can show the whole
// picture.
var ErrIncomplete = errors.New("service: series not loadable")

// ErrInvalidRequest reports a LoadRequest that cannot be run.
var ErrInvalidRequest = errors.New("service: invalid request")

// ErrMixedSeries reports months of one range that are not one series: they differ
// in schema or in what a trade file says about its data (snapshot, currency,
// adjustment, calendar and the rest). No request option allows it (ADR-095);
// rebuild the series from one snapshot.
var ErrMixedSeries = errors.New("service: the months are not one series")

// DataInfo is what the files of a trade-price series say about their data
// (ADR-095). Every month of a loaded series shares it.
type DataInfo struct {
	AvailabilityPolicy string
	Calendar           string
	// PriceBasis is "trade": the bars have no bid, ask or midpoint.
	PriceBasis string
	Currency   string
	VolumeUnit string
	// Adjustment says how past prices were rewritten for corporate actions, and
	// AdjustmentEvidence how that is known ("observed", "documented" or
	// "unverified").
	Adjustment         string
	AdjustmentEvidence string
	// SnapshotFingerprint and SnapshotAsOf identify the one input the series was
	// built from and the date it was obtained.
	SnapshotFingerprint string
	SnapshotAsOf        string
	// Feed is the provider's data feed, such as "sip", for a source that has more
	// than one; empty otherwise.
	Feed string
	// Version is the published version of the series that was read (ADR-098);
	// empty for a series read where it was before versions.
	Version string
	// Composition is a composed series' identity (ADR-100); zero for a series
	// from one provider.
	Composition Composition
	// DerivedFrom is the published series a derived series was computed from (CME
	// daily bars, ADR-103); zero for any other.
	DerivedFrom Derivation
}

// Derivation names the published series a derived series was computed from.
type Derivation = canonical.Derivation

// MonthState is what one month's canonical file came to.
type MonthState string

// The month states (ADR-090).
const (
	// Loaded: a valid file from the build in force with no bad records.
	Loaded MonthState = "loaded"
	// Bad: the file has bad records (bad_count > 0). Its good bars are not
	// complete data, so the month is refused unless the caller allows known-bad
	// months.
	Bad MonthState = "bad"
	// Missing: there is no canonical file for the month. Refused unless the
	// caller allows a gap.
	Missing MonthState = "missing"
	// Stale: the file is not from the build in force (another availability policy,
	// builder or validator version), was derived from a version of another series
	// that is no longer the published one, or is not readable as a canonical file.
	// It is reported and never used: rebuild it.
	Stale MonthState = "stale"
)

// LoadRequest asks for one instrument's bars at one interval whose opening time is
// in [From, To), from the canonical files.
type LoadRequest struct {
	Source, Instrument, Interval string
	// From and To bound the range by opening time, UTC; To is exclusive.
	From, To time.Time
	// AllowBad accepts months that have bad records: their good bars are returned
	// and the month is still reported as Bad. AllowMissing accepts months with no
	// file: the series has a gap there. AllowMissing also accepts interior gaps
	// the calendar does not explain, whether a missing month or bars missing from
	// a month that loaded. Stale months are never accepted.
	AllowBad, AllowMissing bool
	// SkipStale lets a load carry on past a Stale month: its bars are never used (a
	// stale file is not from the build in force) but it no longer fails the load; it
	// is still reported as Stale in the months and its bars are a gap in the series.
	// For a reader that must serve what it can and say what it could not.
	SkipStale bool
	// AsRecorded keeps every observation of a quote series. The default, false, is
	// the regular session: a bar that opens in the weekly close, Friday 17:00
	// (inclusive) to Sunday 17:00 (exclusive) New York (canonical.ClosureAt), is
	// left out of the series. It is a diagnostic selection, and changes no file.
	// It does nothing to a trade-price series, whose build already refuses a bar
	// outside a session. Holiday hours are not excluded.
	AsRecorded bool
}

// MonthStatus is what one UTC month of the range came to.
type MonthStatus struct {
	// Instrument is the contract of the month in a continuous read
	// (LoadContinuous); empty otherwise.
	Instrument string `json:",omitempty"`
	Year       int
	Month      time.Month
	State      MonthState
	// Path is the canonical file's path relative to the data root.
	Path string
	// Good and Bad count the bars and the kept bad records of a file that was read.
	Good, Bad int
	// Reason says why a month is stale or bad.
	Reason string
	// Unreadable is true for a Stale month whose file cannot be read as canonical:
	// it fails validity, not only the build in force.
	Unreadable bool
	// BadReasons counts the file's bad records by reason (incomplete, duplicate,
	// non-session and the rest); nil when it has none.
	BadReasons map[string]int
	// Digest identifies the bytes of the file that was read; empty when none could
	// be. A Verification with the same Digest checked the same file.
	Digest string
}

// GapKind says whether the market calendar explains a gap in a series. It is
// marketdata.GapKind.
type GapKind = marketdata.GapKind

// The gap kinds. A weekend gap is neither: every week has one, so it is not
// reported.
const (
	// KnownClosure: the gap lies inside a year-end holiday window. Reported,
	// never an error.
	KnownClosure = marketdata.GapKnownClosure
	// KnownHole: the provider does not have these bars and never will; the run is
	// on the reviewed list of known provider holes. Reported, never an error.
	KnownHole = marketdata.GapKnownHole
	// Unexplained: bars are missing that neither the calendar nor the list of known
	// provider holes explains. An error unless the request allows missing data.
	Unexplained = marketdata.GapUnexplained
)

// Gap is a run of missing bars between two bars of a series. A load judges a series
// only between its first and last bar: a last bar that is absent may be a candle
// still forming, which a download never stores (ADR-090). A caller that joins two
// loads judges what lies between them with UnexplainedBetween. It is marketdata.Gap;
// in LoadResult.Gaps its Instrument is not set.
type Gap = marketdata.Gap

// PartitionInput identifies one canonical month of quote data that a load read,
// from the month's own metadata: the raw bytes it was built from and the rules it
// was built under, which together decide its rows. It is not a digest of the
// canonical file.
type PartitionInput struct {
	Year  int        `json:"year"`
	Month time.Month `json:"month"`
	// RawFingerprint identifies the bytes of the month's raw partition.
	RawFingerprint     string `json:"raw_fingerprint"`
	BuilderVersion     string `json:"builder_version"`
	ValidatorVersion   string `json:"validator_version"`
	AvailabilityPolicy string `json:"availability_policy"`
}

// LoadResult is the loaded series, the status of every month the range touches, in
// order, and the interior gaps of the series: holiday closures and unexplained
// ones, never the weekly close. When Load fails with ErrIncomplete the Series is
// empty and Months is still complete; Gaps is complete when the months were
// loadable and the gaps are what failed it.
//
// Series.Gaps is the part of that picture that is a missing observation (a known
// hole, or an unexplained gap that was allowed), and also the known holes before the
// first and after the last bar, which the load does not judge; closures are not in it.
type LoadResult struct {
	Series marketdata.Series
	Months []MonthStatus
	Gaps   []Gap
	// Data describes a trade-price series, from its files; nil for quote data and
	// when no file was read. It is set on a failure after the files agreed.
	Data *DataInfo
	// FirstBar and LastBar are when the first and the last bar selected in [From, To)
	// open, zero when none was: bars in Excluded do not count, so a range can have
	// been observed (ObservedEnds) and have neither. They are bars of the months
	// that could be used (Loaded, and Bad when allowed), and are set on an
	// ErrIncomplete failure too, when those bars are not returned.
	FirstBar, LastBar time.Time
	// Excluded is when each bar read in [From, To) that the regular-session
	// selection left out opens, in order; empty when LoadRequest.AsRecorded and
	// for a trade-price series. Like FirstBar it covers the months that could be
	// used, and is set on an ErrIncomplete failure too.
	Excluded []time.Time
	// Inputs are the months the bars and Excluded were read from, in order, for
	// quote data; empty for a trade-price series, which Data identifies. A month
	// that was not used (missing, stale, or bad and not allowed) is not listed.
	Inputs []PartitionInput
}

// ObservedEnds returns when the first and the last bar the load observed in
// [From, To) open. Unlike FirstBar and LastBar, the bars of Excluded count: gaps are
// judged between observed bars, so one the regular session leaves out bounds a gap
// too. Both are zero when no bar was read.
func (r LoadResult) ObservedEnds() (first, last time.Time) {
	first, last = r.FirstBar, r.LastBar
	if n := len(r.Excluded); n > 0 {
		if first.IsZero() || r.Excluded[0].Before(first) {
			first = r.Excluded[0]
		}
		if r.Excluded[n-1].After(last) {
			last = r.Excluded[n-1]
		}
	}
	return first, last
}

// IncompleteError is the ErrIncomplete error: the months or the gaps that stopped
// the load.
type IncompleteError struct {
	Instrument string
	Months     []MonthStatus
	Gaps       []Gap
}

// maxGapsShown bounds how many gaps an error message lists.
const maxGapsShown = 5

func (e *IncompleteError) Error() string {
	parts := make([]string, 0, len(e.Months)+len(e.Gaps))
	for _, m := range e.Months {
		parts = append(parts, fmt.Sprintf("%04d-%02d %s", m.Year, int(m.Month), m.State))
	}
	for i, g := range e.Gaps {
		if i == maxGapsShown {
			parts = append(parts, fmt.Sprintf("and %d more gaps", len(e.Gaps)-maxGapsShown))
			break
		}
		parts = append(parts, "gap "+g.String())
	}
	return fmt.Sprintf("%s: %s: %s", ErrIncomplete, e.Instrument, strings.Join(parts, ", "))
}

// Is makes errors.Is(err, ErrIncomplete) true.
func (e *IncompleteError) Is(target error) bool { return target == ErrIncomplete }

// Load reads the canonical files for the months the range touches and returns the
// bars as one Series, in time order, cut to [From, To) by opening time, and, unless
// LoadRequest.AsRecorded, to the regular session: the bars it leaves out are
// listed in Excluded, and FirstBar and LastBar are of the bars that remain. The
// gaps are judged between the first and last bar observed, excluded ones
// included, so a missing bar beside the weekly close is still found. Each
// month is classified (Loaded, Bad, Missing, Stale). The default is strict: a
// Stale month always fails the load, and a Missing or Bad month fails it unless
// the request allows it (SkipStale lets the load carry on past a Stale month, whose
// bars are still never used); the failure is an *IncompleteError naming the months, and
// the result still carries every month's status. A bar's AvailableAt is the one
// stored in its file, never recomputed. Only a Loaded month, and a Bad month when
// allowed, contribute bars.
//
// All the files read must be of one series (ErrMixedSeries): one schema, and for
// trade data one snapshot with one description, which is returned as Data.
//
// A trade-price series (canonical-trade-v1) must have every session the calendar
// of its profile lists between its first and last bar (canonical.TradeGapsWith): weekends and
// listed closures are not gaps and are not reported, and a missing session is
// Unexplained.
//
// Between its first and last bar a quote series must have every bar the FX market calendar
// expects (canonical.ClosureAt): a missing interior bar is a gap, and an
// Unexplained one fails the load like a missing month unless the request allows
// missing data. Weekends are not reported, year-end holidays are reported as
// KnownClosure, and a run on the reviewed list of known provider holes (bars the
// provider does not have) is reported as KnownHole and is not an error. The ends of the range are not judged. Each month's file is
// validated as it is read (canonical.File.Validate), and months are read in order
// and hold only bars of their own month, so the series is in ascending order by
// time and availability without a second pass over every bar.
func Load(ctx context.Context, req LoadRequest) (LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return LoadResult{}, err
	}
	interval := canonical.Interval(req.Interval)
	switch {
	case req.Source == "" || req.Instrument == "":
		return LoadResult{}, fmt.Errorf("%w: a source and an instrument are required", ErrInvalidRequest)
	case !interval.Valid():
		return LoadResult{}, fmt.Errorf("%w: %q (h1 and d1 only)", ErrUnsupportedInterval, req.Interval)
	case !req.To.After(req.From):
		return LoadResult{}, fmt.Errorf("%w: the end must be after the start", ErrInvalidRequest)
	}
	from := req.From.UTC()
	// The series is resolved once: every month is read from the version current
	// now, even if another is published while the months are read (ADR-098).
	if err := (canonical.Key{Source: req.Source, Symbol: req.Instrument, Interval: interval, Year: from.Year(), Month: from.Month()}).Validate(); err != nil {
		return LoadResult{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	series, err := canonical.Current(req.Source, req.Instrument, interval)
	if err != nil {
		return LoadResult{}, err
	}
	return loadFrom(ctx, req, series)
}

// loadFrom is Load from a series already resolved (canonical.Current), so a
// caller that resolved it reads exactly that version. req has been checked.
func loadFrom(ctx context.Context, req LoadRequest, series canonical.Series) (LoadResult, error) {
	return loadDerived(ctx, req, series, derivedCheck{source: req.Source, instrument: req.Instrument})
}

// loadDerived is loadFrom with the versions a derived series is checked against
// already resolved in derived, for a caller that reads those series too and must
// see one version of each. An interval it does not hold is resolved when needed.
func loadDerived(ctx context.Context, req LoadRequest, series canonical.Series, derived derivedCheck) (LoadResult, error) {
	from, to := req.From.UTC(), req.To.UTC()
	interval := series.Interval
	result := LoadResult{Series: marketdata.Series{Source: req.Source, Instrument: req.Instrument, Interval: req.Interval}}
	var bars []marketdata.Bar
	var stopped []MonthStatus
	var first *canonical.File // the first file read: the series the others must be
	for ms := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); ms.Before(to); ms = ms.AddDate(0, 1, 0) {
		if err := ctx.Err(); err != nil {
			return LoadResult{}, err
		}
		st, f, err := loadMonth(ctx, req, series, ms)
		if err != nil {
			return LoadResult{}, err
		}
		if st.State == Loaded || st.State == Bad {
			reason, err := derived.reason(f.Meta)
			if err != nil {
				return LoadResult{}, err
			}
			if reason != "" {
				st.State, st.Reason = Stale, reason
			}
		}
		result.Months = append(result.Months, st)
		if f.Meta.AvailabilityPolicy != "" { // a file was read
			if first == nil {
				read := f
				first, result.Data = &read, dataInfo(f.Meta)
				if result.Data != nil {
					result.Data.Version = series.Version
				}
			} else if diff := seriesDifference(first.Meta, f.Meta); diff != "" {
				return LoadResult{}, fmt.Errorf("%w: %s %04d-%02d and %04d-%02d differ in %s", ErrMixedSeries, req.Instrument,
					first.Key.Year, int(first.Key.Month), ms.Year(), int(ms.Month()), diff)
			}
		}
		usable := st.State == Loaded || (st.State == Bad && req.AllowBad)
		gapAllowed := (st.State == Missing && req.AllowMissing) || (st.State == Stale && req.SkipStale)
		if !usable && !gapAllowed {
			stopped = append(stopped, st)
		}
		if !usable {
			continue
		}
		if f.Meta.Trade == nil {
			result.Inputs = append(result.Inputs, PartitionInput{Year: ms.Year(), Month: ms.Month(), RawFingerprint: f.Meta.RawFingerprint,
				BuilderVersion: f.Meta.BuilderVersion, ValidatorVersion: f.Meta.ValidatorVersion, AvailabilityPolicy: f.Meta.AvailabilityPolicy})
		}
		for _, b := range f.Bars {
			if !b.Time.Before(from) && b.Time.Before(to) {
				bars = append(bars, b)
			}
		}
	}
	// The selection decides what is returned. The gaps are judged on what was
	// observed (below): an excluded bar still bounds a missing one.
	selected := bars
	if !req.AsRecorded && result.Data == nil {
		var err error
		if selected, result.Excluded, err = regularSession(interval, bars); err != nil {
			return LoadResult{}, err
		}
	}
	if len(selected) > 0 {
		result.FirstBar, result.LastBar = selected[0].Time, selected[len(selected)-1].Time
	}
	if len(stopped) > 0 {
		return result, &IncompleteError{Instrument: req.Instrument, Months: stopped}
	}
	gaps, err := interiorGaps(req.Source, req.Instrument, interval, result.Data != nil, bars)
	if err != nil {
		return LoadResult{Months: result.Months, Data: result.Data, FirstBar: result.FirstBar, LastBar: result.LastBar, Excluded: result.Excluded, Inputs: result.Inputs}, err
	}
	var unexplained []Gap
	for _, g := range gaps {
		gap := classified(g)
		result.Gaps = append(result.Gaps, gap)
		if gap.Kind == Unexplained && !req.AllowMissing {
			unexplained = append(unexplained, gap)
		}
	}
	if len(unexplained) > 0 {
		return result, &IncompleteError{Instrument: req.Instrument, Gaps: unexplained}
	}
	result.Series.Bars = selected
	if result.Series.Gaps, err = seriesGaps(req, result, result.Data != nil); err != nil {
		return LoadResult{Months: result.Months, Data: result.Data, FirstBar: result.FirstBar, LastBar: result.LastBar, Excluded: result.Excluded, Inputs: result.Inputs}, err
	}
	return result, nil
}

// seriesGaps is what Series.Gaps holds for a successful load: the gaps the load
// classified that are missing observations (a known hole, or an unexplained gap the
// request allowed), and the known holes before the first and after the last bar,
// which the load does not judge (a candle still forming is not a hole, and nothing
// is inferred there: no unexplained gap is made up for a stretch no one judged). A
// closure is not missing and is left out, and so are weekends, which are never gaps.
// Each gap names the instrument, and the list is in time order. A range with no bar
// has none: all of it is missing, which is not a gap between bars.
//
// An excluded bar (the weekly close) can bound a classified gap on the side of the
// first selected bar or the last: an unexplained one there is kept, since only the
// load judged it; a known hole there is the same hole head or tail finds, so it is
// left to them.
func seriesGaps(req LoadRequest, r LoadResult, trade bool) ([]marketdata.Gap, error) {
	if r.FirstBar.IsZero() {
		return nil, nil
	}
	head, err := KnownHolesIn(req.Source, req.Instrument, req.Interval, trade, req.From.UTC(), r.FirstBar)
	if err != nil {
		return nil, err
	}
	tail, err := KnownHolesIn(req.Source, req.Instrument, req.Interval, trade, r.LastBar.Add(time.Nanosecond), req.To.UTC())
	if err != nil {
		return nil, err
	}
	out := slices.Concat(head, tail)
	for _, g := range r.Gaps {
		atEdge := g.Start.Before(r.FirstBar) || g.Start.After(r.LastBar)
		if g.Kind == Unexplained || (g.Kind == KnownHole && !atEdge) {
			out = append(out, g)
		}
	}
	for i := range out {
		out[i].Instrument = req.Instrument
	}
	slices.SortFunc(out, func(a, b Gap) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// regularSession returns the quote bars that do not open in the weekly close, in
// their order, and when the ones it left out open. bars is not changed.
func regularSession(interval canonical.Interval, bars []marketdata.Bar) ([]marketdata.Bar, []time.Time, error) {
	kept := make([]marketdata.Bar, 0, len(bars))
	var excluded []time.Time
	for _, b := range bars {
		c, err := canonical.ClosureAt(interval, b.Time)
		if err != nil {
			return nil, nil, err
		}
		if !inRegularSession(c) {
			excluded = append(excluded, b.Time)
			continue
		}
		kept = append(kept, b)
	}
	return kept, excluded, nil
}

// inRegularSession reports whether a bar whose calendar closure is c belongs to
// the regular session: every bar except one opening in the weekly close. A bar in
// a year-end holiday window is in it. regularSession and Suspects both use it, so
// the two cannot disagree about which bars are judged.
func inRegularSession(c canonical.Closure) bool { return c != canonical.Weekend }

// FirstExpectedSession returns when the first US equity session whose daily bar
// opens in [from, to) and is available at now opens, and false when the range
// expects none: weekends and exchange closures are not sessions, and a session not
// yet available is not expected (canonical.FirstUSEquitySessionIn). A trade-price
// series observed with no bar in a range that expects one has no coverage there,
// which Load does not judge: it judges only the gaps between bars.
//
// Availability is us-equity-close-v2's, Stooq's: the signature and meaning are
// those this function has always had. For a series of another policy, such as
// Alpaca's, use SeriesFirstExpectedSession.
func FirstExpectedSession(from, to, now time.Time) (time.Time, bool, error) {
	return firstExpectedSession(canonical.CalendarUSEquityV3, "", canonical.D1, canonical.PolicyUSEquityCloseV2, from, to, now)
}

// SeriesFirstExpectedSession is FirstExpectedSession for one trade-price series:
// a session is expected once it is available under the availability policy of
// the series' profile (us-equity-overnight-v1 for Alpaca SPY d1, ADR-098). A
// series without a profile is ErrUnsupportedSeries.
func SeriesFirstExpectedSession(source, instrument, interval string, from, to, now time.Time) (time.Time, bool, error) {
	p, ok := profileOf(seriesID{source, instrument, interval})
	if !ok {
		return time.Time{}, false, fmt.Errorf("%w: %s %s %s", ErrUnsupportedSeries, source, instrument, interval)
	}
	return firstExpectedSession(p.calendar, instrument, canonical.Interval(interval), p.policy, from, to, now)
}

func firstExpectedSession(calendar, instrument string, interval canonical.Interval, policy string, from, to, now time.Time) (time.Time, bool, error) {
	s, ok, err := canonical.FirstTradeSessionIn(calendar, instrument, interval, policy, from.UTC(), to.UTC(), now)
	return s.Open, ok, err
}

// ErrOutsideCalendar reports a date the series' calendar does not cover, so the
// bars expected there cannot be told.
var ErrOutsideCalendar = canonical.ErrOutsideCalendar

// MissingTailRequest asks how many bars a series should have after the last one
// observed in a range, which Load does not judge.
type MissingTailRequest struct {
	Source, Instrument, Interval string
	// Data is the loaded series' description (LoadResult.Data): nil for quote
	// data, which follows the FX calendar.
	Data *DataInfo
	// From and To are the range by opening time; To is exclusive.
	From, To time.Time
	// LastBar is when the last observed bar opens; zero when the range has none,
	// and then every expected bar of the range is missing.
	LastBar time.Time
	// AsOf is the instant a bar must be available by to be expected: the current
	// time, or an earlier instant a replay reads at.
	AsOf time.Time
}

// MissingTail counts the bars opening in [From, To), after LastBar, that the
// series' calendar expects and that are available at AsOf. Weekends, closures,
// known provider holes and bars not yet available are not counted. It reads and
// creates no bar.
func MissingTail(req MissingTailRequest) (int, error) {
	from := req.From.UTC()
	if after := req.LastBar.UTC().Add(time.Nanosecond); !req.LastBar.IsZero() && after.After(from) {
		from = after
	}
	interval := canonical.Interval(req.Interval)
	known := func(open time.Time) (bool, error) {
		return canonical.InKnownHole(req.Source, req.Instrument, interval, open)
	}
	if req.Data != nil {
		calendar, err := tradeCalendar(req.Source, req.Instrument, req.Interval)
		if err != nil {
			return 0, err
		}
		return canonical.CountTradeExpected(calendar, req.Instrument, interval, req.Data.AvailabilityPolicy, from, req.To.UTC(), req.AsOf, known)
	}
	return canonical.CountExpected(interval, from, req.To.UTC(), req.AsOf, known)
}

// KnownHolesIn returns the runs on the reviewed list of known provider holes of
// the series that overlap [from, to), each cut to it, in time order, with the bars
// each holds under the series' calendar: that of its profile when trade (a
// trade-price series, LoadResult.Data not nil), the FX calendar otherwise. It
// reads no bar: a caller asks for a range with no bars in it, such as the part of
// a load's range before its first bar or after its last, which Load does not judge.
func KnownHolesIn(source, instrument, interval string, trade bool, from, to time.Time) ([]Gap, error) {
	calendar := "" // quote data: the FX calendar
	if trade {
		var err error
		if calendar, err = tradeCalendar(source, instrument, interval); err != nil {
			return nil, err
		}
		// canonical.KnownHolesIn reads "" as quote data, so it is refused here.
		if calendar == "" {
			return nil, fmt.Errorf("%w: %q", canonical.ErrUnknownCalendar, calendar)
		}
	}
	gs, err := canonical.KnownHolesIn(source, instrument, canonical.Interval(interval), calendar, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]Gap, 0, len(gs))
	for _, g := range gs {
		out = append(out, Gap{Kind: KnownHole, Start: g.Start.UTC(), End: g.End.UTC(), Bars: g.Bars})
	}
	return out, nil
}

// interiorGaps returns the gaps between bars, which are in ascending order, under
// the calendar of their schema: that of the series' profile for trade data
// (canonical.TradeGapsWith), the FX calendar for quote data
// (canonical.GapsWith), each with the series' known provider holes. A gap whose
// Closure is canonical.Open is one neither explains.
func interiorGaps(source, instrument string, interval canonical.Interval, trade bool, bars []marketdata.Bar) ([]canonical.Gap, error) {
	known := func(open time.Time) (bool, error) {
		return canonical.InKnownHole(source, instrument, interval, open)
	}
	if trade {
		calendar, err := tradeCalendar(source, instrument, string(interval))
		if err != nil {
			return nil, err
		}
		return canonical.TradeGapsWith(calendar, instrument, interval, bars, known)
	}
	return canonical.GapsWith(interval, bars, known)
}

// classified is the Gap of a gap the calendar rules found.
func classified(g canonical.Gap) Gap {
	kind := KnownClosure
	switch g.Closure {
	case canonical.Open:
		kind = Unexplained
	case canonical.KnownHole:
		kind = KnownHole
	}
	return Gap{Kind: kind, Start: g.Start.UTC(), End: g.End.UTC(), Bars: g.Bars}
}

// UnexplainedBetween returns the unexplained gaps between two bars of one series, the
// one that opens at prev and the one that opens at next, judged as Load judges two
// bars of one load: by the calendar of the series' profile when trade
// (LoadResult.Data not nil), by the FX calendar otherwise. It is for a caller that loaded the two sides separately,
// such as a run's warm-up and range.
//
// prev and next must be opens of observed bars (LoadResult.ObservedEnds) of the same
// series, both of the schema trade says: the calendar of one cannot place the bars of
// the other. That they are is not checked here.
//
// Weekends, closures and known holes are not returned (see KnownHolesIn). It reads and
// creates no bar. An interval other than h1 or d1, or other than d1 when trade, is
// ErrUnsupportedInterval. Otherwise it returns nothing when next is not after prev;
// when it is, a trade open that is no session of the calendar is an error.
func UnexplainedBetween(source, instrument, interval string, trade bool, prev, next time.Time) ([]Gap, error) {
	i := canonical.Interval(interval)
	if !i.Valid() || (trade && i != canonical.D1) {
		return nil, fmt.Errorf("%w: %q (quote data is h1 or d1, trade data d1)", ErrUnsupportedInterval, interval)
	}
	if !next.After(prev) {
		return nil, nil
	}
	gs, err := interiorGaps(source, instrument, i, trade,
		[]marketdata.Bar{{Time: prev.UTC()}, {Time: next.UTC()}})
	if err != nil {
		return nil, err
	}
	var out []Gap
	for _, g := range gs {
		if gap := classified(g); gap.Kind == Unexplained {
			out = append(out, gap)
		}
	}
	return out, nil
}

// dataInfo describes a trade file's data, or nil for a quote file.
func dataInfo(m canonical.Meta) *DataInfo {
	t := m.Trade
	if t == nil {
		return nil
	}
	return &DataInfo{
		AvailabilityPolicy: m.AvailabilityPolicy, Calendar: t.Calendar, PriceBasis: t.PriceBasis, Currency: t.Currency,
		VolumeUnit: t.VolumeUnit, Adjustment: string(t.Adjustment), AdjustmentEvidence: string(t.AdjustmentEvidence),
		SnapshotFingerprint: t.SnapshotFingerprint, SnapshotAsOf: t.SnapshotAsOf, Feed: t.Feed,
		Composition: t.Composition, DerivedFrom: t.DerivedFrom,
	}
}

// seriesDifference names what makes two files parts of different series, or ""
// when they can be joined.
func seriesDifference(a, b canonical.Meta) string {
	if (a.Trade == nil) != (b.Trade == nil) {
		return "schema"
	}
	if a.Trade == nil {
		return ""
	}
	x, y := *a.Trade, *b.Trade
	switch {
	case x.SnapshotFingerprint != y.SnapshotFingerprint:
		return "snapshot"
	case x.Currency != y.Currency:
		return "currency"
	case x.Adjustment != y.Adjustment:
		return "adjustment"
	case x.Calendar != y.Calendar:
		return "calendar"
	case x.Feed != y.Feed:
		return "feed"
	case x.Composition != y.Composition:
		return "composition"
	case x.DerivedFrom != y.DerivedFrom:
		return "derivation"
	case x != y:
		return "data description"
	}
	return ""
}

// readMonth reads one month of a resolved series; tests replace it to publish
// between two months of a load.
var readMonth = func(ctx context.Context, s canonical.Series, k canonical.Key) (canonical.File, error) {
	return s.Read(ctx, k)
}

// loadMonth reads and classifies one month. The file is returned whenever one was
// read, usable or not. Only a failure to read that is not about the file's content
// (an I/O error, cancellation) is an error.
func loadMonth(ctx context.Context, req LoadRequest, series canonical.Series, ms time.Time) (MonthStatus, canonical.File, error) {
	key := canonical.Key{Source: req.Source, Symbol: req.Instrument, Interval: series.Interval, Year: ms.Year(), Month: ms.Month()}
	st := MonthStatus{Year: ms.Year(), Month: ms.Month()}
	path, err := series.Path(key)
	if err != nil {
		return st, canonical.File{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	st.Path = path
	f, err := readMonth(ctx, series, key)
	switch {
	case errors.Is(err, canonical.ErrNotFound):
		st.State = Missing
		return st, canonical.File{}, nil
	case errors.Is(err, canonical.ErrMalformedData):
		schema := canonical.Schema
		if SupportsSeries(req.Source, req.Instrument, req.Interval) {
			schema = canonical.SchemaTrade
		}
		st.State, st.Reason, st.Unreadable = Stale, "not readable as "+schema+": "+firstLine(err), true
		st.Digest = f.Digest
		return st, canonical.File{}, nil
	case err != nil:
		return st, canonical.File{}, err
	}
	st.Good, st.Bad, st.Digest = len(f.Bars), len(f.Bad), f.Digest
	for _, b := range f.Bad {
		if st.BadReasons == nil {
			st.BadReasons = map[string]int{}
		}
		st.BadReasons[string(b.Reason)]++
	}
	if reason := staleReason(key, f.Meta); reason != "" {
		st.State, st.Reason = Stale, reason
		return st, f, nil
	}
	if st.Bad > 0 {
		st.State, st.Reason = Bad, fmt.Sprintf("%d bad records", st.Bad)
		return st, f, nil
	}
	st.State = Loaded
	return st, f, nil
}

// staleReason says why a file's build is not the one in force for its schema, or
// "" when it is. A trade file of a profiled series must also record the profile's
// calendar and volume unit.
func staleReason(k canonical.Key, m canonical.Meta) string {
	policy, builder, validator := canonical.PolicyScheduledCloseV1, BuilderVersion, ValidatorVersion
	var profile seriesProfile
	profiled := false
	if m.Trade != nil {
		policy, builder, validator = canonical.PolicyUSEquityCloseV2, TradeBuilderVersion, TradeValidatorVersion
		if profile, profiled = profileOf(seriesID{k.Source, k.Symbol, string(k.Interval)}); profiled {
			policy = profile.policy
		}
	}
	switch {
	case m.AvailabilityPolicy != policy:
		return fmt.Sprintf("availability policy %q, in force %q", m.AvailabilityPolicy, policy)
	case m.BuilderVersion != builder:
		return fmt.Sprintf("builder %q, in force %q", m.BuilderVersion, builder)
	case m.ValidatorVersion != validator:
		return fmt.Sprintf("validator %q, in force %q", m.ValidatorVersion, validator)
	case profiled && m.Trade.Calendar != profile.calendar:
		return fmt.Sprintf("calendar %q, in force %q", m.Trade.Calendar, profile.calendar)
	case profiled && m.Trade.VolumeUnit != profile.volumeUnit:
		return fmt.Sprintf("volume unit %q, in force %q", m.Trade.VolumeUnit, profile.volumeUnit)
	}
	return ""
}

// derivedCheck says whether a derived file of one instrument of a source is still
// of the series it was computed from. It resolves each input once, so every
// month of a read is judged against the same version.
type derivedCheck struct {
	source, instrument string
	current            map[string]string // interval -> published version
}

// reason says why a file is stale because the series it was derived from has been
// published again or is not published, or "" when it has not or the file is not
// derived.
func (c *derivedCheck) reason(m canonical.Meta) (string, error) {
	if m.Trade == nil || m.Trade.DerivedFrom.IsZero() {
		return "", nil
	}
	d := m.Trade.DerivedFrom
	version, ok := c.current[d.Interval]
	if !ok {
		s, err := canonical.Current(c.source, c.instrument, canonical.Interval(d.Interval))
		if err != nil {
			return "", err
		}
		if c.current == nil {
			c.current = map[string]string{}
		}
		version, c.current[d.Interval] = s.Version, s.Version
	}
	switch version {
	case d.Version:
		return "", nil
	case "":
		return fmt.Sprintf("built from %s version %s, and none is published: build it again", d.Interval, d.Version), nil
	}
	return fmt.Sprintf("built from %s version %s, the published one is %s: build it again", d.Interval, d.Version, version), nil
}

// firstLine keeps an error to one line for a status reason.
func firstLine(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	return s
}
