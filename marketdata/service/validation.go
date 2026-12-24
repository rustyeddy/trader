package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

// The recorded validation of canonical months against raw (#846, ADR-090 section
// 10). A record names the exact bytes that were checked, by fingerprint, so a
// reader can tell whether it speaks of the file it loaded.

// validationVersion is bumped when the record's format or the checks behind it
// change, which makes every earlier record no record at all.
const validationVersion = 1

// UnreadableFingerprint stands for the fingerprint of a file that is there and
// cannot be read.
const UnreadableFingerprint = "unreadable"

// ErrValidationRecord reports a record file that cannot be used. A series with
// one has no validation: its months are validated again and the file replaced.
var ErrValidationRecord = errors.New("service: unusable validation record")

// ValidationResult is what a check of a month against its raw came to.
type ValidationResult string

// The validation results.
const (
	ValidationVerified    ValidationResult = "verified"
	ValidationFailed      ValidationResult = "failed"
	ValidationNoRaw       ValidationResult = "no raw"
	ValidationNoCanonical ValidationResult = "no canonical"
)

// Validation is the record of one month's check.
type Validation struct {
	ValidatedAt time.Time        `json:"validated_at"`
	Result      ValidationResult `json:"result"`
	// RawFingerprint and CanonicalFingerprint are "sha256:<hex>" of the bytes
	// checked; empty for a file that was not there, UnreadableFingerprint for one
	// that could not be read.
	RawFingerprint       string `json:"raw_fingerprint"`
	CanonicalFingerprint string `json:"canonical_fingerprint"`
	// RawModified and CanonicalModified are the files' modification times when
	// they were checked.
	RawModified       time.Time `json:"raw_modified,omitzero"`
	CanonicalModified time.Time `json:"canonical_modified,omitzero"`
	// What the check found, as VerifyCanonical reports it.
	RawRows   int            `json:"raw_rows,omitempty"`
	Bars      int            `json:"bars,omitempty"`
	Bad       int            `json:"bad,omitempty"`
	Explained map[string]int `json:"explained,omitempty"`
	Findings  []Finding      `json:"findings,omitempty"`
	Omitted   int            `json:"omitted_findings,omitempty"`
	Error     string         `json:"error,omitempty"`
	// Checksum is of the entry and its month, set by WriteValidation. An entry
	// without it, or that no longer matches it, was damaged and is no record. It
	// guards against accidental corruption, not forgery.
	Checksum string `json:"checksum"`
}

// checksum is the fingerprint of v, without its Checksum, as month's entry.
func (v Validation) checksum(month string) (string, error) {
	v.Checksum = ""
	data, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("service: encode validation: %w", err)
	}
	return canonical.Fingerprint(append([]byte(month+"\n"), data...)), nil
}

// sealed is v as it will be read back, with its checksum.
func (v Validation) sealed(month string) (Validation, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return Validation{}, fmt.Errorf("service: encode validation: %w", err)
	}
	var read Validation // strings that are not UTF-8 change on the way
	if err := json.Unmarshal(data, &read); err != nil {
		return Validation{}, fmt.Errorf("service: encode validation: %w", err)
	}
	read.Checksum, err = read.checksum(month)
	return read, err
}

// Covers reports whether v still speaks of the files as they are, so the month
// need not be validated again: both fingerprints are the ones checked, and
// neither file's modification time has changed since. A changed time alone (a
// copy, a restore, a file rewritten with the same bytes) is checked once more:
// file times are only a hint, and the fingerprints decide what a record is of.
func (v Validation) Covers(f MonthFiles) bool {
	return v.RawFingerprint == f.RawFingerprint && v.CanonicalFingerprint == f.CanonicalFingerprint &&
		v.RawModified.Equal(f.RawModified) && v.CanonicalModified.Equal(f.CanonicalModified)
}

// MonthKey names one month of a series held by a source.
type MonthKey struct {
	Source, Instrument, Interval string
	Year                         int
	Month                        time.Month
}

// MonthFiles is what a month's raw and canonical files are now.
type MonthFiles struct {
	// RawFingerprint and CanonicalFingerprint are as in Validation.
	RawFingerprint, CanonicalFingerprint string
	RawModified, CanonicalModified       time.Time
}

// ReadMonthFiles fingerprints a month's raw and canonical files. A file that is
// missing or cannot be read is described, not an error; only an invalid key is.
func ReadMonthFiles(k MonthKey) (MonthFiles, error) {
	p := layout.Partition{Source: k.Source, Stage: layout.Raw, Instrument: k.Instrument, Year: k.Year, Month: k.Month, Interval: k.Interval}
	raw, err := p.Path()
	if err != nil {
		return MonthFiles{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	p.Stage = layout.Canonical
	canon, err := p.Path()
	if err != nil {
		return MonthFiles{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	var f MonthFiles
	f.RawFingerprint, f.RawModified = fingerprintFile(raw)
	f.CanonicalFingerprint, f.CanonicalModified = fingerprintFile(canon)
	return f, nil
}

// fingerprintFile is the fingerprint and modification time of a file; the time
// is taken first, so a write during the read leaves a time older than the file's.
func fingerprintFile(path string) (string, time.Time) {
	info, err := store.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", time.Time{}
	}
	if err != nil {
		return UnreadableFingerprint, time.Time{}
	}
	data, err := store.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", time.Time{}
	}
	if err != nil {
		return UnreadableFingerprint, info.ModTime.UTC()
	}
	return canonical.Fingerprint(data), info.ModTime.UTC()
}

// validationFile is the content of one series' record.
type validationFile struct {
	Version int                   `json:"version"`
	Months  map[string]Validation `json:"months"` // by "YYYY-MM"
}

// Validations are the recorded months of one series.
type Validations struct{ months map[string]Validation }

// Month returns the record of a month, and whether there is one: an entry that
// does not match its checksum is none. Only the entry asked for is verified.
func (v Validations) Month(year int, month time.Month) (Validation, bool) {
	name := monthName(year, month)
	r, ok := v.months[name]
	if !ok {
		return Validation{}, false
	}
	if sum, err := r.checksum(name); err != nil || sum != r.Checksum {
		return Validation{}, false
	}
	return r, true
}

func monthName(year int, month time.Month) string { return fmt.Sprintf("%04d-%02d", year, int(month)) }

func decodeValidations(data []byte) (validationFile, error) {
	var f validationFile
	if err := json.Unmarshal(data, &f); err != nil {
		return validationFile{}, fmt.Errorf("%w: %w", ErrValidationRecord, err)
	}
	if f.Version != validationVersion {
		return validationFile{}, fmt.Errorf("%w: version %d, want %d", ErrValidationRecord, f.Version, validationVersion)
	}
	return f, nil
}

// ReadValidations returns a series' recorded validation. A series with no record
// has none, which is not an error. A record that cannot be read or decoded is an error
// (ErrValidationRecord for its content) with no months.
func ReadValidations(source, instrument, interval string) (Validations, error) {
	path, err := layout.ValidationPath(source, instrument, interval)
	if err != nil {
		return Validations{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	data, err := store.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Validations{}, nil
	}
	if err != nil {
		return Validations{}, fmt.Errorf("%w: %w", ErrValidationRecord, err)
	}
	f, err := decodeValidations(data)
	if err != nil {
		return Validations{}, fmt.Errorf("%s: %w", path, err)
	}
	return Validations{months: f.Months}, nil
}

// LockValidation takes a source's validation lock, across processes, waiting
// until it is free or ctx is done. Hold it from before a month's files are read
// until the result is recorded (WriteValidation), so a slower writer can never
// replace a later check with an earlier one.
func LockValidation(ctx context.Context, source string) (release func() error, err error) {
	path, err := layout.ValidationLockPath(source)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	l, err := store.LockFile(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("validation lock: %w", err)
	}
	return l.Unlock, nil
}

// WriteValidation records a month, keeping the series' other months, in one
// atomic replace of the series' record. The caller holds LockValidation. A record
// whose content cannot be used is replaced. The entry's Checksum is set here.
func WriteValidation(ctx context.Context, k MonthKey, v Validation) error {
	path, err := layout.ValidationPath(k.Source, k.Instrument, k.Interval)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return store.Update(ctx, path, func(old []byte, exists bool) ([]byte, error) {
		f := validationFile{Version: validationVersion}
		if exists {
			if prev, err := decodeValidations(old); err == nil {
				f = prev
			}
		}
		if f.Months == nil {
			f.Months = map[string]Validation{}
		}
		name := monthName(k.Year, k.Month)
		entry, err := v.sealed(name)
		if err != nil {
			return nil, err
		}
		f.Months[name] = entry
		return f.encode()
	})
}

func (f validationFile) encode() ([]byte, error) {
	data, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return nil, fmt.Errorf("service: encode validation: %w", err)
	}
	return append(data, '\n'), nil
}

// WithdrawPass removes a month's entry that says verified, in one atomic replace
// of the series' record, so that the month reads unknown until it is recorded
// again. Any other entry claims no more than unknown does or less, and stays; with
// nothing to withdraw, nothing is written. The caller holds LockValidation.
func WithdrawPass(ctx context.Context, k MonthKey) error {
	path, err := layout.ValidationPath(k.Source, k.Instrument, k.Interval)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return store.Update(ctx, path, func(old []byte, exists bool) ([]byte, error) {
		if !exists {
			return nil, store.ErrUnchanged
		}
		f, err := decodeValidations(old)
		if err != nil { // no reader takes anything from it
			return nil, store.ErrUnchanged
		}
		name := monthName(k.Year, k.Month)
		if f.Months[name].Result != ValidationVerified {
			return nil, store.ErrUnchanged
		}
		delete(f.Months, name)
		return f.encode()
	})
}

// HeldMonths lists, in order of instrument, interval and month, every h1 and d1
// month a source holds a raw or a canonical file for.
func HeldMonths(ctx context.Context, source string) ([]MonthKey, error) {
	seen := map[MonthKey]bool{}
	for _, stage := range []layout.Stage{layout.Raw, layout.Canonical} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir, err := layout.StageDir(source, stage)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		parts, _, err := canonical.Partitions(dir)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p.Source == source && p.Stage == stage && canonical.Interval(p.Interval).Valid() {
				seen[MonthKey{Source: source, Instrument: p.Instrument, Interval: p.Interval, Year: p.Year, Month: p.Month}] = true
			}
		}
	}
	out := make([]MonthKey, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b MonthKey) int {
		if c := strings.Compare(a.Instrument, b.Instrument); c != 0 {
			return c
		}
		if c := compareIntervals(a.Interval, b.Interval); c != 0 {
			return c
		}
		return (a.Year*12 + int(a.Month)) - (b.Year*12 + int(b.Month))
	})
	return out, nil
}
