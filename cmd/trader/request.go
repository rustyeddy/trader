package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/trader/internal/logging"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
)

type requestFlags struct {
	config, dataRoot string
	client, file     string
	dryRun           bool
	format           string
}

// requestFile is the desired set as a file holds it: the body of
// POST /v1/marketdata/requests.
type requestFile struct {
	Client   string                   `json:"client"`
	Datasets []service.DatasetRequest `json:"datasets"`
}

func newRequestCmd(a *app) *cobra.Command {
	var f requestFlags
	cmd := &cobra.Command{
		Use:   "request",
		Short: "Make the enrolled set follow a client's desired datasets, and acquire what is missing",
		Long: `Take a client's whole desired set of datasets (ADR-102), answer each one, make
the enrolled-series store follow the set, and acquire what Trader lacks. The file
(--file, - for standard input) is the body of POST /v1/marketdata/requests:

  {"client": "strategies", "datasets": [
    {"source": "oanda", "instrument": "EURUSD", "interval": "h1", "from": "2005-01-03"}]}

  trader data request --file datasets.json --dry-run
  trader data request --file datasets.json

Each dataset is answered:

  available     held and current: enrolled (active) now
  will_acquire  downloaded, built and validated now; pending until that passes,
                then active. One that fails stays pending and the nightly refresh
                retries it.
  unsupported   no source Trader has supplies it
  unavailable   a source supports it but cannot supply it now (the reason says
                why: credentials not configured, a historical source, or held
                data that fails the audit, which a refresh cannot repair); nothing
                is changed, and it is not withdrawn

A series this client requested earlier that the set no longer holds is withdrawn:
no longer refreshed, nothing deleted. Series enrolled by hand (trader data
enroll) or for another client are never changed. History wanted before a held
series' first bar is recorded in the store as unfetched_history, for a backfill
to schedule. Repeating a request changes nothing and downloads nothing that is
already held.

The request takes the refresh lock first. When a refresh or another request
holds it, it exits with a message naming the holder and changes nothing.
--dry-run takes no lock, prints the answers and what would change, and writes
nothing. The credentials are read from the environment, as trader data refresh
reads them.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.runRequest(cmd, f) },
	}
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configFlagUsage)
	fl.StringVar(&f.dataRoot, "data-root", "", "data root (default: "+envDataRoot+", then marketdata.root in the config file, then "+store.DefaultRoot+")")
	fl.StringVar(&f.file, "file", "", "the desired set, as JSON (required; - for standard input)")
	fl.StringVar(&f.client, "client", "", "the client whose set it is, when the file names none (it must agree if both do)")
	fl.BoolVar(&f.dryRun, "dry-run", false, "print the answers and what would change; change nothing")
	fl.StringVar(&f.format, "format", formatText, "output format: text or json")
	return cmd
}

func (a *app) runRequest(cmd *cobra.Command, f requestFlags) error {
	if err := checkFormat(f.format); err != nil {
		return err
	}
	set, err := readRequestFile(cmd.InOrStdin(), f.file, f.client)
	if err != nil {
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

	rc := service.RequestConfig{Refresh: a.refreshConfig(cfg), DryRun: f.dryRun}
	if rc.Refresh.Run = strings.TrimSpace(a.getenv(envInvocationID)); rc.Refresh.Run == "" {
		rc.Refresh.Run = service.NewRefreshRun(rc.Refresh.Now)
	}
	var writeErr error
	rep, err := service.Request(ctx, logging.WithComponent(slog.Default(), logging.ComponentMarketData), rc, set.Client, set.Datasets,
		func(ans service.RequestAnswers) {
			if text {
				writeErr = errors.Join(writeErr, writeAnswers(out, ans))
			}
		}, func(r service.SeriesRefresh) {
			if text {
				writeErr = errors.Join(writeErr, writeRefreshed(out, r))
			}
		})
	if errors.Is(err, service.ErrRefreshRunning) {
		return fmt.Errorf("the refresh lock is held, so nothing was changed; try again when it is free: %w", err)
	}
	if text {
		writeErr = errors.Join(writeErr, writeRequestResults(out, rep))
	} else if rep.Answers.Client != "" {
		writeErr = errors.Join(writeErr, writeJSON(out, rep, "write request"))
	}
	return errors.Join(err, writeErr)
}

// readRequestFile reads the desired set from path (- is in), strictly, and
// settles its client with the --client flag.
func readRequestFile(in io.Reader, path, client string) (requestFile, error) {
	var set requestFile
	if strings.TrimSpace(path) == "" {
		return set, errors.New("--file is required")
	}
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(in)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return set, fmt.Errorf("read %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&set); err != nil {
		return set, fmt.Errorf("%s: %w", path, err)
	}
	switch client = strings.TrimSpace(client); {
	case client != "" && set.Client != "" && client != set.Client:
		return set, fmt.Errorf("--client %s, but %s names client %s", client, path, set.Client)
	case client != "":
		set.Client = client
	case set.Client == "":
		return set, fmt.Errorf("%s names no client: give --client", path)
	}
	return set, nil
}

func writeAnswers(out io.Writer, a service.RequestAnswers) error {
	verb := "request"
	if a.DryRun {
		verb = "dry run: request"
	}
	if _, err := fmt.Fprintf(out, "%s for %s: %d datasets\n", verb, a.Client, len(a.Datasets)); err != nil {
		return wrapWrite(err)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, err := fmt.Fprintln(w, "Series\tFrom\tAnswer\tState\tNote")
	for _, d := range a.Datasets {
		state := "-"
		if d.Enrollment != nil {
			state = string(d.Enrollment.State)
		}
		_, werr := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", d.SeriesKey, d.From, d.Answer, state, orNone(d.Reason))
		err = errors.Join(err, werr)
	}
	err = errors.Join(err, w.Flush())
	for _, e := range a.Withdrawn {
		_, werr := fmt.Fprintf(out, "%s: withdrawn; it is no longer refreshed and its data is kept\n", e.SeriesKey)
		err = errors.Join(err, werr)
	}
	if !a.Changed {
		_, werr := fmt.Fprintln(out, "the enrolled set already follows this request: nothing changed")
		err = errors.Join(err, werr)
	}
	return wrapWrite(err)
}

func writeRequestResults(out io.Writer, rep service.RequestReport) error {
	var err error
	for _, d := range rep.Results {
		line := fmt.Sprintf("%s %s %s: %s", d.Source, d.Instrument, d.Interval, d.Enrollment.State)
		if c := d.Coverage; c != nil && c.FirstBar != nil && c.LastBar != nil {
			line += fmt.Sprintf(", bars %s to %s", stamp(*c.FirstBar), stamp(*c.LastBar))
		}
		if v := d.Validation; v != nil {
			line += fmt.Sprintf(", validation ok %t", v.OK)
		}
		_, werr := fmt.Fprintln(out, line)
		err = errors.Join(err, werr)
	}
	return wrapWrite(err)
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
