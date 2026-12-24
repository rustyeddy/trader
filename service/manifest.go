package service

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// ManifestVersion is the version of the Manifest format. It changes when a field
// changes meaning or is removed; adding a field does not change it.
const ManifestVersion = 1

// The freshness states of a dataset (Freshness.State).
const (
	// FreshCurrent: the last bar is the latest bar the market's calendar and the
	// dataset's availability policy expect to be available at the manifest's time.
	FreshCurrent = "current"
	// FreshBehind: the last bar opens before that latest expected bar.
	FreshBehind = "behind"
	// FreshUnknown: the latest expected bar cannot be told: no canonical bar, an
	// interval canonical does not support, a date the calendar does not cover, or
	// files that name a calendar or policy no longer in force.
	FreshUnknown = "unknown"
)

// Manifest is the corpus manifest: every dataset under the data root, at one
// instant, in a stable order (source, interval shortest first, instrument), so two
// manifests can be compared. It marshals to the JSON that both `trader data
// manifest --format json` and GET /v1/marketdata/manifest return.
type Manifest struct {
	// Version is ManifestVersion.
	Version int `json:"manifest_version"`
	// AsOf is the instant freshness was judged at, UTC.
	AsOf time.Time `json:"as_of"`
	// Datasets is empty, never null, for an empty data root.
	Datasets []ManifestDataset `json:"datasets"`
}

// ManifestDataset is one dataset Trader holds: one instrument at one interval from
// one source (and feed), enrolled or not.
type ManifestDataset struct {
	Source string `json:"source"`
	// Feed is the provider's data feed ("sip" for alpaca), as the files record it;
	// absent for a source with one feed and for a dataset with no canonical bar.
	Feed       string `json:"feed,omitempty"`
	Instrument string `json:"instrument"`
	// Interval is the lower-case token, or empty for raw files that are not bar
	// partitions (tick files, say).
	Interval string `json:"interval"`
	// State is the series' state as trader data summary counts it (current,
	// behind, needs_attention, raw_only or unknown), and Reason why it needs
	// attention or is unknown.
	State  SeriesState `json:"state"`
	Reason string      `json:"reason,omitempty"`
	// Data is the dataset's properties as its files record them: price basis,
	// adjustment and its evidence, currency, volume unit, calendar, availability
	// policy, the published snapshot fingerprint and version, and for a composed
	// series its composition. Absent for quote data (OANDA), whose files record
	// none of these, and for a dataset with no canonical bar.
	Data *SeriesData `json:"data,omitempty"`
	// Qualification is the coverage state of the data held (#840). Bars are judged
	// missing from the first observed bar to the last (how far the data reaches is
	// Freshness), and validity over every canonical month held, months outside those
	// bars included. A dataset with no readable bar is invalid when a month it holds
	// has bad records or cannot be read, although Coverage and Validation are then
	// absent, and unknown otherwise; one that could not be audited is unknown.
	Qualification marketdata.Qualification `json:"qualification"`
	// Coverage is what the canonical bars cover; absent when there are none.
	Coverage  *ManifestCoverage `json:"coverage,omitempty"`
	Freshness Freshness         `json:"freshness"`
	// Validation is what the audit of the canonical bars found; absent when there
	// are none.
	Validation *ManifestValidation `json:"validation,omitempty"`
	// Default is true for the dataset a read that names no source reads
	// (DefaultSource), so a client can match an unqualified request without
	// guessing among rows.
	Default bool `json:"default"`
	// Enrollment is the dataset's entry in the enrolled-series store (ADR-101),
	// reported for every dataset: not_enrolled when it has none.
	Enrollment ManifestEnrollment `json:"enrollment"`
}

// EnrollmentNone is the enrollment state of a dataset the store has no entry for.
const EnrollmentNone = "not_enrolled"

// ManifestEnrollment is a dataset's enrollment as the store records it.
type ManifestEnrollment struct {
	// State is active, pending (requested and still being acquired, not yet
	// enrolled: ADR-102), inactive (withdrawn: no longer refreshed, nothing
	// deleted) or not_enrolled.
	State string `json:"state"`
	// From is the first day of the history wanted, YYYY-MM-DD.
	From        string     `json:"from,omitempty"`
	EnrolledAt  *time.Time `json:"enrolled_at,omitempty"`
	WithdrawnAt *time.Time `json:"withdrawn_at,omitempty"`
	// LastRefresh is the last refresh attempt: its start and end, result (ok,
	// failed, skipped or incomplete), error, the last bar and state after it, and
	// its cutoff, the latest bar it aimed for. Absent before the first attempt.
	LastRefresh *RefreshRecord `json:"last_refresh,omitempty"`
	// RequestedBy names the client whose request holds the series; absent for a
	// series enrolled by hand.
	RequestedBy string `json:"requested_by,omitempty"`
	// UnfetchedHistory is the history wanted from From that the series does not
	// hold yet, for a backfill to schedule; absent when it holds it.
	UnfetchedHistory *HistoryGap `json:"unfetched_history,omitempty"`
}

// ManifestCoverage is the coverage of a dataset's canonical bars, as trader data
// status and audit report it over the dataset's months.
type ManifestCoverage struct {
	// FirstBar and LastBar are when the first and the last bar open, UTC; null
	// when no bar could be read.
	FirstBar *time.Time `json:"first_bar"`
	LastBar  *time.Time `json:"last_bar"`
	// Bars counts the bars; zero when the series could not be loaded (see
	// ManifestValidation.LoadError).
	Bars int `json:"bars"`
	// Gaps are the runs of missing bars inside the series, explained (a closure or
	// a known provider hole) or not; weekends are not reported.
	Gaps             []AuditGap `json:"gaps"`
	GapsUnexplained  int        `json:"gaps_unexplained"`
	GapsKnownClosure int        `json:"gaps_known_closure"`
	GapsKnownHole    int        `json:"gaps_known_hole"`
}

// Freshness is a dataset's last bar against the latest bar expected to be
// available at the manifest's time under the market's calendar and the dataset's
// availability policy. It says nothing about soundness (see Validation).
type Freshness struct {
	// State is FreshCurrent, FreshBehind or FreshUnknown.
	State string `json:"state"`
	// LastBar is when the latest canonical bar opens and LatestExpected when the
	// latest bar expected opens, UTC; null when not known.
	LastBar        *time.Time `json:"last_bar"`
	LatestExpected *time.Time `json:"latest_expected"`
}

// ManifestValidation is what trader data audit finds in a dataset's canonical
// months: the bad records, and for OANDA the cross-check of each month against
// its raw partition. Only the months and partitions with a problem are listed;
// the counts cover all of them.
type ManifestValidation struct {
	// OK is true when a strict audit (no --allow-bad, no --allow-missing) passes:
	// every month loaded and clean, no unexplained gap, and every raw cross-check
	// verified or, for a trade-price series, skipped.
	OK bool `json:"ok"`
	// Months counts the canonical months of the range, then by state.
	Months        int `json:"months"`
	MonthsLoaded  int `json:"months_loaded"`
	MonthsBad     int `json:"months_bad"`
	MonthsMissing int `json:"months_missing"`
	MonthsStale   int `json:"months_stale"`
	// BadRecords counts the bad records of every month, and BadReasons by reason.
	BadRecords int            `json:"bad_records"`
	BadReasons map[string]int `json:"bad_reasons,omitempty"`
	// ProblemMonths are the months not loaded clean: bad, missing or stale.
	ProblemMonths []AuditMonth `json:"problem_months,omitempty"`
	// The raw cross-check, as AuditSummary counts it, from the recorded validation
	// (#846): building the manifest opens no raw file. RawSkipped says why it was
	// not run (a trade-price series is built from one snapshot).
	RawChecked      int `json:"raw_checked"`
	RawVerified     int `json:"raw_verified"`
	RawFailed       int `json:"raw_failed"`
	RawUnverifiable int `json:"raw_unverifiable"`
	RawFindings     int `json:"raw_findings"`
	// RawUnvalidated counts canonical months with no validation on record of the
	// file held (#846): run trader data verify --sweep. It fails OK.
	RawUnvalidated int    `json:"raw_unvalidated"`
	RawSkipped     string `json:"raw_skipped,omitempty"`
	// RawProblems are the partitions that failed or cannot be certified, with
	// their findings.
	RawProblems []AuditPartition `json:"raw_problems,omitempty"`
	// LoadError is why the series could not be loaded or audited, if it could not.
	LoadError string `json:"load_error,omitempty"`
}

// manifestAttempts bounds how often one dataset is read again when it was
// republished while it was being read.
const manifestAttempts = 3

// BuildManifest lists every dataset under the data root at now (Inventory, as
// trader data summary does) and audits each one that has canonical months over
// those months (Audit, as trader data audit does, accepting bad and missing
// months so every problem is counted rather than stopping the load, and then
// judging the result as a strict audit would), so the coverage, the validation
// and the properties are those the other reports give. Freshness is the
// inventory's latest expected bar, judged for a dataset that needs attention too.
//
// Each row describes one publication: the series is judged again after its audit,
// and when its bounds or its latest expected bar moved in between (a refresh
// published), the row is read again, up to manifestAttempts times; a series that
// keeps moving is listed with a load error saying so. It reads only: no provider,
// no network, no credential. A dataset that cannot be audited is listed with the
// reason. Only a failure to read the data root, or cancellation, is an error. log
// may be nil.
func BuildManifest(ctx context.Context, log *slog.Logger, now time.Time) (Manifest, error) {
	return buildManifest(ctx, log, now, Audit)
}

// auditFunc is Audit, or in a test an Audit that publishes first.
type auditFunc func(context.Context, *slog.Logger, AuditRequest) (AuditReport, error)

func buildManifest(ctx context.Context, log *slog.Logger, now time.Time, audit auditFunc) (Manifest, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now = now.UTC()
	series, err := mdservice.Inventory(ctx, now)
	if err != nil {
		return Manifest{}, err
	}
	m := Manifest{Version: ManifestVersion, AsOf: now, Datasets: make([]ManifestDataset, 0, len(series))}
	for _, s := range series {
		d, err := manifestDataset(ctx, log, s, now, audit)
		if err != nil {
			return Manifest{}, err
		}
		m.Datasets = append(m.Datasets, d)
	}
	// The store is read after the data, so a refresh record is never older than
	// the publication its row describes. A row whose recorded refresh reached a
	// later bar than the row's own audit (a refresh landed after that row was
	// read) is read again, data then store, until the two agree.
	enrolled, err := mdservice.ReadEnrolled()
	if err != nil {
		return Manifest{}, err
	}
	m.Datasets = withEnrollment(m.Datasets, enrolled)
	for i := range m.Datasets {
		for attempt := 1; behindItsRefresh(m.Datasets[i]); attempt++ {
			d := &m.Datasets[i]
			if attempt > manifestAttempts {
				if d.Validation == nil {
					d.Validation = &ManifestValidation{}
				}
				d.Validation.OK = false
				d.Qualification = unknownCoverage()
				d.Validation.LoadError = fmt.Sprintf("the last refresh reached %s but the data read ends earlier, %d times; read the manifest again",
					d.Enrollment.LastRefresh.LastBar.UTC().Format(time.RFC3339), manifestAttempts)
				break
			}
			s, err := mdservice.InventorySeries(ctx, d.Source, d.Instrument, d.Interval, now)
			if err != nil {
				return Manifest{}, err
			}
			again, err := manifestDataset(ctx, log, s, now, audit)
			if err != nil {
				return Manifest{}, err
			}
			if enrolled, err = mdservice.ReadEnrolled(); err != nil {
				return Manifest{}, err
			}
			attach(&again, enrolled.Series)
			*d = again
		}
	}
	return m, nil
}

// behindItsRefresh reports whether a row's recorded refresh reached a later bar
// than the row's data: the record and the audit saw different publications, and
// a check trusting the record would certify coverage the audit did not see. A row
// ahead of its record (a build by hand after the refresh) is consistent.
func behindItsRefresh(d ManifestDataset) bool {
	r := d.Enrollment.LastRefresh
	if r == nil || r.LastBar.IsZero() {
		return false
	}
	last := d.Freshness.LastBar
	if d.Coverage != nil && d.Coverage.LastBar != nil {
		last = d.Coverage.LastBar
	}
	return last == nil || r.LastBar.After(*last)
}

// withEnrollment sets each row's enrollment and default, and adds a row for each
// enrolled series that holds no data yet, so an enrollment never goes unreported.
func withEnrollment(rows []ManifestDataset, enrolled Enrolled) []ManifestDataset {
	seen := make(map[SeriesKey]bool, len(rows))
	for i := range rows {
		seen[SeriesKey{Source: rows[i].Source, Instrument: rows[i].Instrument, Interval: rows[i].Interval}] = true
		attach(&rows[i], enrolled.Series)
	}
	added := false
	for _, e := range enrolled.Series {
		if seen[e.SeriesKey] {
			continue
		}
		reason := "enrolled; no data held yet"
		if e.State == EnrollmentPending {
			reason = "requested by " + e.RequestedBy + "; being acquired, no data held yet"
		}
		d := ManifestDataset{Source: e.Source, Instrument: e.Instrument, Interval: e.Interval,
			State: SeriesUnknown, Reason: reason, Freshness: Freshness{State: FreshUnknown}, Qualification: unknownCoverage()}
		attach(&d, enrolled.Series)
		rows = append(rows, d)
		added = true
	}
	if added {
		slices.SortStableFunc(rows, func(a, b ManifestDataset) int {
			return mdservice.CompareSeries(SeriesKey{Source: a.Source, Instrument: a.Instrument, Interval: a.Interval},
				SeriesKey{Source: b.Source, Instrument: b.Instrument, Interval: b.Interval})
		})
	}
	return rows
}

// attach sets a row's enrollment from the store's series, and whether it is the
// default dataset.
func attach(d *ManifestDataset, series []Enrollment) {
	k := SeriesKey{Source: d.Source, Instrument: d.Instrument, Interval: d.Interval}
	var e Enrollment
	if i := slices.IndexFunc(series, func(x Enrollment) bool { return x.SeriesKey == k }); i >= 0 {
		e = series[i]
	}
	d.Enrollment = manifestEnrollment(e)
	def, err := DefaultSource([]string{k.Instrument}, k.Interval)
	d.Default = err == nil && k.Source == def
}

// manifestEnrollment is a store entry as the manifest reports it; the zero
// Enrollment is not_enrolled.
func manifestEnrollment(e Enrollment) ManifestEnrollment {
	if e.State == "" {
		return ManifestEnrollment{State: EnrollmentNone}
	}
	return ManifestEnrollment{State: string(e.State), From: e.From, EnrolledAt: timeOrNil(e.EnrolledAt),
		WithdrawnAt: timeOrNil(e.WithdrawnAt), LastRefresh: e.LastRefresh, RequestedBy: e.RequestedBy,
		UnfetchedHistory: e.UnfetchedHistory}
}

// manifestDataset is the row of the series s, as listed at now. A series with
// canonical months is audited and then judged again; the row is kept only when
// the two judgements agree on the series' bounds and latest expected bar, so its
// freshness and its coverage describe the same publication.
func manifestDataset(ctx context.Context, log *slog.Logger, s mdservice.SeriesInventory, now time.Time, audit auditFunc) (ManifestDataset, error) {
	for attempt := 1; ; attempt++ {
		d := ManifestDataset{Source: s.Source, Instrument: s.Instrument, Interval: s.Interval, State: s.State,
			Reason: s.Reason, Freshness: freshness(s), Qualification: unknownCoverage()}
		if s.Months == 0 {
			return d, nil
		}
		if err := auditDataset(ctx, log, s, &d, audit); err != nil {
			return ManifestDataset{}, err
		}
		after, err := mdservice.InventorySeries(ctx, s.Source, s.Instrument, s.Interval, now)
		if err != nil {
			return ManifestDataset{}, err
		}
		if samePublication(s, after) {
			return d, nil
		}
		log.Info("series republished while the manifest read it", "source", s.Source, "instrument", s.Instrument,
			"interval", s.Interval, "attempt", attempt)
		if attempt == manifestAttempts {
			if d.Validation == nil {
				d.Validation = &ManifestValidation{}
			}
			d.Validation.OK = false
			d.Qualification = unknownCoverage()
			d.Validation.LoadError = fmt.Sprintf("the series was republished while it was read, %d times; read the manifest again", attempt)
			return d, nil
		}
		s = after
	}
}

// samePublication reports whether two judgements of a series see the same months
// held (what the audit covers), the same bounds
// and the same latest expected bar, so a row built between them is consistent.
func samePublication(a, b mdservice.SeriesInventory) bool {
	return a.Months == b.Months && a.FirstMonth.Equal(b.FirstMonth) && a.LastMonth.Equal(b.LastMonth) && a.FirstBar.Equal(b.FirstBar) && a.LastBar.Equal(b.LastBar) &&
		a.Expected.Equal(b.Expected) && a.State == b.State && a.Reason == b.Reason
}

// freshness is the inventory's judgement of how far s reaches.
func freshness(s mdservice.SeriesInventory) Freshness {
	f := Freshness{State: FreshUnknown, LastBar: timeOrNil(s.LastBar), LatestExpected: timeOrNil(s.Expected)}
	switch {
	case s.LastBar.IsZero() || s.Expected.IsZero():
	case s.LastBar.Before(s.Expected):
		f.State = FreshBehind
	default:
		f.State = FreshCurrent
	}
	return f
}

// auditDataset audits s over its canonical months and fills d's data, coverage
// and validation from the report. Of a series with no readable bar it fills only
// the coverage state, which its bad or unreadable months decide. Only cancellation
// is an error.
func auditDataset(ctx context.Context, log *slog.Logger, s mdservice.SeriesInventory, d *ManifestDataset, audit auditFunc) error {
	report, err := audit(ctx, log, AuditRequest{Source: s.Source, Instruments: []string{s.Instrument}, Interval: s.Interval,
		From: s.FirstMonth, To: s.LastMonth.AddDate(0, 1, 0), AllowBad: true, AllowMissing: true, observedOnly: true})
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if s.FirstBar.IsZero() {
		if len(report.Instruments) > 0 {
			d.Qualification = report.Instruments[0].Qualification
		}
		return nil
	}
	if len(report.Instruments) == 0 { // the audit could not run at all
		d.Validation = &ManifestValidation{LoadError: "the series cannot be audited"}
		if err != nil {
			d.Validation.LoadError = err.Error()
		}
		return nil
	}
	ia, sum := report.Instruments[0], report.Summary
	d.Data, d.Qualification = ia.Data, ia.Qualification
	if ia.Data != nil {
		d.Feed = ia.Data.Feed
	}
	d.Coverage = &ManifestCoverage{FirstBar: ia.FirstBar, LastBar: ia.LastBar, Bars: ia.Bars, Gaps: ia.Gaps,
		GapsUnexplained: sum.GapsUnexplained, GapsKnownClosure: sum.GapsClosure, GapsKnownHole: sum.GapsKnownHole}
	strict := sum.MonthsBad == 0 && sum.MonthsMissing == 0 && sum.MonthsStale == 0 && sum.GapsUnexplained == 0
	v := &ManifestValidation{OK: ia.OK && strict, Months: sum.Months, MonthsLoaded: sum.MonthsLoaded, MonthsBad: sum.MonthsBad,
		MonthsMissing: sum.MonthsMissing, MonthsStale: sum.MonthsStale, RawChecked: sum.RawChecked,
		RawVerified: sum.RawVerified, RawFailed: sum.RawFailed, RawUnverifiable: sum.RawUnverifiable,
		RawFindings: sum.RawFindings, RawUnvalidated: sum.rawUnvalidated, RawSkipped: report.RawSkipped, LoadError: ia.LoadError}
	for _, month := range ia.Months {
		v.BadRecords += month.Bad
		for reason, n := range month.BadReasons {
			if v.BadReasons == nil {
				v.BadReasons = map[string]int{}
			}
			v.BadReasons[reason] += n
		}
		if month.State != string(MonthLoaded) || month.Bad > 0 {
			v.ProblemMonths = append(v.ProblemMonths, month)
		}
	}
	for _, p := range ia.Raw {
		if p.State == VerifyBad || p.State == AuditUnverifiable {
			v.RawProblems = append(v.RawProblems, p)
		}
	}
	d.Validation = v
	return nil
}

// unknownCoverage is the qualification of a dataset that was not judged.
func unknownCoverage() marketdata.Qualification {
	return marketdata.Qualification{State: marketdata.CoverageUnknown}
}

// timeOrNil is t in UTC, or nil when it is zero.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}
