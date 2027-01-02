package main

import (
	"context"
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

// databentoOnlyFlags are the download flags only --source databento takes.
var databentoOnlyFlags = []string{"quote-only", "max-cost", "force"}

// runDownloadDatabento resolves the options of `trader data download --source
// databento` and hands the request to the application service. Transport only.
// The data root comes from the flag, the environment or the config file; the
// file's instruments, interval and base URL describe the OANDA data and are not
// used.
func (a *app) runDownloadDatabento(cmd *cobra.Command, f downloadFlags) error {
	fl := cmd.Flags()
	if fl.Changed("interval") {
		return errors.New("--interval does not apply to --source databento: the bars are hourly")
	}
	if len(f.instruments) != 1 {
		return errors.New("--source databento needs exactly one --instrument, a futures contract such as ESH2024")
	}
	req := service.DatabentoRequest{
		Instrument: strings.ToUpper(strings.TrimSpace(f.instruments[0])),
		MaxCost:    f.maxCost, QuoteOnly: f.quoteOnly, Force: f.force,
	}
	if fl.Changed("from") || fl.Changed("to") {
		if !fl.Changed("from") || !fl.Changed("to") {
			return errors.New("--from and --to must be given together: they select a status download")
		}
		var err error
		if req.StatusFrom, err = databentoDate("from", f.from); err != nil {
			return err
		}
		if req.StatusTo, err = databentoDate("to", f.to); err != nil {
			return err
		}
	}
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	if a.getenv(envDatabentoAPIKey) == "" {
		return errors.New(envDatabentoAPIKey + " is not set (the key is read only from the environment)")
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	out := cmd.OutOrStdout()
	// The first failure to write the summary stops the run: nothing is bought
	// when its price could not be shown.
	var writeErr error
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
			stop()
		}
	}
	req.Now = a.now()
	err = service.DownloadDatabento(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.DatabentoConfig{BaseURL: strings.TrimSpace(f.baseURL), Credential: databentoKeyFromEnv{getenv: a.getenv}},
		req, func(e service.DatabentoEvent) {
			item := fmt.Sprintf("databento %s %s %s to %s", req.Instrument, e.Schema, e.Start.Format(time.RFC3339), e.End.Format(time.RFC3339))
			switch e.Kind {
			case service.DatabentoQuote:
				say("%s: quote USD %s\n", item, e.Cost)
			case service.DatabentoHeld:
				say("%s: held, no cost (response sha256 %s)\n", item, e.SHA256)
			case service.DatabentoTotal:
				say("databento %s: total to buy USD %s\n", req.Instrument, e.Cost)
			case service.DatabentoResponse:
				say("%s: response sha256 %s\n", item, e.SHA256)
			case service.DatabentoWarning:
				say("%s: warning: %s\n", item, e.Warning)
			case service.DatabentoFile:
				kept := ""
				if e.Bad > 0 {
					kept = fmt.Sprintf(", bad rows kept %d", e.Bad)
				}
				say("%s: %s, rows %d%s\n", filepath.Join(store.Root(), e.Path), e.Action, e.Rows, kept)
			}
		})
	return errors.Join(err, writeErr)
}

// databentoDate reads one end of a status range. Go's zero time is refused: the
// service takes it to mean that no date was given.
func databentoDate(flag, value string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: %q is not YYYY-MM-DD", flag, value)
	}
	if t.IsZero() {
		return time.Time{}, fmt.Errorf("--%s: %s is not a date with data", flag, value)
	}
	return t, nil
}

// databentoKeyFromEnv asks the environment for the key on every request, so the
// client never holds it.
type databentoKeyFromEnv struct{ getenv func(string) string }

func (k databentoKeyFromEnv) Key(context.Context) (string, error) {
	return k.getenv(envDatabentoAPIKey), nil
}
