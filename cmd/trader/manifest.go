package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

type manifestFlags struct {
	config, dataRoot string
	format           string
}

func newManifestCmd(a *app) *cobra.Command {
	var f manifestFlags
	cmd := &cobra.Command{
		Use:   "manifest",
		Short: "List every dataset held, with its properties, coverage, freshness and validation",
		Long: `Print the corpus manifest: every dataset under the data root (one source,
instrument and interval, and the feed the files record), enrolled or not, sorted
by source, interval (shortest first) and instrument, with the manifest's version
and the instant it was judged at. For each dataset it reports:

  state       as trader data summary counts it: current, behind, needs_attention,
              raw_only or unknown, and why when it needs attention or is unknown
  data        the properties its files record (price basis, adjustment and its
              evidence, currency, volume unit, calendar, availability policy),
              the published snapshot fingerprint and version, and for a composed
              series its composition; quote data (oanda) records none of these
  coverage    first and last bar, bar count and the gaps inside the series
              (closures, known provider holes and unexplained), as trader data
              status and audit report them over the dataset's canonical months
  freshness   the last bar against the latest bar the market's calendar and the
              availability policy expect to be available now: current, behind or
              unknown; a weekend or a holiday is never behind
  qualification
              the coverage state of the data held, from its first observed bar to
              its last: complete, qualified, incomplete, invalid or unknown
  validation  what trader data audit finds: months bad, missing or stale, the bad
              records by reason, and for oanda the cross-check against raw as recorded
              by trader data verify --sweep, build and refresh (the manifest opens no
              raw file); "Validated at" is the oldest of those records

A dataset with only raw files has a state and no coverage. --format json prints
the manifest as one JSON object, the same one GET /v1/marketdata/manifest serves
(trader serve). It reads only, needs no token and makes no network call. The data
root is --data-root, then ` + envDataRoot + `, then marketdata.root in the config
file, then the default ` + store.DefaultRoot + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runManifest(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

// runManifest resolves the data root, asks the application service for the
// manifest and formats it. Transport only: no provider and no domain package.
func (a *app) runManifest(cmd *cobra.Command, f manifestFlags) error {
	if err := checkFormat(f.format); err != nil {
		return err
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

	m, err := service.BuildManifest(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), a.now())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if f.format == formatJSON {
		return writeJSON(out, m, "write manifest")
	}
	if len(m.Datasets) == 0 {
		_, err := fmt.Fprintf(out, "no market data under %s\n", store.Root())
		return wrapManifestWrite(err)
	}
	_, err = fmt.Fprintf(out, "manifest v%d as of %s, data root %s\n", m.Version, m.AsOf.Format(time.RFC3339), store.Root())
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, werr := fmt.Fprintln(w, "Source\tFeed\tInstrument\tInterval\tState\tFreshness\tFirst bar\tLast bar\tLatest expected\tBars\tUnexplained gaps\tBad records\tAudit\tEnrollment\tLast refresh\tCoverage state\tValidated at")
	err = errors.Join(err, werr)
	for _, d := range m.Datasets {
		first, bars, gaps, bad, audit := "-", "-", "-", "-", "-"
		if c := d.Coverage; c != nil {
			first, bars, gaps = barTime(c.FirstBar), fmt.Sprint(c.Bars), fmt.Sprint(c.GapsUnexplained)
		}
		if v := d.Validation; v != nil {
			bad, audit = fmt.Sprint(v.BadRecords), okText(v.OK)
		}
		refreshed := "-"
		if r := d.Enrollment.LastRefresh; r != nil {
			refreshed = string(r.Result) + " " + r.Ended.UTC().Format("2006-01-02T15:04Z")
		}
		_, werr := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			d.Source, dash(d.Feed), d.Instrument, dash(d.Interval), d.State, d.Freshness.State, first,
			barTime(d.Freshness.LastBar), barTime(d.Freshness.LatestExpected), bars, gaps, bad, audit,
			d.Enrollment.State, refreshed, d.Qualification.State, stamp(d.Qualification.ValidatedAt))
		err = errors.Join(err, werr)
	}
	return wrapManifestWrite(errors.Join(err, w.Flush()))
}

// barTime shows when a bar opens, or - when there is none.
func barTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("2006-01-02T15:04Z")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// wrapManifestWrite names a failure to write the manifest.
func wrapManifestWrite(err error) error {
	if err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}
