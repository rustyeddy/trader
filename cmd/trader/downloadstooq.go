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

// runDownloadStooq resolves the options of `trader data download --source stooq`
// and hands the request to the application service. Transport only. The data
// root comes from the flag, the environment or the config file; the file's
// instruments, interval and base URL describe the OANDA data and are not used.
func (a *app) runDownloadStooq(cmd *cobra.Command, f downloadFlags) error {
	fl := cmd.Flags()
	if fl.Changed("from") || fl.Changed("to") {
		return errors.New("--from and --to do not apply to --source stooq: the whole history is downloaded")
	}
	if fl.Changed("interval") && strings.ToLower(strings.TrimSpace(f.interval)) != "d1" {
		return fmt.Errorf("--source stooq has only the d1 interval, not %q", f.interval)
	}
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	var symbols []string
	for _, s := range f.instruments {
		symbols = append(symbols, strings.ToUpper(strings.TrimSpace(s)))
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
	req := service.StooqRefreshRequest{Instruments: symbols, Now: time.Now().UTC()}
	err = service.DownloadStooq(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.StooqConfig{BaseURL: strings.TrimSpace(f.baseURL)}, req, func(r service.StooqRefresh) {
			sayStooqRefresh(say, r)
		})
	return errors.Join(err, writeErr)
}

// sayStooqRefresh prints what one symbol's refresh came to.
func sayStooqRefresh(say func(string, ...any), r service.StooqRefresh) {
	sym := r.Instrument
	if r.URL != "" {
		say("%s: downloaded %d bytes from %s at %s\n", sym, r.Bytes, r.URL, r.RetrievedAt.UTC().Format(time.RFC3339))
	}
	if r.Fingerprint != "" {
		say("%s: snapshot %s as of %s, archived at %s\n", sym, r.Fingerprint, r.SnapshotAsOf, filepath.Join(store.Root(), r.SnapshotPath))
		if r.Previous == "" {
			say("%s: no previous snapshot on disk\n", sym)
		} else {
			say("%s: previous snapshot %s, still archived under %s\n", sym, r.Previous, filepath.Join(store.Root(), filepath.Dir(r.SnapshotPath)))
		}
		say("%s: against the series on disk: bars changed %d, added %d, removed %d", sym, r.Changes.Changed, r.Changes.Added, r.Changes.Removed)
		if r.Changes.Unreadable > 0 {
			say(", months not compared (unreadable) %d", r.Changes.Unreadable)
		}
		say("\n")
	}
	if published := r.Built + r.Replaced + r.Unchanged; published > 0 {
		say("%s: months built %d, unchanged %d, replaced %d; good bars %d, bad records %d\n",
			sym, r.Built, r.Unchanged, r.Replaced, r.Good, r.Bad)
	}
	switch {
	case r.Err != nil && r.Built+r.Replaced > 0:
		say("%s: FAILED after publishing %d months: %v; reads refuse the series until the refresh is run again\n",
			sym, r.Built+r.Replaced, r.Err)
	case r.Err != nil:
		say("%s: FAILED, nothing published, the series on disk is unchanged: %v\n", sym, r.Err)
	default:
		say("%s: %s, last bar %s, latest expected %s", sym, r.Series.State, day(r.Series.LastBar), day(r.Series.Expected))
		if r.Series.Reason != "" {
			say(" (%s)", r.Series.Reason)
		}
		say("\n")
	}
}

// day is a bar's date, or "none".
func day(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.DateOnly)
}
