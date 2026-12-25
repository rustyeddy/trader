// Package results keeps what a run leaves behind: a directory per run under a
// results root, named by its RunID, holding run.json (what the run was and how it
// ended), events.jsonl (the engine's journal of every order transition) and
// account.jsonl (the account's equity after every frame). It is the one place that
// opens those files; the engine only writes to the io.Writers it is handed, and a
// client such as Investor only reads the files.
package results

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rustyeddy/trader/internal/clock"
	"github.com/rustyeddy/trader/internal/id"
)

// DefaultRoot is where the results of runs are kept when nothing else is
// configured. It is a default, not a place the code knows: the transport resolves
// the root (flag, environment, config file, this) and passes it in.
const DefaultRoot = "/srv/trading/backtest/results"

// Run states, as run.json says them.
const (
	Running   = "running"
	Completed = "completed"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// File names inside a run directory.
const (
	RunFile     = "run.json"      // the Record
	EventsFile  = "events.jsonl"  // one JSON line per order transition
	AccountFile = "account.jsonl" // one JSON line per account observation
)

// Record is run.json: what a run was and how it ended. It holds no result of its
// own: Result is the run's summary, copied as it came, and the orders and fills
// are events.jsonl, the engine's own record, and the account's equity over time is
// account.jsonl. A reader needs only these files.
type Record struct {
	RunID id.RunID `json:"run_id"`
	Kind  string   `json:"kind"`
	// TraderVersion is the version of the Trader that made the run, as `trader
	// version` prints it, there from Start; absent in records written before the
	// field existed.
	TraderVersion string `json:"trader_version,omitempty"`
	Strategy      struct {
		Name      string `json:"name"`
		Transport string `json:"transport"`
		Addr      string `json:"addr,omitempty"` // the worker's address, for a tcp strategy
		// Gaps is whether a strategy client asked to be told of known missing
		// observations, which can change what it trades. Absent when it did not, and
		// for the built-in strategy, which is always told.
		Gaps bool `json:"gaps,omitempty"`
	} `json:"strategy"`
	Source      string    `json:"source"`
	Interval    string    `json:"interval"`
	Instruments []string  `json:"instruments"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`

	// StartedAt and EndedAt are wall-clock time. Nothing else in a run's files is: the
	// events carry the simulated time only.
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitzero"`

	// Settings are the risk and account settings the run is sized and admitted under,
	// the engine's, copied as they came to Start: every run has them, however it ends.
	Settings any `json:"settings,omitempty"`
	// Evidence, the engine's, says what the run's result is evidence of when that is
	// limited (a research-only run, ADR-095). Like Settings it is there from Start.
	Evidence any `json:"evidence,omitempty"`
	// Data describes the bars the run loaded, from their files (the snapshot,
	// adjustment and calendar of a trade-price series, ADR-095), once they are
	// loaded (SetData). Absent for quote data and for a run that loaded nothing.
	Data any `json:"data,omitempty"`
	// Session says which bars of the sources the run took (service.RunSession):
	// the selection, there from Start, and what it left out (SetSession).
	Session any `json:"session,omitempty"`
	// Warnings are what a reader of the run should know that did not stop it, such
	// as known provider holes in the range (SetWarnings). Absent when there are none.
	Warnings any `json:"warnings,omitempty"`

	// Status is Running from the start, so a crash leaves a run that says so, and
	// then Completed, Failed or Cancelled. Error says why for the last two.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`

	// Result is the summary of a completed run, set by Finish: the engine's,
	// with what the run's bars were for a trade-price run (service.BacktestSummary).
	Result any `json:"result,omitempty"`
}

// journalFile is a run's journal file with its buffer.
type journalFile struct {
	f   *os.File
	buf *bufio.Writer
}

// createJournal makes the journal file name in dir; it must not exist.
func createJournal(dir, name string) (*journalFile, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("run journal %s: %w", name, err)
	}
	return &journalFile{f: f, buf: bufio.NewWriter(f)}, nil
}

// close flushes and closes the file, reporting both failures.
func (j *journalFile) close(name string) error {
	var err error
	if ferr := j.buf.Flush(); ferr != nil {
		err = fmt.Errorf("journal %s: %w", name, ferr)
	}
	if cerr := j.f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("journal %s: %w", name, cerr))
	}
	return err
}

// Run is a run in progress: its directory, its journal files and its record.
type Run struct {
	dir     string
	rec     Record
	events  *journalFile
	account *journalFile
}

// Start makes the run's directory under root, named by the RunID, and opens its
// journal. The directory is created, never reused: a RunID that already has one is
// an error. run.json is written at once with status "running".
func Start(root string, rec Record) (*Run, error) {
	if root == "" {
		return nil, errors.New("no results root")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("results root: %w", err)
	}
	dir := filepath.Join(root, rec.RunID.String())
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("run directory: %w", err)
	}
	events, err := createJournal(dir, EventsFile)
	if err != nil {
		return nil, err
	}
	account, err := createJournal(dir, AccountFile)
	if err != nil {
		_ = events.f.Close()
		return nil, err
	}
	r := &Run{dir: dir, rec: rec, events: events, account: account}
	r.rec.Status = Running
	if err := writeRecord(dir, r.rec); err != nil {
		_ = events.f.Close()
		_ = account.f.Close()
		return nil, err
	}
	return r, nil
}

// SetData records what the run's bars were (Record.Data). It is written to
// run.json with the outcome, by Finish.
func (r *Run) SetData(data any) { r.rec.Data = data }

// SetSession records the run's session selection (Record.Session). It is written
// to run.json with the outcome, by Finish.
func (r *Run) SetSession(session any) { r.rec.Session = session }

// SetWarnings records the run's warnings (Record.Warnings). They are written to
// run.json with the outcome, by Finish.
func (r *Run) SetWarnings(warnings any) { r.rec.Warnings = warnings }

// Dir is the run's directory.
func (r *Run) Dir() string { return r.dir }

// Journal is where the engine writes the run's events.
func (r *Run) Journal() io.Writer { return r.events.buf }

// AccountJournal is where the engine writes the run's account observations.
func (r *Run) AccountJournal() io.Writer { return r.account.buf }

// Finish ends the run: it flushes and closes the journals and rewrites run.json
// with the outcome. runErr is how the run ended (nil for completed), result the
// engine's summary when it completed.
//
// The status is the run's own: completed, cancelled (runErr is context.Canceled) or
// failed. The journal is always flushed and closed, and if that fails too the error
// is added to the run's, never dropped: a completed run becomes failed, since what it
// recorded is not all there, and a failed or cancelled one keeps its status and says
// in its error that the journals may be incomplete. The returned error carries both
// (errors.Is still finds the run's own).
func (r *Run) Finish(runErr error, result any) error {
	jerr := errors.Join(r.events.close(EventsFile), r.account.close(AccountFile))

	status := Completed
	switch {
	case runErr == nil && jerr != nil:
		status, runErr, jerr = Failed, jerr, nil
	case runErr == nil:
	case errors.Is(runErr, context.Canceled):
		status = Cancelled
	default:
		status = Failed
	}
	if jerr != nil {
		runErr = fmt.Errorf("%w (and the journal is incomplete: %w)", runErr, jerr)
	}

	r.rec.EndedAt = clock.Clock()
	r.rec.Status = status
	if runErr != nil {
		r.rec.Error = runErr.Error()
	} else {
		r.rec.Result = result
	}
	if err := writeRecord(r.dir, r.rec); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

// Status is the run's status: Running until Finish, then how it ended.
func (r *Run) Status() string { return r.rec.Status }

// writeRecord replaces run.json with rec: written to a temporary file, synced and
// renamed over it, so a reader sees the old record or the new one and never half.
func writeRecord(dir string, rec Record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("run record: %w", err)
	}
	tmp := filepath.Join(dir, RunFile+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("run record: %w", err)
	}
	_, werr := f.Write(append(data, '\n'))
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("run record: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, RunFile)); err != nil {
		return fmt.Errorf("run record: %w", err)
	}
	return nil
}
