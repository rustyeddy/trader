package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

type summaryFlags struct {
	config, dataRoot string
	format           string
}

func newSummaryCmd(a *app) *cobra.Command {
	var f summaryFlags
	cmd := &cobra.Command{
		Use:   "summary",
		Short: "Count the market data held, per source and interval",
		Long: `Summarize the market data under the data root, one row per source and interval,
without changing anything. It needs no instrument, interval or range: every source
directory with a raw, unzipped or canonical stage is listed. A series is one
instrument at one interval with a partition file in any stage; an instrument
directory of raw files that are not bar partitions (Dukascopy ticks, say) is one
series with no interval, shown as -. Raw files outside an instrument directory (a
bundle) name no instrument and are not counted.

Each series is counted in exactly one column:

  Current          the canonical months are all clean and from the build in force,
                   and the last bar is the latest one the market calendar expects
                   to be available now
  Behind           as Current, but the last bar is older than that, by any amount
  Needs attention  a canonical month is stale (another build, or unreadable,
                   including an impossible header) or has bad records, a month is
                   missing between the first and the last, bars the calendar and
                   the known provider holes do not explain are missing between one
                   month's last bar and the next one's first, or the months are not
                   one series
  Raw only         raw files and no canonical month
  Unknown          the months are sound but the latest expected bar cannot be told:
                   an interval canonical does not support, or a date past the end
                   of the US equity calendar

The latest expected bar follows the calendar of the files' schema: the FX calendar
for quote data (weekly close, year-end holidays, known provider holes) and the US
equity calendar for trade data. A bar is expected once its availability policy
makes it available: a bar still forming and a closure are never missing, and no
provider delay beyond that policy is modeled.

Only each canonical month's header is read (its build, bad-record count and first
and last bar), not its bars: gaps inside a month and the raw cross-check are trader
data audit's, and trader data status shows each month. The seams between months
are checked, since the headers show them. --log-level DEBUG shows each series with
its last and expected bar and the reason it needs attention or is unknown. It needs
no token and makes no network call. --format json prints the same rows as one JSON
object. The data root is
--data-root, then ` + envDataRoot + `, then marketdata.root in the config file, then
the default ` + store.DefaultRoot + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runSummary(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

// runSummary resolves the data root, asks the application service for the
// summary and formats it. Transport only: no provider and no domain package.
func (a *app) runSummary(cmd *cobra.Command, f summaryFlags) error {
	if f.format != formatText && f.format != formatJSON {
		return fmt.Errorf("--format %q: want %s or %s", f.format, formatText, formatJSON)
	}
	cfg, err := loadConfig(f.config, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	summary, err := service.SummarizeData(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), a.now())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if f.format == formatJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			Root string `json:"root"`
			service.DataSummary
		}{store.Root(), summary}); err != nil {
			return wrapWrite(err)
		}
		return nil
	}
	if len(summary.Rows) == 0 {
		_, err := fmt.Fprintf(out, "no market data under %s\n", store.Root())
		return wrapWrite(err)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, err = fmt.Fprintln(w, "Source\tInterval\tInstruments\tCurrent\tBehind\tNeeds attention\tRaw only\tUnknown")
	for _, r := range summary.Rows {
		interval := r.Interval
		if interval == "" {
			interval = "-"
		}
		_, werr := fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n",
			r.Source, interval, r.Instruments, r.Current, r.Behind, r.NeedsAttention, r.RawOnly, r.Unknown)
		err = errors.Join(err, werr)
	}
	return wrapWrite(errors.Join(err, w.Flush()))
}

// wrapWrite names a failure to write the summary.
func wrapWrite(err error) error {
	if err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	return nil
}
