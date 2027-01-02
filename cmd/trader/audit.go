package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

const (
	formatText = "text"
	formatJSON = "json"
)

type auditFlags struct {
	buildFlags
	source                 string
	allowBad, allowMissing bool
	sample                 int
	format                 string
}

func newAuditCmd(a *app) *cobra.Command {
	var f auditFlags
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Audit canonical data: months, gaps and the raw cross-check",
		Long: `Audit the canonical bars (ADR-090) of a range in one report, changing nothing.
For each instrument it combines:

  months   loaded, bad, missing or stale (a file from another build)
  coverage when the first and the last bar observed in the range open, or none;
           shown also for a series that is not loadable, from its usable months
  gaps     bars missing inside the series against the market calendar of its
           source (see below)
  state    how qualified the selection is: complete, qualified (known holes only),
           incomplete (unexplained missing bars), invalid or unknown, with the
           counts behind it; --allow-bad, --allow-missing and --sample do not change it.
           Its raw evidence is the validation recorded by trader data verify --sweep,
           build and refresh, and "validated" is when (the oldest month's); a month
           not validated as it is now is unknown. It can differ from the raw lines
  tail     how many bars the calendar expects after the last observed one, before
           --to and available by now; shown only when there are any
  suspect oanda quotes only: bars of the regular session with few quotes (3 or
           fewer), a flat bid and ask, or the same bid and ask as the bar exactly
           one interval earlier (both sides in both bars; never compared across
           a missing bar or the weekly close). A flag is labelled where it lies:
           week open and week close are the scheduled h1 hours (Sunday 17:00 and
           Friday 16:00 New York; d1 has none), and year end, which takes
           precedence. A heuristic for review, not proof of a bad price. Counts are of the checked bars, not
           of the range: months not loaded in full counts only the bad or missing
           months you allowed, and the coverage state says what else is missing.
           It lists bars for one instrument, counts for several, and changes
           neither the verdict nor the exit code
  raw     oanda only: each canonical file against the raw partition it was built
           from (the checks of trader data verify): raw rows accounted for, exact
           prices and volume, bad-record reasons, the raw fingerprint and build, and
           canonical validity (duplicate or out-of-order times, invalid OHLC). A
           stooq, alpaca, composite or databento series is built from one snapshot, not raw
           partition by partition: the cross-check is skipped and the report says so; its
           duplicate bars and other rejected rows are the bad records of its
           months, counted by reason

` + sourceHelp + `

The command exits non-zero if the data is not sound: a stale month, a bad or
missing month, an unexplained gap or a missing tail (unless --allow-bad /
--allow-missing accept them), a trade-price series with no bar in a range that
expects a trading session available by now under its availability policy (unless --allow-missing; a range of only weekends and
exchange holidays expects none), or a file that disagrees with its raw. --format json
prints the whole report as one JSON object for tools; the default is text. --sample N
limits the raw cross-check to N months per instrument; months and gaps always cover
the whole range and does not limit the coverage state. h1 and d1 only. It reads only and needs no token or
network. The data root is --data-root, then ` + envDataRoot + `, then marketdata.root in
the config file, then the default ` + store.DefaultRoot + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runAudit(cmd, f)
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
	fl.BoolVar(&f.allowBad, "allow-bad", false, "accept months that have bad records")
	fl.BoolVar(&f.allowMissing, "allow-missing", false, "accept months with no canonical file and gaps the calendar does not explain")
	fl.IntVar(&f.sample, "sample", 0, "cross-check only N months per instrument against raw, evenly spaced (0: every month)")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

// runAudit resolves the options and hands the request to the application service,
// then formats the report. Transport only: no provider and no domain package.
func (a *app) runAudit(cmd *cobra.Command, f auditFlags) error {
	if err := checkFormat(f.format); err != nil {
		return err
	}
	opts, err := a.resolveSourceRange(cmd, f.buildFlags, f.source)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	req := service.AuditRequest{Source: opts.source, Instruments: opts.symbols, Interval: opts.interval, From: opts.from, To: opts.to,
		AllowBad: f.allowBad, AllowMissing: f.allowMissing, Sample: f.sample}
	report, err := service.Audit(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), req)
	if err != nil && !errors.Is(err, service.ErrAuditFailed) {
		return err // the request could not run, or was cancelled: there is no report
	}
	out := cmd.OutOrStdout()
	if f.format == formatJSON {
		return errors.Join(err, writeJSON(out, report, "write report"))
	}
	var writeErr error // the first failure to write the report
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write report: %w", werr)
		}
	}
	writeAuditText(say, report)
	return errors.Join(err, writeErr)
}

func writeAuditText(say func(string, ...any), r service.AuditReport) {
	for _, ia := range r.Instruments {
		say("%s\n", ia.Instrument)
		if ia.Data != nil {
			say("  data: %s\n", dataText(*ia.Data))
		}
		for _, m := range ia.Months {
			line := fmt.Sprintf("  %04d-%02d: %s", m.Year, m.Month, m.State)
			switch m.State {
			case "loaded":
				line += fmt.Sprintf(", good %d", m.Good)
			case "bad":
				line += fmt.Sprintf(", good %d, bad %d%s", m.Good, m.Bad, badReasonsText(m.BadReasons))
			case "stale":
				line += ": " + m.Reason
			}
			say("%s\n", line)
		}
		for _, g := range ia.Gaps {
			say("  gap %s %s %s, %d bars\n", g.Kind, g.Start.Format(time.RFC3339), g.End.Format(time.RFC3339), g.Bars)
		}
		for _, p := range ia.Raw {
			name := fmt.Sprintf("  raw %04d-%02d", p.Year, p.Month)
			switch p.State {
			case "verified":
				say("%s: verified, rows %d, bars %d, bad %d%s\n", name, p.RawRows, p.Bars, p.Bad, explainedText(p.Explained))
			case service.AuditUnverifiable:
				say("%s: UNVERIFIABLE, a canonical file and no raw partition to check it against\n", name)
			case "no raw":
				say("%s: no raw partition\n", name)
			case "no canonical":
				say("%s: rows %d, no canonical file\n", name, p.RawRows)
			default:
				if p.Error != "" {
					say("%s: failed: %s\n", name, p.Error)
					continue
				}
				say("%s: FAILED, rows %d, bars %d, bad %d, %d findings\n", name, p.RawRows, p.Bars, p.Bad, len(p.Findings)+p.Omitted)
				for _, fd := range p.Findings {
					say("    %s: %s\n", fd.Kind, auditFindingText(fd))
				}
				if p.Omitted > 0 {
					say("    and %d more\n", p.Omitted)
				}
			}
		}
		say("  coverage state: %s\n", qualificationText(ia.Qualification))
		say("  %s\n", coverageText(ia.SeriesStatus, time.RFC3339))
		if t := ia.MissingTail; t != nil {
			after := "no bar observed"
			if t.LastBar != nil {
				after = "last bar " + t.LastBar.Format(time.RFC3339)
			}
			say("  missing tail: %d expected bars, %s\n", t.Bars, after)
		}
		if ia.LoadError != "" {
			say("  not loadable: %s\n", ia.LoadError)
		}
		for _, sh := range ia.SpreadShifts {
			say("  warning: %s\n", sh)
		}
		writeSuspectText(say, ia, len(r.Instruments) == 1)
		say("  %s: %d bars\n", okText(ia.OK), ia.Bars)
	}
	s := r.Summary
	say("total: months %d (loaded %d, bad %d, missing %d, stale %d); bars %d; gaps %d unexplained, %d known closures, %d known holes; raw verified %d, failed %d, unverifiable %d, no raw %d, no canonical %d, findings %d\n",
		s.Months, s.MonthsLoaded, s.MonthsBad, s.MonthsMissing, s.MonthsStale, s.Bars, s.GapsUnexplained, s.GapsClosure, s.GapsKnownHole,
		s.RawVerified, s.RawFailed, s.RawUnverifiable, s.RawNoRaw, s.RawNoCanonical, s.RawFindings)
	writeSuspectTotal(say, r)
	if r.RawSkipped != "" {
		say("note: no raw cross-check: %s\n", r.RawSkipped)
	}
	if r.Sample > 0 && r.RawSkipped == "" {
		// Months and gaps were checked over the whole range; the raw cross-check
		// only over a sample, so an OK certifies only that part.
		say("note: sampled: the raw cross-check covered %d of %d months\n", s.RawChecked, s.Months)
	}
	say("audit: %s\n", okText(r.OK))
}

// qualificationText is a coverage state with the evidence behind it: the counts
// that are not zero.
func qualificationText(q service.Qualification) string {
	s := string(q.State)
	for _, c := range []struct {
		n    int
		what string
	}{
		{q.InvalidMonths, "invalid months"}, {q.UnexplainedBars, "unexplained bars"},
		{q.UnknownMonths, "unknown months"}, {q.KnownHoleBars, "known hole bars"},
	} {
		if c.n > 0 {
			s += fmt.Sprintf(", %d %s", c.n, c.what)
		}
	}
	if !q.ValidatedAt.IsZero() {
		s += ", validated " + q.ValidatedAt.UTC().Format(time.RFC3339)
	}
	return s
}

// checkFormat refuses an output format other than text and json.
func checkFormat(format string) error {
	if format != formatText && format != formatJSON {
		return fmt.Errorf("--format %q: want %s or %s", format, formatText, formatJSON)
	}
	return nil
}

// writeJSON writes v as one indented JSON object; a failure is named by what.
func writeJSON(w io.Writer, v any, what string) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func okText(ok bool) string {
	if ok {
		return "OK"
	}
	return "FAILED"
}

func auditFindingText(f service.AuditFinding) string {
	s := f.Detail
	if f.RawRow > 0 {
		s = fmt.Sprintf("row %d: %s", f.RawRow, s)
	}
	if f.Time != nil {
		s = f.Time.Format("2006-01-02T15:04Z") + " " + s
	}
	return s
}
