package service

import (
	"context"
	"encoding/json"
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

// An entry that no longer matches its checksum is no record, whether or not it
// still makes sense; the series' other months keep theirs.
func TestReadValidations_ADamagedEntryIsNoRecord(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join("oanda", "validation", "EURUSD", "EURUSD-h1.json")
	failed := Validation{ValidatedAt: at, Result: ValidationFailed, RawFingerprint: "r", CanonicalFingerprint: "c",
		Bars: 2, Findings: []Finding{{Kind: FindMismatch, Detail: "not UTF-8: \xff <>&"}}}
	for name, damage := range map[string]func(months map[string]any){
		"failed made a consistent pass": func(m map[string]any) {
			e := m["2024-01"].(map[string]any)
			e["result"] = "verified"
			delete(e, "findings")
		},
		"a count":          func(m map[string]any) { m["2024-01"].(map[string]any)["bars"] = 3 },
		"the time":         func(m map[string]any) { m["2024-01"].(map[string]any)["validated_at"] = "2026-12-02T00:00:00Z" },
		"a finding lost":   func(m map[string]any) { delete(m["2024-01"].(map[string]any), "findings") },
		"no checksum":      func(m map[string]any) { delete(m["2024-01"].(map[string]any), "checksum") },
		"another checksum": func(m map[string]any) { m["2024-01"].(map[string]any)["checksum"] = "sha256:0" },
		"moved to another month": func(m map[string]any) {
			m["2024-03"], m["2024-01"] = m["2024-01"], map[string]any{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			require.NoError(t, WriteValidation(context.Background(), validationKey(time.January), failed))
			require.NoError(t, WriteValidation(context.Background(), validationKey(time.February), failed))
			before, err := ReadValidations("oanda", "EURUSD", "h1")
			require.NoError(t, err)
			_, ok := before.Month(2024, time.January)
			require.True(t, ok, "as written it is a record")
			data, err := store.Read(path)
			require.NoError(t, err)
			var file map[string]any
			require.NoError(t, json.Unmarshal(data, &file))
			damage(file["months"].(map[string]any))
			data, err = json.Marshal(file)
			require.NoError(t, err)
			require.NoError(t, store.Write(context.Background(), path, data))

			got, err := ReadValidations("oanda", "EURUSD", "h1")

			require.NoError(t, err)
			for _, month := range []time.Month{time.January, time.March} {
				_, ok = got.Month(2024, month)
				assert.False(t, ok, month.String())
			}
			_, ok = got.Month(2024, time.February)
			assert.True(t, ok)
		})
	}
}

func TestWithdrawPass_RemovesOnlyAPass(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	path := filepath.Join("oanda", "validation", "EURUSD", "EURUSD-h1.json")
	require.NoError(t, WithdrawPass(ctx, validationKey(time.January)))
	assert.NoFileExists(t, filepath.Join(store.Root(), path), "nothing to withdraw writes nothing")
	for month, result := range map[time.Month]ValidationResult{time.January: ValidationVerified, time.February: ValidationFailed,
		time.March: ValidationVerified} {
		require.NoError(t, WriteValidation(ctx, validationKey(month), Validation{Result: result}))
	}

	require.NoError(t, WithdrawPass(ctx, validationKey(time.January)))
	require.NoError(t, WithdrawPass(ctx, validationKey(time.February)))

	got, err := ReadValidations("oanda", "EURUSD", "h1")
	require.NoError(t, err)
	for month, kept := range map[time.Month]bool{time.January: false, time.February: true, time.March: true} {
		_, ok := got.Month(2024, month)
		assert.Equal(t, kept, ok, month.String())
	}
	require.NoError(t, store.Write(ctx, path, []byte("{")))
	require.NoError(t, WithdrawPass(ctx, validationKey(time.March)))
	data, err := store.Read(path)
	require.NoError(t, err)
	assert.Equal(t, "{", string(data), "an unusable record claims nothing and is left")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	assert.ErrorIs(t, WithdrawPass(cancelled, validationKey(time.March)), context.Canceled)
	assert.ErrorIs(t, WithdrawPass(ctx, MonthKey{Source: ".."}), ErrInvalidRequest)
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
	assert.NotEmpty(t, read.Checksum)
	read.Checksum = ""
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
