package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

type verifyFlags struct {
	buildFlags
	sample int
	sweep  bool
	full   bool
}

func newVerifyCmd(a *app) *cobra.Command {
	var f verifyFlags
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check canonical bars against the raw store; --sweep records the results",
		Long: `Check each canonical file (ADR-090) against the raw partition it was built from,
without changing anything. For every month of the range it asks, row by row:

  - is every raw row either the source of one bar or a bad record, and does every
    bar and bad record have its raw row?
  - do a bar's bid, ask and volume equal its raw row's exactly (prices are exact
    decimals; nothing is rounded or tolerated), and is its mid their midpoint?
  - is each bad record's reason true of its raw row (still forming, off the
    boundary, a repeat, out of order, crossed, invalid)? These are the only expected
    differences between raw and canonical; they are counted, not failures.
  - was the file built from the raw bytes now on disk, by the builder, validator and
    availability policy in force, and is it valid canonical-v2 (times ascending, so
    no duplicates; on the boundary; valid OHLC)?

A month with no raw, or raw and no canonical file, is reported and is not a
failure. The command exits non-zero if any month disagrees. --sample N checks N
months per instrument, evenly spaced from the first to the last of the range (each
in full); without it every month is checked. h1 and d1 only; OANDA only. Without
--sweep it only reads.

--sweep validates the data held and records the results, which is where reads (REST
bars, the SDK, the manifest and the audit's coverage state) take their raw evidence
from: they open no raw file. It goes over every h1 and d1 month held, enrolled or
not, and checks a month when it has no record, or the content or modification time
of its raw or canonical file differs from the one recorded (so a raw file that has
become newer is checked); every other month is skipped. --full (only with --sweep) checks every month, to
find damage the rules above would not. --instrument, --interval, --from and --to
are optional with --sweep and only narrow it (the config file's instruments and
interval do not); --sample does not apply. Each month's result, time and file
fingerprints go to <data root>/oanda/validation. A month read before it has been
recorded, or rebuilt since, is unknown, as is one while it is being checked again
or whose new result could not be saved. A month whose recorded pass cannot be
withdrawn is not checked and keeps that pass; the total counts it as not checked,
not as failed. The command exits non-zero if any month is failed, newly
or on record, or could not be checked or recorded; that month does not stop the
others. Run it once after
upgrading, and nightly after the refresh (etc/systemd).

It needs no token or network. The data root is --data-root, then
` + envDataRoot + `, then marketdata.root in the config file, then the default ` + store.DefaultRoot + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.sweep {
				return a.runSweep(cmd, f)
			}
			if f.full {
				return errors.New("--full applies only with --sweep")
			}
			return a.runVerify(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringSliceVar(&f.instruments, "instrument", nil, "instrument, such as EURUSD; repeat or separate with commas (default: marketdata.instruments)")
	fl.StringVar(&f.interval, "interval", "", "h1 or d1 (default: marketdata.interval)")
	fl.StringVar(&f.from, "from", "", "first instant, UTC: YYYY-MM-DD or RFC 3339 (required without --sweep)")
	fl.StringVar(&f.to, "to", "", "end of the range, exclusive, UTC: YYYY-MM-DD or RFC 3339 (required without --sweep)")
	fl.IntVar(&f.sample, "sample", 0, "check only N months per instrument, evenly spaced (0: every month)")
	fl.BoolVar(&f.sweep, "sweep", false, "validate every month held that needs it and record the results")
	fl.BoolVar(&f.full, "full", false, "with --sweep, validate every month whatever its record says")
	return cmd
}

// runVerify resolves the options and hands the request to the application
// service. Transport only: no provider and no domain package.
func (a *app) runVerify(cmd *cobra.Command, f verifyFlags) error {
	opts, err := a.resolveRange(cmd, f.buildFlags)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	out := cmd.OutOrStdout()
	var writeErr error // the first failure to write the summary
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
		}
	}
	var counts struct {
		verified, failed, noRaw, noCanonical int
		findings, rawRows                    int
		reported                             int
	}
	explained := map[string]int{}
	req := service.VerifyRequest{Instruments: opts.symbols, Interval: opts.interval, From: opts.from, To: opts.to, Sample: f.sample}
	err = service.VerifyCanonical(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), req, func(r service.PartitionVerification) {
		counts.reported++
		counts.rawRows += r.RawRows
		name := fmt.Sprintf("%s %04d-%02d", r.Instrument, r.Year, int(r.Month))
		for reason, n := range r.Explained {
			explained[reason] += n
		}
		switch r.State {
		case service.VerifyOK:
			counts.verified++
			say("%s: verified, raw rows %d, bars %d, bad %d%s\n", filepath.Join(store.Root(), r.Path), r.RawRows, r.Bars, r.Bad, explainedText(r.Explained))
		case service.VerifyNoRaw:
			counts.noRaw++
			say("%s: no raw partition\n", name)
		case service.VerifyNoCanonical:
			counts.noCanonical++
			say("%s: raw rows %d, no canonical file\n", name, r.RawRows)
		default:
			counts.failed++
			if r.Err != nil {
				say("%s: failed: %v\n", name, r.Err)
				return
			}
			say("%s: FAILED, raw rows %d, bars %d, bad %d, %d findings\n", filepath.Join(store.Root(), r.Path), r.RawRows, r.Bars, r.Bad, len(r.Findings)+r.Omitted)
			for _, fd := range r.Findings {
				say("  %s\n", fd)
			}
			if r.Omitted > 0 {
				say("  and %d more\n", r.Omitted)
			}
			counts.findings += len(r.Findings) + r.Omitted
		}
	})
	if err == nil || counts.reported > 0 { // a request that could not run has no total
		say("total: verified %d, failed %d, no raw %d, no canonical %d; raw rows %d, findings %d%s\n",
			counts.verified, counts.failed, counts.noRaw, counts.noCanonical, counts.rawRows, counts.findings, explainedText(explained))
	}
	return errors.Join(err, writeErr)
}

// runSweep resolves the data root and the optional filters and hands the sweep to
// the application service. Transport only: no provider and no domain package.
func (a *app) runSweep(cmd *cobra.Command, f verifyFlags) error {
	if cmd.Flags().Changed("sample") {
		return errors.New("--sample does not apply to --sweep")
	}
	cfg, err := loadConfig(f.config, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	req := service.SweepRequest{Instruments: f.instruments, Interval: strings.ToLower(f.interval), Full: f.full}
	for _, bound := range []struct {
		name, value string
		to          *time.Time
	}{{"from", f.from, &req.From}, {"to", f.to, &req.To}} {
		if bound.value == "" {
			continue
		}
		if *bound.to, err = parseInstant(bound.value); err != nil {
			return fmt.Errorf("--%s: %w", bound.name, err)
		}
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	out := cmd.OutOrStdout()
	var writeErr error // the first failure to write the summary
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
		}
	}
	var checked, unchanged, notChecked, verified, failed, noRaw, noCanonical, reported int
	err = service.SweepValidation(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), req, func(r service.MonthValidation) {
		reported++
		name := fmt.Sprintf("%s %s %04d-%02d", r.Instrument, r.Interval, r.Year, int(r.Month))
		switch {
		case r.NotChecked:
			notChecked++
			say("%s: NOT CHECKED: %v\n", name, r.Err)
			return
		case r.Skipped:
			unchanged++
		default:
			checked++
		}
		switch r.State {
		case service.VerifyOK:
			verified++
		case service.VerifyNoRaw:
			noRaw++
		case service.VerifyNoCanonical:
			noCanonical++
		default:
			failed++
		}
		if r.Skipped && r.State != service.VerifyBad {
			return
		}
		when := ""
		switch {
		case r.Skipped:
			when = " (on record since " + r.ValidatedAt.UTC().Format(time.RFC3339) + ")"
		case r.ValidatedAt.IsZero():
			when = " (not recorded)"
		}
		if r.State != service.VerifyBad {
			say("%s: %s%s\n", name, r.State, when)
			return
		}
		if r.Err != nil {
			say("%s: failed%s: %v\n", name, when, r.Err)
			return
		}
		say("%s: FAILED%s, raw rows %d, bars %d, bad %d, %d findings\n", name, when, r.RawRows, r.Bars, r.Bad, len(r.Findings)+r.Omitted)
		for _, fd := range r.Findings {
			say("  %s\n", fd)
		}
		if r.Omitted > 0 {
			say("  and %d more\n", r.Omitted)
		}
	})
	if err == nil || reported > 0 {
		say("total: months %d, checked %d, unchanged %d, not checked %d; verified %d, failed %d, no raw %d, no canonical %d\n",
			reported, checked, unchanged, notChecked, verified, failed, noRaw, noCanonical)
	}
	return errors.Join(err, writeErr)
}

// explainedText renders the expected differences, " (explained: incomplete 2, ...)",
// or nothing when there are none.
func explainedText(explained map[string]int) string {
	if len(explained) == 0 {
		return ""
	}
	reasons := make([]string, 0, len(explained))
	for reason := range explained {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s %d", reason, explained[reason]))
	}
	return " (explained: " + strings.Join(parts, ", ") + ")"
}
