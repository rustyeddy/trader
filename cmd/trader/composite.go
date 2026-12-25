package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

// maxDiscrepanciesShown bounds how many discrepancies a build lists, before the
// cutover and recorded after it; it counts them all.
const maxDiscrepanciesShown = 5

// compositeSymbol checks the options `data build` and `data download` share for
// --source composite and returns the one instrument. names are the flags that do
// not apply.
func compositeSymbol(cmd *cobra.Command, instruments []string, interval string, names ...string) (string, error) {
	fl := cmd.Flags()
	for _, name := range names {
		if fl.Changed(name) {
			return "", fmt.Errorf("--%s does not apply to --source composite: the series is composed whole", name)
		}
	}
	if len(instruments) != 1 {
		return "", errors.New("--source composite needs exactly one --instrument")
	}
	if fl.Changed("interval") && strings.ToLower(strings.TrimSpace(interval)) != "d1" {
		return "", fmt.Errorf("--source composite has only d1, not %q", interval)
	}
	return strings.ToUpper(strings.TrimSpace(instruments[0])), nil
}

// runBuildComposite resolves the options of `trader data build --source
// composite` and hands the request to the application service. Transport only.
func (a *app) runBuildComposite(cmd *cobra.Command, f buildFlags) error {
	symbol, err := compositeSymbol(cmd, f.instruments, f.interval, "from", "to", "input", "member", "snapshot-as-of")
	if err != nil {
		return err
	}
	if err := a.useConfiguredRoot(cmd, f.config, f.dataRoot); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	say, writeErr := sayer(cmd)
	built, err := service.BuildComposite(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.CompositeBuildRequest{Instrument: symbol, BuiltAt: a.now().UTC()}, nil)
	sayCompositeBuild(say, symbol, built, err)
	return errors.Join(err, *writeErr)
}

// runDownloadComposite resolves the options of `trader data download --source
// composite` and hands the request to the application service: one refresh of
// the composed series. Transport only.
func (a *app) runDownloadComposite(cmd *cobra.Command, f downloadFlags) error {
	symbol, err := compositeSymbol(cmd, f.instruments, f.interval, "from", "to")
	if err != nil {
		return err
	}
	if err := a.useConfiguredRoot(cmd, f.config, f.dataRoot); err != nil {
		return err
	}
	if a.getenv(envAlpacaKeyID) == "" || a.getenv(envAlpacaSecretKey) == "" {
		return errors.New(envAlpacaKeyID + " and " + envAlpacaSecretKey + " must be set (the keys are read only from the environment)")
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	say, writeErr := sayer(cmd)
	months := 0
	got, err := service.DownloadComposite(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.AlpacaConfig{BaseURL: strings.TrimSpace(f.baseURL), Credential: alpacaKeysFromEnv{getenv: a.getenv}},
		service.CompositeRefreshRequest{Instrument: symbol, Now: a.now()}, func(service.AlpacaRawMonth) { months++ })
	if d := got.Download; !d.Retrieved.IsZero() {
		say("alpaca %s d1: feed %s, adjustment %s; retrieved %s, bars stamped through %s\n", symbol, d.Feed, d.Adjustment,
			d.Retrieved.Format(time.RFC3339), d.End.Format(time.RFC3339))
	}
	if d := got.Download; d.Bars > 0 {
		say("alpaca %s d1: raw months %d; bars %d, %s to %s\n", symbol, months, d.Bars, d.First.Format(time.DateOnly), d.Last.Format(time.DateOnly))
	}
	if b := got.Alpaca; b.Fingerprint != "" {
		say("alpaca %s d1: snapshot %s as of %s\n", symbol, b.Fingerprint, b.SnapshotAsOf)
		sayVersion(say, "alpaca "+symbol+" d1: ", b.Version, b.PreviousVersion)
	}
	sayCompositeBuild(say, symbol, got.Build, err)
	if s := got.Series; s.State != "" {
		say("composite %s d1: %s, last bar %s, latest expected %s", symbol, s.State, day(s.LastBar), day(s.Expected))
		if s.Reason != "" {
			say(" (%s)", s.Reason)
		}
		say("\n")
	}
	return errors.Join(err, *writeErr)
}

// sayCompositeBuild prints what composing a series came to.
func sayCompositeBuild(say func(string, ...any), symbol string, b service.CompositeBuild, err error) {
	name := "composite " + symbol + " d1: "
	if !b.Composition.IsZero() {
		c, v := b.Composition, b.Check
		say("%scomposed: %s\n", name, compositionText(c))
		say("%sinputs: %s bars %d before %s, %s bars %d from it\n", name, c.Before.Source, b.BeforeBars, c.Cutover, c.From.Source, b.FromBars)
		tolerance := v.Tolerance
		if v.ReturnTolerance != "" {
			tolerance += " (daily returns " + v.ReturnTolerance + ")"
		}
		say("%soverlap %s to %s, %d sessions; tolerance %s, level window %d sessions; first verified session %s\n",
			name, v.OverlapFirst, v.OverlapLast, v.Sessions, tolerance, v.Window, v.FirstVerified)
		say("%sdiscrepancies before the cutover, which %s supplies: %d\n", name, c.Before.Source, v.BeforeCutover)
		sayDiscrepancies(say, name, c, b.Discrepancies)
		if v.Recorded == nil {
			say("%sdiscrepancies after the cutover, on the reviewed list: %d\n", name, len(v.Reviewed))
			for _, d := range v.Reviewed {
				say("%s  %s: %s return %s, %s return %s, the reviewed difference %s: %s\n", name, d.Session, c.Before.Source, d.Before,
					c.From.Source, d.From, d.Expected, d.Reason)
			}
		} else {
			say("%sdiscrepancies after the cutover, recorded, which %s supplies: %d\n", name, c.From.Source, len(v.Recorded))
			sayDiscrepancies(say, name, c, v.Recorded)
		}
		for _, g := range v.Gaps {
			say("%smissing sessions kept as a gap: %d from %s (%s)\n", name, g.Sessions, g.First, g.Source)
		}
	}
	if b.Fingerprint != "" {
		say("%ssnapshot %s as of %s, archived at %s\n", name, b.Fingerprint, b.SnapshotAsOf, filepath.Join(store.Root(), b.SnapshotPath))
		say("%sagainst the series on disk: %s\n", name, b.Changes)
	}
	sayVersion(say, name, b.Version, b.PreviousVersion)
	switch {
	case errors.Is(err, service.ErrNotPublished), errors.Is(err, service.ErrComposition):
		say("%snothing published; the series on disk is unchanged\n", name)
	case err != nil:
		say("%sFAILED; the series on disk is unchanged unless a version is named above: %v\n", name, err)
	}
}

// sayDiscrepancies lists the first maxDiscrepanciesShown of list, which is
// largest first, and counts the rest.
func sayDiscrepancies(say func(string, ...any), name string, c service.Composition, list []service.Discrepancy) {
	for i, d := range list {
		if i == maxDiscrepanciesShown {
			say("%s  and %d more\n", name, len(list)-maxDiscrepanciesShown)
			return
		}
		say("%s  %s: %s return %s, %s return %s\n", name, d.Session, c.Before.Source, d.Before, c.From.Source, d.From)
	}
}

// compositionText is a composed series' identity on one line.
func compositionText(c service.Composition) string {
	in := func(i service.CompositionInput) string {
		feed := ""
		if i.Feed != "" {
			feed = " " + i.Feed
		}
		return fmt.Sprintf("%s%s %s (version %s)", i.Source, feed, i.Snapshot, i.Version)
	}
	return fmt.Sprintf("%s before %s, %s from it; %s prices x %s (%s)", in(c.Before), c.Cutover, in(c.From),
		c.Before.Source, c.Factor, c.Rebase)
}

// sayer is a printer to cmd's output that keeps the first write error.
func sayer(cmd *cobra.Command) (func(string, ...any), *error) {
	out := cmd.OutOrStdout()
	var writeErr error
	return func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
		}
	}, &writeErr
}

// useConfiguredRoot points the store at the data root from the flag, the
// environment or the config file.
func (a *app) useConfiguredRoot(cmd *cobra.Command, config, dataRoot string) error {
	cfg, err := loadConfig(config, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	return useRoot(resolveRoot(dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root))
}
