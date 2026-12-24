package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
)

// The enrolled-series store's types, as the market-data domain service defines
// them (#805).
type (
	SeriesKey       = mdservice.SeriesKey
	Enrollment      = mdservice.Enrollment
	Enrolled        = mdservice.Enrolled
	EnrollmentState = mdservice.EnrollmentState
	RefreshRecord   = mdservice.RefreshRecord
	RefreshResult   = mdservice.RefreshResult
	HistoryGap      = mdservice.HistoryGap
)

// The enrollment states and refresh results.
const (
	EnrollmentActive   = mdservice.Active
	EnrollmentInactive = mdservice.Inactive
	EnrollmentPending  = mdservice.Pending
	RefreshOK          = mdservice.RefreshOK
	RefreshFailed      = mdservice.RefreshFailed
	RefreshSkipped     = mdservice.RefreshSkipped
	RefreshIncomplete  = mdservice.RefreshIncomplete
)

var (
	// ErrNotEnrolled reports a series the store has no entry for.
	ErrNotEnrolled = mdservice.ErrNotEnrolled
	// ErrInvalidEnrollment reports a series or history start of the wrong form.
	ErrInvalidEnrollment = mdservice.ErrInvalidEnrollment
	// ErrUnsupportedSeries reports a series no configured source can supply.
	ErrUnsupportedSeries = errors.New("service: no source supplies the series")
	// ErrRefreshRunning reports that another refresh holds the refresh lock.
	ErrRefreshRunning = mdservice.ErrRefreshRunning
	// ErrSeriesRefreshFailed reports that one or more enrolled series failed
	// to refresh.
	ErrSeriesRefreshFailed = errors.New("service: series failed to refresh")
)

// ReadEnrolled returns the enrolled-series store.
func ReadEnrolled() (Enrolled, error) { return mdservice.ReadEnrolled() }

// Enroll asks Trader to keep a series current: it checks that a source can
// supply the series, then adds it to the store as active (or reactivates it).
// It reports changed false when the series was already active from the same
// start. The history is downloaded by the next refresh.
func Enroll(ctx context.Context, e Enrollment, now time.Time) (Enrollment, bool, error) {
	if err := supplies(e.SeriesKey); err != nil {
		return Enrollment{}, false, err
	}
	return mdservice.Enroll(ctx, e, now)
}

// Withdraw stops refreshing a series. Nothing of it is deleted.
func Withdraw(ctx context.Context, key SeriesKey, now time.Time) (Enrollment, error) {
	return mdservice.Withdraw(ctx, key, now)
}

// supplies reports whether a source Trader can refresh supplies the series:
// OANDA at h1 or d1 (the intervals BuildCanonical builds), a trade series whose
// market rules Trader has (Stooq, Alpaca), or a composed series.
func supplies(k SeriesKey) error {
	switch k.Source {
	case SourceOANDA:
		if k.Interval != "h1" && k.Interval != "d1" {
			return fmt.Errorf("%w: oanda %s: only h1 and d1 are built", ErrUnsupportedSeries, k.Interval)
		}
		if err := (oanda.PartitionKey{Symbol: k.Instrument, Interval: oanda.RawInterval(k.Interval), Year: 2000, Month: time.January}).Validate(); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrUnsupportedSeries, k, err)
		}
		return nil
	case SourceStooq, SourceAlpaca:
		if mdservice.SupportsSeries(k.Source, k.Instrument, k.Interval) {
			return nil
		}
	case SourceComposite:
		if mdservice.Composes(k.Source, k.Instrument, k.Interval) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrUnsupportedSeries, k)
}

// RefreshAction is what a refresh does for one series.
type RefreshAction string

// The refresh actions.
const (
	// ActionDownload downloads the series from its watermark and builds it.
	ActionDownload RefreshAction = "download"
	// ActionNone leaves a current series alone.
	ActionNone RefreshAction = "none"
	// ActionSkip leaves a series whose source the refresh does not update.
	ActionSkip RefreshAction = "skip"
)

// RefreshItem is the download plan for one active series.
type RefreshItem struct {
	SeriesKey
	// Enrollment is the series' state in the store: active, or pending (being
	// acquired), which the refresh activates only once its data validates.
	Enrollment EnrollmentState `json:"enrollment"`
	Action     RefreshAction   `json:"action"`
	// State, LastBar and Expected are the series as Inventory judges it before
	// the refresh: its state, when its latest canonical bar opens, and when the
	// latest bar the calendar expects opens. LastBar is the watermark.
	State    mdservice.SeriesState `json:"state"`
	LastBar  time.Time             `json:"last_bar,omitzero"`
	Expected time.Time             `json:"expected,omitzero"`
	// From and To bound what ActionDownload fetches, [From, To). A source that
	// publishes whole histories (Alpaca, composite) is fetched whole; From is
	// then its watermark, for the record.
	From time.Time `json:"from,omitzero"`
	To   time.Time `json:"to,omitzero"`
	// Reason says why a series is skipped.
	Reason string `json:"reason,omitempty"`
}

// RefreshPlan is the download plan: one item per active or pending series, in
// the store's order. Inactive series are not refreshed and are not in it.
type RefreshPlan struct {
	AsOf  time.Time     `json:"as_of"`
	Items []RefreshItem `json:"items"`
}

// PlanRefresh says what a refresh at now would do for each active series, and
// each pending one (a requested series still being acquired, ADR-102), without
// downloading or writing anything.
func PlanRefresh(ctx context.Context, now time.Time) (RefreshPlan, error) {
	return planRefresh(ctx, now, nil)
}

// planRefresh is PlanRefresh limited to the series in only, when only is not nil.
func planRefresh(ctx context.Context, now time.Time, only map[SeriesKey]bool) (RefreshPlan, error) {
	now = now.UTC()
	enrolled, err := mdservice.ReadEnrolled()
	if err != nil {
		return RefreshPlan{}, err
	}
	plan := RefreshPlan{AsOf: now, Items: []RefreshItem{}}
	for _, e := range enrolled.Series {
		if (e.State != EnrollmentActive && e.State != EnrollmentPending) || (only != nil && !only[e.SeriesKey]) {
			continue
		}
		inv, err := mdservice.InventorySeries(ctx, e.Source, e.Instrument, e.Interval, now)
		if err != nil {
			return RefreshPlan{}, fmt.Errorf("plan %s: %w", e.SeriesKey, err)
		}
		plan.Items = append(plan.Items, planItem(e, inv, now))
	}
	return plan, nil
}

func planItem(e Enrollment, inv mdservice.SeriesInventory, now time.Time) RefreshItem {
	it := RefreshItem{SeriesKey: e.SeriesKey, Enrollment: e.State, State: inv.State, LastBar: inv.LastBar, Expected: inv.Expected}
	switch {
	case e.Source == SourceStooq:
		it.Action, it.Reason = ActionSkip, "stooq is a historical source; it is not refreshed"
	case inv.State == mdservice.Current:
		it.Action = ActionNone
	default:
		it.Action, it.To = ActionDownload, now
		it.From = inv.LastBar
		if it.From.IsZero() {
			// No canonical bar yet: the whole history wanted.
			it.From, _ = time.Parse(time.DateOnly, e.From)
		}
	}
	return it
}

// RefreshConfig is what the transport decides about reaching the providers.
// A provider with no credential cannot be refreshed: its series fail, naming the
// missing credential, and the others go on.
type RefreshConfig struct {
	OANDA  ProviderConfig
	Alpaca AlpacaConfig
	// Now is when the refresh runs and freshness is judged; zero means now.
	Now time.Time
	// Owner names the process in the refresh lock, such as "pid 4242 on host";
	// the transport knows it.
	Owner string
	// Run identifies this refresh run in every attempt it records
	// (RefreshRecord.Run); empty means one is generated.
	Run string
}

// SeriesRefresh is what refreshing one series came to.
type SeriesRefresh struct {
	SeriesKey
	Action RefreshAction `json:"action"`
	Record RefreshRecord `json:"record"`
}

// RefreshReport is a whole refresh: its plan and one result per planned series.
type RefreshReport struct {
	Plan    RefreshPlan     `json:"plan"`
	Results []SeriesRefresh `json:"results"`
}

// Refresh brings every active series up to date (#805): it plans as
// PlanRefresh does, then for each series downloads from its watermark, builds,
// validates and publishes, and records the attempt in the store. A series that
// fails keeps its last usable snapshot published; the others go on, and
// ErrSeriesRefreshFailed is returned at the end. Only one refresh runs at a time,
// across processes: another one returns ErrRefreshRunning. plan (may be nil) gets
// the plan before any download, and report (may be nil) each series' result.
// log may be nil.
func Refresh(ctx context.Context, log *slog.Logger, cfg RefreshConfig, plan func(RefreshPlan), report func(SeriesRefresh)) (RefreshReport, error) {
	return refreshEnrolled(ctx, log, newRefreshers(log, cfg), cfg.Owner, refreshRun(cfg), cfg.Now, plan, report)
}

// refreshRun is the run id of cfg, generated when it names none.
func refreshRun(cfg RefreshConfig) string {
	if cfg.Run != "" {
		return cfg.Run
	}
	return NewRefreshRun(cfg.Now)
}

// newRefreshers builds each provider's client from cfg when a series first
// needs it.
func newRefreshers(log *slog.Logger, cfg RefreshConfig) refreshers {
	return refreshers{oanda: func() (CandleFetcher, error) {
		if cfg.OANDA.Credential == nil {
			return nil, errors.New("no OANDA credential")
		}
		return oanda.NewClient(oanda.ClientConfig{BaseURL: cfg.OANDA.BaseURL, Credential: cfg.OANDA.Credential,
			Logger: log, MinRequestInterval: cfg.OANDA.RequestGap})
	}, alpaca: func() (AlpacaFetcher, error) {
		if cfg.Alpaca.Credential == nil {
			return nil, errors.New("no Alpaca credential")
		}
		return alpacaClient(cfg.Alpaca)
	}}
}

// refreshers build each provider's client when a series first needs it, so a
// refresh with only OANDA series never needs Alpaca's keys.
type refreshers struct {
	oanda  func() (CandleFetcher, error)
	alpaca func() (AlpacaFetcher, error)
}

func refreshEnrolled(ctx context.Context, log *slog.Logger, f refreshers, owner, run string, now time.Time, planned func(RefreshPlan), report func(SeriesRefresh)) (RefreshReport, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	release, err := lockRefresh(log, owner, now)
	if err != nil {
		return RefreshReport{}, err
	}
	defer release()
	return refreshLocked(ctx, log, f, run, now, nil, planned, report)
}

// refreshLocked is the refresh of the enrolled series in only (all when nil),
// by a caller that holds the refresh lock.
func refreshLocked(ctx context.Context, log *slog.Logger, f refreshers, run string, now time.Time, only map[SeriesKey]bool, planned func(RefreshPlan), report func(SeriesRefresh)) (RefreshReport, error) {
	plan, err := planRefresh(ctx, now, only)
	if err != nil {
		return RefreshReport{}, err
	}
	if planned != nil {
		planned(plan)
	}
	out := RefreshReport{Plan: plan, Results: []SeriesRefresh{}}
	var oc CandleFetcher
	var ac AlpacaFetcher
	failed := 0
	for _, it := range plan.Items {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rec := RefreshRecord{Started: time.Now().UTC(), Result: RefreshOK, Run: run}
		var stepErr error
		switch it.Action {
		case ActionSkip:
			rec.Result, rec.Error = RefreshSkipped, it.Reason
		case ActionDownload:
			switch it.Source {
			case SourceOANDA:
				if oc == nil {
					oc, stepErr = f.oanda()
				}
				if stepErr == nil {
					stepErr = refreshOANDA(ctx, log, oc, it, now)
				}
			case SourceAlpaca, SourceComposite:
				if ac == nil {
					ac, stepErr = f.alpaca()
				}
				if stepErr == nil {
					stepErr = refreshTrade(ctx, log, ac, it, now)
				}
			default:
				stepErr = fmt.Errorf("%w: %s", ErrUnsupportedSeries, it.SeriesKey)
			}
		}
		if stepErr != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			rec.Result, rec.Error = RefreshFailed, stepErr.Error()
			failed++
			log.Warn("refresh failed", "series", it.String(), "err", stepErr)
		}
		after, err := mdservice.InventorySeries(ctx, it.Source, it.Instrument, it.Interval, now)
		if err != nil {
			return out, err
		}
		rec.Ended, rec.FirstBar, rec.LastBar, rec.State = time.Now().UTC(), after.FirstBar, after.LastBar, after.State
		// The cutoff is the latest bar the plan expected, or for a series that had
		// none yet, the one expected now that it has bars (judged at the same now).
		cutoff := it.Expected
		if cutoff.IsZero() {
			cutoff = after.Expected
		}
		rec.Cutoff = cutoff
		short := !cutoff.IsZero() && after.LastBar.Before(cutoff)
		empty := after.LastBar.IsZero() // a download that left no bar at all
		if rec.Result == RefreshOK && it.Action == ActionDownload && (short || empty) {
			// Every step ran, but the series still ends short of the cutoff.
			rec.Result = RefreshIncomplete
			if empty {
				rec.Error = "no bars published: the provider served none from " + it.From.Format(time.RFC3339)
			} else {
				rec.Error = fmt.Sprintf("bars through %s; expected %s", stampOrNone(after.LastBar), cutoff.Format(time.RFC3339))
			}
			failed++
			log.Warn("refresh incomplete", "series", it.String(), "last_bar", after.LastBar, "expected", cutoff)
		}
		if rec.Result == RefreshOK && it.Enrollment == EnrollmentPending {
			// A pending series is enrolled only once its data passes the audit
			// (ADR-102), whether it was downloaded now or was already current.
			ok, why, err := validates(ctx, log, after, now)
			if err != nil {
				return out, err
			}
			if !ok {
				rec.Result, rec.Error = RefreshFailed, "the acquired data fails validation: "+why
				failed++
				log.Warn("acquisition fails validation", "series", it.String(), "why", why)
			}
		}
		if err := mdservice.RecordRefresh(ctx, it.SeriesKey, rec); err != nil {
			return out, err
		}
		r := SeriesRefresh{SeriesKey: it.SeriesKey, Action: it.Action, Record: rec}
		out.Results = append(out.Results, r)
		if report != nil {
			report(r)
		}
	}
	if failed > 0 {
		return out, fmt.Errorf("%w: %d of %d failed or incomplete", ErrSeriesRefreshFailed, failed, len(plan.Items))
	}
	return out, nil
}

// refreshOANDA downloads the item's window into the raw store, then builds the
// canonical months it touches staged (mdservice.BuildStaged): all of them are
// converted first and published only if every one is clean and no bar is missing
// from the watermark on that the calendar does not explain, so a failure leaves
// the published series unchanged. The raw archive only ever gains closed candles.
func refreshOANDA(ctx context.Context, log *slog.Logger, c CandleFetcher, it RefreshItem, now time.Time) error {
	req := DownloadRequest{Instruments: []string{it.Instrument}, Interval: it.Interval, From: it.From, To: it.To}
	if err := DownloadRaw(ctx, log, c, req, nil); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	var parts []marketdata.SourcePartition
	for ms := monthStart(it.From); ms.Before(it.To); ms = ms.AddDate(0, 1, 0) {
		key := oanda.PartitionKey{Symbol: it.Instrument, Interval: oanda.RawInterval(it.Interval), Year: ms.Year(), Month: ms.Month()}
		p, err := oanda.ReadSourcePartition(ctx, key)
		if errors.Is(err, fs.ErrNotExist) {
			continue // no candle that month yet
		}
		if err != nil {
			return fmt.Errorf("build: %w", err)
		}
		parts = append(parts, p)
	}
	built, err := mdservice.BuildStaged(ctx, parts, now, it.From)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	// Recorded now, so new data does not wait for the nightly sweep (#846).
	// A record that cannot be made fails the series, although its bars are
	// published: every month is still tried.
	var unrecorded []error
	for _, b := range built {
		if err := recordMonth(ctx, log, it.Instrument, it.Interval, time.Date(b.Year, b.Month, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			unrecorded = append(unrecorded, err)
		}
	}
	return errors.Join(unrecorded...)
}

// stampOrNone formats an instant, or says there is none.
func stampOrNone(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// refreshTrade refreshes an Alpaca or composed series, each published whole
// (ADR-098, ADR-100).
func refreshTrade(ctx context.Context, log *slog.Logger, c AlpacaFetcher, it RefreshItem, now time.Time) error {
	if it.Source == SourceComposite {
		_, err := RefreshComposite(ctx, log, c, CompositeRefreshRequest{Instrument: it.Instrument, Now: now}, nil)
		return err
	}
	if _, err := DownloadAlpacaRaw(ctx, log, c, AlpacaDownloadRequest{Instrument: it.Instrument, Now: now}, nil); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	_, err := BuildAlpaca(ctx, log, AlpacaBuildRequest{Instrument: it.Instrument, BuiltAt: now}, nil)
	return err
}

// NewRefreshRun generates the id of a refresh run that has none from its
// caller: the time it started and random bits.
func NewRefreshRun(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "refresh-" + now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}

// lockRefresh takes the refresh lock (mdservice.LockRefresh) for owner.
func lockRefresh(log *slog.Logger, owner string, now time.Time) (func(), error) {
	release, err := mdservice.LockRefresh(owner, now)
	if err != nil {
		return nil, err
	}
	return func() {
		if err := release(); err != nil {
			log.Warn("refresh lock not released", "err", err)
		}
	}, nil
}
