package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validationKey(month time.Month) MonthKey {
	return MonthKey{Source: "oanda", Instrument: "EURUSD", Interval: "h1", Year: 2024, Month: month}
}

func writeStored(t *testing.T, stage, content string, modified time.Time) string {
	t.Helper()
	path := filepath.Join("oanda", stage, "EURUSD", "2024", "01", "EURUSD-2024-01-h1.csv")
	require.NoError(t, store.Write(context.Background(), path, []byte(content)))
	abs := filepath.Join(store.Root(), path)
	require.NoError(t, os.Chtimes(abs, modified, modified))
	return abs
}

func TestValidation_Covers(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v := Validation{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at, CanonicalModified: at}
	same := MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at, CanonicalModified: at}
	assert.True(t, v.Covers(same))
	for name, change := range map[string]func(f *MonthFiles){
		"raw time later":         func(f *MonthFiles) { f.RawModified = at.Add(time.Hour) },
		"raw time earlier":       func(f *MonthFiles) { f.RawModified = at.Add(-time.Hour) },
		"canonical time later":   func(f *MonthFiles) { f.CanonicalModified = at.Add(time.Hour) },
		"canonical time earlier": func(f *MonthFiles) { f.CanonicalModified = at.Add(-time.Hour) },
		"other raw":              func(f *MonthFiles) { f.RawFingerprint = "x" },
		"other canonical":        func(f *MonthFiles) { f.CanonicalFingerprint = "x" },
		"canonical is gone":      func(f *MonthFiles) { f.CanonicalFingerprint, f.CanonicalModified = "", time.Time{} },
		"raw cannot be read":     func(f *MonthFiles) { f.RawFingerprint = UnreadableFingerprint },
	} {
		f := same
		change(&f)
		assert.False(t, v.Covers(f), name)
	}
}

// A record whose result and findings or files disagree is no evidence; the
// series' other months keep theirs.
func TestReadValidations_AContradictoryEntryIsNoRecord(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	found := []Finding{{Kind: FindMismatch, Detail: "x"}}
	good := Validation{ValidatedAt: at, Result: ValidationVerified, RawFingerprint: "r", CanonicalFingerprint: "c"}
	for name, tt := range map[string]struct {
		change func(v *Validation)
		kept   bool
	}{
		"verified":                       {func(*Validation) {}, true},
		"verified with findings":         {func(v *Validation) { v.Findings = found }, false},
		"verified with omitted findings": {func(v *Validation) { v.Omitted = 1 }, false},
		"verified with an error":         {func(v *Validation) { v.Error = "x" }, false},
		"verified without raw":           {func(v *Validation) { v.RawFingerprint = "" }, false},
		"verified without canonical":     {func(v *Validation) { v.CanonicalFingerprint = "" }, false},
		"verified of an unreadable raw":  {func(v *Validation) { v.RawFingerprint = UnreadableFingerprint }, false},
		"failed with findings":           {func(v *Validation) { v.Result, v.Findings = ValidationFailed, found }, true},
		"failed with an error":           {func(v *Validation) { v.Result, v.Error = ValidationFailed, "x" }, true},
		"failed with nothing found":      {func(v *Validation) { v.Result = ValidationFailed }, false},
		"no raw":                         {func(v *Validation) { v.Result, v.RawFingerprint = ValidationNoRaw, "" }, true},
		"no raw that names one":          {func(v *Validation) { v.Result = ValidationNoRaw }, false},
		"no canonical":                   {func(v *Validation) { v.Result, v.CanonicalFingerprint = ValidationNoCanonical, "" }, true},
		"no canonical that names one":    {func(v *Validation) { v.Result = ValidationNoCanonical }, false},
		"an unknown result":              {func(v *Validation) { v.Result = "passed" }, false},
		"no result":                      {func(v *Validation) { v.Result = "" }, false},
		"no time":                        {func(v *Validation) { v.ValidatedAt = time.Time{} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			v := good
			tt.change(&v)
			require.NoError(t, WriteValidation(context.Background(), validationKey(time.January), v))
			require.NoError(t, WriteValidation(context.Background(), validationKey(time.February), good))

			got, err := ReadValidations("oanda", "EURUSD", "h1")

			require.NoError(t, err)
			_, ok := got.Month(2024, time.January)
			assert.Equal(t, tt.kept, ok)
			_, ok = got.Month(2024, time.February)
			assert.True(t, ok)
		})
	}
}

func TestReadMonthFiles(t *testing.T) {
	storetest.Root(t)
	early, late := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	none, err := ReadMonthFiles(validationKey(time.January))
	require.NoError(t, err)
	assert.Equal(t, MonthFiles{}, none)

	raw := writeStored(t, "raw", "raw", late)
	canon := writeStored(t, "canonical", "canonical", early)
	got, err := ReadMonthFiles(validationKey(time.January))
	require.NoError(t, err)
	assert.Equal(t, MonthFiles{RawFingerprint: canonical.Fingerprint([]byte("raw")),
		CanonicalFingerprint: canonical.Fingerprint([]byte("canonical")), RawModified: late, CanonicalModified: early}, got)

	require.NoError(t, os.Remove(canon))
	require.NoError(t, os.Remove(raw))
	require.NoError(t, os.Mkdir(raw, 0o750))
	got, err = ReadMonthFiles(validationKey(time.January))
	require.NoError(t, err)
	assert.Equal(t, UnreadableFingerprint, got.RawFingerprint)
	assert.Empty(t, got.CanonicalFingerprint)

	_, err = ReadMonthFiles(MonthKey{Source: "oanda", Instrument: "../x", Interval: "h1", Year: 2024, Month: time.January})
	assert.ErrorIs(t, err, ErrInvalidRequest)
}

func TestWriteValidation_KeepsTheOtherMonthsAndReplacesAnUnusableRecord(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	path := filepath.Join("oanda", "validation", "EURUSD", "EURUSD-h1.json")
	jan := Validation{ValidatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Result: ValidationFailed,
		RawFingerprint: "r", CanonicalFingerprint: "c", Bars: 2, Bad: 1, Explained: map[string]int{"incomplete": 1},
		Findings: []Finding{{Time: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC)}}, Error: "boom"}

	none, err := ReadValidations("oanda", "EURUSD", "h1")
	require.NoError(t, err)
	_, ok := none.Month(2024, time.January)
	assert.False(t, ok)

	require.NoError(t, WriteValidation(ctx, validationKey(time.January), jan))
	require.NoError(t, WriteValidation(ctx, validationKey(time.February), Validation{ValidatedAt: jan.ValidatedAt, Result: ValidationVerified, RawFingerprint: "r", CanonicalFingerprint: "c"}))
	got, err := ReadValidations("oanda", "EURUSD", "h1")
	require.NoError(t, err)
	read, ok := got.Month(2024, time.January)
	require.True(t, ok)
	assert.Equal(t, jan, read)
	_, ok = got.Month(2024, time.February)
	assert.True(t, ok)

	for name, content := range map[string]string{"not json": "{", "another version": `{"version":99,"months":{"2024-01":{}}}`} {
		require.NoError(t, store.Write(ctx, path, []byte(content)))
		bad, err := ReadValidations("oanda", "EURUSD", "h1")
		assert.ErrorIs(t, err, ErrValidationRecord, name)
		_, ok = bad.Month(2024, time.January)
		assert.False(t, ok, name)

		require.NoError(t, WriteValidation(ctx, validationKey(time.February), Validation{ValidatedAt: jan.ValidatedAt, Result: ValidationVerified, RawFingerprint: "r", CanonicalFingerprint: "c"}))
		fixed, err := ReadValidations("oanda", "EURUSD", "h1")
		require.NoError(t, err, name)
		_, ok = fixed.Month(2024, time.February)
		assert.True(t, ok, name)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	assert.ErrorIs(t, WriteValidation(cancelled, validationKey(time.January), jan), context.Canceled)
	_, err = ReadValidations("oanda", "../x", "h1")
	assert.ErrorIs(t, err, ErrInvalidRequest)
	assert.ErrorIs(t, WriteValidation(ctx, MonthKey{Source: ".."}, jan), ErrInvalidRequest)
}

func TestLockValidation_IsExclusive(t *testing.T) {
	storetest.Root(t)
	release, err := LockValidation(context.Background(), "oanda")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err = LockValidation(ctx, "oanda")
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, release())
	again, err := LockValidation(context.Background(), "oanda")
	require.NoError(t, err)
	require.NoError(t, again())
	_, err = LockValidation(context.Background(), "a/b")
	assert.ErrorIs(t, err, ErrInvalidRequest)
}

func TestHeldMonths_ListsRawAndCanonicalOnce(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	for _, path := range []string{
		"oanda/raw/GBPUSD/2024/02/GBPUSD-2024-02-h1.csv",
		"oanda/raw/EURUSD/2024/01/EURUSD-2024-01-h1.csv",
		"oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv",
		"oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-d1.csv",
		"oanda/raw/EURUSD/2024/01/EURUSD-2024-01-m1.csv",
		"oanda/canonical/EURUSD/2023/12/EURUSD-2023-12-h1.csv",
	} {
		require.NoError(t, store.Write(ctx, path, []byte("x")))
	}

	got, err := HeldMonths(ctx, "oanda")

	require.NoError(t, err)
	var names []string
	for _, k := range got {
		names = append(names, k.Instrument+" "+k.Interval+" "+monthName(k.Year, k.Month))
	}
	assert.Equal(t, []string{"EURUSD h1 2023-12", "EURUSD h1 2024-01", "EURUSD d1 2024-01", "GBPUSD h1 2024-02"}, names)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = HeldMonths(cancelled, "oanda")
	assert.ErrorIs(t, err, context.Canceled)
}
