package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// SeriesData describes a trade-price series (a Stooq one) from its files, for a
// report: what the bars are, how past prices were adjusted (ADR-073) and the one
// snapshot the series was built from (ADR-095).
type SeriesData struct {
	// PriceBasis is "trade": the bars have no bid, ask or mid.
	PriceBasis         string `json:"price_basis"`
	Currency           string `json:"currency"`
	VolumeUnit         string `json:"volume_unit"`
	Adjustment         string `json:"adjustment"`
	AdjustmentEvidence string `json:"adjustment_evidence"`
	AvailabilityPolicy string `json:"availability_policy"`
	Calendar           string `json:"calendar"`
	// SnapshotFingerprint and SnapshotAsOf identify the input the series was
	// built from and the date it was obtained.
	SnapshotFingerprint string `json:"snapshot_fingerprint"`
	SnapshotAsOf        string `json:"snapshot_as_of"`
	// Feed is the provider's data feed ("sip" for alpaca); absent for a source
	// with one feed.
	Feed string `json:"feed,omitempty"`
	// Version is the published version that was read (ADR-098); absent for a
	// series read where it was before versions.
	Version string `json:"version,omitempty"`
	// Composition is a composed series' identity (ADR-100): each input's source,
	// feed, snapshot and version, the cutover and the rebase rule and factor.
	// Absent for a series from one provider.
	Composition Composition `json:"composition,omitzero"`
	// DerivedFrom is the published series a derived series was computed from (CME
	// daily bars, ADR-103): its interval and version. Absent for any other.
	DerivedFrom Derivation `json:"derived_from,omitzero"`
}

// Qualification is the coverage state of a selection and its evidence, as the
// public model defines it (marketdata.Qualification).
type Qualification = marketdata.Qualification

// SeriesStatus is what one instrument's load came to, for a report.
type SeriesStatus struct {
	Instrument string `json:"instrument"`
	// Data describes a trade-price series; absent for quote data (OANDA).
	Data   *SeriesData  `json:"data,omitempty"`
	Months []AuditMonth `json:"months"`
	// Bars counts the bars of the loaded series; zero when the load was refused.
	Bars int `json:"bars"`
	// FirstBar and LastBar are when the first and the last bar observed in the
	// range open, UTC: the coverage. Both are null when no bar was observed. When
	// the load was refused they are still the bounds of the bars read from the
	// months that could be used, so a report shows where the data is.
	FirstBar *time.Time `json:"first_bar"`
	LastBar  *time.Time `json:"last_bar"`
	Gaps     []AuditGap `json:"gaps"`
	// LoadError is why the series could not be loaded as asked, if it could not.
	LoadError string `json:"load_error,omitempty"`
}

// StatusSummary counts the months, bars and gaps of a report, over every
// instrument.
type StatusSummary struct {
	Months          int `json:"months"`
	MonthsLoaded    int `json:"months_loaded"`
	MonthsBad       int `json:"months_bad"`
	MonthsMissing   int `json:"months_missing"`
	MonthsStale     int `json:"months_stale"`
	Bars            int `json:"bars"`
	GapsUnexplained int `json:"gaps_unexplained"`
	GapsClosure     int `json:"gaps_known_closure"`
	GapsKnownHole   int `json:"gaps_known_hole"`
}

// StatusReport is the result of Status: machine-readable as it is (it marshals to
// JSON), and what a transport formats for people.
type StatusReport struct {
	Source       string         `json:"source"`
	Interval     string         `json:"interval"`
	From         time.Time      `json:"from"`
	To           time.Time      `json:"to"`
	AllowBad     bool           `json:"allow_bad"`
	AllowMissing bool           `json:"allow_missing"`
	Instruments  []SeriesStatus `json:"instruments"`
	Summary      StatusSummary  `json:"summary"`
	// OK is true when every instrument loaded as asked.
	OK bool `json:"ok"`
}

// Status loads req (LoadSeries) and reports, per instrument, every month's state,
// the bar count, the interior gaps and, for a trade-price series, what its files
// say about the data; and the counts over all of them. It defines no rule of its
// own. The error is LoadSeries': with ErrNotLoadable the report is complete; a
// request that cannot run returns an empty report; on cancellation the report
// holds the instruments loaded before it. Nothing is written. log may be nil.
// A status describes what the files hold, so it always reads as recorded,
// whatever req.AsRecorded says.
func Status(ctx context.Context, log *slog.Logger, req LoadRequest) (StatusReport, error) {
	req.AsRecorded = true
	results, err := LoadSeries(ctx, log, req)
	if len(results) == 0 {
		return StatusReport{}, err
	}
	source, _ := readableSource(req.Source, req.Instruments, req.Interval) // LoadSeries accepted it
	report := StatusReport{Source: source, Interval: req.Interval, From: req.From.UTC(), To: req.To.UTC(),
		AllowBad: req.AllowBad, AllowMissing: req.AllowMissing, Instruments: []SeriesStatus{}, OK: err == nil}
	for _, r := range results {
		report.Instruments = append(report.Instruments, report.Summary.add(r))
	}
	return report, err
}

// add counts one instrument's load and returns it as a report shows it.
func (s *StatusSummary) add(r SeriesResult) SeriesStatus {
	st := SeriesStatus{Instrument: r.Instrument, Data: seriesData(r.Data), Months: []AuditMonth{}, Gaps: []AuditGap{}}
	for _, m := range r.Months {
		st.Months = append(st.Months, AuditMonth{Year: m.Year, Month: int(m.Month), State: string(m.State), Path: m.Path,
			Good: m.Good, Bad: m.Bad, Reason: m.Reason, BadReasons: m.BadReasons})
		s.Months++
		switch m.State {
		case MonthLoaded:
			s.MonthsLoaded++
		case MonthBad:
			s.MonthsBad++
		case MonthMissing:
			s.MonthsMissing++
		case MonthStale:
			s.MonthsStale++
		}
	}
	for _, g := range r.Gaps {
		st.Gaps = append(st.Gaps, AuditGap{Kind: string(g.Kind), Start: g.Start, End: g.End, Bars: g.Bars})
		switch g.Kind {
		case GapUnexplained:
			s.GapsUnexplained++
		case GapKnownHole:
			s.GapsKnownHole++
		default:
			s.GapsClosure++
		}
	}
	if !r.FirstBar.IsZero() {
		first, last := r.FirstBar.UTC(), r.LastBar.UTC()
		st.FirstBar, st.LastBar = &first, &last
	}
	if r.Err != nil {
		st.LoadError = r.Err.Error()
	} else {
		st.Bars = len(r.Series.Bars)
		s.Bars += st.Bars
	}
	return st
}

// seriesData is d for a report, or nil for quote data.
func seriesData(d *DataInfo) *SeriesData {
	if d == nil {
		return nil
	}
	return &SeriesData{PriceBasis: d.PriceBasis, Currency: d.Currency, VolumeUnit: d.VolumeUnit, Adjustment: d.Adjustment,
		AdjustmentEvidence: d.AdjustmentEvidence, AvailabilityPolicy: d.AvailabilityPolicy, Calendar: d.Calendar,
		SnapshotFingerprint: d.SnapshotFingerprint, SnapshotAsOf: d.SnapshotAsOf, Feed: d.Feed, Version: d.Version,
		Composition: d.Composition, DerivedFrom: d.DerivedFrom}
}
