package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

// backtestFlags are the options of `trader backtest`: status's, plus the source.
type backtestFlags struct {
	statusFlags
	source       string
	resultsRoot  string
	researchOnly bool
	asRecorded   bool
	policy       policyFlags
}

// policyFlags are the research policy a run asks for: a named policy, overrides,
// or both. A flag that was not given inherits.
type policyFlags struct {
	name, sizing, riskPerTrade, equityFraction, maxAggregateRisk string
	maxOrderNotional, maxOrderLeverage, maxGrossLeverage         string
	disable                                                      []string
}

func (p *policyFlags) register(fl *pflag.FlagSet) {
	fl.StringVar(&p.name, "policy", "", "a named research policy of research.policies in the config file")
	fl.StringVar(&p.sizing, "sizing", "", "override the sizing rule: stop_risk or equity_fraction")
	fl.StringVar(&p.riskPerTrade, "risk-per-trade", "", "override the planned loss per trade, a fraction of equity (0.01 is 1%)")
	fl.StringVar(&p.equityFraction, "equity-fraction", "", "override the equity_fraction target, a fraction of equity (1 is 100%)")
	fl.StringVar(&p.maxAggregateRisk, "max-aggregate-risk", "", "override the aggregate planned loss limit, a fraction of equity")
	fl.StringVar(&p.maxOrderNotional, "max-order-notional", "", "override the largest notional of one order, in USD")
	fl.StringVar(&p.maxOrderLeverage, "max-order-leverage", "", "override the per-order leverage cap, a multiple of equity")
	fl.StringVar(&p.maxGrossLeverage, "max-gross-leverage", "", "override the account-wide leverage cap, a multiple of equity")
	fl.StringSliceVar(&p.disable, "disable", nil, "turn off per_trade_risk or aggregate_risk")
}

// selection is the service's request: an override only for each flag given, so
// an empty or zero value is refused rather than read as absent.
func (p policyFlags) selection(fl *pflag.FlagSet) (service.PolicySelection, error) {
	if fl.Changed("policy") && p.name == "" {
		return service.PolicySelection{}, errors.New("--policy is empty")
	}
	given := map[string]string{}
	for flag, value := range map[string]string{
		"sizing": p.sizing, "risk-per-trade": p.riskPerTrade, "equity-fraction": p.equityFraction,
		"max-aggregate-risk": p.maxAggregateRisk, "max-order-notional": p.maxOrderNotional,
		"max-order-leverage": p.maxOrderLeverage, "max-gross-leverage": p.maxGrossLeverage,
	} {
		if fl.Changed(flag) {
			given[strings.ReplaceAll(flag, "-", "_")] = value
		}
	}
	if fl.Changed("disable") && len(p.disable) == 0 {
		return service.PolicySelection{}, errors.New("--disable is empty")
	}
	return service.ParsePolicySelection(p.name, given, p.disable)
}

func newBacktestCmd(a *app) *cobra.Command {
	var f backtestFlags
	cmd := &cobra.Command{
		Use:   "backtest",
		Short: "Backtest canonical bars from the data store",
		Long: `Backtest the canonical bars (ADR-090) of one or more instruments over a UTC
range, all at one interval and from one source, on one shared account: EMAX on each
instrument, with the fixed settings of the EMAX scenarios. Every bar available at
the same instant reaches the strategy together; an instrument with no bar at that
instant is absent, never carried forward.

The run and its warm-up take the regular session: a quote bar that opens from
Friday 17:00 to Sunday 17:00 New York is left out, so it cannot warm up, signal or
fill. --as-recorded takes every observation instead, as a diagnostic. run.json
records the selection and how many bars it left out ("session").

Months are loaded as trader data status describes them: by default the run fails
if any month is stale, missing or bad. --allow-bad and --allow-missing accept
those two (a stale month is never accepted). The command reads only, needs no
token and makes no network call. The data root is --data-root, then
` + envDataRoot + `, then marketdata.root in the config file, then the default ` + store.DefaultRoot + `;
--instrument and --interval also fall back to that file. h1 and d1 only; the
engine trades the instruments it has a market for.

Every run is journaled: it gets a RunID and a directory of that name under the
results root, holding run.json (what the run was, and how it ended, with the
summary and its maximum equity drawdowns), events.jsonl (every order transition)
and account.jsonl (the account's equity after every frame). The results root is --results-root, then
` + envResultsRoot + `, then results.root in the config file, then the default ` + service.DefaultResultsRoot + `.
A run that fails or is cancelled is journaled too, with its status and why.

A run is sized under the account's defaults, then the policy --policy names, then
this run's override flags (--sizing, --risk-per-trade, --equity-fraction, the
--max- limits and --disable), all against research in the config file, which the
owner writes. An unknown name, an invalid value or an override that loosens a
setting further than research.authorized allows is refused before the run exists.
run.json's settings record what was in effect. With no config and none of these
flags the run is sized as before.

--source stooq backtests Stooq's SPY, QQQ, SH, PSQ and NVDA daily trade bars
(ADR-095, ADR-099): the
prices are trade prices with no bid or ask, dividend-adjusted by Stooq (for SH,
PSQ and NVDA that adjustment is unverified), and no commission,
spread or slippage is charged, so the result is research-only, not evidence of
executable performance. Such a run is refused unless --research-only accepts it,
and run.json then records "evidence": {"class": "research-only", ...} and the
snapshot, adjustment and calendar of the bars ("data"). With --source stooq,
--instrument is required, --interval defaults to d1, and the config file's
instrument list and interval are not used. SPY, QQQ, SH, PSQ and NVDA have
markets: each trades whole shares on a cash account (margin rate 1) and is never
sold short. The 2% entry buffer was measured on SPY only and is unmeasured for
NVDA, so check a run's rejected entries. The other funds can be read but not
backtested.

--source composite backtests the composed daily series of SPY, QQQ, SH, PSQ or
NVDA (ADR-100): Stooq's history before the scheduled cutover, 2022-07-05, rebased,
and Alpaca's SIP bars from it on. A composite is published only if the two series
pass the overlap and composition checks at that cutover (trader data build --help);
NVDA's have not yet been run on real data. It trades as --source stooq does, is
research-only for the same reasons and one
more (composed-sources), and needs --research-only; its data object also names
the composition (both inputs' snapshots and versions, the cutover and the
factor). Every bar is available at 04:15 New York the next day, Alpaca's policy:
the strategy decides then, before the next session opens, and a market order
fills at the next session's open, as on Stooq. Each single provider stays
selectable: --source stooq is unchanged.
`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runBacktest(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.source, "source", "", "the source whose canonical bars are traded (one Trader can backtest: oanda, stooq or composite; default: the instruments' default source)")
	fl.BoolVar(&f.researchOnly, "research-only", false, "accept a research-only run: required by --source stooq and composite")
	fl.StringSliceVar(&f.instruments, "instrument", nil, "instrument, such as EURUSD or SPY; repeat or separate with commas (default for oanda: marketdata.instruments)")
	fl.StringVar(&f.interval, "interval", "", "h1 or d1 (default: marketdata.interval for oanda, d1 for stooq and composite)")
	fl.StringVar(&f.from, "from", "", "first instant, UTC: YYYY-MM-DD or RFC 3339 (required)")
	fl.StringVar(&f.to, "to", "", "end of the range, exclusive, UTC: YYYY-MM-DD or RFC 3339 (required)")
	fl.StringVar(&f.resultsRoot, "results-root", "", "results root (default: "+envResultsRoot+", then results.root in the config file, then "+service.DefaultResultsRoot+")")
	fl.BoolVar(&f.asRecorded, "as-recorded", false, "diagnostic: keep the quote bars of the weekly close (default: the regular session only)")
	fl.BoolVar(&f.allowBad, "allow-bad", false, "accept months that have bad records (their good bars load)")
	fl.BoolVar(&f.allowMissing, "allow-missing", false, "accept months with no canonical file (a gap in the series)")
	f.policy.register(fl)
	return cmd
}

// runBacktest resolves the options (flag, environment, file), hands the request to
// the application service and prints what it returns. Transport only.
func (a *app) runBacktest(cmd *cobra.Command, f backtestFlags) error {
	opts, err := a.resolveSourceRange(cmd, f.buildFlags, f.source)
	if err != nil {
		return err
	}
	selection, err := f.policy.selection(cmd.Flags())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	res, err := service.RunBacktest(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), service.BacktestRequest{
		Source: opts.source, Instruments: opts.symbols, Interval: opts.interval, From: opts.from, To: opts.to,
		AllowBad: f.allowBad, AllowMissing: f.allowMissing, ResearchOnly: f.researchOnly,
		AsRecorded:  f.asRecorded,
		Policies:    opts.research,
		Policy:      selection,
		Version:     version(),
		ResultsRoot: orDefault(resolveRoot(f.resultsRoot, a.getenv(envResultsRoot), opts.resultsRoot), service.DefaultResultsRoot),
	})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if err := res.Write(out); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	if _, err := fmt.Fprintf(out, "run %s: %s\n", res.RunID, res.Dir); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	return nil
}

// orDefault is v, or def when v is empty.
func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
