package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/internal/clock"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// ErrAuditFailed reports that Audit finished and found the data not sound: a month
// that is stale, bad or missing (unless allowed), a gap the calendar does not
// explain (unless allowed), or a canonical file that disagrees with its raw. The
// AuditReport returned with it is complete.
var ErrAuditFailed = errors.New("service: audit failed")

// AuditRequest asks for the audit of every instrument's canonical data from one
// source at one interval over [From, To). Source is SourceOANDA (the default when
// empty) or SourceStooq. AllowBad and AllowMissing mean what they do for a
// load: they accept months with bad records, and months with no file or bars
// missing that the calendar does not explain. Sample, when positive, limits the
// raw cross-check to that many months per instrument (see VerifyRequest); the
// months and gaps are always checked over the whole range, and the coverage state
// (InstrumentAudit.Qualification) covers every month from the recorded
// validation (#846), whatever the sample.
type AuditRequest struct {
	Source       string
	Instruments  []string
	Interval     string
	From, To     time.Time
	AllowBad     bool
	AllowMissing bool
	Sample       int
	// observedOnly judges the data held and not how far it reaches: the manifest
	// audits whole months and reports freshness on its own.
	observedOnly bool
	// checkRaw makes such an audit check raw itself instead of taking the
	// recorded validation: admission of a dataset request (validates), which
	// writes nothing and must not depend on what a sweep has recorded.
	checkRaw bool
}

// AuditMonth is what one month's canonical file came to (see MonthStatus), in
// an audit or a status report.
type AuditMonth struct {
	Year   int    `json:"year"`
	Month  int    `json:"month"`
	State  string `json:"state"`
	Path   string `json:"path"`
	Good   int    `json:"good"`
	Bad    int    `json:"bad"`
	Reason string `json:"reason,omitempty"`
	// BadReasons counts the bad records by reason (duplicate, incomplete,
	// non-session and the rest); absent when there are none.
	BadReasons map[string]int `json:"bad_reasons,omitempty"`
}

// AuditGap is a run of missing bars inside the series (see Gap): "closure" for a
// year-end holiday (bars after the last one are a MissingTail), "known_hole" for a run on the reviewed list of bars the provider
// does not have, "unexplained" for anything else. Weekends are not reported.
type AuditGap struct {
	Kind  string    `json:"kind"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Bars  int       `json:"bars"`
}

// AuditFinding is one disagreement between a canonical file and its raw.
type AuditFinding struct {
	Kind   string     `json:"kind"`
	Time   *time.Time `json:"time,omitempty"`
	RawRow int        `json:"raw_row,omitempty"`
	Detail string     `json:"detail"`
}

// The raw states of an audit, those of a verification plus AuditUnverifiable.
const (
	// AuditUnverifiable: there is a canonical file for the month and no raw
	// partition to check it against. It fails the audit: it cannot be certified.
	AuditUnverifiable = "unverifiable"
)

// AuditPartition is the raw cross-check of one month (see PartitionVerification).
type AuditPartition struct {
	Year      int            `json:"year"`
	Month     int            `json:"month"`
	Path      string         `json:"path,omitempty"`
	State     string         `json:"state"`
	RawRows   int            `json:"raw_rows"`
	Bars      int            `json:"bars"`
	Bad       int            `json:"bad"`
	Explained map[string]int `json:"explained,omitempty"`
	Findings  []AuditFinding `json:"findings,omitempty"`
	Omitted   int            `json:"omitted_findings,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// InstrumentAudit is everything found for one instrument: its load, as Status
// reports it, and the raw cross-check.
type InstrumentAudit struct {
	SeriesStatus
	// Qualification is the coverage state of the selection (#840), whatever
	// AllowBad, AllowMissing and Sample say. Its raw evidence is the recorded
	// validation (#846), not Raw, so the two can differ when a file changed since
	// it was validated. It does not change OK.
	Qualification marketdata.Qualification `json:"qualification"`
	Raw           []AuditPartition         `json:"raw"`
	// MissingTail is the bars expected after the last observed one; absent when
	// there are none. It fails the audit unless AllowMissing.
	MissingTail *MissingTail `json:"missing_tail,omitempty"`
	// SpreadShifts are the lasting changes of the quoted spread in the range
	// (marketdata.SpreadShifts). They are a warning: they never fail the audit.
	// Absent when there are none, and not judged for a trade-price series.
	SpreadShifts []SpreadShiftInfo `json:"spread_shifts,omitempty"`
	// OK is true when nothing about this instrument fails the audit.
	OK bool `json:"ok"`
	// Suspect is the suspect observations of the loaded bars (#841): a heuristic
	// for review, never proof of a bad price. It changes neither OK nor the exit
	// code. Absent when they are not judged: SuspectNotJudged says why for an
	// OANDA instrument, and AuditReport.SuspectSkipped for a trade-price source.
	Suspect          *AuditSuspect `json:"suspect_observations,omitempty"`
	SuspectNotJudged string        `json:"suspect_not_judged,omitempty"`
}

// AuditSummary counts what the audit found, over every instrument.
type AuditSummary struct {
	StatusSummary
	RawVerified int `json:"raw_verified"`
	RawFailed   int `json:"raw_failed"`
	RawNoRaw    int `json:"raw_no_raw"`
	// RawUnverifiable counts months that have a canonical file but no raw to check
	// it against; each fails the audit.
	RawUnverifiable int `json:"raw_unverifiable"`
	// RawChecked counts the months cross-checked against raw (all of them, unless
	// the audit was sampled).
	RawChecked     int `json:"raw_checked"`
	RawNoCanonical int `json:"raw_no_canonical"`
	RawFindings    int `json:"raw_findings"`
	// rawUnvalidated counts canonical months with no validation on record of the
	// file read; only the manifest's audit, which reads the record, has any.
	rawUnvalidated     int
	InstrumentsFailing int `json:"instruments_failing"`
	// Suspect adds up the instruments' suspect observations; absent when the
	// audit does not judge them (see AuditReport.SuspectSkipped).
	Suspect *AuditSuspectSummary `json:"suspect_observations,omitempty"`
}

// AuditReport is the result of Audit: machine-readable as it is (it marshals to
// JSON), and what a transport formats for people.
type AuditReport struct {
	Source       string    `json:"source"`
	Interval     string    `json:"interval"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	AllowBad     bool      `json:"allow_bad"`
	AllowMissing bool      `json:"allow_missing"`
	Sample       int       `json:"sample"`
	// RawSkipped says why the raw cross-check was not run, when it was not: a
	// Stooq or Alpaca series is built from one snapshot, not per raw partition.
	RawSkipped  string            `json:"raw_skipped,omitempty"`
	Instruments []InstrumentAudit `json:"instruments"`
	Summary     AuditSummary      `json:"summary"`
	OK          bool              `json:"ok"`
	// SuspectSkipped says why suspect observations were not judged, when they were
	// not: a trade-price series has no quotes.
	SuspectSkipped string `json:"suspect_skipped,omitempty"`
}

// Audit is the operator's integrity check of one source's canonical data. For each
// instrument it combines what the other use cases look at one by one, so the
// operator has one answer:
//
//   - every month's state: loaded, bad, missing or stale (a file from another
//     build, whose raw fingerprint, builder, validator and availability policy are
//     the file's own manifest);
//   - the bars missing inside the series against the market calendar: for OANDA
//     weekends are not reported, year-end holidays are known closures, anything
//     else is unexplained; for Stooq weekends and exchange holidays are not
//     reported and a missing session is unexplained (see LoadSeries);
//   - each canonical file against the raw partition it was built from. A month
//     with a canonical file and no raw cannot be certified and fails the audit
//     ("unverifiable"); a month with neither is the missing month above. Raw-row
//     accounting, exact prices and volume, bad-record reasons, fingerprint, and
//     canonical validity such as duplicate or out-of-order times and invalid OHLC
//     (see VerifyCanonical). OANDA only: a Stooq series has no raw partitions,
//     so the cross-check is skipped and the report says so (RawSkipped); its
//     duplicate dates and other rejected rows are the bad records of its months.
//
// It also reports the spread shifts in the range (SpreadShifts), as a warning
// that never fails it, and, for OANDA quotes, the suspect observations of the loaded
// bars (Suspect, #841; ADR-090 section 12), a heuristic that never fails it either. It reuses those rules and defines none of its own. A report is always returned
// with ErrAuditFailed when the data is not sound; a request that cannot run, or
// cancellation, returns the error alone. Nothing is written. log may be nil.
func Audit(ctx context.Context, log *slog.Logger, req AuditRequest) (AuditReport, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if len(req.Instruments) == 0 {
		return AuditReport{}, errors.New("audit: no instrument")
	}
	if !req.To.After(req.From) {
		return AuditReport{}, errors.New("audit: --to must be after --from")
	}
	if req.Sample < 0 {
		return AuditReport{}, errors.New("audit: --sample must not be negative")
	}
	source, err := readableSource(req.Source, req.Instruments, req.Interval)
	if err != nil {
		return AuditReport{}, fmt.Errorf("audit: %w", err)
	}
	report := AuditReport{Source: source, Interval: req.Interval, From: req.From.UTC(), To: req.To.UTC(),
		AllowBad: req.AllowBad, AllowMissing: req.AllowMissing, Sample: req.Sample, OK: true}
	if !req.observedOnly {
		if report.SuspectSkipped = suspectSkipped(source); report.SuspectSkipped == "" {
			report.Summary.Suspect = &AuditSuspectSummary{}
		}
	}
	if tradeSource(source) {
		report.RawSkipped = "the " + source + " series is built from one snapshot, not raw partition by partition; its snapshot is named in each instrument's data"
	}

	for _, symbol := range req.Instruments {
		if err := ctx.Err(); err != nil {
			return AuditReport{}, err
		}
		loaded, lerr := LoadSeries(ctx, log, LoadRequest{Source: source, Instruments: []string{symbol}, Interval: req.Interval,
			From: req.From, To: req.To, AllowBad: req.AllowBad, AllowMissing: req.AllowMissing,
			AsRecorded: true}) // an audit judges what the files hold
		if cerr := ctx.Err(); cerr != nil {
			return AuditReport{}, cerr
		}
		if len(loaded) == 0 { // the request itself was refused
			return AuditReport{}, lerr
		}
		r := loaded[0]
		ia := InstrumentAudit{SeriesStatus: report.Summary.add(r), Raw: []AuditPartition{}, OK: r.Err == nil}
		if r.Err == nil && tradeSource(source) && !req.AllowMissing && r.FirstBar.IsZero() {
			if reason := noCoverage(source, symbol, req.Interval, req.From, req.To, clock.Clock()); reason != "" {
				ia.LoadError, ia.OK = reason, false
			}
		}
		if !req.observedOnly {
			tail, err := auditTail(req, source, r)
			if err != nil { // the bars expected cannot be told: fail closed
				ia.LoadError, ia.OK = fmt.Sprintf("the bars expected after the last one cannot be judged: %v", err), false
			}
			if ia.MissingTail = tail; tail != nil && !req.AllowMissing {
				ia.OK = false
			}
		}
		if !req.observedOnly && r.Err == nil {
			ia.SpreadShifts = spreadShiftInfos(r.Series.Bars, time.Time{}, time.Time{})
		}
		if report.Summary.Suspect != nil {
			auditSuspects(req.Interval, r, &ia, report.Summary.Suspect)
		}
		// Read once: the manifest's validation and coverage state come from the
		// same records.
		records := recorded(log, source, symbol, req.Interval)
		if source == SourceOANDA {
			if req.observedOnly && !req.checkRaw { // the manifest: a read, which opens no raw file
				err = recordedCrossCheck(ctx, r, records, &ia, &report.Summary)
			} else {
				err = crossCheck(ctx, log, req, r, &ia, &report.Summary)
			}
			if err != nil {
				return AuditReport{}, err
			}
		}
		if ia.Qualification, err = qualifyAudit(ctx, log, req, source, r, records); err != nil {
			return AuditReport{}, err
		}
		if !ia.OK {
			report.OK = false
			report.Summary.InstrumentsFailing++
		}
		report.Instruments = append(report.Instruments, ia)
	}
	if !report.OK {
		return report, fmt.Errorf("%w: %d of %d instruments", ErrAuditFailed, report.Summary.InstrumentsFailing, len(report.Instruments))
	}
	return report, nil
}

// qualifyAudit is the coverage state of one instrument's audit (qualify), from
// the audit's load, or from a permissive one when that load failed, and from the
// recorded validation, never from the audit's own cross-check. Only cancellation
// is an error.
func qualifyAudit(ctx context.Context, log *slog.Logger, req AuditRequest, source string, r SeriesResult,
	records mdservice.Validations) (marketdata.Qualification, error) {
	got := mdservice.LoadResult{Months: r.Months, Gaps: r.Gaps, Data: r.Data, FirstBar: r.FirstBar, LastBar: r.LastBar}
	if r.Err != nil { // the gaps may not have been judged: read all that can be
		var err error
		got, err = mdservice.Load(ctx, mdservice.LoadRequest{Source: source, Instrument: r.Instrument, Interval: req.Interval,
			From: req.From, To: req.To, AllowBad: true, AllowMissing: true, SkipStale: true, AsRecorded: true})
		if cerr := ctx.Err(); cerr != nil {
			return marketdata.Qualification{}, cerr
		}
		switch {
		case errors.Is(err, mdservice.ErrMixedSeries):
			return marketdata.Qualification{State: marketdata.CoverageInvalid}, nil
		case err != nil:
			return marketdata.Qualification{State: marketdata.CoverageUnknown}, nil
		}
	}
	return qualify(ctx, mdservice.QualifyRequest{Source: source, Instrument: r.Instrument, Interval: req.Interval,
		From: req.From.UTC(), To: req.To.UTC(), AsOf: clock.Clock(), ObservedOnly: req.observedOnly}, got, records)
}

// auditTail is the missing tail of one instrument's load. A stale month, or a bad
// one not allowed, holds bars the load did not read: where the data ends is then
// unknown, and the month already fails the audit.
func auditTail(req AuditRequest, source string, r SeriesResult) (*MissingTail, error) {
	for _, m := range r.Months {
		if m.State == MonthStale || (m.State == MonthBad && !req.AllowBad) {
			return nil, nil
		}
	}
	// Trade data of a series with no profile (a wrongly labelled file) has no
	// calendar. With missing data allowed the tail decides nothing, so it is left
	// out; a strict audit still fails closed below.
	if req.AllowMissing && r.Data != nil && !mdservice.SupportsSeries(source, r.Instrument, req.Interval) {
		return nil, nil
	}
	return missingTail(mdservice.MissingTailRequest{Source: source, Instrument: r.Instrument, Interval: req.Interval,
		Data: r.Data, From: req.From, To: req.To, LastBar: r.LastBar, AsOf: clock.Clock()}, r.Months)
}

// noCoverage is why a strict audit of a trade-price series that observed no bar
// in [from, to) fails, or "" when the range expects no session by now (only
// weekends, exchange closures, or sessions not yet available): Load judges only
// the gaps between bars, so an empty range would otherwise pass. A range the US
// equity calendar does not cover cannot be judged and fails too.
func noCoverage(source, instrument, interval string, from, to, now time.Time) string {
	open, ok, err := mdservice.SeriesFirstExpectedSession(source, instrument, interval, from, to, now)
	switch {
	case err != nil:
		return fmt.Sprintf("no bars, and the sessions expected cannot be judged: %v", err)
	case ok:
		return fmt.Sprintf("no bars, but the range expects the session opening %s", open.UTC().Format(time.RFC3339))
	}
	return ""
}

// crossCheck checks each canonical month of r against its OANDA raw partition
// (VerifyCanonical), adds the results to ia and sum, and fails ia when a month
// disagrees or cannot be certified. Only a check that could not run is an error.
func crossCheck(ctx context.Context, log *slog.Logger, req AuditRequest, r SeriesResult, ia *InstrumentAudit, sum *AuditSummary) error {
	hasCanonical := map[[2]int]bool{}
	for _, m := range r.Months {
		hasCanonical[[2]int{m.Year, int(m.Month)}] = m.State != MonthMissing
	}
	verr := VerifyCanonical(ctx, log, VerifyRequest{Instruments: []string{r.Instrument}, Interval: req.Interval,
		From: req.From, To: req.To, Sample: req.Sample}, func(p PartitionVerification) {
		ap := auditPartition(p)
		sum.RawChecked++
		sum.RawFindings += len(p.Findings) + p.Omitted
		if p.State == VerifyNoRaw && hasCanonical[[2]int{p.Year, int(p.Month)}] {
			ap.State = AuditUnverifiable
			sum.RawUnverifiable++
			ia.OK = false
		}
		ia.Raw = append(ia.Raw, ap)
		switch p.State {
		case VerifyOK:
			sum.RawVerified++
		case VerifyBad:
			sum.RawFailed++
			ia.OK = false
		case VerifyNoRaw:
			if ap.State != AuditUnverifiable {
				sum.RawNoRaw++
			}
		case VerifyNoCanonical:
			sum.RawNoCanonical++
		}
	})
	if verr != nil && !errors.Is(verr, ErrVerifyFailed) {
		return verr
	}
	return nil
}

func auditPartition(p PartitionVerification) AuditPartition {
	ap := AuditPartition{Year: p.Year, Month: int(p.Month), Path: p.Path, State: p.State, RawRows: p.RawRows,
		Bars: p.Bars, Bad: p.Bad, Explained: p.Explained, Omitted: p.Omitted}
	if p.Err != nil {
		ap.Error = p.Err.Error()
	}
	ap.Findings = auditFindings(p.Findings)
	return ap
}

func auditFindings(findings []Finding) []AuditFinding {
	var out []AuditFinding
	for _, f := range findings {
		af := AuditFinding{Kind: string(f.Kind), RawRow: f.RawRow, Detail: f.Detail}
		if !f.Time.IsZero() {
			t := f.Time.UTC()
			af.Time = &t
		}
		out = append(out, af)
	}
	return out
}
