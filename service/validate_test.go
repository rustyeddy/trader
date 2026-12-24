package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	mdservice "github.com/rustyeddy/trader/marketdata/service"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replaceRaw replaces a raw EURUSD h1 month of 2024, and does not sweep.
func replaceRaw(t *testing.T, month time.Month, records ...oanda.Record) {
	t.Helper()
	key := oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: month}
	require.NoError(t, oanda.WritePartition(context.Background(), key, records, false))
}

func janKey(symbol string) mdservice.MonthKey {
	return mdservice.MonthKey{Source: SourceOANDA, Instrument: symbol, Interval: "h1", Year: 2024, Month: time.January}
}

// swept runs a sweep and returns what it reported, by "SYMBOL interval YYYY-MM".
func swept(t *testing.T, req SweepRequest) (map[string]MonthValidation, error) {
	t.Helper()
	got := map[string]MonthValidation{}
	err := SweepValidation(context.Background(), nil, req, func(r MonthValidation) {
		got[r.Instrument+" "+r.Interval+" "+time.Date(r.Year, r.Month, 1, 0, 0, 0, 0, time.UTC).Format("2006-01")] = r
	})
	return got, err
}

// checkedMonths lists what a sweep checked rather than skipped.
func checkedMonths(got map[string]MonthValidation) []string {
	var out []string
	for name, r := range got {
		if !r.Skipped {
			out = append(out, name)
		}
	}
	return out
}

func recordFor(t *testing.T, k mdservice.MonthKey) (mdservice.Validation, bool) {
	t.Helper()
	records, err := mdservice.ReadValidations(k.Source, k.Instrument, k.Interval)
	require.NoError(t, err)
	return records.Month(k.Year, k.Month)
}

// forget removes every record, as before the first sweep.
func forget(t *testing.T) {
	t.Helper()
	require.NoError(t, store.Remove(context.Background(), "oanda/validation"))
}

func monthPath(t *testing.T, stage, symbol string) string {
	t.Helper()
	return filepath.Join(store.Root(), "oanda", stage, symbol, "2024", "01", symbol+"-2024-01-h1.csv")
}

// rewrite changes a file's content and keeps its modification time, so that only
// its fingerprint tells.
func rewrite(t *testing.T, path string, change func([]byte) []byte) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, change(data), 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

// threeHours builds EURUSD h1 2024-01-09 00:00 to 02:00.
func threeHours(t *testing.T) {
	t.Helper()
	buildHours(t, "EURUSD", utc(2024, 1, 9, 0), 3)
}

func TestSweepValidation_ValidatesEveryMonthHeldAndRecordsIt(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	putRaw(t, "GBPUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true)) // raw only, not enrolled
	require.NoError(t, oanda.WritePartition(context.Background(),
		oanda.PartitionKey{Symbol: "USDJPY", Interval: oanda.RawD1, Year: 2024, Month: time.January},
		[]oanda.Record{rec(utc(2024, 1, 8, 22), true)}, true))
	require.NoError(t, BuildCanonical(context.Background(), nil,
		BuildRequest{Instruments: []string{"USDJPY"}, Interval: "d1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}, nil))
	require.NoError(t, os.RemoveAll(filepath.Join(store.Root(), "oanda", "raw", "USDJPY"))) // canonical only
	forget(t)
	before := time.Now().UTC().Add(-time.Second)

	got, err := swept(t, SweepRequest{})

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"EURUSD h1 2024-01", "GBPUSD h1 2024-01", "USDJPY d1 2024-01"}, checkedMonths(got))
	files, err := mdservice.ReadMonthFiles(janKey("EURUSD"))
	require.NoError(t, err)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationVerified, v.Result)
	assert.True(t, v.ValidatedAt.After(before))
	assert.Equal(t, files.RawFingerprint, v.RawFingerprint)
	assert.Equal(t, files.CanonicalFingerprint, v.CanonicalFingerprint)
	assert.Contains(t, v.RawFingerprint, "sha256:")
	raw, ok := recordFor(t, janKey("GBPUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationNoCanonical, raw.Result)
	assert.Empty(t, raw.CanonicalFingerprint)
	assert.Equal(t, VerifyNoRaw, got["USDJPY d1 2024-01"].State)

	again, err := swept(t, SweepRequest{})

	require.NoError(t, err)
	assert.Len(t, again, 3)
	assert.Empty(t, checkedMonths(again), "nothing changed")
	later, _ := recordFor(t, janKey("EURUSD"))
	assert.Equal(t, v, later)

	full, err := swept(t, SweepRequest{Full: true})

	require.NoError(t, err)
	assert.Len(t, checkedMonths(full), 3, "a full sweep validates every month")
	later, _ = recordFor(t, janKey("EURUSD"))
	assert.True(t, later.ValidatedAt.After(v.ValidatedAt))
}

func TestSweepValidation_ValidatesAgainWhatChanged(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(t *testing.T)
		want   mdservice.ValidationResult
	}{
		"raw became newer than canonical": {func(t *testing.T) {
			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(monthPath(t, "raw", "EURUSD"), later, later))
		}, mdservice.ValidationVerified},
		"raw changed, its time kept": {func(t *testing.T) {
			rewrite(t, monthPath(t, "raw", "EURUSD"), func(b []byte) []byte { return append(b, []byte("2024-01-09T03:00:00Z,1,1,1,1,1,1,1,1,1,true\n")...) })
		}, mdservice.ValidationFailed},
		"canonical damaged, its time kept": {func(t *testing.T) {
			rewrite(t, monthPath(t, "canonical", "EURUSD"), func([]byte) []byte { return []byte("damaged\n") })
		}, mdservice.ValidationFailed},
		"never validated": {forget, mdservice.ValidationVerified},
		"the record cannot be used": {func(t *testing.T) {
			require.NoError(t, store.Write(context.Background(), "oanda/validation/EURUSD/EURUSD-h1.json", []byte("{")))
		}, mdservice.ValidationVerified},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			tt.change(t)

			got, err := swept(t, SweepRequest{})

			if tt.want == mdservice.ValidationFailed {
				require.ErrorIs(t, err, ErrVerifyFailed)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, checkedMonths(got), 1)
			v, ok := recordFor(t, janKey("EURUSD"))
			require.True(t, ok)
			assert.Equal(t, tt.want, v.Result)

			again, err := swept(t, SweepRequest{})

			assert.Empty(t, checkedMonths(again))
			if tt.want == mdservice.ValidationFailed {
				assert.ErrorIs(t, err, ErrVerifyFailed, "a failure on record still fails the sweep")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSweepValidation_TheFiltersNarrowItAndBadRequestsAreRefused(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	buildHours(t, "GBPUSD", utc(2024, 2, 6, 0), 1)

	byInstrument, err := swept(t, SweepRequest{Instruments: []string{"GBPUSD"}, Full: true})
	require.NoError(t, err)
	byInterval, err := swept(t, SweepRequest{Interval: "d1", Full: true})
	require.NoError(t, err)
	byRange, err := swept(t, SweepRequest{From: utc(2024, 2, 15, 0), Full: true})
	require.NoError(t, err)
	before, err := swept(t, SweepRequest{To: utc(2024, 2, 1, 0), Full: true})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"GBPUSD h1 2024-02"}, checkedMonths(byInstrument))
	assert.Empty(t, byInterval)
	assert.ElementsMatch(t, []string{"GBPUSD h1 2024-02"}, checkedMonths(byRange))
	assert.ElementsMatch(t, []string{"EURUSD h1 2024-01"}, checkedMonths(before))
	for name, req := range map[string]SweepRequest{
		"interval":   {Interval: "m1"},
		"instrument": {Instruments: []string{"XAUUSD"}},
		"range":      {From: utc(2024, 2, 1, 0), To: utc(2024, 1, 1, 0)},
	} {
		_, err := swept(t, req)
		assert.Error(t, err, name)
	}
}

// An interrupted sweep leaves whole records for the months it finished and none
// for the rest, and the next one completes them.
func TestSweepValidation_AnInterruptedSweepLeavesNoPartialRecord(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 31, 23), 2) // January and February
	forget(t)

	for name, during := range map[string]bool{"between months": false, "during a check": true} {
		t.Run(name, func(t *testing.T) {
			forget(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if during {
				n := 0
				checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
					if n++; n == 2 {
						cancel()
					}
					return verifyMonth(ctx, log, symbol, interval, ms)
				}
				defer func() { checkMonth = verifyMonth }()
			}

			err := SweepValidation(ctx, nil, SweepRequest{}, func(MonthValidation) {
				if !during {
					cancel()
				}
			})

			require.ErrorIs(t, err, context.Canceled)
			_, january := recordFor(t, janKey("EURUSD"))
			feb := janKey("EURUSD")
			feb.Month = time.February
			_, february := recordFor(t, feb)
			assert.True(t, january)
			assert.False(t, february)
		})
	}

	got, err := swept(t, SweepRequest{})
	require.NoError(t, err)
	assert.Len(t, checkedMonths(got), 1)
}

// A result is recorded only for the files the check read.
func TestSweepValidation_FilesThatChangeDuringACheckAreCheckedAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		changes int // how many checks change the raw file
		record  bool
	}{"once": {1, true}, "every time": {validateAttempts, false}} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			forget(t)
			checks := 0
			checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
				res := verifyMonth(ctx, log, symbol, interval, ms)
				if checks++; checks <= tt.changes {
					replaceRaw(t, time.January, rec(utc(2024, 1, 9, 2+checks), true))
				}
				return res
			}
			defer func() { checkMonth = verifyMonth }()

			got, err := swept(t, SweepRequest{})

			require.ErrorIs(t, err, ErrVerifyFailed)
			v, ok := recordFor(t, janKey("EURUSD"))
			require.Equal(t, tt.record, ok)
			if ok { // the second check saw the changed raw, and says so
				files, err := mdservice.ReadMonthFiles(janKey("EURUSD"))
				require.NoError(t, err)
				assert.Equal(t, files.RawFingerprint, v.RawFingerprint)
				assert.Equal(t, mdservice.ValidationFailed, v.Result)
				return
			}
			assert.ErrorContains(t, got["EURUSD h1 2024-01"].Err, "changed while")
			assert.Equal(t, validateAttempts, checks)
		})
	}
}

func TestSweepValidation_ACanonicalFileThatCannotBeReadIsNotRecorded(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	forget(t)
	path := monthPath(t, "canonical", "EURUSD")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(store.Root(), path)) // held, and reading it fails

	got, err := swept(t, SweepRequest{})

	require.ErrorIs(t, err, ErrVerifyFailed)
	assert.Error(t, got["EURUSD h1 2024-01"].Err)
	_, ok := recordFor(t, janKey("EURUSD"))
	assert.False(t, ok)
}

// The sweep waits for the validation lock, which another process may hold.
func TestSweepValidation_WaitsForTheLockUntilCancelled(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	release, err := mdservice.LockValidation(context.Background(), SourceOANDA)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err = SweepValidation(ctx, nil, SweepRequest{Full: true}, nil)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// A sweep beside a build of the same months, run under the race detector: what is
// left on record is of the files that are there, and says they agree.
func TestSweepValidation_BesideABuildLeavesNoWrongRecord(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 31, 12), 24) // January and February
	ctx := context.Background()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			err := SweepValidation(ctx, nil, SweepRequest{Full: true}, nil)
			if err != nil {
				assert.ErrorIs(t, err, ErrVerifyFailed)
			}
		}
	}()

	for i := range 20 { // each round changes both raw months and builds them again
		for _, m := range []struct {
			month time.Month
			at    time.Time
		}{{time.January, utc(2024, 1, 30, i)}, {time.February, utc(2024, 2, 2, i)}} {
			replaceRaw(t, m.month, rec(m.at, true))
		}
		require.NoError(t, BuildCanonical(ctx, nil, janToMar("EURUSD"), nil))
	}
	close(stop)
	wg.Wait()

	for _, month := range []time.Month{time.January, time.February} {
		k := janKey("EURUSD")
		k.Month = month
		files, err := mdservice.ReadMonthFiles(k)
		require.NoError(t, err)
		v, ok := recordFor(t, k)
		require.True(t, ok)
		assert.Equal(t, files.CanonicalFingerprint, v.CanonicalFingerprint, "%s", month)
		assert.Equal(t, files.RawFingerprint, v.RawFingerprint, "%s", month)
		assert.Equal(t, mdservice.ValidationVerified, v.Result, "%s", month)
	}
}

func TestBuildCanonical_RecordsTheMonthsItWritesAndSurvivesNotBeingAbleTo(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationVerified, v.Result)

	storetest.Root(t)
	require.NoError(t, store.Write(context.Background(), "oanda/validation", []byte("in the way")))
	threeHours(t) // the build succeeds

	q := qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
	assert.Equal(t, marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}, q)
}

func TestRefresh_RecordsTheValidationOfTheMonthsItWrites(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")

	_, err := refreshEnrolled(context.Background(), nil, oandaOnly(&dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}),
		"test", "run-1", refreshNow, nil, nil)

	require.NoError(t, err)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationVerified, v.Result)
}

// Reads take the raw evidence from the record: they give the same state and time
// with the raw file gone, or unopenable, as with it there.
func TestReads_OpenNoRawFile(t *testing.T) {
	from, to := utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)
	for name, spoil := range map[string]func(t *testing.T, path string){
		"removed": func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) },
		"cannot be read": func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o750))
		},
		"changed, not yet swept": func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("garbage\n"), 0o600)) },
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			read := func() []marketdata.Qualification {
				bars, audit := qualifications(t, from, to)
				d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")
				require.True(t, d.Validation.OK)
				require.Equal(t, 1, d.Validation.RawVerified)
				return []marketdata.Qualification{bars.Coverage.Qualification, audit.Qualification, d.Qualification}
			}
			before := read()
			spoil(t, monthPath(t, "raw", "EURUSD"))

			after := read()

			assert.Equal(t, before, after)
			assert.Equal(t, marketdata.CoverageComplete, after[0].State)
			assert.False(t, after[0].ValidatedAt.IsZero())
			assert.Equal(t, after[0], after[1])
			assert.Equal(t, after[0], after[2])
		})
	}
}

// A month never validated, or published again since, is unknown to every read,
// and the manifest says why it is not OK.
func TestReads_AMonthNotValidatedAsItIsIsUnknown(t *testing.T) {
	from, to := utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)
	for name, change := range map[string]func(t *testing.T){
		"never validated": forget,
		"published again": func(t *testing.T) { // rebuilt without a record
			src, err := oanda.ReadSourcePartition(context.Background(), oanda.PartitionKey{Symbol: "EURUSD", Interval: oanda.RawH1, Year: 2024, Month: time.January})
			require.NoError(t, err)
			src.Fingerprint = "sha256:other"
			_, err = mdservice.Build(context.Background(), src, utc(2026, 1, 1, 0))
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			change(t)
			want := marketdata.Qualification{State: marketdata.CoverageUnknown, UnknownMonths: 1}

			bars, audit := qualifications(t, from, to)
			d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

			assert.Equal(t, want, bars.Coverage.Qualification)
			assert.Equal(t, want, audit.Qualification)
			assert.Equal(t, want, d.Qualification)
			assert.False(t, d.Validation.OK)
			assert.Equal(t, 1, d.Validation.RawUnvalidated)
			assert.Len(t, bars.Bars, 3)
			assert.True(t, bars.Coverage.Complete)
		})
	}
}

// Accepting a held series validates what has no record, so a series is not judged
// unsound only for not having been swept.
func TestValidates_RecordsWhatHasNoRecordFirst(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	forget(t)
	inv, err := mdservice.InventorySeries(context.Background(), SourceOANDA, "EURUSD", "h1", manifestNow)
	require.NoError(t, err)

	ok, why, err := validates(context.Background(), nil, inv, manifestNow)

	require.NoError(t, err)
	assert.True(t, ok, why)
}
