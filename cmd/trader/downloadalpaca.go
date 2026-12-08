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

// runDownloadAlpaca resolves the options of `trader data download --source
// alpaca` and hands the request to the application service. Transport only. The
// data root comes from the flag, the environment or the config file; the file's
// instruments, interval and base URL describe the OANDA data and are not used.
func (a *app) runDownloadAlpaca(cmd *cobra.Command, f downloadFlags) error {
	fl := cmd.Flags()
	for _, name := range []string{"from", "to", "interval"} {
		if fl.Changed(name) {
			return fmt.Errorf("--%s does not apply to --source alpaca: the whole daily history is downloaded", name)
		}
	}
	if len(f.instruments) != 1 {
		return errors.New("--source alpaca needs exactly one --instrument")
	}
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	if a.getenv(envAlpacaKeyID) == "" || a.getenv(envAlpacaSecretKey) == "" {
		return errors.New(envAlpacaKeyID + " and " + envAlpacaSecretKey + " must be set (the keys are read only from the environment)")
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
	counts := map[string]int{}
	symbol := strings.ToUpper(strings.TrimSpace(f.instruments[0]))
	got, err := service.DownloadAlpaca(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		service.AlpacaConfig{BaseURL: strings.TrimSpace(f.baseURL), Credential: alpacaKeysFromEnv{getenv: a.getenv}},
		service.AlpacaDownloadRequest{Instrument: symbol, Now: a.now()},
		func(m service.AlpacaRawMonth) {
			counts[m.Action]++
			say("%s: %s, bars %d\n", filepath.Join(store.Root(), m.Path), m.Action, m.Bars)
		})
	say("alpaca %s d1: feed %s, adjustment %s; retrieved %s, bars stamped through %s\n", symbol, got.Feed, got.Adjustment,
		got.Retrieved.Format(time.RFC3339), got.End.Format(time.RFC3339))
	if err == nil {
		say("total: months %d (added %d, changed %d, same %d); bars %d, %s to %s\n", counts["added"]+counts["changed"]+counts["same"],
			counts["added"], counts["changed"], counts["same"], got.Bars, got.First.Format(time.DateOnly), got.Last.Format(time.DateOnly))
	}
	return errors.Join(err, writeErr)
}

// alpacaKeysFromEnv asks the environment for the keys on every request, so the
// client never holds them.
type alpacaKeysFromEnv struct{ getenv func(string) string }

func (k alpacaKeysFromEnv) Keys(context.Context) (string, string, error) {
	return k.getenv(envAlpacaKeyID), k.getenv(envAlpacaSecretKey), nil
}
