package trader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	remotestrat "github.com/rustyeddy/trader/strategy"
)

// Result is the summary of one finished run.
type Result struct{ r *result }

// Write prints the summary: orders, trades, money and open positions. It holds
// nothing that varies between runs.
func (r *Result) Write(w io.Writer) error { return r.r.write(w) }

// Summary is what a finished run came to, as data: the numbers Write prints, exact,
// for a run record to keep. It is read from the result, not calculated again.
type Summary struct {
	Strategy       string     `json:"strategy"`
	Account        string     `json:"account"`
	InitialBalance num.Money  `json:"initial_balance"`
	Settings       Settings   `json:"settings"` // the risk and account settings the run used
	Bars           int        `json:"bars"`
	Orders         OrderCount `json:"orders"`
	Trades         int        `json:"trades"`
	Wins           int        `json:"wins"`
	Losses         int        `json:"losses"`
	BreakEven      int        `json:"break_even"`
	Realized       num.Money  `json:"realized"`
	Unrealized     num.Money  `json:"unrealized"`
	Balance        num.Money  `json:"balance"`
	Equity         num.Money  `json:"equity"`
	Open           []Position `json:"open"`

	// Fees is every fee the run's fills paid, the entry fees of positions still
	// open included, and NetRealized is Realized less Fees, so that Balance is
	// InitialBalance plus NetRealized. Realized stays gross. Both are absent when
	// no fee is modelled; an explicit zero fee gives zero amounts.
	Fees        *num.Money `json:"fees,omitempty"`
	NetRealized *num.Money `json:"net_realized,omitempty"`

	// NetReturnPct is (final equity - initial equity) / initial equity, in percent
	// (1.5 is 1.5%). Equity counts open positions at their latest mark.
	NetReturnPct num.Rate `json:"net_return_pct"`
	// WinRate is Wins / Trades as a fraction, null when no trade closed (a rate over
	// nothing is not zero). A break-even trade counts in Trades, not in Wins.
	WinRate *num.Rate `json:"win_rate"`
	// AverageWin is gross profit / Wins and AverageLoss is gross loss / Losses
	// (negative), each over the closed trades' realized P&L in the account's
	// currency; null when there are no winners (losers). Expectancy is Realized /
	// Trades (a break-even trade counts), null with no trades. ProfitFactor is gross
	// profit / |gross loss|: zero when there are losses and no profit, null when
	// there is no loss. Money rounds half-even at its scale. The P&L is from fills,
	// so a quoted bid/ask spread is in it; no financing or standalone slippage is
	// modeled, and a bar without a quote has no spread. It is gross of fees: these
	// statistics, Wins, Losses and BreakEven included, take none off (see Fees).
	AverageWin   *num.Money `json:"average_win"`
	AverageLoss  *num.Money `json:"average_loss"`
	Expectancy   *num.Money `json:"expectancy"`
	ProfitFactor *num.Rate  `json:"profit_factor"`
	// MaxDrawdown is the equity drawdown with the largest amount and
	// MaxPercentDrawdown the one with the largest percentage; they can be different
	// falls. See Drawdown. Both are absent for a result that was not observed per
	// frame (the scenario regression).
	MaxDrawdown        *Drawdown `json:"max_drawdown,omitempty"`
	MaxPercentDrawdown *Drawdown `json:"max_percent_drawdown,omitempty"`
	// Evidence is set when the run's result is not evidence of executable
	// performance: a run on Stooq's adjusted trade prices is research-only
	// (ADR-095). The engine sets it from the run's markets; absent otherwise.
	Evidence *Evidence `json:"evidence,omitempty"`
	// PriceSeries says, per instrument, how many of the traded bars had both a bid
	// and an ask, on which orders traded on their side (#750, #761; see
	// Settings.FillPricePolicy). Absent for a run made before it was
	// recorded, and for the scenario regression.
	PriceSeries []PriceSeries `json:"price_series,omitempty"`
	// Missing is what the run knew it did not observe: known gaps and the trades and
	// positions they touch (see MissingObservations). Absent when no series of the run
	// lists a gap, so the summary of such a run is as it was. The numbers above are
	// never edited by it.
	Missing *MissingObservations `json:"missing,omitempty"`
}

// PriceSeries is how one instrument's traded bars were priced.
type PriceSeries struct {
	Instrument string `json:"instrument"`
	Bars       int    `json:"bars"`        // traded bars (warm-up bars are not traded)
	QuotedBars int    `json:"quoted_bars"` // of those, the ones with both a bid and an ask
}

// Drawdown is one mark-to-market equity drawdown of a run: a fall of equity
// (balance plus unrealized P&L) below its running peak, among the account
// observations of account.jsonl (the initial one and one after each traded frame;
// see accountLine). It is a replay of that file, so a reader gets the same figures
// from it:
//
//	peak = max equity so far (the initial observation counts, and a later equal
//	       equity does not move the peak time); depth = peak - equity;
//	pct  = depth / peak, in percent, to eight places.
//
// A summary reports two. In Summary.MaxDrawdown, Amount is the largest depth of the
// run, in the account's currency, and Pct is that same fall's percentage, which
// need not be the run's largest. In Summary.MaxPercentDrawdown, Pct is the largest
// pct of the run and Amount that same fall's depth. Each takes the first of equals.
// PeakTime and TroughTime are the times of the observations of that fall's peak and
// trough, and PeakEquity and TroughEquity their equity. A run that never fell (no
// trades, or equity only rising) has Amount and Pct zero with peak and trough both
// the initial observation. A fall that has not recovered by the end still counts;
// there is no recovery time. Sampling is per completed frame, not intrabar, so an
// excursion inside a bar is not seen.
type Drawdown struct {
	Amount       num.Money `json:"amount"`
	Pct          num.Rate  `json:"pct"`
	PeakEquity   num.Money `json:"peak_equity"`
	TroughEquity num.Money `json:"trough_equity"`
	PeakTime     time.Time `json:"peak_time"`
	TroughTime   time.Time `json:"trough_time"`
}

// OrderCount is how many orders ended where, as in Write's orders line.
type OrderCount struct {
	Submitted int `json:"submitted"`
	Filled    int `json:"filled"`
	Rejected  int `json:"rejected"`
	// OutsideBound is how many of Rejected were opens that would have filled past
	// their entry price bound.
	OutsideBound int `json:"rejected_outside_bound"`
	Cancelled    int `json:"cancelled"`
	Pending      int `json:"pending"`
}

// Position is a position still open when the run ended.
type Position struct {
	Instrument string       `json:"instrument"`
	Direction  string       `json:"direction"`
	Units      num.Quantity `json:"units"`
	EntryPrice num.Price    `json:"entry_price"`
	MarkPrice  num.Price    `json:"mark_price"`
}

// Summary returns the run's numbers.
func (r *Result) Summary() Summary {
	x := r.r
	s := Summary{
		Strategy: x.strategy, Account: runAccount, InitialBalance: num.MustParseMoney(runBalance, usdCurrency),
		Settings: x.settings,
		Bars:     x.bars,
		Orders:   OrderCount{Submitted: x.submitted, Filled: x.filled, Rejected: x.rejected, OutsideBound: x.outsideBound, Cancelled: x.cancelled, Pending: x.pending},
		Trades:   x.trades, Wins: x.wins, Losses: x.losses, BreakEven: x.breakEven,
		Realized: x.realized, Unrealized: x.unrealized, Balance: x.balance, Equity: x.equity,
		Open: []Position{},
	}
	s.NetReturnPct = x.netReturnPct
	if x.fees.IsValid() {
		fees, net := x.fees, x.net
		s.Fees, s.NetRealized = &fees, &net
	}
	if x.trades > 0 {
		// Wins and Trades are counts, so the rate is exact to the scale of num.Rate.
		w := num.MustParseRate(strconv.Itoa(x.wins))
		n := num.MustParseRate(strconv.Itoa(x.trades))
		if r, err := w.DivRate(n); err == nil {
			s.WinRate = &r
		}
	}
	s.AverageWin, s.AverageLoss, s.Expectancy, s.ProfitFactor = x.averageWin, x.averageLoss, x.expectancy, x.profitFactor
	s.MaxDrawdown, s.MaxPercentDrawdown = x.drawdown, x.percentDrawdown
	if e := x.evidence; e != nil {
		s.Evidence = &Evidence{Class: e.Class, Reasons: slices.Clone(e.Reasons)}
	}
	s.PriceSeries = slices.Clone(x.priceSeries)
	if x.missing != nil {
		m := *x.missing
		m.Trades, m.Open = slices.Clone(m.Trades), slices.Clone(m.Open)
		s.Missing = &m
	}
	for _, p := range x.open {
		s.Open = append(s.Open, Position{Instrument: p.instrument, Direction: p.direction.String(), Units: p.units,
			EntryPrice: p.entryPrice, MarkPrice: p.markPrice})
	}
	return s
}

// The fixed configuration of RunSeries: the one the EMAX scenarios were worked out
// for, applied to each instrument of the run. Choosing a strategy and an account
// is a later piece of work.
const (
	runShort   = 2
	runLong    = 4
	runBalance = "10000" // USD

	// StrategyEMAX names the strategy RunSeries trades unless RunOptions names a
	// worker, which is StrategyRemote.
	StrategyEMAX   = "emax"
	StrategyRemote = "remote"
	runStrategy    = StrategyEMAX
	runAccount     = "sim123"
)

// RunOptions are the optional parts of a run.
//
// Journaling is the application's rule, not the engine's: every run started through
// service.RunBacktest (which is what `trader backtest` calls) is journaled, with a
// RunID and a results directory. RunSeries and RunSeriesWith are the engine's
// library entry points and write a journal only if handed a writer, which is how
// tests and any other caller that does not want a run directory use them. The
// scenario regression (Run, the six EMAX scenarios) is not a run in that sense: it
// is the baseline the journaled runs are compared with, and has no directory.
type RunOptions struct {
	// Journal, when not nil, is written one JSON line for every transition of every
	// order of the run, in the order they happen (see journal). The engine opens no
	// file; the caller owns the writer. If a write fails the run stops with that
	// error, and what was written before it stays.
	Journal io.Writer

	// Account, when not nil, is written one JSON line for the account before the
	// first traded frame and one after each traded frame (see accountLine), the
	// equity the summary's maximum drawdown is read from. Like Journal the engine
	// opens no file and a failed write stops the run. The drawdowns are in the
	// summary whether or not there is a writer.
	Account io.Writer

	// Remote, when not nil, is a strategy client that has connected to Trader and
	// asked for this run: it trades instead of the built-in EMAX. Trader asks it,
	// for every group of bars, what it wants (package strategy). Everything else is
	// the same run: the same engine loop, account sizing, broker and journal. The
	// bars before tradeFrom reach it as warm-up (Client.Warm): it prefills its
	// indicators from them, and an order in its answer to one is an error. The
	// connection stays open; whoever accepted it closes it.
	Remote *remotestrat.Client
	// RemoteGaps says that Remote asked to be told of known missing observations
	// (strategy.RunRequest.Gaps). It is then sent each gap that EMAX would be told of,
	// with the bar that closes it; otherwise it is sent none. It changes nothing else.
	RemoteGaps bool

	// ResearchOnly accepts a run whose result can only be research-only
	// (RunEvidence): one on Stooq's dividend-adjusted trade prices (ADR-095).
	// Without it such a run is refused with ErrResearchOnly before anything is
	// traded. It changes nothing else, and does not make a run research-only: the
	// engine decides that from the run's markets.
	ResearchOnly bool

	// Policy, when not nil, is the research policy the run's account is sized and
	// admitted under (ResolvePolicy). Nil is the engine's defaults. The run's
	// Settings record what was in effect.
	Policy *Policy
}

// RunSeries backtests the series, which a reader has already loaded, on one
// shared account and broker: EMAX on each instrument, one strategy callback per
// distinct availability instant (see backtest.runSeriesFrom). name labels the
// summary.
//
// tradeFrom, when not zero, is the first instant that is traded: a bar that opens
// before it only prefills the indicators (the strategy's warm-up) and is neither
// replayed on the broker nor counted in the summary. The warm-up bars come first in
// each series. With a zero tradeFrom every bar is traded.
//
// The engine opens no file and knows no provider. It validates every series
// (marketdata.Series.Validate) before replaying, so a caller cannot skip that; a
// series of an instrument the engine has no market for, or of another interval
// or source than the rest, is refused with an error that names it. The source,
// only a label to the engine, is recorded in the summary's Settings.
//
// The bars enter the engine whole: every price series they have (bid, ask, mid,
// trade), exactly as given, reaches the broker and the strategy. A mid between
// two ticks, which an odd bid/ask spread gives, is an observation like any
// other; only the prices orders are sized and filled at are rounded to whole
// ticks (market.executable). Normalizing rewrites the instrument on a copy, so
// the series passed in are not changed. Series are of different instruments; an
// empty series contributes nothing.
func RunSeries(ctx context.Context, name string, tradeFrom time.Time, series ...marketdata.Series) (*Result, error) {
	return RunSeriesWith(ctx, RunOptions{}, name, tradeFrom, series...)
}

// newRunBroker builds what every RunSeries run on bars from source trades on: the
// broker, the source's markets (catalogFor) and the one account.
func newRunBroker(source string) (*broker, *account, error) {
	markets, err := catalogFor(source)
	if err != nil {
		return nil, nil, err
	}
	br := newBroker("sim", markets)
	return br, br.addAccount(runAccount, num.MustParseMoney(runBalance, usdCurrency)), nil
}

// requireAccepted refuses, with ErrResearchOnly, a run on bars from source whose
// result is research-only and was not accepted as such. A run with no evidence
// needs no acceptance.
func requireAccepted(source string, evidence *Evidence, accepted bool) error {
	if evidence == nil || accepted {
		return nil
	}
	return fmt.Errorf("run: %w: %s bars are %s (%s)", ErrResearchOnly, source,
		evidence.Class, strings.Join(evidence.Reasons, ", "))
}

// RunSeriesWith is RunSeries with options. A run with the zero RunOptions is a
// RunSeries run, and what it trades does not depend on the options: a journal only
// records.
func RunSeriesWith(ctx context.Context, opts RunOptions, name string, tradeFrom time.Time, series ...marketdata.Series) (*Result, error) {
	if len(series) == 0 {
		return nil, errors.New("run: no series")
	}
	// A run trades one source, on that source's markets (catalogFor), so the
	// sources are checked before the markets are chosen.
	for _, s := range series[1:] {
		if s.Source != series[0].Source {
			return nil, fmt.Errorf("run: %s is from %q and %s from %q: a run trades one source", series[0].Instrument, series[0].Source, s.Instrument, s.Source)
		}
	}
	source := series[0].Source
	br, act, err := newRunBroker(source)
	if err != nil {
		return nil, fmt.Errorf("run: %w", err)
	}
	evidence := br.markets.evidence()
	if err := requireAccepted(source, evidence, opts.ResearchOnly); err != nil {
		return nil, err
	}
	if err := opts.Policy.applyTo(act); err != nil {
		return nil, fmt.Errorf("run: %w", err)
	}
	settings := settingsOf(br, act) // as the run starts
	markets := br.markets
	run := make([]marketdata.Series, len(series))
	instruments := make([]string, 0, len(series))
	bars := 0
	var priceSeries []PriceSeries
	for i, s := range series {
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("run: %s: %w", s.Instrument, err)
		}
		// Normalizing rewrites the bars' instrument, so work on a copy: the
		// caller's are left alone.
		s.Bars = slices.Clone(s.Bars)
		if err := markets.normalize(&s); err != nil {
			return nil, fmt.Errorf("run: %s: %w", s.Instrument, err)
		}
		run[i] = s
		instruments = append(instruments, s.Instrument)
		count := PriceSeries{Instrument: s.Instrument}
		for _, b := range s.Bars {
			if tradeFrom.IsZero() || !b.Time.Before(tradeFrom) {
				bars++
				count.Bars++
				if quoted(b) {
					count.QuotedBars++
				}
			}
		}
		priceSeries = append(priceSeries, count)
	}
	slices.Sort(instruments)
	settings.Source = source

	var strat strategy
	if opts.Remote != nil {
		strat = newRemote(StrategyRemote, opts.Remote, opts.RemoteGaps)
	} else {
		emax := &emaxEach{id: runStrategy, instruments: instruments, short: runShort, long: runLong,
			stopPct: rateOnePercent, markets: markets}
		if err := emax.init(); err != nil {
			return nil, err
		}
		strat = emax
	}
	if opts.Journal != nil {
		br.journal = newJournal(opts.Journal)
	}
	alog := &accountLog{w: opts.Account}
	tr := &trader{
		broker:     br,
		account:    act,
		strategy:   strat,
		accountLog: alog,
	}
	if err := (&backtest{}).runSeriesFrom(ctx, tr, tradeFrom, run...); err != nil {
		return nil, err
	}
	if err := br.journal.err(); err != nil { // the last frame's transitions too
		return nil, fmt.Errorf("journal: %w", err)
	}
	res, err := newResult(name, bars, tr)
	if err != nil {
		return nil, err
	}
	res.settings, res.evidence = settings, evidence
	slices.SortFunc(priceSeries, func(a, b PriceSeries) int { return strings.Compare(a.Instrument, b.Instrument) })
	res.priceSeries = priceSeries
	// The last observation is the account the summary reports, or the run is wrong.
	if alog.seq > 0 && (!alog.last.Equal(res.equity)) {
		return nil, fmt.Errorf("account journal: last equity %s differs from the final equity %s", alog.last, res.equity)
	}
	if alog.seq > 0 {
		dd, pctDD := alog.dd, alog.pctDD
		res.drawdown, res.percentDrawdown = &dd, &pctDD
		pct, _, err := alog.netReturnPct()
		if err != nil {
			return nil, fmt.Errorf("net return: %w", err)
		}
		res.netReturnPct = pct
	}
	return &Result{r: res}, nil
}
