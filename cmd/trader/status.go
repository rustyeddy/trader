package main

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

// statusFlags are the options of `trader data status`: build's, plus the source,
// the two switches that accept a month that is missing or has bad records, and
// the output format.
type statusFlags struct {
	buildFlags
	source                 string
	allowBad, allowMissing bool
	format                 string
}

func newStatusCmd(a *app) *cobra.Command {
	var f statusFlags
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show which canonical months can be loaded",
		Long: `Check the canonical bars (ADR-090) a range would load, without changing anything.
For each instrument it reads every UTC month the range touches and says what it
found:

  loaded   a valid file from the build in force, with no bad records
  bad      the file has bad records, so it is not complete data; their reasons
           (duplicate, incomplete, non-session and the rest) are counted
  missing  there is no canonical file for the month
  stale    the file is not from the build in force (another availability policy,
           builder or validator version) or is not canonical-v2: it is never used;
           rebuild it with trader data build

the gaps inside the series against the market calendar of its source, and the
coverage: when the first and the last bar observed in the range open ("coverage:
first bar ..., last bar ...", or "coverage: none" when there is no bar). A series
that is not loadable still shows the bounds of the bars read from its usable months.

` + sourceHelp + `

By default the command fails if any month is stale, missing or bad. --allow-bad and
--allow-missing accept those two (a stale month is never accepted). --format json
prints the whole report as one JSON object for tools; the default is text. It reads
only, needs no token and makes no network call. The data root is --data-root, then
` + envDataRoot + `, then marketdata.root in the config file, then the default ` + store.DefaultRoot + `;
--instrument and --interval also fall back to that file for oanda. h1 and d1 only.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runStatus(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.source, "source", "", sourceFlagUsage)
	fl.StringSliceVar(&f.instruments, "instrument", nil, "instrument, such as EURUSD or SPY; repeat or separate with commas (default for oanda: marketdata.instruments)")
	fl.StringVar(&f.interval, "interval", "", "h1 or d1 (default: marketdata.interval for oanda, d1 for stooq, alpaca and composite, h1 for databento, which has both)")
	fl.StringVar(&f.from, "from", "", "first instant, UTC: YYYY-MM-DD or RFC 3339 (required)")
	fl.StringVar(&f.to, "to", "", "end of the range, exclusive, UTC: YYYY-MM-DD or RFC 3339 (required)")
	fl.BoolVar(&f.allowBad, "allow-bad", false, "accept months that have bad records (their good bars load)")
	fl.BoolVar(&f.allowMissing, "allow-missing", false, "accept months with no canonical file (a gap in the series)")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

// sourceFlagUsage and sourceHelp describe --source for status and audit.
const (
	sourceFlagUsage = "where the data came from: oanda, stooq, alpaca, databento or composite (default: the instruments' default source)"
	sourceHelp      = `With no --source, each instrument reads from its default source (#821):
composite, then Alpaca, then Stooq for a US equity, databento for a futures
contract, and oanda for a pair. A contract named with neither --source nor
--interval reads databento h1.
--source databento reads the trade bars of an ES or MES contract such as
ESH2024 (ADR-103), hourly (h1) or daily (d1), judged on the CME equity-index
calendar: closed hours are not gaps, and a missing open hour, or for d1 a
missing trade date, between two stored bars is unexplained (the d1 build also
lists trade dates missing before the first bar or after the last). A d1 series
is stale once the h1 series changes. --instrument is required,
--interval defaults to h1, and the config file's instrument list and interval
are not used.
--source oanda reads OANDA's quote bars and judges them on the FX
calendar: weekends are not gaps, year-end holidays are known closures and runs on
the reviewed list of provider holes are known holes. --source stooq reads Stooq's
daily trade bars of a US fund or NVDA, and --source alpaca Alpaca's daily trade
bars of one from its consolidated (SIP) feed (ADR-098), and --source composite the series
composed from the two at a scheduled cutover, published only if they pass its
overlap and composition checks (ADR-100); all are judged on the US
equity session calendar: weekends and exchange holidays are not gaps, and a
missing session is unexplained. A stooq, alpaca, composite or databento series also reports
what the data is on its data: line: trade prices, the currency, the adjustment
for corporate actions (total-return: split- and dividend-adjusted, ADR-073), the
calendar, the feed (sip, for alpaca), the snapshot it was built from (its
fingerprint and the date it was obtained), the published version read and, for
the composed series, its composition: each input's snapshot and version, the
cutover and the rebase factor. With --source stooq, alpaca or composite,
--instrument is required, --interval defaults to d1, and the config file's
instrument list and interval are not used.`
)

// resolveSourceRange resolves the options of a read from one source, and the
// source itself (opts.source). With no --source it is the instruments' default
// (service.DefaultSource, #821): composite, Alpaca or Stooq for a US equity,
// databento for a futures contract, OANDA for a pair, judged at --interval, in
// lower case as resolveRange reads it, or, when that is not set, d1, the only
// interval an equity has; with no --instrument it is OANDA. A contract has both
// h1 and d1, so with neither --source nor --interval it resolves to databento
// and then reads h1. For stooq, alpaca, composite and databento the config
// file's instrument list and interval describe the OANDA data and are not used:
// --instrument is required and --interval defaults to d1, or h1 for databento.
func (a *app) resolveSourceRange(cmd *cobra.Command, f buildFlags, source string) (rangeOptions, error) {
	if source == "" {
		source = service.SourceOANDA
		if cmd.Flags().Changed("instrument") {
			interval := strings.ToLower(f.interval)
			if !cmd.Flags().Changed("interval") {
				interval = "d1"
			}
			var err error
			if source, err = service.DefaultSource(f.instruments, interval); err != nil {
				return rangeOptions{}, err
			}
		}
	}
	defaultInterval := ""
	switch source {
	case service.SourceStooq, service.SourceAlpaca, service.SourceComposite:
		defaultInterval = "d1"
	case service.SourceDatabento:
		defaultInterval = "h1"
	}
	if defaultInterval != "" {
		fl := cmd.Flags()
		if !fl.Changed("instrument") {
			return rangeOptions{}, fmt.Errorf("--source %s needs --instrument", source)
		}
		if !fl.Changed("interval") {
			f.interval = defaultInterval
			if err := fl.Set("interval", f.interval); err != nil {
				return rangeOptions{}, err
			}
		}
	}
	opts, err := a.resolveRange(cmd, f)
	opts.source = source
	return opts, err
}

// runStatus resolves the options (flag, environment, file) and hands the request
// to the application service, then formats the report. Transport only: no
// provider and no domain package.
func (a *app) runStatus(cmd *cobra.Command, f statusFlags) error {
	if err := checkFormat(f.format); err != nil {
		return err
	}
	opts, err := a.resolveSourceRange(cmd, f.buildFlags, f.source)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	req := service.LoadRequest{Source: opts.source, Instruments: opts.symbols, Interval: opts.interval, From: opts.from, To: opts.to,
		AllowBad: f.allowBad, AllowMissing: f.allowMissing}
	report, err := service.Status(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), req)
	out := cmd.OutOrStdout()
	if f.format == formatJSON {
		if err != nil && !errors.Is(err, service.ErrNotLoadable) {
			return err // the request could not run, or was cancelled: there is no whole report
		}
		return errors.Join(err, writeJSON(out, report, "write summary"))
	}
	var writeErr error // the first failure to write the summary
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
		}
	}
	for _, r := range report.Instruments {
		if r.Data != nil {
			say("%s: data: %s\n", r.Instrument, dataText(*r.Data))
		}
		for _, m := range r.Months {
			name := fmt.Sprintf("%s %04d-%02d", r.Instrument, m.Year, m.Month)
			switch m.State {
			case string(service.MonthLoaded):
				say("%s: loaded, good %d\n", name, m.Good)
			case string(service.MonthBad):
				say("%s: bad, good %d, bad %d%s\n", name, m.Good, m.Bad, badReasonsText(m.BadReasons))
			case string(service.MonthMissing):
				say("%s: missing\n", name)
			case string(service.MonthStale):
				say("%s: stale: %s\n", name, m.Reason)
			}
		}
		for _, g := range r.Gaps {
			say("%s: gap %s\n", r.Instrument, service.Gap{Kind: service.GapKind(g.Kind), Start: g.Start, End: g.End, Bars: g.Bars})
		}
		say("%s: %s\n", r.Instrument, coverageText(r, "2006-01-02T15:04Z"))
		if f.source == "" && r.FirstBar == nil { // the reader did not choose it
			say("%s: nothing found in source %s, the default; name another with --source\n", r.Instrument, opts.source)
		}
		if r.LoadError != "" {
			say("%s: not loadable\n", r.Instrument)
			continue
		}
		say("%s: %d bars\n", r.Instrument, r.Bars)
	}
	if len(report.Instruments) > 0 {
		s := report.Summary
		say("total: loaded %d, bad %d, missing %d, stale %d; bars %d; gaps: %d unexplained, %d known closures, %d known holes\n",
			s.MonthsLoaded, s.MonthsBad, s.MonthsMissing, s.MonthsStale, s.Bars, s.GapsUnexplained, s.GapsClosure, s.GapsKnownHole)
	}
	return errors.Join(err, writeErr)
}

// coverageText says where the bars observed in the range begin and end, with the
// opening times in layout, or that there are none.
func coverageText(r service.SeriesStatus, layout string) string {
	if r.FirstBar == nil {
		return "coverage: none"
	}
	return fmt.Sprintf("coverage: first bar %s, last bar %s", r.FirstBar.Format(layout), r.LastBar.Format(layout))
}

// dataText describes a trade-price series in one line: the feed when the source
// has more than one, and the version read when it is published as versions.
func dataText(d service.SeriesData) string {
	out := fmt.Sprintf("%s prices in %s, adjustment %s (%s), calendar %s", d.PriceBasis, d.Currency, d.Adjustment,
		d.AdjustmentEvidence, d.Calendar)
	if d.Feed != "" {
		out += ", feed " + d.Feed
	}
	out += fmt.Sprintf("; snapshot %s as of %s", d.SnapshotFingerprint, d.SnapshotAsOf)
	if d.Version != "" {
		out += ", version " + d.Version
	}
	if !d.Composition.IsZero() {
		out += "; composed: " + compositionText(d.Composition)
	}
	if !d.DerivedFrom.IsZero() {
		out += "; built from " + d.DerivedFrom.Interval + " version " + d.DerivedFrom.Version
	}
	return out
}

// badReasonsText counts a month's bad records by reason, in reason order, as
// " (duplicate 1, incomplete 2)"; empty when there are none.
func badReasonsText(reasons map[string]int) string {
	if len(reasons) == 0 {
		return ""
	}
	parts := make([]string, 0, len(reasons))
	for _, r := range slices.Sorted(maps.Keys(reasons)) {
		parts = append(parts, fmt.Sprintf("%s %d", r, reasons[r]))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
