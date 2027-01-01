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

const (
	// envOANDAToken is the only place the OANDA credential comes from
	// (ADR-078 S-1): there is deliberately no flag and no config key for it.
	envOANDAToken = "TRADER_OANDA_TOKEN"
	envDataRoot   = "TRADER_DATA_ROOT"

	// envAlpacaKeyID and envAlpacaSecretKey are the only place Alpaca's key pair
	// comes from (ADR-078), for `data download --source alpaca`.
	envAlpacaKeyID     = "TRADER_ALPACA_KEY_ID"
	envAlpacaSecretKey = "TRADER_ALPACA_SECRET_KEY"

	// envDatabentoAPIKey is the only place Databento's key comes from (ADR-078),
	// for `data download --source databento`.
	envDatabentoAPIKey = "TRADER_DATABENTO_API_KEY"

	// envResultsRoot is where a run's results (its RunID directory) go.
	envResultsRoot = "TRADER_RESULTS_ROOT"

	// defaultBaseURL is OANDA's practice host, so a run without a base URL can
	// only read demo data; the live host is chosen explicitly.
	defaultBaseURL = "https://api-fxpractice.oanda.com"

	// defaultRequestGap spaces provider requests so a long download stays well
	// inside OANDA's limits. A 401 is still never retried: it is a permanent
	// error (the credential), not something pacing or retrying can fix.
	defaultRequestGap = 500 * time.Millisecond
)

// newDataCmd is the "data" command group. cmd/trader is the composition root
// (ADR-089): the one place that reads the environment and the config file and
// builds the logger and the credential the packages are given.
func newDataCmd(a *app) *cobra.Command {
	data := &cobra.Command{
		Use:   "data",
		Short: "Market data commands",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	data.AddCommand(newDownloadCmd(a))
	data.AddCommand(newBuildCmd(a))
	data.AddCommand(newRebuildCmd(a))
	data.AddCommand(newStatusCmd(a))
	data.AddCommand(newVerifyCmd(a))
	data.AddCommand(newAuditCmd(a))
	data.AddCommand(newSummaryCmd(a))
	data.AddCommand(newManifestCmd(a))
	data.AddCommand(newMigrateCmd(a))
	data.AddCommand(newEnrollCmd(a))
	data.AddCommand(newWithdrawCmd(a))
	data.AddCommand(newRefreshCmd(a))
	data.AddCommand(newRequestCmd(a))
	return data
}

type downloadFlags struct {
	config      string
	dataRoot    string
	instruments []string
	interval    string
	from, to    string
	baseURL     string
	source      string

	// --source databento only.
	quoteOnly bool
	maxCost   string
	force     bool
}

func newDownloadCmd(a *app) *cobra.Command {
	var f downloadFlags
	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download OANDA candles, Stooq daily equity history, Alpaca SIP daily bars or Databento CME futures, or refresh the composed SPY series",
		Long: `Download OANDA bid/ask candles for a UTC range into the raw store, one month
partition file at a time:

  <data root>/oanda/raw/<instrument>/<YYYY>/<MM>/<instrument>-<YYYY>-<MM>-<interval>.csv

Rows already on file are never changed; only missing rows are added, and a
candle the provider still reports as forming is never stored (a price that is
still moving belongs to a tick feed, not to the immutable candle archive). The token is read
only from ` + envOANDAToken + `. The data root is --data-root, then ` + envDataRoot + `, then
marketdata.root in the config file, then the default ` + store.DefaultRoot + `; --instrument, --interval and --base-url also
fall back to that file.

With --source stooq it optionally refreshes Stooq's daily history of US funds (SPY,
SH, PSQ, QQQ, IWM, EFA, TLT, SHY, GLD and the XL sector funds, ADR-095) and of the
US stock NVDA; Stooq is the historical source, not the current one: one request per symbol, no credential, and the whole history each time,
since Stooq re-adjusts past prices on every ex-dividend date:

  trader data download --source stooq --instrument SPY

Each download is kept as received, with its URL and retrieval time, under
stooq/snapshots/<SYM>/<sha256>.raw (and .json); no earlier snapshot is ever
overwritten. It is built as a new snapshot of the series, dated the UTC day it was
retrieved, and the bars that changed, were added or were removed against the series
on disk are counted. Nothing is published unless the whole download is good: a
failed request, a file that cannot be read, a bad record, a month on disk that
cannot be compared, a bar the series on disk has and the download lacks, or a
session missing that the series on disk does not lack leaves the last good series in
place and fails the command. Without --instrument every supported symbol is refreshed. --from, --to and
--interval do not apply; --base-url is Stooq's host (default https://stooq.com), and
the config file's instruments and base_url, which describe OANDA, are not used.

With --source alpaca it downloads one symbol's whole daily history (the same funds
and NVDA)
from Alpaca's consolidated SIP feed, adjusted for splits and dividends, from 2016
to the latest bar taken as final by now (04:15 New York the next day, after the
overnight session and the free feed's delay; ADR-098), into raw monthly files that name the feed and
adjustment, beside any IEX files, which are never touched:

  <data root>/alpaca/raw/SPY/<YYYY>/<MM>/SPY-<YYYY>-<MM>-d1-sip-split-dividend.csv

Every month is rewritten, since a dividend revises the whole adjusted history;
build the series afterwards with trader data build --source alpaca. The keys are
read only from ` + envAlpacaKeyID + ` and ` + envAlpacaSecretKey + `. --base-url
defaults to https://data.alpaca.markets (the config file's is OANDA's and is not
used); --from, --to and --interval do not apply.

With --source composite it is the one refresh of a composed series (a US fund's or
NVDA's d1, ADR-100): Stooq's history before the scheduled cutover, 2022-07-05, rebased,
and Alpaca's SIP bars from it on, published only if the two series pass the overlap
and composition checks at that cutover (trader data build --help); NVDA's have not
yet been run on real data. It downloads Alpaca as --source alpaca does, builds it as data
build --source alpaca does, and composes the series again from the current
published Stooq and Alpaca versions, as data build --source composite does:

  trader data download --source composite --instrument SPY

Stooq's archived history is reused as published; it is not downloaded. The
command stops at the first step that fails, and each step publishes a complete
new version or nothing, so the previous composed series stays readable. It ends
with the series' freshness: its last bar against the latest bar expected under
Alpaca's availability. The keys are read as for --source alpaca.

With --source databento it buys one CME futures contract's data from Databento
(GLBX.MDP3, ADR-103): its definition and hourly bars, or, with --from and --to
(YYYY-MM-DD, --to exclusive), its market status messages of those days. Databento
charges for each request, so the price is asked for first: --quote-only stops
there, and nothing is bought above --max-cost, which has no default.

  trader data download --source databento --instrument ESH2024 --quote-only
  trader data download --source databento --instrument ESH2024 --max-cost 2.50

Each billed response is kept as received under databento/responses/, and the raw
files under databento/raw/ are written from it. What a stored response covers is
not bought again unless --force is given. The definition must agree with
Trader's tick size, multiplier, currency and expiry. The key is read only from
` + envDatabentoAPIKey + `. --interval does not apply.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.source != "databento" {
				for _, name := range databentoOnlyFlags {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--%s applies only to --source databento", name)
					}
				}
			}
			switch f.source {
			case "oanda":
				return a.runDownload(cmd, f)
			case "stooq":
				return a.runDownloadStooq(cmd, f)
			case "alpaca":
				return a.runDownloadAlpaca(cmd, f)
			case "composite":
				return a.runDownloadComposite(cmd, f)
			case "databento":
				return a.runDownloadDatabento(cmd, f)
			default:
				return fmt.Errorf("--source %q is not oanda, stooq, alpaca, databento or composite", f.source)
			}
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringSliceVar(&f.instruments, "instrument", nil, "instrument, such as EURUSD; repeat or separate with commas (default: marketdata.instruments)")
	fl.StringVar(&f.interval, "interval", "", "m1, h1, h4 or d1 (OANDA's default: marketdata.interval); rejected with --source databento")
	fl.StringVar(&f.from, "from", "", "first instant, UTC: YYYY-MM-DD or RFC 3339 (required for OANDA); with --source databento, optional, YYYY-MM-DD only, and with --to selects a status download")
	fl.StringVar(&f.to, "to", "", "end of the range, exclusive, UTC: YYYY-MM-DD or RFC 3339 (required for OANDA); with --source databento, optional, YYYY-MM-DD only, and given with --from")
	fl.StringVar(&f.baseURL, "base-url", "", "OANDA REST host (default: marketdata.base_url, then the practice host); with --source stooq, Stooq's host; with --source alpaca, Alpaca's market data host; with --source databento, Databento's historical API host")
	fl.StringVar(&f.source, "source", "oanda", "where to download from: oanda, stooq, alpaca or databento; or composite, to refresh the composed series")
	fl.BoolVar(&f.quoteOnly, "quote-only", false, "with --source databento, report the price and buy nothing")
	fl.StringVar(&f.maxCost, "max-cost", "", "with --source databento, the most to spend in USD, such as 2.50 (no default)")
	fl.BoolVar(&f.force, "force", false, "with --source databento, buy again what is already stored")
	return cmd
}

// runDownload resolves every option (flag, environment, file), builds the
// client with the credential injected, and downloads.
func (a *app) runDownload(cmd *cobra.Command, f downloadFlags) error {
	fl := cmd.Flags()
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return err
	}
	md := cfg.Marketdata
	if md.Provider != "" && md.Provider != "oanda" {
		return fmt.Errorf("config: marketdata.provider %q is not supported (only oanda)", md.Provider)
	}

	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), md.Root)); err != nil {
		return err
	}
	symbols := pick(fl.Changed("instrument"), f.instruments, md.Instruments)
	if len(symbols) == 0 {
		return errors.New("no instrument: set --instrument or marketdata.instruments in the config file (see --config)")
	}
	token := pickString(fl.Changed("interval"), f.interval, md.Interval)
	if token == "" {
		return errors.New("no interval: set --interval or marketdata.interval in the config file (see --config)")
	}
	from, to, err := parseRange(f.from, f.to)
	if err != nil {
		return err
	}
	baseURL := pickString(fl.Changed("base-url"), f.baseURL, md.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if a.getenv(envOANDAToken) == "" {
		return errors.New(envOANDAToken + " is not set (the token is read only from the environment)")
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	out := cmd.OutOrStdout()
	var total service.DownloadResult
	var writeErr error // the first failure to write the summary
	say := func(format string, args ...any) {
		if _, werr := fmt.Fprintf(out, format, args...); werr != nil && writeErr == nil {
			writeErr = fmt.Errorf("write summary: %w", werr)
		}
	}
	req := service.DownloadRequest{Instruments: symbols, Interval: strings.ToLower(token), From: from, To: to}
	provider := service.ProviderConfig{BaseURL: baseURL, Credential: tokenFromEnv{getenv: a.getenv}, RequestGap: a.requestGap}
	err = service.Download(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), provider, req, func(r service.DownloadResult) {
		total.Fetched += r.Fetched
		total.Added += r.Added
		total.Replaced += r.Replaced
		total.Kept += r.Kept
		total.Incomplete += r.Incomplete
		total.Differing += r.Differing
		say("%s: fetched %d, added %d, replaced %d, kept %d, not stored (incomplete) %d\n",
			filepath.Join(store.Root(), r.Path), r.Fetched, r.Added, r.Replaced, r.Kept, r.Incomplete)
	})
	say("total: fetched %d, added %d, replaced %d, kept %d, not stored (incomplete) %d, stored rows that differ from the provider %d\n",
		total.Fetched, total.Added, total.Replaced, total.Kept, total.Incomplete, total.Differing)
	return errors.Join(err, writeErr)
}

// tokenFromEnv asks the environment for the token on every request, so the
// client never holds it.
type tokenFromEnv struct{ getenv func(string) string }

func (t tokenFromEnv) Token(context.Context) (string, error) {
	return t.getenv(envOANDAToken), nil
}

// pick returns the flag's values when the flag was given, else the file's.
func pick(flagSet bool, flag, file []string) []string {
	if flagSet {
		return flag
	}
	return file
}

func pickString(flagSet bool, flag, file string) string {
	if flagSet {
		return strings.TrimSpace(flag)
	}
	return strings.TrimSpace(file)
}

// parseRange reads --from and --to, each a UTC date or an RFC 3339 instant.
func parseRange(from, to string) (time.Time, time.Time, error) {
	if from == "" || to == "" {
		return time.Time{}, time.Time{}, errors.New("--from and --to are required")
	}
	f, err := parseInstant(from)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("--from: %w", err)
	}
	t, err := parseInstant(to)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("--to: %w", err)
	}
	if !t.After(f) {
		return time.Time{}, time.Time{}, errors.New("--to must be after --from")
	}
	return f, t, nil
}

func parseInstant(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not YYYY-MM-DD or an RFC 3339 instant", s)
	}
	return t.UTC(), nil
}
