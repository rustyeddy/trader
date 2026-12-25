package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	mdservice "github.com/rustyeddy/trader/marketdata/service"
)

// ErrInvalidDatasetRequest reports a dataset request of the wrong form: no
// client name, or a series listed twice.
var ErrInvalidDatasetRequest = mdservice.ErrInvalidDatasetRequest

// DatasetRequest is one dataset a client wants: a series, and the first day of
// the history wanted (YYYY-MM-DD).
type DatasetRequest struct {
	SeriesKey
	From string `json:"from"`
}

// Answer is Trader's immediate answer to one requested dataset (ADR-102).
type Answer string

// The answers.
const (
	// AnswerAvailable: held and current; the series is enrolled (active) now.
	AnswerAvailable Answer = "available"
	// AnswerWillAcquire: Trader downloads, builds and validates it in the
	// request's job; the series is pending until that passes.
	AnswerWillAcquire Answer = "will_acquire"
	// AnswerUnsupported: no source Trader has can supply the series.
	AnswerUnsupported Answer = "unsupported"
	// AnswerUnavailable: a source supports it but cannot supply it now, for a
	// reason given (no credential configured, a historical source). Nothing is
	// changed; repeat the request once the reason is gone.
	AnswerUnavailable Answer = "unavailable"
)

// DatasetAnswer is the answer to one requested dataset.
type DatasetAnswer struct {
	DatasetRequest
	Answer Answer `json:"answer"`
	// Reason says why a dataset is unsupported or unavailable, and notes what
	// an available or acquired one lacks, such as history before its first bar.
	Reason string `json:"reason,omitempty"`
	// Enrollment is the series' entry in the store after the request, when it
	// has one.
	Enrollment *Enrollment `json:"enrollment,omitempty"`
}

// RequestAnswers are the immediate answers to a request, and what it changed.
type RequestAnswers struct {
	Client   string          `json:"client"`
	AsOf     time.Time       `json:"as_of"`
	DryRun   bool            `json:"dry_run,omitempty"`
	Datasets []DatasetAnswer `json:"datasets"`
	// Withdrawn are the client's series the request no longer holds: inactive
	// now, nothing of them deleted.
	Withdrawn []Enrollment `json:"withdrawn"`
	// Changed reports whether the store changed (or, with DryRun, would).
	Changed bool `json:"changed"`
}

// Acquiring lists the series the request's job acquires: the will_acquire ones.
func (a RequestAnswers) Acquiring() []SeriesKey {
	var out []SeriesKey
	for _, d := range a.Datasets {
		if d.Answer == AnswerWillAcquire {
			out = append(out, d.SeriesKey)
		}
	}
	return out
}

// RequestReport is a whole request: its answers, the refresh that acquired the
// will_acquire datasets, and each one's terminal result as the manifest
// describes it (coverage, validation, snapshot, enrollment), read after the
// acquisition.
type RequestReport struct {
	Answers  RequestAnswers    `json:"answers"`
	Acquired RefreshReport     `json:"acquired"`
	Results  []ManifestDataset `json:"results"`
}

// RequestConfig is how a request reaches the providers (as a refresh does),
// and whether it only says what it would do.
type RequestConfig struct {
	Refresh RefreshConfig
	DryRun  bool
}

// Request makes Trader's enrolled set follow a client's whole desired set
// (ADR-102) and acquires what it lacks:
//
//  1. Unless DryRun, it takes the refresh lock first; when another refresh or
//     request holds it, it changes nothing and returns ErrRefreshRunning naming
//     the holder.
//  2. It answers each dataset (Answer) and applies the set to the store
//     (mdservice.ApplyRequest): an available series becomes active, one to
//     acquire pending, and the client's series the set no longer holds are
//     withdrawn. answered (may be nil) gets the answers before any download.
//  3. It refreshes the will_acquire series, as a refresh does: a pending one
//     whose acquisition passes becomes active. report (may be nil) gets each
//     series' result. A series that fails stays pending, the nightly refresh
//     retries it, and ErrSeriesRefreshFailed is returned at the end.
//
// With DryRun it returns the answers only and changes nothing. Repeating a
// request launches no new work for a series already acquired. log may be nil.
func Request(ctx context.Context, log *slog.Logger, cfg RequestConfig, client string, datasets []DatasetRequest,
	answered func(RequestAnswers), report func(SeriesRefresh)) (RequestReport, error) {
	return request(ctx, log, newRefreshers(log, cfg.Refresh), cfg, client, datasets, answered, report)
}

func request(ctx context.Context, log *slog.Logger, f refreshers, cfg RequestConfig, client string, datasets []DatasetRequest,
	answered func(RequestAnswers), report func(SeriesRefresh)) (RequestReport, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := cfg.Refresh.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if datasets == nil {
		// A missing or null list is not the empty set: withdrawing everything
		// the client asked for takes an explicit [].
		return RequestReport{}, fmt.Errorf("%w: datasets is required (send [] to withdraw every series the client requested)", ErrInvalidDatasetRequest)
	}
	for i := range datasets {
		datasets[i].SeriesKey = mdservice.NormalSeriesKey(datasets[i].SeriesKey)
		if err := mdservice.ValidateEnrollment(datasets[i].SeriesKey, datasets[i].From); err != nil {
			return RequestReport{}, err
		}
	}
	if !cfg.DryRun {
		release, err := lockRefresh(log, cfg.Refresh.Owner, now)
		if err != nil {
			return RequestReport{}, err
		}
		defer release()
	}

	ans := RequestAnswers{Client: client, AsOf: now, DryRun: cfg.DryRun, Datasets: make([]DatasetAnswer, 0, len(datasets)), Withdrawn: []Enrollment{}}
	var want []Enrollment
	var keep []SeriesKey
	for _, d := range datasets {
		a, w, err := answer(ctx, log, cfg.Refresh, d, now)
		if err != nil {
			return RequestReport{}, err
		}
		switch {
		case w != nil:
			want = append(want, *w)
		case a.Answer == AnswerUnavailable:
			keep = append(keep, d.SeriesKey) // still wanted: not withdrawn
		}
		ans.Datasets = append(ans.Datasets, a)
	}
	out, err := mdservice.ApplyRequest(ctx, client, want, keep, now, cfg.DryRun)
	if err != nil {
		return RequestReport{}, err
	}
	ans.Changed = out.Changed
	ans.Withdrawn = append(ans.Withdrawn, out.Withdrawn...)
	for i := range ans.Datasets {
		for _, e := range out.Series {
			if e.SeriesKey == ans.Datasets[i].SeriesKey {
				e := e
				ans.Datasets[i].Enrollment = &e
			}
		}
	}
	rep := RequestReport{Answers: ans, Acquired: RefreshReport{Results: []SeriesRefresh{}}, Results: []ManifestDataset{}}
	if answered != nil {
		answered(ans)
	}
	acquiring := ans.Acquiring()
	if cfg.DryRun || len(acquiring) == 0 {
		return rep, nil
	}

	only := make(map[SeriesKey]bool, len(acquiring))
	for _, k := range acquiring {
		only[k] = true
	}
	acquired, refreshErr := refreshLocked(ctx, log, f, refreshRun(cfg.Refresh), now, only, nil, report)
	rep.Acquired = acquired
	if refreshErr != nil && !errors.Is(refreshErr, ErrSeriesRefreshFailed) {
		return rep, refreshErr
	}
	enrolled, err := mdservice.ReadEnrolled()
	if err != nil {
		return rep, err
	}
	for _, k := range acquiring {
		inv, err := mdservice.InventorySeries(ctx, k.Source, k.Instrument, k.Interval, now)
		if err != nil {
			return rep, err
		}
		d, err := manifestDataset(ctx, log, inv, now, Audit)
		if err != nil {
			return rep, err
		}
		attach(&d, enrolled.Series)
		rep.Results = append(rep.Results, d)
	}
	return rep, refreshErr
}

// answer judges one requested dataset at now, and returns the entry to apply
// for it: nil for an unsupported or unavailable dataset, which is not changed.
// A held series must pass the manifest's audit (validates) to be available or
// acquired: held data that fails it is unavailable, with how to repair it, since
// a refresh only adds bars after the latest one.
func answer(ctx context.Context, log *slog.Logger, cfg RefreshConfig, d DatasetRequest, now time.Time) (DatasetAnswer, *Enrollment, error) {
	a := DatasetAnswer{DatasetRequest: d}
	if err := supplies(d.SeriesKey); err != nil {
		a.Answer, a.Reason = AnswerUnsupported, err.Error()
		return a, nil, nil
	}
	inv, err := mdservice.InventorySeries(ctx, d.Source, d.Instrument, d.Interval, now)
	if err != nil {
		return a, nil, fmt.Errorf("request %s: %w", d.SeriesKey, err)
	}
	held := !inv.LastBar.IsZero()
	gap, err := mdservice.UnfetchedHistory(d.SeriesKey, d.From, inv.FirstBar, now)
	if err != nil {
		return a, nil, fmt.Errorf("request %s: %w", d.SeriesKey, err)
	}
	var notes []string
	if gap != nil {
		notes = append(notes, fmt.Sprintf("history from %s to %s is not held; it is recorded as unfetched_history for a backfill",
			gap.From, gap.To.Format(time.RFC3339)))
	}
	if held {
		// Held data must pass the audit to be enrolled. A refresh only moves
		// forward from the latest bar, so it cannot repair a problem inside what
		// is held: answer unavailable with what to do, rather than promise an
		// acquisition that cannot pass.
		valid, why, err := validates(ctx, log, inv, now)
		if err != nil {
			return a, nil, fmt.Errorf("request %s: %w", d.SeriesKey, err)
		}
		if !valid {
			a.Answer = AnswerUnavailable
			a.Reason = strings.Join(append(notes, "the held data fails validation ("+why+"), which a refresh cannot repair: "+
				"find the problem months with trader data audit, download and build them again, then repeat the request"), "; ")
			return a, nil, nil
		}
	}
	if d.Source == SourceComposite && !held {
		// A composite starts with Stooq's history, which nothing downloads for it.
		stooq, err := mdservice.InventorySeries(ctx, SourceStooq, d.Instrument, d.Interval, now)
		if err != nil {
			return a, nil, fmt.Errorf("request %s: %w", d.SeriesKey, err)
		}
		if stooq.LastBar.IsZero() {
			a.Answer, a.Reason = AnswerUnavailable, "composite is composed from stooq's history, and none of this series is published: build it first"
			return a, nil, nil
		}
	}
	a.Reason = strings.Join(notes, "; ")
	w := &Enrollment{SeriesKey: d.SeriesKey, From: d.From, UnfetchedHistory: gap}
	switch {
	case d.Source == SourceStooq && held:
		// A historical source: what is held, and valid, is all there is.
		a.Answer, w.State = AnswerAvailable, EnrollmentActive
	case d.Source == SourceStooq:
		a.Answer, a.Reason = AnswerUnavailable, "stooq is a historical source: Trader does not download it, and holds none of this series"
		return a, nil, nil
	case inv.State == mdservice.Current:
		a.Answer, w.State = AnswerAvailable, EnrollmentActive
	case !credentialed(cfg, d.Source):
		a.Answer = AnswerUnavailable
		a.Reason = strings.TrimPrefix(a.Reason+"; credentials not configured for "+d.Source, "; ")
		return a, nil, nil
	default:
		// Not held yet, or held, valid and behind: the refresh downloads what is
		// missing from the latest bar on, then validates it.
		a.Answer, w.State = AnswerWillAcquire, EnrollmentPending
	}
	return a, w, nil
}

// validates reports whether the series' published data passes the audit the
// manifest runs (its validation), and if not, why.
func validates(ctx context.Context, log *slog.Logger, inv mdservice.SeriesInventory, now time.Time) (bool, string, error) {
	if inv.Months == 0 || inv.FirstBar.IsZero() {
		return false, "no canonical bars are published", nil
	}
	// Raw is checked here, in memory: admission writes nothing (a dry run must
	// not, ADR-102) and does not depend on what has been recorded.
	d, err := manifestDataset(ctx, log, inv, now, func(ctx context.Context, log *slog.Logger, req AuditRequest) (AuditReport, error) {
		req.checkRaw = true
		return Audit(ctx, log, req)
	})
	if err != nil {
		return false, "", err
	}
	v := d.Validation
	if v == nil {
		return false, "it could not be audited", nil
	}
	if v.OK {
		return true, "", nil
	}
	var why []string
	if v.LoadError != "" {
		why = append(why, v.LoadError)
	}
	if c := d.Coverage; c != nil && c.GapsUnexplained > 0 {
		why = append(why, fmt.Sprintf("%d unexplained gaps", c.GapsUnexplained))
	}
	for _, n := range []struct {
		n    int
		what string
	}{{v.MonthsBad, "bad months"}, {v.MonthsMissing, "missing months"}, {v.MonthsStale, "stale months"},
		{v.BadRecords, "bad records"}, {v.RawFailed, "raw partitions failing verification"}} {
		if n.n > 0 {
			why = append(why, fmt.Sprintf("%d %s", n.n, n.what))
		}
	}
	if len(why) == 0 {
		why = append(why, "the audit did not pass")
	}
	return false, strings.Join(why, ", "), nil
}

// credentialed reports whether cfg has the credential the source's downloads
// need: OANDA's token for OANDA, Alpaca's keys for Alpaca and composite series.
func credentialed(cfg RefreshConfig, source string) bool {
	switch source {
	case SourceOANDA:
		return cfg.OANDA.Credential != nil
	case SourceAlpaca, SourceComposite:
		return cfg.Alpaca.Credential != nil
	}
	return false
}
