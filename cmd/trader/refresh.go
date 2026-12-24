package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

// enrollFlags are the flags of enroll and withdraw: one series, and for enroll
// the start of the history wanted.
type enrollFlags struct {
	config, dataRoot             string
	source, instrument, interval string
	from                         string
	format                       string
}

func (f *enrollFlags) register(cmd *cobra.Command, withFrom bool) {
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.source, "source", "", "oanda, stooq, alpaca or composite (required)")
	fl.StringVar(&f.instrument, "instrument", "", "instrument, such as EURUSD or SPY (required)")
	fl.StringVar(&f.interval, "interval", "", "h1 or d1 (required)")
	if withFrom {
		fl.StringVar(&f.from, "from", "", "first day of the history wanted, YYYY-MM-DD (required)")
	}
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
}

func (f enrollFlags) key() (service.SeriesKey, error) {
	k := service.SeriesKey{Source: strings.TrimSpace(f.source), Instrument: strings.TrimSpace(f.instrument),
		Interval: strings.ToLower(strings.TrimSpace(f.interval))}
	if k.Source == "" || k.Instrument == "" || k.Interval == "" {
		return k, errors.New("--source, --instrument and --interval are required")
	}
	return k, nil
}

func newEnrollCmd(a *app) *cobra.Command {
	var f enrollFlags
	cmd := &cobra.Command{
		Use:   "enroll",
		Short: "Ask Trader to keep a series current",
		Long: `Enroll a series in the enrolled-series store, <data root>/` + "enrolled.yml" + `, so that
trader data refresh keeps it current. A withdrawn series is reactivated; enrolling
an active series again only changes the start of the history wanted.

  trader data enroll --source oanda --instrument EURUSD --interval h1 --from 2020-01-01

The series must be one a source can supply: OANDA at h1 or d1, or a Stooq,
Alpaca or composite series whose market rules Trader has. Nothing is downloaded
now; the next refresh downloads the history from --from on. The store is Trader's
state: change it with enroll and withdraw (or the REST API), not by hand.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.runEnroll(cmd, f, true) },
	}
	f.register(cmd, true)
	return cmd
}

func newWithdrawCmd(a *app) *cobra.Command {
	var f enrollFlags
	cmd := &cobra.Command{
		Use:   "withdraw",
		Short: "Stop refreshing a series; nothing is deleted",
		Long: `Withdraw a series from the enrolled-series store: trader data refresh no longer
updates it. Nothing is deleted: the series stays published and readable, and
enroll reactivates it.

  trader data withdraw --source oanda --instrument EURUSD --interval h1`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.runEnroll(cmd, f, false) },
	}
	f.register(cmd, false)
	return cmd
}

// runEnroll enrolls (enroll true) or withdraws a series and prints the entry.
func (a *app) runEnroll(cmd *cobra.Command, f enrollFlags, enroll bool) error {
	if err := checkFormat(f.format); err != nil {
		return err
	}
	k, err := f.key()
	if err != nil {
		return err
	}
	if enroll && strings.TrimSpace(f.from) == "" {
		return errors.New("--from is required")
	}
	cfg, err := loadConfig(f.config, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	if err := useRoot(resolveRoot(f.dataRoot, a.getenv(envDataRoot), cfg.Marketdata.Root)); err != nil {
		return err
	}
	var e service.Enrollment
	changed := true
	if enroll {
		e, changed, err = service.Enroll(cmd.Context(), service.Enrollment{SeriesKey: k, From: strings.TrimSpace(f.from)}, a.now())
	} else {
		e, err = service.Withdraw(cmd.Context(), k, a.now())
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if f.format == formatJSON {
		return writeJSON(out, e, "write enrollment")
	}
	var msg string
	switch {
	case !enroll:
		msg = fmt.Sprintf("%s: withdrawn; it is no longer refreshed and its data is kept\n", e.SeriesKey)
	case !changed:
		msg = fmt.Sprintf("%s: already enrolled from %s\n", e.SeriesKey, e.From)
	default:
		msg = fmt.Sprintf("%s: enrolled from %s; the next refresh downloads it\n", e.SeriesKey, e.From)
	}
	_, err = io.WriteString(out, msg)
	return wrapWrite(err)
}

// envInvocationID is the id systemd gives each run of a unit; a refresh run by
// the nightly unit records it in every attempt (RefreshRecord.Run).
const envInvocationID = "INVOCATION_ID"

type refreshFlags struct {
	config, dataRoot string
	dryRun           bool
	format           string
}

func newRefreshCmd(a *app) *cobra.Command {
	var f refreshFlags
	cmd := &cobra.Command{
		Use:   "refresh",
		Short: "Bring every enrolled series up to date",
		Long: `Refresh every active series in the enrolled-series store (trader data enroll):
for each one, download from its watermark (the latest canonical bar), build,
validate and publish, then record the attempt in the store. A series with no
canonical bar is downloaded from the start its enrollment asks for. A current
series is left alone; a Stooq series is skipped (Stooq is a historical source).
Alpaca and composite series are published whole, as data download does for them.

It first prints the download plan: per series, its state, its last and expected
bar, and what will be fetched. --dry-run prints only the plan and changes nothing.

OANDA months are converted first and published only if every one is clean and no
bar is missing from the watermark on that the calendar does not explain; a write
that fails restores the months already written (best effort), so a failure leaves
the published series as it was. A series that fails keeps its last
usable snapshot, the others go on, and the command exits non-zero. A series whose
steps all ran but which still ends before the latest bar the plan expected (the
provider had not served it) is incomplete, which also exits non-zero. So is one
published whose validation could not be recorded (it is failed; trader data
verify --sweep records it, with nothing downloaded again). A validation recorded
as failed does not fail the series: reads say invalid. Only one refresh
runs at a time, across processes: it holds an OS lock on
<data root>/refresh.lock, released by the kernel if the process ends.

The credentials are read only from the environment, as data download reads them:
` + envOANDAToken + ` for OANDA, ` + envAlpacaKeyID + ` and ` + envAlpacaSecretKey + ` for Alpaca and
composite series. A series whose credential is missing fails; the others go on.
It is made to run nightly from a systemd timer (see the Users Guide). Every attempt
records the run that made it: systemd's INVOCATION_ID under a unit, else a
generated id, printed first, so a check the unit triggers can tell its attempts
from a manual or REST run's.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.runRefresh(cmd, f) },
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.BoolVar(&f.dryRun, "dry-run", false, "print the download plan only")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

func (a *app) runRefresh(cmd *cobra.Command, f refreshFlags) error {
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
	out := cmd.OutOrStdout()
	text := f.format == formatText

	if f.dryRun {
		plan, err := service.PlanRefresh(ctx, a.now())
		if err != nil {
			return err
		}
		if !text {
			return writeJSON(out, plan, "write plan")
		}
		return writePlan(out, plan)
	}
	var writeErr error
	rc := a.refreshConfig(cfg)
	// Under systemd the run is the unit's invocation, so a check the unit
	// triggers can tell this run's attempts from another's.
	if rc.Run = strings.TrimSpace(a.getenv(envInvocationID)); rc.Run == "" {
		rc.Run = service.NewRefreshRun(rc.Now)
	}
	report, err := service.Refresh(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData),
		rc, func(p service.RefreshPlan) {
			if text {
				_, werr := fmt.Fprintf(out, "refresh run %s\n", rc.Run)
				writeErr = errors.Join(writeErr, werr, writePlan(out, p))
			}
		}, func(r service.SeriesRefresh) {
			if text {
				writeErr = errors.Join(writeErr, writeRefreshed(out, r))
			}
		})
	if !text && !errors.Is(err, service.ErrRefreshRunning) {
		writeErr = errors.Join(writeErr, writeJSON(out, report, "write refresh"))
	}
	return errors.Join(err, writeErr)
}

// refreshConfig is how a refresh reaches the providers: OANDA as data download
// does, Alpaca with the keys from the environment. A credential that is not set
// leaves its provider without one, so only its series fail.
func (a *app) refreshConfig(cfg fileConfig) service.RefreshConfig {
	host, _ := os.Hostname()
	rc := service.RefreshConfig{Now: a.now(), Owner: fmt.Sprintf("pid %d on %s", os.Getpid(), host)}
	baseURL := strings.TrimSpace(cfg.Marketdata.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	rc.OANDA = service.ProviderConfig{BaseURL: baseURL, RequestGap: a.requestGap}
	if a.getenv(envOANDAToken) != "" {
		rc.OANDA.Credential = tokenFromEnv{getenv: a.getenv}
	}
	if a.getenv(envAlpacaKeyID) != "" && a.getenv(envAlpacaSecretKey) != "" {
		rc.Alpaca.Credential = alpacaKeysFromEnv{getenv: a.getenv}
	}
	return rc
}

func writePlan(out io.Writer, p service.RefreshPlan) error {
	if _, err := fmt.Fprintf(out, "download plan as of %s: %d active series\n", p.AsOf.Format(time.RFC3339), len(p.Items)); err != nil {
		return wrapWrite(err)
	}
	if len(p.Items) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, err := fmt.Fprintln(w, "Series\tState\tLast bar\tExpected\tAction\tFrom\tTo")
	for _, it := range p.Items {
		action := string(it.Action)
		if it.Reason != "" {
			action += " (" + it.Reason + ")"
		}
		_, werr := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", it.SeriesKey, it.State,
			stamp(it.LastBar), stamp(it.Expected), action, stamp(it.From), stamp(it.To))
		err = errors.Join(err, werr)
	}
	return wrapWrite(errors.Join(err, w.Flush()))
}

func writeRefreshed(out io.Writer, r service.SeriesRefresh) error {
	line := fmt.Sprintf("%s: %s, last bar %s, %s", r.SeriesKey, r.Record.Result, stamp(r.Record.LastBar), r.Record.State)
	if r.Record.Error != "" {
		line += ": " + r.Record.Error
	}
	_, err := fmt.Fprintln(out, line)
	return wrapWrite(err)
}

// stamp formats an instant for a table, - when it is not known.
func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04")
}
