package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
)

// EnrolledVersion is the format of the enrolled-series store. It changes when a
// reader of the old format would misread the new one.
const EnrolledVersion = 1

// EnrollmentState says whether Trader keeps a series current.
type EnrollmentState string

// The enrollment states. A withdrawn series is Inactive: it is no longer
// refreshed, and nothing of it is deleted. A Pending series was requested by a
// client (ADR-102) and is being acquired: the refresh downloads it like an
// Active one, and it becomes Active once a refresh of it ends ok.
const (
	Active   EnrollmentState = "active"
	Inactive EnrollmentState = "inactive"
	Pending  EnrollmentState = "pending"
)

// RefreshResult is how the last refresh of a series ended.
type RefreshResult string

// The refresh results.
const (
	// RefreshOK: every step ran and the series was published (or was current).
	RefreshOK RefreshResult = "ok"
	// RefreshFailed: a step failed; the last usable snapshot stays published.
	RefreshFailed RefreshResult = "failed"
	// RefreshSkipped: the refresh does not update the series' source.
	RefreshSkipped RefreshResult = "skipped"
	// RefreshIncomplete: every step ran, but the series still ends before the
	// latest bar the plan expected (the provider had not served it).
	RefreshIncomplete RefreshResult = "incomplete"
)

// SeriesKey names one series: a source, an instrument and an interval.
type SeriesKey struct {
	Source     string `yaml:"source" json:"source"`
	Instrument string `yaml:"instrument" json:"instrument"`
	Interval   string `yaml:"interval" json:"interval"`
}

func (k SeriesKey) String() string { return k.Source + " " + k.Instrument + " " + k.Interval }

// RefreshRecord is what the last refresh attempt of a series came to.
type RefreshRecord struct {
	Started time.Time     `yaml:"started" json:"started"`
	Ended   time.Time     `yaml:"ended" json:"ended"`
	Result  RefreshResult `yaml:"result" json:"result"`
	// Error is why a Failed or Skipped refresh did not publish, or how far an
	// Incomplete one fell short.
	Error string `yaml:"error,omitempty" json:"error,omitempty"`
	// LastBar is when the series' latest canonical bar opens after the attempt;
	// zero when there is none.
	LastBar time.Time `yaml:"last_bar,omitempty" json:"last_bar,omitzero"`
	// State is the series' inventory state after the attempt.
	State SeriesState `yaml:"state,omitempty" json:"state,omitempty"`
	// Cutoff is the latest bar the attempt aimed for: the plan's expected bar,
	// or for a series with no bar yet, the one expected once it has bars. A check
	// judges the attempt against it, not against a later clock. Zero when unknown.
	Cutoff time.Time `yaml:"cutoff,omitempty" json:"cutoff,omitzero"`
	// FirstBar is when the series' earliest canonical bar opens after the
	// attempt; zero when there is none.
	FirstBar time.Time `yaml:"first_bar,omitempty" json:"first_bar,omitzero"`
	// Run identifies the refresh run that made the attempt: systemd's
	// INVOCATION_ID when a unit ran trader data refresh, otherwise an id the run
	// generated. A check triggered by a run can tell its attempts from another
	// run's.
	Run string `yaml:"run,omitempty" json:"run,omitempty"`
}

// Enrollment is one series Trader has been asked to keep current.
type Enrollment struct {
	SeriesKey `yaml:",inline"`
	// From is the first day of the history wanted, YYYY-MM-DD.
	From  string          `yaml:"from" json:"from"`
	State EnrollmentState `yaml:"state" json:"state"`
	// EnrolledAt is when the series was last enrolled or reactivated.
	EnrolledAt time.Time `yaml:"enrolled_at" json:"enrolled_at"`
	// WithdrawnAt is when an Inactive series was withdrawn.
	WithdrawnAt time.Time `yaml:"withdrawn_at,omitempty" json:"withdrawn_at,omitzero"`
	// LastRefresh is the last refresh attempt, nil before the first.
	LastRefresh *RefreshRecord `yaml:"last_refresh,omitempty" json:"last_refresh,omitempty"`
	// RequestedBy names the client whose desired set holds the series
	// (ADR-102); empty for a series enrolled by hand, which no request withdraws.
	RequestedBy string `yaml:"requested_by,omitempty" json:"requested_by,omitempty"`
	// UnfetchedHistory is the history wanted from From that the series does not
	// hold: the expected bars before its first canonical bar. nil when it holds
	// its history from From, or holds no bar yet. Fetching it is scheduled
	// separately; the refresh only moves forward.
	UnfetchedHistory *HistoryGap `yaml:"unfetched_history,omitempty" json:"unfetched_history,omitempty"`
}

// HistoryGap is history wanted and not held: From (YYYY-MM-DD, the enrollment's
// From) up to To, when the series' first canonical bar opens.
type HistoryGap struct {
	From string    `yaml:"from" json:"from"`
	To   time.Time `yaml:"to" json:"to"`
}

// Enrolled is the enrolled-series store, as the file holds it.
type Enrolled struct {
	Version int          `yaml:"version" json:"version"`
	Series  []Enrollment `yaml:"series" json:"series"`
}

var (
	// ErrNotEnrolled reports a series the store has no entry for.
	ErrNotEnrolled = errors.New("service: series is not enrolled")
	// ErrInvalidEnrollment reports a series or history start of the wrong form.
	ErrInvalidEnrollment = errors.New("service: invalid enrollment")
	// ErrRefreshRunning reports that another refresh holds the refresh lock.
	ErrRefreshRunning = errors.New("service: a refresh is already running")
)

// ReadEnrolled returns the enrolled-series store. A data root with no store has
// no enrolled series: Version is EnrolledVersion and Series is empty.
func ReadEnrolled() (Enrolled, error) {
	data, err := store.Read(layout.EnrolledPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Enrolled{Version: EnrolledVersion, Series: []Enrollment{}}, nil
		}
		return Enrolled{}, err
	}
	return decodeEnrolled(data)
}

// Enroll adds the series to the store as Active, or reactivates an Inactive one
// (or activates a Pending one), with From as the history wanted. A series
// enrolled by hand names no requesting client, so no request withdraws it.
// Enrolling an Active series again only updates From (and clears its client);
// it reports changed false when nothing changed. The caller has
// checked that a source can supply the series; Enroll checks its form.
func Enroll(ctx context.Context, e Enrollment, now time.Time) (Enrollment, bool, error) {
	e.Source, e.Instrument, e.Interval = strings.TrimSpace(e.Source), strings.TrimSpace(e.Instrument), strings.ToLower(strings.TrimSpace(e.Interval))
	if err := validEnrollment(e.SeriesKey, e.From); err != nil {
		return Enrollment{}, false, err
	}
	var got Enrollment
	var changed bool
	err := updateEnrolled(ctx, func(s *Enrolled) error {
		i := s.index(e.SeriesKey)
		if i < 0 {
			got = Enrollment{SeriesKey: e.SeriesKey, From: e.From, State: Active, EnrolledAt: now.UTC()}
			s.Series = append(s.Series, got)
			changed = true
			return nil
		}
		cur := &s.Series[i]
		if cur.State == Active && cur.From == e.From && cur.RequestedBy == "" {
			got = *cur
			return store.ErrUnchanged
		}
		if cur.State != Active {
			// Enrolling by hand makes the series Active at once, a Pending one too.
			cur.State, cur.EnrolledAt, cur.WithdrawnAt = Active, now.UTC(), time.Time{}
		}
		// A series enrolled by hand is the operator's: no client's request
		// changes or withdraws it any more (ADR-102).
		cur.From, cur.RequestedBy = e.From, ""
		got, changed = *cur, true
		return nil
	})
	return got, changed, err
}

// Withdraw marks an enrolled series Inactive: it is no longer refreshed, and
// nothing of it is deleted. Withdrawing an Inactive series changes nothing.
func Withdraw(ctx context.Context, key SeriesKey, now time.Time) (Enrollment, error) {
	var got Enrollment
	err := updateEnrolled(ctx, func(s *Enrolled) error {
		i := s.index(key)
		if i < 0 {
			return fmt.Errorf("%w: %s", ErrNotEnrolled, key)
		}
		cur := &s.Series[i]
		if cur.State == Inactive {
			got = *cur
			return store.ErrUnchanged
		}
		cur.State, cur.WithdrawnAt = Inactive, now.UTC()
		got = *cur
		return nil
	})
	return got, err
}

// RecordRefresh stores the last refresh attempt of an enrolled series and the
// history it still lacks (UnfetchedHistory, judged from rec.FirstBar at
// rec.Ended). A Pending series whose attempt ended RefreshOK becomes Active: its
// acquisition passed validation (ADR-102).
func RecordRefresh(ctx context.Context, key SeriesKey, rec RefreshRecord) error {
	return updateEnrolled(ctx, func(s *Enrolled) error {
		i := s.index(key)
		if i < 0 {
			return fmt.Errorf("%w: %s", ErrNotEnrolled, key)
		}
		cur := &s.Series[i]
		r := rec
		cur.LastRefresh = &r
		gap, err := UnfetchedHistory(cur.SeriesKey, cur.From, rec.FirstBar, rec.Ended)
		if err != nil {
			return err
		}
		cur.UnfetchedHistory = gap
		if cur.State == Pending && rec.Result == RefreshOK {
			cur.State, cur.EnrolledAt = Active, rec.Ended.UTC()
		}
		return nil
	})
}

// updateEnrolled is the store's read-modify-write, under the store's advisory
// lock, so an enroll, a withdraw and a refresh's record never lose one another's
// update, across processes. fn may return store.ErrUnchanged to leave the file
// as it is. The series are kept sorted.
func updateEnrolled(ctx context.Context, fn func(*Enrolled) error) (err error) {
	l, err := store.LockFile(ctx, layout.EnrolledLockPath)
	if err != nil {
		return fmt.Errorf("lock %s: %w", layout.EnrolledPath, err)
	}
	defer func() { err = errors.Join(err, l.Unlock()) }()
	return store.Update(ctx, layout.EnrolledPath, func(old []byte, exists bool) ([]byte, error) {
		s := Enrolled{Version: EnrolledVersion}
		if exists {
			var err error
			if s, err = decodeEnrolled(old); err != nil {
				return nil, err
			}
		}
		if err := fn(&s); err != nil {
			return nil, err
		}
		s.sort()
		return encodeEnrolled(s)
	})
}

func (s *Enrolled) index(k SeriesKey) int {
	return slices.IndexFunc(s.Series, func(e Enrollment) bool { return e.SeriesKey == k })
}

func (s *Enrolled) sort() {
	slices.SortFunc(s.Series, func(a, b Enrollment) int { return CompareSeries(a.SeriesKey, b.SeriesKey) })
}

// CompareSeries is the order every series list uses (Inventory, the
// enrolled-series store, the manifest): by source, then interval (shortest
// first, an empty one last), then instrument.
func CompareSeries(a, b SeriesKey) int {
	if c := strings.Compare(a.Source, b.Source); c != 0 {
		return c
	}
	if c := compareIntervals(a.Interval, b.Interval); c != 0 {
		return c
	}
	return strings.Compare(a.Instrument, b.Instrument)
}

func decodeEnrolled(data []byte) (Enrolled, error) {
	var s Enrolled
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return Enrolled{}, fmt.Errorf("%s: %w", layout.EnrolledPath, err)
	}
	if s.Version != EnrolledVersion {
		return Enrolled{}, fmt.Errorf("%s: version %d is not %d", layout.EnrolledPath, s.Version, EnrolledVersion)
	}
	seen := map[SeriesKey]bool{}
	for _, e := range s.Series {
		if err := validEnrollment(e.SeriesKey, e.From); err != nil {
			return Enrolled{}, fmt.Errorf("%s: %w", layout.EnrolledPath, err)
		}
		if e.State != Active && e.State != Inactive && e.State != Pending {
			return Enrolled{}, fmt.Errorf("%s: %s: state %q is not active, inactive or pending", layout.EnrolledPath, e.SeriesKey, e.State)
		}
		if e.State == Pending && e.RequestedBy == "" {
			return Enrolled{}, fmt.Errorf("%s: %s: a pending series names no requested_by client", layout.EnrolledPath, e.SeriesKey)
		}
		if seen[e.SeriesKey] {
			return Enrolled{}, fmt.Errorf("%s: %s is enrolled twice", layout.EnrolledPath, e.SeriesKey)
		}
		seen[e.SeriesKey] = true
	}
	if s.Series == nil {
		s.Series = []Enrollment{}
	}
	return s, nil
}

func encodeEnrolled(s Enrolled) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("# Trader's enrolled series: the series `trader data refresh` keeps current.\n" +
		"# Changed by `trader data enroll`, `withdraw` and `request` (or the REST API).\n")
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// validEnrollment checks the form of a series and its history start: names that
// can be path components and a date. Whether a source can supply the series is
// the application service's to check.
func validEnrollment(k SeriesKey, from string) error {
	for _, c := range []struct{ what, v string }{{"source", k.Source}, {"instrument", k.Instrument}, {"interval", k.Interval}} {
		if c.v == "" {
			return fmt.Errorf("%w: no %s", ErrInvalidEnrollment, c.what)
		}
		if strings.ContainsAny(c.v, "/\\ \t") {
			return fmt.Errorf("%w: %s %q", ErrInvalidEnrollment, c.what, c.v)
		}
	}
	if _, err := time.Parse(time.DateOnly, from); err != nil {
		return fmt.Errorf("%w: %s: from %q is not YYYY-MM-DD", ErrInvalidEnrollment, k, from)
	}
	return nil
}

// RefreshLock is who holds the refresh lock, and since when.
type RefreshLock struct {
	Owner   string    `json:"owner"`
	Started time.Time `json:"started"`
}

// LockRefresh takes the refresh lock, an OS advisory lock held for the whole
// refresh, so two refreshes (the nightly timer and a REST request, say) never run
// at once, across processes. When another holds it, it returns ErrRefreshRunning
// naming the holder. The kernel releases the lock if the process ends, so a crash
// never leaves it held. release unlocks it.
func LockRefresh(owner string, now time.Time) (release func() error, err error) {
	l, err := store.TryLockFile(layout.RefreshLockPath)
	if errors.Is(err, store.ErrLocked) {
		var held RefreshLock
		if info, rerr := store.ReadLockInfo(layout.RefreshLockPath); rerr == nil {
			_ = json.Unmarshal(info, &held) // an unreadable note still means "running"
		}
		return nil, fmt.Errorf("%w: %s since %s", ErrRefreshRunning, held.Owner, held.Started.Format(time.RFC3339))
	}
	if err != nil {
		return nil, fmt.Errorf("refresh lock: %w", err)
	}
	info, err := json.Marshal(RefreshLock{Owner: owner, Started: now.UTC()})
	if err == nil {
		err = l.SetInfo(info)
	}
	if err != nil {
		return nil, errors.Join(err, l.Unlock())
	}
	return l.Unlock, nil
}
