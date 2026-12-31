package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader"
	"github.com/rustyeddy/trader/internal/clock"
	"github.com/rustyeddy/trader/internal/id"
	"github.com/rustyeddy/trader/internal/results"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	remotestrat "github.com/rustyeddy/trader/strategy"
)

// DefaultResultsRoot is where a run's results go when nothing else is configured.
const DefaultResultsRoot = results.DefaultRoot

// runIDs makes the RunID of every run.
var runIDs = id.NewGenerator(clock.Clock, id.Random{})

// BacktestRequest is what one historical backtest asks for: the canonical bars of
// every instrument from one source at one interval whose opening time is in
// [From, To), replayed together on one shared account. The values come from the
// transport. AllowBad and AllowMissing are LoadRequest's: by default a month that
// is missing or has bad records fails the run, and a stale month always does.
type BacktestRequest struct {
	// Source is the provider the bars come from, one of backtestSources (empty
	// means SourceOANDA). A SourceStooq or SourceComposite run (SPY d1 trade bars)
	// is research-only (ADR-095, ADR-099, ADR-100): it runs only when ResearchOnly
	// accepts that.
	Source      string
	Instruments []string
	// Interval is the lower-case token, h1 or d1: one interval per run.
	Interval     string
	From, To     time.Time
	AllowBad     bool
	AllowMissing bool
	// ResearchOnly accepts a run whose result can only be research-only
	// (trader.RunEvidence): a Stooq run. Without it such a request is refused
	// before a run exists, with trader.ErrResearchOnly.
	ResearchOnly bool
	// AsRecorded is a diagnostic: the run and its warm-up take every observation
	// of the quote bars. By default both take the regular session only, so a bar
	// that opens in the weekly close cannot warm up, signal or fill.
	AsRecorded bool

	// Policies is the owner's research policy configuration, and Policy what this
	// run selects from it (trader.ResolvePolicy). Both zero is the engine's
	// defaults. A selection that cannot be resolved is refused before a run exists,
	// with trader.ErrPolicy.
	Policies trader.PolicyConfig
	Policy   trader.PolicySelection

	// Remote, when not nil, is a strategy client connected to Trader that asked for
	// this run and trades it instead of the built-in EMAX (see
	// trader.RunOptions.Remote); RemoteAddr is its address, recorded in run.json. It
	// is warmed up from the months before From like the built-in strategy. The
	// connection is the caller's to close.
	Remote     *remotestrat.Client
	RemoteAddr string
	// RemoteGaps says the client asked to be told of known missing observations
	// (trader.RunOptions.RemoteGaps). It is recorded in run.json.
	RemoteGaps bool

	// OnStart, when not nil, is called with the RunID as soon as the run exists
	// (its directory and journal are made) and before anything is loaded or traded.
	// If it returns an error the run is not carried on: it ends as failed with that
	// error, and keeps its RunID.
	OnStart func(runID string) error

	// ResultsRoot is the directory the run's results go under (results.DefaultRoot
	// unless the transport was told otherwise). It is required: every run is
	// journaled, so there is no way to run without one.
	ResultsRoot string

	// Version is the version of the calling program, recorded in run.json as
	// trader_version from the start of the run. Empty is recorded as "unknown".
	Version string
}

// BacktestRun is a backtest: the engine's summary and where the run's results are.
// RunBacktest also returns one, without a Result, alongside the error of a run that
// failed or was cancelled after it was made, so the caller can say which run it was.
type BacktestRun struct {
	*trader.Result
	RunID id.RunID
	// Dir is the run's directory: run.json and events.jsonl.
	Dir string
	// Status is how the run ended in run.json: completed, failed or cancelled.
	Status string
	// Data is what the run's bars were, run.json's data (RunData): absent for
	// quote data (OANDA) and for a run whose bars did not load.
	Data []RunData
	// Session is run.json's session: the selection, and what it left out.
	Session RunSession
	// Warnings are run.json's warnings (RunWarning): the known provider holes and
	// the gaps nothing explains that the run was replayed across, and the spread
	// shifts in it. An unexplained gap of the warm-up, or across the start of the
	// range, is listed by a strict run too; one between two bars of the range only
	// when the run allowed missing data, since it fails a strict run.
	Warnings []RunWarning
}

// RunSession is the session selection of a run: run.json's session.
type RunSession struct {
	// Selection is SessionRegular or SessionAsRecorded.
	Selection string `json:"selection"`
	// Instruments counts, per loaded instrument, the bars the selection left out;
	// absent when the bars were never loaded.
	Instruments []RunExcluded `json:"instruments,omitempty"`
}

// RunExcluded is what the regular-session selection left out of one instrument.
// A count that was not measured is absent, never zero.
type RunExcluded struct {
	Instrument string `json:"instrument"`
	// ExcludedBars are of the run's range, absent when it did not load.
	// WarmupExcludedBars are of the month before it (warmupBars), absent when the
	// warm-up was never read or could not be.
	ExcludedBars       *int `json:"excluded_bars,omitempty"`
	WarmupExcludedBars *int `json:"warmup_excluded_bars,omitempty"`
	// Inputs and WarmupInputs identify the canonical months of quote data the
	// range and the warm-up were read from; absent with their counts and for
	// trade data (RunData).
	Inputs       []PartitionInput `json:"inputs,omitempty"`
	WarmupInputs []PartitionInput `json:"warmup_inputs,omitempty"`
}

// runSession is the RunSession of the loaded series; warm is each instrument's
// warm-up load, nil before the warm-up loaded.
func runSession(asRecorded bool, loaded []SeriesResult, warm map[string]SeriesResult) RunSession {
	s := RunSession{Selection: SessionSelection(asRecorded)}
	for _, r := range loaded {
		e := RunExcluded{Instrument: r.Instrument}
		if measured(r) {
			e.ExcludedBars, e.Inputs = &r.Excluded, r.Inputs
		}
		if w, ok := warm[r.Instrument]; ok && measured(w) {
			e.WarmupExcludedBars, e.WarmupInputs = &w.Excluded, w.Inputs
		}
		s.Instruments = append(s.Instruments, e)
	}
	return s
}

// measured reports whether a load succeeded and read at least one month, so what
// it says was left out was looked for.
func measured(r SeriesResult) bool {
	return r.Err == nil && slices.ContainsFunc(r.Months, func(m MonthStatus) bool {
		return m.State == MonthLoaded || m.State == MonthBad
	})
}

// RunWarning is something a run's reader should know that did not stop it: a run
// of bars inside the history the run replayed (the month before its range, the
// range, and the stretch between them) that no observation exists for, so the
// replay went from the bar before them to the bar after (#822, #843). Its Kind is
// GapKnownHole, bars the provider does not have, or GapUnexplained, bars nothing
// explains. An unexplained gap between two bars of the range is there only when the
// request allowed missing data: without it the gap fails the load and is never a
// warning. The warm-up is always read allowing missing data (warmupBars), so its
// unexplained gaps are listed, and so is one across the start of the range, from the
// last bar of the warm-up to the first of the range (runGaps). A year-end closure and
// a weekend are not missing and are never warnings. The other kind is
// WarnSpreadShift: a lasting change of the quoted spread inside the range, so a
// run's costs are not the same before and after it (#834).
type RunWarning struct {
	Instrument string  `json:"instrument"`
	Kind       GapKind `json:"kind"`
	// Start is when the first missing bar would open and End when the bar after the
	// last one opens, [Start, End), UTC; Bars counts the missing bars. For a spread
	// shift Start is when it began, End and Bars are absent and Spread says what
	// changed.
	Start  time.Time        `json:"start"`
	End    time.Time        `json:"end,omitzero"`
	Bars   int              `json:"bars,omitempty"`
	Spread *SpreadShiftInfo `json:"spread,omitempty"`
}

// WarnSpreadShift is the RunWarning kind of a spread shift (see
// marketdata.SpreadShifts). It is not a gap kind; it shares the field.
const WarnSpreadShift GapKind = "spread_shift"

// SpreadShiftInfo is one spread shift, as a report or run.json shows it: the
// median spread, as a fraction of the price, before and after (the rule is in
// marketdata.SpreadShifts), and their ratio (see marketdata.SpreadShift).
type SpreadShiftInfo struct {
	Time   time.Time `json:"time"`
	Before float64   `json:"before"`
	After  float64   `json:"after"`
	Ratio  float64   `json:"ratio"`
}

// spreadShiftInfos is the spread shifts of bars, in order, from the first at or
// after from and before to: a shift outside the range of a run is not the run's.
// A zero from or to leaves that end open.
func spreadShiftInfos(bars []marketdata.Bar, from, to time.Time) []SpreadShiftInfo {
	var out []SpreadShiftInfo
	for _, sh := range marketdata.SpreadShifts(bars) {
		if sh.Time.Before(from) || (!to.IsZero() && !sh.Time.Before(to)) {
			continue
		}
		out = append(out, SpreadShiftInfo{Time: sh.Time.UTC(), Before: sh.Before, After: sh.After, Ratio: sh.Ratio})
	}
	return out
}

func (i SpreadShiftInfo) String() string {
	dir := "widened"
	if i.Ratio < 1 {
		dir = "narrowed"
	}
	return fmt.Sprintf("spread %s from %s: median %.3g to %.3g of the price (x%.2g)", dir, i.Time.UTC().Format(time.RFC3339), i.Before, i.After, i.Ratio)
}

func (w RunWarning) String() string {
	if w.Spread != nil {
		return w.Instrument + ": " + w.Spread.String()
	}
	return fmt.Sprintf("%s: %s, %d bars missing from %s to %s", w.Instrument, w.Kind, w.Bars,
		w.Start.UTC().Format(time.RFC3339), w.End.UTC().Format(time.RFC3339))
}

// runWarnings is a RunWarning for every missing observation in the range of the
// loaded series, in instrument and time order: the known provider holes and, when
// the run allowed missing data, the unexplained gaps, those before the first bar
// and after the last (the ends of the range, which a load does not judge, as far as
// they are known holes) as well as those between bars. They are the series' Gaps. A
// series with no bar has none: its run fails for want of bars.
func runWarnings(loaded []SeriesResult) []RunWarning {
	var ws []RunWarning
	for _, r := range loaded {
		ws = append(ws, gapWarnings(r.Instrument, r.Series.Gaps)...)
	}
	return ws
}

// gapWarnings is a RunWarning for each gap, which are missing observations.
func gapWarnings(instrument string, gs []marketdata.Gap) []RunWarning {
	ws := make([]RunWarning, 0, len(gs))
	for _, g := range gs {
		ws = append(ws, RunWarning{Instrument: instrument, Kind: g.Kind, Start: g.Start.UTC(), End: g.End.UTC(), Bars: g.Bars})
	}
	return ws
}

// runGaps is the gaps of one instrument over the warm-up, the range and the stretch
// between them, in order, from what the two loads classified. One rule covers every
// combination of a side that has selected bars, only bars the regular session
// excluded, or none:
//
//   - A side's own gaps are its Series.Gaps when it selected a bar and, when it
//     selected none, the gaps its load classified (SeriesResult.Gaps) between the bars
//     it saw, the excluded ones too. Unexplained gaps are all kept.
//   - Neither load judges the stretch from the last bar the warm-up observed to the
//     first the range observed (excluded bars count), so its unexplained gaps are
//     judged here, as between two bars of one load (mdservice.UnexplainedBetween).
//     Without a bar on both sides nothing bounds a stretch, and none is made up. Nor
//     is it judged unless both bars are of the source's own schema, trade or quote:
//     the source's calendar and known holes cannot place others. warmupBars does not
//     check a warm-up with no selected bar, so it can differ from the range.
//   - Known holes are asked for once over the stretch the loads left unjudged, [lo, hi),
//     uncut: from the last warm-up bar (or the request's From when the warm-up
//     selected none) to the first bar of the range (or the request's To when the range
//     selected none). The known holes either side had listed there, cut at From or To,
//     are replaced by that lookup.
//
// An instrument with no selected bar on either side adds nothing to the replay and
// has no gaps, as a series with no bar has none. The warm-up load allows missing
// data, so its unexplained gaps are listed with their kind; they do not make the run
// fail. Nor does one across the start of the range, wherever it lies: a strict run
// completes and warns (owner decision on #869). One between two bars of the range
// fails a strict load.
func runGaps(source, interval string, from, to time.Time, r SeriesResult, warm *SeriesResult) ([]marketdata.Gap, error) {
	warmed := warm != nil && len(warm.Series.Bars) > 0
	ranged := len(r.Series.Bars) > 0
	if !warmed && !ranged {
		return nil, nil
	}
	own := func(x *SeriesResult) []marketdata.Gap {
		if x == nil {
			return nil
		}
		if len(x.Series.Bars) > 0 {
			return x.Series.Gaps
		}
		var out []marketdata.Gap
		for _, g := range x.Gaps {
			if g.Kind != GapKnownClosure {
				g.Instrument = r.Instrument
				out = append(out, g)
			}
		}
		return out
	}
	lo, hi := from.UTC(), to.UTC()
	if warmed {
		lo = warm.LastBar.Add(time.Nanosecond)
	}
	if ranged {
		hi = r.FirstBar
	}
	stretch, err := mdservice.KnownHolesIn(source, r.Instrument, interval, r.Data != nil, lo, hi)
	if err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(slices.Concat(own(warm), own(&r)), func(g marketdata.Gap) bool {
		return g.Kind == GapKnownHole && !g.Start.Before(lo) && g.Start.Before(hi)
	})
	for _, g := range stretch {
		g.Instrument = r.Instrument
		out = append(out, g)
	}
	trade := tradeSource(source)
	if warm != nil && !warm.observedLast.IsZero() && !r.observedFirst.IsZero() && (warm.Data != nil) == trade && (r.Data != nil) == trade {
		across, err := mdservice.UnexplainedBetween(source, r.Instrument, interval, trade, warm.observedLast, r.observedFirst)
		if err != nil {
			return nil, err
		}
		for _, g := range across {
			g.Instrument = r.Instrument
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(a, b marketdata.Gap) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// BacktestSummary is a completed run's summary: the engine's, and what its bars
// were (Data, run.json's data). A trade-price run's Data names the dataset it
// traded (snapshot, version and, for a composed series, its composition), so a
// reader of the summary alone can replay the run. It is run.json's result and
// what a strategy client receives.
type BacktestSummary struct {
	trader.Summary
	Data []RunData `json:"data,omitempty"`
}

// BacktestSummary is the summary of a completed run; it needs the run's Result.
func (r *BacktestRun) BacktestSummary() BacktestSummary {
	return BacktestSummary{Summary: r.Summary(), Data: r.Data}
}

// RunBacktest loads the canonical series for req (LoadSeries) and replays them on
// the engine (trader.RunSeriesWith), returning the engine's summary and where the
// run's results are. It coordinates the two and holds no rule of its own: what
// loads is the market-data service's policy, and what runs, and what it validates
// first, is the engine's.
//
// Every run is journaled. A run exists from the moment the request is well formed
// enough to describe (the source is supported, a research-only run is accepted as
// such, and there is a results root): it gets
// a RunID and a directory under req.ResultsRoot with run.json (which holds the
// engine's settings from the start), events.jsonl and
// account.jsonl, and it ends there with a status, completed, failed or cancelled, whatever happened
// after: bars that cannot be loaded, a request the engine refuses, a cancellation.
// Only an unsupported source, an unaccepted research-only run, a missing results
// root or a directory that cannot be made stop it before a run exists, since there
// is then nowhere to record it. run.json also holds the engine's evidence class of
// a research-only run from the start, what the loaded bars were (RunData) once
// they loaded, and, for a completed run, its BacktestSummary as the result.
//
// A request that cannot be run, or an instrument that cannot be loaded as asked,
// is an error that names the source, instrument, interval and range (and, for a
// load, the months and their states) and the run's directory; a load failure is
// also ErrNotLoadable, and nothing is replayed unless every instrument loaded. A
// range with no bars at all is an error: there is nothing to backtest. The bars of
// the month before From, when they can be loaded, prefill the strategy's indicators
// and are not traded (warmupBars). Cancellation stops the run and returns the
// context's error. log may be nil.
func RunBacktest(ctx context.Context, log *slog.Logger, req BacktestRequest) (*BacktestRun, error) {
	source, err := backtestSource(req.Source, req.Instruments, req.Interval)
	if err != nil {
		return nil, fmt.Errorf("backtest: %w", err)
	}
	if _, err := readableSource(source, req.Instruments, req.Interval); err != nil {
		return nil, fmt.Errorf("backtest: %w", err)
	}
	evidence, err := trader.RunEvidence(source)
	if err != nil {
		return nil, fmt.Errorf("backtest: %w", err)
	}
	if evidence != nil && !req.ResearchOnly {
		return nil, fmt.Errorf("backtest: %w: a %s run is %s (%s); accept it as such to run it",
			trader.ErrResearchOnly, source, evidence.Class, strings.Join(evidence.Reasons, ", "))
	}
	policy, err := trader.ResolvePolicy(req.Policies, req.Policy) // once, for the whole run
	if err != nil {
		return nil, fmt.Errorf("backtest: %w", err)
	}
	runID, err := runIDs.RunID()
	if err != nil {
		return nil, fmt.Errorf("backtest: run id: %w", err)
	}
	settings, err := trader.RunSettingsWith(source, policy)
	if err != nil {
		return nil, fmt.Errorf("backtest: settings: %w", err)
	}
	settings.Source = source
	rec := results.Record{
		RunID: runID, Kind: "backtest", Source: source, Interval: req.Interval,
		Instruments: req.Instruments, From: req.From.UTC(), To: req.To.UTC(), StartedAt: clock.Clock(),
		Settings: settings, TraderVersion: req.Version,
	}
	if rec.TraderVersion == "" { // absent would read as a record from before the field
		rec.TraderVersion = "unknown"
	}
	if evidence != nil { // a nil *Evidence in the interface would be written as null
		rec.Evidence = evidence
	}
	session := runSession(req.AsRecorded, nil, nil) // there from the start
	rec.Session = session
	rec.Strategy.Name, rec.Strategy.Transport = trader.StrategyEMAX, "in-process"
	if req.Remote != nil {
		rec.Strategy.Name, rec.Strategy.Transport, rec.Strategy.Addr = trader.StrategyRemote, "tcp", req.RemoteAddr
		rec.Strategy.Gaps = req.RemoteGaps
	}
	run, err := results.Start(req.ResultsRoot, rec)
	if err != nil {
		return nil, fmt.Errorf("backtest: %w", err)
	}

	done := &BacktestRun{RunID: runID, Session: session}
	if req.OnStart != nil {
		err = req.OnStart(runID.String())
	}
	if err == nil {
		done.Result, done.Data, done.Warnings, err = runBacktest(ctx, log, req, source, policy, run.Journal(), run.AccountJournal(), &done.Session)
		run.SetSession(done.Session)
		if len(done.Data) > 0 {
			run.SetData(done.Data)
		}
		if len(done.Warnings) > 0 {
			run.SetWarnings(done.Warnings)
		}
	}
	var summary any
	if done.Result != nil {
		summary = done.BacktestSummary()
	}
	err = run.Finish(err, summary)
	done.Dir, done.Status = run.Dir(), run.Status()
	if err != nil {
		return done, fmt.Errorf("%w (run %s, journal in %s)", err, runID, run.Dir())
	}
	return done, nil
}

// backtestSources are the sources a backtest can trade, in the order an error
// lists them: those whose canonical bars the engine has markets for (a Stooq or a
// composite run is research-only, ADR-099, ADR-100). This is the
// one place a source is enabled for `trader backtest` and the strategy protocol.
var backtestSources = []string{SourceOANDA, SourceStooq, SourceComposite}

// backtestSource is the source a backtest of source trades (empty means the
// instruments' DefaultSource), or why it cannot: no one default, or a source not
// in backtestSources.
func backtestSource(source string, instruments []string, interval string) (string, error) {
	if source == "" {
		var err error
		if source, err = DefaultSource(instruments, interval); err != nil {
			return "", err
		}
	}
	if !slices.Contains(backtestSources, source) {
		return "", fmt.Errorf("source %q is not supported (supported: %s)", source, strings.Join(backtestSources, ", "))
	}
	return source, nil
}

// RunData is what one instrument's bars in a run were, from their files: the data
// object of run.json (ADR-095). Only a trade-price series (a Stooq one) has it.
type RunData struct {
	Instrument string `json:"instrument"`
	SeriesData
	// Bars counts the loaded bars of the range, warm-up not included; FirstBar and
	// LastBar are when the first and last of them open.
	Bars     int       `json:"bars"`
	FirstBar time.Time `json:"first_bar"`
	LastBar  time.Time `json:"last_bar"`
	// WarmupBars counts the warm-up bars the strategy was prefilled with (zero when
	// there were none); WarmupFirstBar and WarmupLastBar are when the first and last
	// of them open. They are of the same data as the range (warmupBars).
	WarmupBars     int        `json:"warmup_bars"`
	WarmupFirstBar *time.Time `json:"warmup_first_bar,omitempty"`
	WarmupLastBar  *time.Time `json:"warmup_last_bar,omitempty"`
}

// runData is the RunData of every loaded series that describes its data.
func runData(loaded []SeriesResult) []RunData {
	var data []RunData
	for _, r := range loaded {
		if d := seriesData(r.Data); d != nil {
			data = append(data, RunData{Instrument: r.Instrument, SeriesData: *d, Bars: len(r.Series.Bars),
				FirstBar: r.FirstBar.UTC(), LastBar: r.LastBar.UTC()})
		}
	}
	return data
}

// withWarmup adds to data the warm-up bars of each instrument.
func withWarmup(data []RunData, warm map[string][]marketdata.Bar) {
	for i := range data {
		w := warm[data[i].Instrument]
		if len(w) == 0 {
			continue
		}
		first, last := w[0].Time.UTC(), w[len(w)-1].Time.UTC()
		data[i].WarmupBars, data[i].WarmupFirstBar, data[i].WarmupLastBar = len(w), &first, &last
	}
}

// betweenLoads, when not nil, runs after the range is loaded and before the
// warm-up is: a test publishes new data there.
var betweenLoads func()

// runBacktest loads and replays, writing the engine's journal to journal. It
// returns what the loaded bars were (runData) and the gaps in them (runWarnings,
// each also logged as a warning) whenever they loaded, also when the
// replay then fails. It sets session to what the selection left out, as far as the
// bars loaded.
func runBacktest(ctx context.Context, log *slog.Logger, req BacktestRequest, source string, policy *trader.Policy, journal, account io.Writer, session *RunSession) (*trader.Result, []RunData, []RunWarning, error) {
	what := fmt.Sprintf("%s %s %s [%s, %s)", source, strings.Join(req.Instruments, ","), req.Interval,
		req.From.UTC().Format(time.RFC3339), req.To.UTC().Format(time.RFC3339))

	results, err := LoadSeries(ctx, log, LoadRequest{Source: source, Instruments: req.Instruments, Interval: req.Interval,
		From: req.From, To: req.To, AllowBad: req.AllowBad, AllowMissing: req.AllowMissing, AsRecorded: req.AsRecorded})
	*session = runSession(req.AsRecorded, results, nil)
	if err != nil {
		var causes []error
		for _, r := range results {
			if r.Err != nil {
				causes = append(causes, r.Err)
			}
		}
		if len(causes) == 0 {
			return nil, nil, nil, fmt.Errorf("backtest %s: %w", what, err)
		}
		return nil, nil, nil, fmt.Errorf("backtest %s: %w: %w", what, err, errors.Join(causes...))
	}
	data := runData(results)
	// The range's own warnings are what is reported if the run stops before the
	// warm-up is joined to it.
	warnings := runWarnings(results)
	logWarnings := func(ws []RunWarning) {
		if log != nil {
			for _, w := range ws {
				msg := "missing observations"
				if w.Spread != nil {
					msg = "spread shift in the range"
				}
				log.Warn(msg, "warning", w.String())
			}
		}
	}

	bars := 0
	for _, r := range results {
		bars += len(r.Series.Bars)
	}
	if bars == 0 {
		logWarnings(warnings)
		return nil, data, warnings, fmt.Errorf("backtest %s: no bars in the range", what)
	}
	if betweenLoads != nil {
		betweenLoads()
	}
	warm, warmLoads, err := warmupBars(ctx, log, req, source, results)
	if err != nil {
		logWarnings(warnings)
		return nil, data, warnings, fmt.Errorf("backtest %s: %w", what, err)
	}
	*session = runSession(req.AsRecorded, results, warmLoads)
	withWarmup(data, warm)
	// The warm-up, the range and what lies between them are one history to the
	// replay: each instrument's series and its warnings are made together from it.
	var gapWarns, shiftWarns []RunWarning
	series := make([]marketdata.Series, 0, len(results))
	for _, r := range results {
		var warmLoad *SeriesResult
		if l, ok := warmLoads[r.Instrument]; ok {
			warmLoad = &l
		}
		gaps, err := runGaps(source, req.Interval, req.From, req.To, r, warmLoad)
		if err != nil {
			logWarnings(warnings)
			return nil, data, warnings, fmt.Errorf("backtest %s: %w", what, err)
		}
		gapWarns = append(gapWarns, gapWarnings(r.Instrument, gaps)...)
		s := r.Series
		s.Gaps = gaps
		if w := warm[r.Instrument]; len(w) > 0 {
			s.Bars = append(append(make([]marketdata.Bar, 0, len(w)+len(s.Bars)), w...), s.Bars...)
		}
		series = append(series, s)
		// The warm-up is the history a shift in the range's first days is judged
		// against; a range that starts after a shift cannot show it.
		for _, sh := range spreadShiftInfos(s.Bars, req.From, req.To) {
			shiftWarns = append(shiftWarns, RunWarning{Instrument: r.Instrument, Kind: WarnSpreadShift, Start: sh.Time, Spread: &sh})
		}
	}
	warnings = append(gapWarns, shiftWarns...)
	logWarnings(warnings)
	res, err := trader.RunSeriesWith(ctx, trader.RunOptions{Journal: journal, Account: account, Remote: req.Remote, RemoteGaps: req.RemoteGaps,
		ResearchOnly: req.ResearchOnly, Policy: policy}, what, req.From, series...)
	if err != nil {
		return nil, data, warnings, fmt.Errorf("backtest %s: %w", what, err)
	}
	return res, data, warnings, nil
}

// ErrDataChanged reports a run whose warm-up was read from other data than its
// range: the data were published again between the two reads. Running it again
// reads one publication for both.
var ErrDataChanged = errors.New("the data changed while the run loaded them")

// sameData reports whether two loads read the same data: both quote data (nil),
// or trade data with the same description, snapshot fingerprint included.
func sameData(a, b *SeriesData) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// describeData names the data a load read, for an error.
func describeData(d *SeriesData) string {
	if d == nil {
		return "quote data"
	}
	return fmt.Sprintf("snapshot %s as of %s", d.SnapshotFingerprint, d.SnapshotAsOf)
}

// warmupLookback is how far before From the warm-up looks for bars.
const warmupLookback = 1 // months

// warmupBars returns, per instrument, the bars that opened in the month before From,
// for the strategy to prefill its indicators with: the run then starts with them
// ready instead of cold. They are not traded.
//
// Warm-up is best effort, "when it is available". It uses the same loader and the
// same policy as the run, except that a missing month is simply not there; an
// instrument whose earlier months cannot be loaded (stale, or bad when bad is not
// allowed) is run without a warm-up, and the log says so.
//
// The range and the warm-up are two loads, so the data can be published again
// between them (a new Stooq snapshot, or a new version of it). A warm-up is used
// only when its data are the range's (sameData: the same description, snapshot
// fingerprint included); otherwise the run fails with ErrDataChanged, since its
// warm-up would be of data run.json does not name and could not be replayed.
// Only that and cancellation are errors. The warm-up takes the run's session
// selection; the second map is each instrument's warm-up load, for those that
// loaded.
func warmupBars(ctx context.Context, log *slog.Logger, req BacktestRequest, source string, loaded []SeriesResult) (map[string][]marketdata.Bar, map[string]SeriesResult, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	results, err := LoadSeries(ctx, log, LoadRequest{Source: source, Instruments: req.Instruments, Interval: req.Interval,
		From: req.From.AddDate(0, -warmupLookback, 0), To: req.From, AllowBad: req.AllowBad, AllowMissing: true,
		AsRecorded: req.AsRecorded})
	if cerr := ctx.Err(); cerr != nil {
		return nil, nil, cerr
	}
	if err != nil && !errors.Is(err, ErrNotLoadable) {
		return nil, nil, err
	}
	ranged := make(map[string]*DataInfo, len(loaded))
	for _, r := range loaded {
		ranged[r.Instrument] = r.Data
	}
	warm := make(map[string][]marketdata.Bar, len(results))
	loads := make(map[string]SeriesResult, len(results))
	for _, r := range results {
		if r.Err != nil {
			log.Warn("no warm-up: the months before the range cannot be loaded", "symbol", r.Instrument, "error", r.Err)
			continue
		}
		if len(r.Series.Bars) > 0 && !sameData(seriesData(r.Data), seriesData(ranged[r.Instrument])) {
			return nil, nil, fmt.Errorf("%w: %s warm-up is %s, the range %s", ErrDataChanged, r.Instrument,
				describeData(seriesData(r.Data)), describeData(seriesData(ranged[r.Instrument])))
		}
		warm[r.Instrument], loads[r.Instrument] = r.Series.Bars, r
		log.Info("warm-up bars", "symbol", r.Instrument, "bars", len(r.Series.Bars))
	}
	return warm, loads, nil
}
