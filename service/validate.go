package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/rustyeddy/trader/internal/clock"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
)

// ErrNotValidated reports data that was published and whose validation could not
// be recorded: the bars are there and read as unknown until
// trader data verify --sweep records them; nothing needs downloading again.
var ErrNotValidated = errors.New("service: published, but its validation was not recorded (run trader data verify --sweep)")

// SweepRequest asks for the OANDA months held to be validated against raw where
// their record does not cover them (#846). Every field narrows the sweep; the
// zero value covers every h1 and d1 month held, enrolled or not.
type SweepRequest struct {
	Instruments []string
	// Interval is h1, d1 or empty for both.
	Interval string
	// From and To, when set, keep the UTC months [From, To) touches.
	From, To time.Time
	// Full validates every month, whatever its record says.
	Full bool
}

// MonthValidation is what a sweep came to for one month.
type MonthValidation struct {
	PartitionVerification
	Interval string
	// Skipped: the record covers the files as they are, so nothing was checked;
	// State and the counts are the record's.
	Skipped bool
	// NotChecked: an error (Err) stopped the month before its files were checked
	// against each other. State is VerifyBad, but nothing was found wrong with the
	// data, and what was on record, a pass included, may still be there.
	NotChecked bool
	// ValidatedAt is when the result reported was recorded; zero when the month
	// could not be checked, and then nothing was recorded and Err says why.
	ValidatedAt time.Time
}

// SweepValidation validates, with the checks of VerifyCanonical, every OANDA
// month held whose record does not cover its files, records each result and its
// time, and calls report (when not nil) for every month, skipped ones included.
// A month needs validating when it has no record, either file differs from the
// one recorded, in content or modification time
// (mdservice.Validation.Covers). Months are recorded one at a time, so an
// interrupted sweep leaves whole records and the rest as they were, except the
// month being checked, which has no pass (validateMonth). A raw
// partition of an instrument or interval outside OANDA's scope is not held data
// and is passed over.
//
// ErrVerifyFailed is returned at the end when any month is failed, newly or on
// record, or could not be checked or recorded; one month's failure does not stop
// the others. Only cancellation, and a store that cannot be listed, stop the
// sweep. log may be nil.
func SweepValidation(ctx context.Context, log *slog.Logger, req SweepRequest, report func(MonthValidation)) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if req.Interval != "" && req.Interval != "h1" && req.Interval != "d1" {
		return fmt.Errorf("verify: interval %q: h1 or d1", req.Interval)
	}
	if !req.From.IsZero() && !req.To.IsZero() && !req.To.After(req.From) {
		return errors.New("verify: --to must be after --from")
	}
	for _, symbol := range req.Instruments {
		if err := (oanda.PartitionKey{Symbol: symbol, Interval: oanda.RawH1, Year: 2000, Month: time.January}).Validate(); err != nil {
			return fmt.Errorf("verify: instrument %q: %w", symbol, err)
		}
	}
	held, err := mdservice.HeldMonths(ctx, SourceOANDA)
	if err != nil {
		return err
	}
	failed := 0
	for _, k := range held {
		if err := ctx.Err(); err != nil {
			return err
		}
		month := time.Date(k.Year, k.Month, 1, 0, 0, 0, 0, time.UTC)
		switch {
		case len(req.Instruments) > 0 && !slices.Contains(req.Instruments, k.Instrument),
			req.Interval != "" && req.Interval != k.Interval,
			!req.From.IsZero() && month.Before(monthStart(req.From)),
			!req.To.IsZero() && !month.Before(req.To),
			(oanda.PartitionKey{Symbol: k.Instrument, Interval: oanda.RawInterval(k.Interval), Year: k.Year, Month: k.Month}).Validate() != nil:
			continue
		}
		res, err := validateMonth(ctx, log, k, req.Full)
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil { // this month's record; the others are still swept
			res.NotChecked = res.State == ""
			res.State, res.Err = VerifyBad, err
		}
		if res.State == VerifyBad {
			failed++
		}
		if report != nil {
			report(res)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d partitions", ErrVerifyFailed, failed)
	}
	return nil
}

// validateAttempts bounds how often a month is checked again because its files
// changed while it was being checked.
const validateAttempts = 3

// checkMonth is verifyMonth; tests replace it to change files during a check.
var checkMonth = verifyMonth

// validateMonth validates one month, unless full is false and its record covers
// its files, and records the result. It holds the source's validation lock from
// before the files are read until the record is written.
//
// A recorded pass is withdrawn before the month is checked
// (mdservice.WithdrawPass), so a check that finds a mismatch and cannot save it
// never leaves the pass readable: the month reads unknown from then until the new
// result is saved. When the pass cannot be withdrawn, the month is not checked.
//
// A result is recorded only when the files are the same before and after the
// check and are exactly the ones it read (checked); a month that keeps changing,
// or whose canonical file cannot be read, is reported as failed and not recorded.
// Cancellation and a record that cannot be locked or written are errors.
func validateMonth(ctx context.Context, log *slog.Logger, k mdservice.MonthKey, full bool) (MonthValidation, error) {
	out := MonthValidation{Interval: k.Interval}
	out.Instrument, out.Year, out.Month = k.Instrument, k.Year, k.Month
	release, err := mdservice.LockValidation(ctx, k.Source)
	if err != nil {
		return out, err
	}
	defer func() {
		if err := release(); err != nil {
			log.Warn("validation lock not released", "err", err)
		}
	}()
	records := recorded(log, k.Source, k.Instrument, k.Interval)
	start := time.Date(k.Year, k.Month, 1, 0, 0, 0, 0, time.UTC)
	before, err := mdservice.ReadMonthFiles(k)
	if err != nil {
		return out, err
	}
	if v, ok := records.Month(k.Year, k.Month); ok && !full && v.Covers(before) {
		out.State, out.RawRows, out.Bars, out.Bad = string(v.Result), v.RawRows, v.Bars, v.Bad
		out.Explained, out.Findings, out.Omitted = v.Explained, v.Findings, v.Omitted
		out.Digest, out.RawFingerprint, out.ValidatedAt, out.Skipped = v.CanonicalFingerprint, v.RawFingerprint, v.ValidatedAt, true
		if v.Error != "" {
			out.Err = errors.New(v.Error)
		}
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := mdservice.WithdrawPass(ctx, k); err != nil {
		return out, fmt.Errorf("the recorded pass of %s %s %04d-%02d cannot be withdrawn: %w",
			k.Instrument, k.Interval, k.Year, int(k.Month), err)
	}
	for range validateAttempts {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		res := checkMonth(ctx, log, k.Instrument, oanda.RawInterval(k.Interval), start)
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out.PartitionVerification = res
		if res.State == VerifyBad && res.Err != nil && !res.RawUnreadable {
			return out, nil // the canonical file could not be read: there is nothing to tie a result to
		}
		after, err := mdservice.ReadMonthFiles(k)
		if err != nil {
			return out, err
		}
		if !checked(res, before, after) {
			before = after
			continue
		}
		v := mdservice.Validation{ValidatedAt: clock.Clock(), Result: mdservice.ValidationResult(res.State),
			RawFingerprint: after.RawFingerprint, CanonicalFingerprint: after.CanonicalFingerprint,
			RawModified: before.RawModified, CanonicalModified: before.CanonicalModified,
			RawRows: res.RawRows, Bars: res.Bars, Bad: res.Bad, Explained: res.Explained, Findings: res.Findings, Omitted: res.Omitted}
		if res.Err != nil {
			v.Error = res.Err.Error()
		}
		if err := mdservice.WriteValidation(ctx, k, v); err != nil {
			return out, fmt.Errorf("record validation of %s %s %04d-%02d: %w", k.Instrument, k.Interval, k.Year, int(k.Month), err)
		}
		out.ValidatedAt = v.ValidatedAt
		return out, nil
	}
	out.State, out.Err = VerifyBad, errors.New("the files changed while they were being checked; nothing recorded")
	return out, nil
}

// checked reports whether res is the result of checking exactly the files before
// and after describe: nothing changed in between, and what the check says it
// read, or found absent, is what is there.
func checked(res PartitionVerification, before, after mdservice.MonthFiles) bool {
	if before.RawFingerprint != after.RawFingerprint || before.CanonicalFingerprint != after.CanonicalFingerprint {
		return false
	}
	raw := res.RawFingerprint
	switch {
	case res.State == VerifyNoRaw: // the canonical file was not needed, nor read
		return after.RawFingerprint == "" && after.CanonicalFingerprint != ""
	case res.RawUnreadable:
		if raw == "" {
			raw = mdservice.UnreadableFingerprint
		}
		return after.RawFingerprint == raw // the canonical file was not read
	}
	return after.RawFingerprint == raw && after.CanonicalFingerprint == res.Digest
}

// recordMonth validates and records a month a build or a refresh published,
// unless its record already covers it. A record that cannot be made leaves the
// month unknown to reads, unless an earlier record of the very same canonical file
// could not be withdrawn, and is returned (ErrNotValidated, or the context's error
// on cancellation): it does not undo the publication.
func recordMonth(ctx context.Context, log *slog.Logger, symbol, interval string, month time.Time) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	k := mdservice.MonthKey{Source: SourceOANDA, Instrument: symbol, Interval: interval, Year: month.Year(), Month: month.Month()}
	res, err := validateMonth(ctx, log, k, false)
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if err == nil && res.ValidatedAt.IsZero() {
		err = res.Err
		if err == nil {
			err = errors.New("nothing to record")
		}
	}
	if err != nil {
		log.Warn("validation not recorded", "symbol", symbol, "year", k.Year, "month", int(k.Month), "error", err)
		return fmt.Errorf("%w: %s %s %04d-%02d: %w", ErrNotValidated, symbol, interval, k.Year, int(k.Month), err)
	}
	return nil
}

// recordedCrossCheck is crossCheck from the recorded validation: it opens no raw
// file. A canonical month with no record of the file the load read is not
// validated and fails ia.
func recordedCrossCheck(ctx context.Context, r SeriesResult, records mdservice.Validations,
	ia *InstrumentAudit, sum *AuditSummary) error {
	for _, m := range r.Months {
		if err := ctx.Err(); err != nil {
			return err
		}
		v, ok := records.Month(m.Year, m.Month)
		if m.State == MonthMissing {
			if !ok || v.CanonicalFingerprint != "" {
				continue
			}
		} else if !ok || !recordOf(v, m.Digest) {
			sum.rawUnvalidated++
			ia.OK = false
			continue
		}
		p := AuditPartition{Year: m.Year, Month: int(m.Month), Path: m.Path, State: string(v.Result), RawRows: v.RawRows,
			Bars: v.Bars, Bad: v.Bad, Explained: v.Explained, Findings: auditFindings(v.Findings), Omitted: v.Omitted, Error: v.Error}
		sum.RawChecked++
		sum.RawFindings += len(v.Findings) + v.Omitted
		switch v.Result {
		case mdservice.ValidationVerified:
			sum.RawVerified++
		case mdservice.ValidationFailed:
			sum.RawFailed++
			ia.OK = false
		case mdservice.ValidationNoRaw:
			if m.State != MonthMissing {
				p.State = AuditUnverifiable
				sum.RawUnverifiable++
				ia.OK = false
			} else {
				sum.RawNoRaw++
			}
		case mdservice.ValidationNoCanonical:
			sum.RawNoCanonical++
		}
		ia.Raw = append(ia.Raw, p)
	}
	return nil
}

// readValidations is mdservice.ReadValidations; tests replace it to commit a
// record between two reads.
var readValidations = mdservice.ReadValidations
