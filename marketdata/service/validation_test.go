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
	v := Validation{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at}
	for name, tt := range map[string]struct {
		files MonthFiles
		want  bool
	}{
		"as recorded":        {MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at}, true},
		"touched, not newer": {MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at.Add(time.Hour)}, true},
		"newer as recorded":  {MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at, RawNewer: true}, true},
		"become newer":       {MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c", RawModified: at.Add(time.Hour), RawNewer: true}, false},
		"other raw":          {MonthFiles{RawFingerprint: "x", CanonicalFingerprint: "c", RawModified: at}, false},
		"other canonical":    {MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "x", RawModified: at}, false},
		"canonical is gone":  {MonthFiles{RawFingerprint: "r", RawModified: at}, false},
		"raw cannot be read": {MonthFiles{RawFingerprint: UnreadableFingerprint, CanonicalFingerprint: "c", RawModified: at}, false},
	} {
		assert.Equal(t, tt.want, v.Covers(tt.files), name)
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
		CanonicalFingerprint: canonical.Fingerprint([]byte("canonical")), RawModified: late, RawNewer: true}, got)

	require.NoError(t, os.Remove(canon))
	require.NoError(t, os.Remove(raw))
	require.NoError(t, os.Mkdir(raw, 0o750))
	got, err = ReadMonthFiles(validationKey(time.January))
	require.NoError(t, err)
	assert.Equal(t, UnreadableFingerprint, got.RawFingerprint)
	assert.Empty(t, got.CanonicalFingerprint)
	assert.False(t, got.RawNewer)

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
	require.NoError(t, WriteValidation(ctx, validationKey(time.February), Validation{Result: ValidationVerified}))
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

		require.NoError(t, WriteValidation(ctx, validationKey(time.February), Validation{Result: ValidationVerified}))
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
