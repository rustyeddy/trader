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

// runBuildDatabento resolves the options of `trader data build --source
// databento` and hands the request to the application service. Transport only.
func (a *app) runBuildDatabento(cmd *cobra.Command, f buildFlags) error {
	fl := cmd.Flags()
	for _, name := range []string{"from", "to", "input", "member", "snapshot-as-of"} {
		if fl.Changed(name) {
			return fmt.Errorf("--%s does not apply to --source databento: the series is built from the contract's raw months", name)
		}
	}
	if len(f.instruments) != 1 {
		return errors.New("--source databento needs exactly one --instrument")
	}
	interval := "h1"
	if fl.Changed("interval") {
		interval = strings.ToLower(strings.TrimSpace(f.interval))
	}
	if interval != "h1" && interval != "d1" {
		return fmt.Errorf("--source databento has only h1 and d1, not %q", f.interval)
	}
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
	symbol := strings.ToUpper(strings.TrimSpace(f.instruments[0]))
	log := logging.WithComponent(slog.Default(), logging.ComponentMarketData)
	req := service.DatabentoBuildRequest{Instrument: symbol, BuiltAt: a.now().UTC()}
	month := func(r service.PartitionResult) {
		counts[r.Action]++
		good += r.Good
		say("%s: %s, good %d, bad %d\n", filepath.Join(store.Root(), r.Path), r.Action, r.Good, r.Bad)
	}
	total := func() {
		say("total: built %d, unchanged %d, replaced %d; good bars %d\n",
			counts[service.Built], counts[service.Unchanged], counts[service.Replaced], good)
	}
	if interval == "d1" {
		built, err := service.BuildDatabentoDaily(ctx, log, req, month)
		switch {
		case errors.Is(err, service.ErrNotPublished):
			say("%s: nothing published; the series on disk is unchanged\n", symbol)
		case err == nil:
			say("data: built from h1 version %s, d1 bars available when the session's last hour is\n", built.HourlyVersion)
			sayVersion(say, "", built.Version, built.PreviousVersion)
			total()
			for _, d := range built.Missing {
				say("%s: %s: no daily bar, %d of %d expected hours missing\n", symbol, d.TradeDate, d.Missing, d.Expected)
			}
		}
		return errors.Join(err, writeErr)
	}
	built, err := service.BuildDatabento(ctx, log, req, month)
	if built.Fingerprint != "" {
		say("snapshot: %s as of %s, archived at %s\n", built.Fingerprint, built.SnapshotAsOf, filepath.Join(store.Root(), built.SnapshotPath))
		say("data: trade prices, adjustment unadjusted (documented), h1 bars available when the hour ends\n")
	}
	sayVersion(say, "", built.Version, built.PreviousVersion)
	switch {
	case errors.Is(err, service.ErrNotPublished):
		say("%s: nothing published; the series on disk is unchanged\n", symbol)
	case err == nil:
		total()
		if built.Missing > 0 {
			say("%s: %s without a good bar; trader data audit --allow-missing --allow-bad lists them\n", symbol, plural(built.Missing, "expected hour"))
		}
		if built.Bad > 0 {
			say("%s: %s\n", symbol, plural(built.Bad, "bad record"))
			err = fmt.Errorf("%w: %d", errBadRecords, built.Bad)
		}
	}
	return errors.Join(err, writeErr)
}
