package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

// rebuildFlags are the options of `trader data rebuild`.
type rebuildFlags struct {
	config, dataRoot             string
	source, instrument, snapshot string
}

func newRebuildCmd(a *app) *cobra.Command {
	var f rebuildFlags
	cmd := &cobra.Command{
		Use:   "rebuild",
		Short: "Rebuild a Stooq, Alpaca, Databento or composite series from its archived input, as a new version",
		Long: `Rebuild one published trade-price series (a US fund's Stooq, Alpaca or composite series, d1;
or an ES or MES contract's Databento series, h1) from
the archived input it was built from, under the builder, calendar and availability
policy of this binary, and publish it as a new version, keeping the previous one
(ADR-098):

  trader data rebuild --source stooq --instrument SPY --snapshot sha256:<hex>

It is the way back after an upgrade (a new calendar or availability policy) has
made the published months unreadable: a strict refresh (data download --source
stooq, data build --source alpaca) refuses to compare with months it cannot read
and stays refused. --snapshot pins the input: the fingerprint of a snapshot
archived under <source>/snapshots/<SYM>/, which every month of the published
series must record (the version's manifest.json, or the snapshot_fingerprint
in each month's # meta line for a series built before versions; a rebuild that
names another archived snapshot says which one the series records). The bytes are
verified against it and parsed as when they were first built.

Nothing is published, and the series stays as it was, when the snapshot was never
archived, the published series was built from another one (or there is none: use
data build), or the rebuilt series has a bad record or lacks a bar of a month on
disk that can still be read. A rebuild takes no network and no token.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runRebuild(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.source, "source", "", "stooq, alpaca, databento or composite (required)")
	fl.StringVar(&f.instrument, "instrument", "", "the series' symbol, such as SPY (required)")
	fl.StringVar(&f.snapshot, "snapshot", "", "the archived input to rebuild from: sha256:<hex> (required)")
	return cmd
}

// runRebuild resolves the data root and hands the request to the application
// service. Transport only.
func (a *app) runRebuild(cmd *cobra.Command, f rebuildFlags) error {
	source := strings.ToLower(strings.TrimSpace(f.source))
	symbol := strings.ToUpper(strings.TrimSpace(f.instrument))
	switch {
	case source != service.SourceStooq && source != service.SourceAlpaca && source != service.SourceComposite &&
		source != service.SourceDatabento:
		return fmt.Errorf("--source %q is not stooq, alpaca, databento or composite", f.source)
	case symbol == "":
		return errors.New("--instrument is required")
	case strings.TrimSpace(f.snapshot) == "":
		return errors.New("--snapshot is required: the archived input the series was built from")
	}
	fl := cmd.Flags()
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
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
	counts := map[service.Action]int{}
	good := 0
	built, err := service.RebuildSeries(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.RebuildRequest{Source: source, Instrument: symbol, Snapshot: strings.TrimSpace(f.snapshot), BuiltAt: a.now().UTC()},
		func(r service.PartitionResult) {
			counts[r.Action]++
			good += r.Good
			say("%s: %s, good %d, bad %d\n", filepath.Join(store.Root(), r.Path), r.Action, r.Good, r.Bad)
		})
	if built.Fingerprint != "" {
		say("snapshot: %s as of %s, archived at %s\n", built.Fingerprint, built.SnapshotAsOf, filepath.Join(store.Root(), built.SnapshotPath))
		say("against the series on disk: %s\n", built.Changes)
	}
	sayVersion(say, "", built.Version, built.PreviousVersion)
	switch {
	case errors.Is(err, service.ErrNotPublished):
		say("%s: nothing published; the series on disk is unchanged\n", symbol)
	case err == nil:
		say("total: built %d, unchanged %d, replaced %d; good bars %d\n",
			counts[service.Built], counts[service.Unchanged], counts[service.Replaced], good)
	}
	return errors.Join(err, writeErr)
}
