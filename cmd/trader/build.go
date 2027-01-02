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

// buildFlags are the options of `trader data build`: the same as download's that
// apply (there is no token and no host, since nothing is fetched).
type buildFlags struct {
	config      string
	dataRoot    string
	instruments []string
	interval    string
	from, to    string
}

// stooqFlags are the options only `trader data build --source stooq` takes.
type stooqFlags struct {
	source, input, member, asOf string
}

func newBuildCmd(a *app) *cobra.Command {
	var f buildFlags
	var s stooqFlags
	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build canonical bars from the raw store",
		Long: `Build canonical-v2 bars (ADR-090) from the raw OANDA store, one month
partition file at a time:

  <data root>/oanda/canonical/<instrument>/<YYYY>/<MM>/<instrument>-<YYYY>-<MM>-<interval>.csv

Each bar gets its mid price and its modeled availability time. A raw row that is
not a good bar (still forming, off the interval boundary, crossed, malformed in
shape, a duplicate or out of order) is kept in the file as a bad record with its
reason and raw row number, so a partition with bad records is never mistaken for
complete data. A month whose raw file is missing is reported and skipped; a month
that cannot be built is reported as failed and the rest carry on. A file already
built from the same raw bytes is left alone; one from a different build is
replaced. Each month built or unchanged is validated against raw and the result
recorded for reads (trader data verify --sweep); if it cannot be recorded the
month is still published, the others go on and the command fails. A validation
that is recorded as failed does not fail the build. Raw is only read. The command needs no token and makes no network call.
The data root is --data-root, then ` + envDataRoot + `, then marketdata.root in
the config file, then the default ` + store.DefaultRoot + `; --instrument and
--interval also fall back to that file.
h1 and d1 only.

The US funds --source stooq and alpaca support are SPY, SH, PSQ, QQQ, IWM, EFA,
TLT, SHY, GLD, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV and XLY, and they support
the US stock NVDA; composite has them all.

With --source stooq it builds the whole history of one US fund's or NVDA's daily trade bars
(canonical-trade-v1, ADR-095) from Stooq's own daily format:

  trader data build --source stooq --instrument SPY \
    --input stooq/raw/d_us_txt.zip --member 'data/daily/us/nyse etfs/2/spy.us.txt' \
    --snapshot-as-of 2026-09-10

--input is relative to the data root: the bundle ZIP, with --member naming the
symbol's file, or that file extracted. The bytes are archived unchanged under
stooq/snapshots/SPY/ and every month of the series is published; there is no
--from or --to, since a series is one snapshot. --snapshot-as-of is the date the
input was obtained, required the first time its bytes are built. A row that is not
a good bar is kept as a bad record, and the command then fails after publishing.
--instrument must be given; --interval is d1.

With --source alpaca it builds one US fund's or NVDA's daily trade bars from the raw SIP months
trader data download --source alpaca wrote (ADR-098):

  trader data build --source alpaca --instrument SPY

The raw months must be one download. They are archived as one snapshot under
alpaca/snapshots/SPY/, and the whole series is published at once, only if it has
no bad records, keeps every bar already published and adds no unexplained gap;
otherwise nothing is published and the series on disk stays as it was. It is
published as a new version, switched in atomically; the version it replaces is
kept under alpaca/versions/SPY/d1/ (ADR-098). Bars open at 09:30 and are
available at 04:15 New York the next day (us-equity-overnight-v1). A date after the US equity calendar's last
(2028-12-31) fails the build.

With --source composite it composes a fund's or NVDA's daily series from the
current published Stooq and Alpaca versions (ADR-100):

  trader data build --source composite --instrument SPY

Stooq supplies the sessions before the cutover (2022-07-05 for every symbol), its
prices multiplied by Alpaca's close over Stooq's on the
cutover session, and Alpaca every session from it on, unchanged; a session
either lacks stays missing, a gap that status and audit report. It refuses,
publishing nothing, unless both inputs load whole (every month their published
versions list) and the price ratio stays within the tolerance of the factor over
20 overlapping sessions before the cutover and 20 after it: 1 bp for SPY, 15 bp
for the other funds and NVDA. For SPY every overlapping daily return from the cutover on
must also agree within 1 bp or be on the reviewed list with its reviewed
difference. For the other funds and NVDA a later difference over 5 bp is listed and
recorded in the snapshot, not refused. The composed bars are archived as one
snapshot under composite/snapshots/<SYM>/ and published as a new version under
composite/versions/<SYM>/d1/; once the series is published, a build that would
drop a bar or add a gap publishes nothing. Every bar is available at 04:15 New
York the next day, Alpaca's policy.

With --source databento it builds one ES or MES contract's hourly trade bars
from the raw months trader data download --source databento wrote, or its daily
bars from the published hourly ones (ADR-103):

  trader data build --source databento --instrument ESH2024
  trader data build --source databento --instrument ESH2024 --interval d1

For h1, the default, the raw months must be one download. They are archived as one snapshot under
databento/snapshots/ESH2024/ and the whole series is published at once as a new
version. A missing hour or a bad row does not stop it: nothing is filled, the
hour stays a gap (trader data audit --allow-missing --allow-bad lists them) and the row a bad record, and
with bad records the command fails after publishing. A download that lacks a bar
already published publishes nothing. Prices are unadjusted, a bar is available
when its hour ends, and the calendar covers trade dates to 2024-12-31.

For d1 there is one bar per CME trade date, built from the published h1 series:
the first hour's open, the highest high, the lowest low, the last hour's close
(the last trade, not the settlement) and the summed volume. It opens when the
session opens, is in the file of that instant's UTC month, and is available when
the session's last expected hour is (cme-session-close-v1). A trade date missing
an expected hour gets no bar and is listed; the others are published. The d1
series is stale once the h1 series is published again: build it again.

--instrument must be one contract; --interval is h1 or d1; there is no --from or
--to.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch s.source {
			case "oanda":
				for _, name := range []string{"input", "member", "snapshot-as-of"} {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--%s applies only to --source stooq", name)
					}
				}
				return a.runBuild(cmd, f)
			case "stooq":
				return a.runBuildStooq(cmd, f, s)
			case "alpaca":
				return a.runBuildAlpaca(cmd, f)
			case "composite":
				return a.runBuildComposite(cmd, f)
			case "databento":
				return a.runBuildDatabento(cmd, f)
			default:
				return fmt.Errorf("--source %q is not oanda, stooq, alpaca, databento or composite", s.source)
			}
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringSliceVar(&f.instruments, "instrument", nil, "instrument, such as EURUSD; repeat or separate with commas (default: marketdata.instruments)")
	fl.StringVar(&f.interval, "interval", "", "h1 or d1 (default: marketdata.interval for oanda, h1 for databento, which has both; each other source has one interval)")
	fl.StringVar(&f.from, "from", "", "first instant, UTC: YYYY-MM-DD or RFC 3339 (oanda only, required)")
	fl.StringVar(&f.to, "to", "", "end of the range, exclusive, UTC: YYYY-MM-DD or RFC 3339 (oanda only, required)")
	fl.StringVar(&s.source, "source", "oanda", "where the raw data came from: oanda, stooq, alpaca or databento; or composite, composed from stooq and alpaca")
	fl.StringVar(&s.input, "input", "", "stooq: the file to read, relative to the data root (required)")
	fl.StringVar(&s.member, "member", "", "stooq: the symbol's file inside a ZIP input")
	fl.StringVar(&s.asOf, "snapshot-as-of", "", "stooq: the date the input was obtained, YYYY-MM-DD (required for new bytes)")
	return cmd
}

// rangeOptions are the options build and status share: what to read, and the data
// root, resolved from flag, environment and file.
type rangeOptions struct {
	symbols     []string
	interval    string
	from, to    time.Time
	resultsRoot string // results.root of the config file; the flag and the environment are not here
	source      string // the source of the read (resolveSourceRange); empty for a build
	// research is the config file's research policies.
	research service.PolicyConfig
}

// resolveRange resolves the shared options (flag, environment, file) and points
// the store at the configured data root. It reads no token and makes no request.
func (a *app) resolveRange(cmd *cobra.Command, f buildFlags) (rangeOptions, error) {
	fl := cmd.Flags()
	cfg, err := loadConfig(f.config, fl.Changed("config"))
	if err != nil {
		return rangeOptions{}, err
	}
	md := cfg.Marketdata
	if md.Provider != "" && md.Provider != "oanda" {
		return rangeOptions{}, fmt.Errorf("config: marketdata.provider %q is not supported (only oanda)", md.Provider)
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), md.Root)); err != nil {
		return rangeOptions{}, err
	}
	symbols := pick(fl.Changed("instrument"), f.instruments, md.Instruments)
	if len(symbols) == 0 {
		return rangeOptions{}, errors.New("no instrument: set --instrument or marketdata.instruments in the config file (see --config)")
	}
	interval := strings.ToLower(pickString(fl.Changed("interval"), f.interval, md.Interval))
	if interval == "" {
		return rangeOptions{}, errors.New("no interval: set --interval or marketdata.interval in the config file (see --config)")
	}
	from, to, err := parseRange(f.from, f.to)
	if err != nil {
		return rangeOptions{}, err
	}
	return rangeOptions{symbols: symbols, interval: interval, from: from, to: to, resultsRoot: cfg.Results.Root, research: cfg.Research}, nil
}

// runBuild resolves every option and hands the request to the application
// service. It is transport only: no provider and no domain package is imported
// here.
func (a *app) runBuild(cmd *cobra.Command, f buildFlags) error {
	opts, err := a.resolveRange(cmd, f)
	if err != nil {
		return err
	}
	symbols, interval, from, to := opts.symbols, opts.interval, opts.from, opts.to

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
		built, unchanged, replaced, missing, failed int
		good, bad                                   int
		reported                                    int // partitions reported so far
	}
	req := service.BuildRequest{Instruments: symbols, Interval: interval, From: from, To: to, BuiltAt: time.Now().UTC()}
	err = service.BuildCanonical(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), req, func(r service.PartitionResult) {
		counts.reported++
		counts.good += r.Good
		counts.bad += r.Bad
		switch r.Action {
		case service.Built:
			counts.built++
		case service.Unchanged:
			counts.unchanged++
		case service.Replaced:
			counts.replaced++
		case service.Missing:
			counts.missing++
		case service.Failed:
			counts.failed++
		}
		name := fmt.Sprintf("%s %04d-%02d", r.Instrument, r.Year, int(r.Month))
		switch r.Action {
		case service.Missing:
			say("%s: no raw partition\n", name)
		case service.Failed:
			say("%s: failed: %v\n", name, r.Err)
		default:
			say("%s: %s, good %d, bad %d\n", filepath.Join(store.Root(), r.Path), r.Action, r.Good, r.Bad)
		}
		if r.NotValidated != nil {
			say("%s: %v\n", name, r.NotValidated)
		}
	})
	if err == nil || counts.reported > 0 { // a request that could not run has no total
		say("total: built %d, unchanged %d, replaced %d, missing raw %d, failed %d; good bars %d, bad records %d\n",
			counts.built, counts.unchanged, counts.replaced, counts.missing, counts.failed, counts.good, counts.bad)
	}
	return errors.Join(err, writeErr)
}
