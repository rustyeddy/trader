package service

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		"canonical restored with an older time": {func(t *testing.T) {
			old := time.Now().Add(-1000 * time.Hour)
			require.NoError(t, os.Chtimes(monthPath(t, "canonical", "EURUSD"), old, old))
		}, mdservice.ValidationVerified},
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

const eurRecords = "oanda/validation/EURUSD/EURUSD-h1.json"

// obstruct puts a file where a series' records, or all of them, would go.
func obstruct(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, store.Remove(context.Background(), path))
	require.NoError(t, store.Write(context.Background(), path, []byte("in the way")))
}

func TestBuildCanonical_ReportsAMonthItCouldNotRecordAndCarriesOn(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationVerified, v.Result)

	storetest.Root(t)
	obstruct(t, "oanda/validation/EURUSD")
	putRaw(t, "EURUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true))
	putRaw(t, "GBPUSD", 2024, time.January, rec(utc(2024, 1, 9, 0), true))

	got, err := run(t, janToMar("EURUSD", "GBPUSD"))

	require.ErrorIs(t, err, ErrNotValidated)
	require.Len(t, got, 4)
	assert.ErrorIs(t, got[0].NotValidated, ErrNotValidated)
	assert.Equal(t, Built, got[0].Action, "the bars are published")
	assert.NoError(t, got[2].NotValidated)
	_, ok = recordFor(t, janKey("GBPUSD"))
	assert.True(t, ok, "the other series is recorded")
}

// A refresh that publishes and cannot record says so, keeps the bars, and goes on
// to the other series; a sweep records them without downloading anything.
func TestRefresh_ASeriesThatCannotBeRecordedFailsAndTheOthersProceed(t *testing.T) {
	storetest.Root(t)
	gbp := SeriesKey{Source: SourceOANDA, Instrument: "GBPUSD", Interval: "h1"}
	enroll(t, refreshEURUSD, "2024-01-02")
	enroll(t, gbp, "2024-01-02")
	obstruct(t, "oanda/validation/EURUSD")
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 36)}

	got, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-1", refreshNow, nil, nil)

	require.ErrorIs(t, err, ErrSeriesRefreshFailed)
	require.Len(t, got.Results, 2)
	eur, other := got.Results[0], got.Results[1]
	assert.Equal(t, RefreshFailed, eur.Record.Result)
	assert.Contains(t, eur.Record.Error, "validation was not recorded")
	assert.False(t, eur.Record.LastBar.IsZero(), "the bars are published")
	assert.Equal(t, RefreshOK, other.Record.Result)

	require.NoError(t, store.Remove(context.Background(), "oanda/validation/EURUSD"))
	asked := len(f.reqs)
	_, err = swept(t, SweepRequest{})

	require.NoError(t, err)
	assert.Len(t, f.reqs, asked)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	assert.Equal(t, mdservice.ValidationVerified, v.Result)
}

func TestSweepValidation_OneSeriesThatCannotBeRecordedDoesNotStopTheRest(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	buildHours(t, "GBPUSD", utc(2024, 1, 9, 0), 3)
	forget(t)
	obstruct(t, "oanda/validation/EURUSD")

	got, err := swept(t, SweepRequest{})

	require.ErrorIs(t, err, ErrVerifyFailed)
	eur := got["EURUSD h1 2024-01"]
	assert.Equal(t, VerifyBad, eur.State)
	assert.Error(t, eur.Err)
	assert.True(t, eur.ValidatedAt.IsZero())
	assert.Equal(t, VerifyOK, got["GBPUSD h1 2024-01"].State)
	_, ok := recordFor(t, janKey("GBPUSD"))
	assert.True(t, ok)
}

// A result that does not agree with what the record says was found is no
// evidence: reads are unknown and the sweep checks the month again.
func TestReads_ADamagedRecordIsNoEvidence(t *testing.T) {
	edit := func(old, with string) func(t *testing.T, entry map[string]any) {
		return func(t *testing.T, entry map[string]any) {
			require.Equal(t, old, entry["result"])
			entry["result"] = with
		}
	}
	for name, damage := range map[string]func(t *testing.T, entry map[string]any){
		"failed turned verified": edit("failed", "verified"),
		"an unknown result":      edit("failed", "fine"),
		"failed turned verified and its findings gone": func(t *testing.T, entry map[string]any) {
			entry["result"] = "verified"
			delete(entry, "findings")
			delete(entry, "omitted_findings")
			delete(entry, "error")
		},
		"no checksum": func(t *testing.T, entry map[string]any) { delete(entry, "checksum") },
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			replaceRaw(t, time.January, rec(utc(2024, 1, 9, 0), true))
			_, err := swept(t, SweepRequest{})
			require.ErrorIs(t, err, ErrVerifyFailed)
			data, err := store.Read(eurRecords)
			require.NoError(t, err)
			var file map[string]any
			require.NoError(t, json.Unmarshal(data, &file))
			damage(t, file["months"].(map[string]any)["2024-01"].(map[string]any))
			data, err = json.Marshal(file)
			require.NoError(t, err)
			require.NoError(t, store.Write(context.Background(), eurRecords, data))

			q := qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
			d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")
			got, err := swept(t, SweepRequest{})

			assert.Equal(t, marketdata.CoverageUnknown, q.State)
			assert.False(t, d.Validation.OK)
			assert.Len(t, checkedMonths(got), 1)
			assert.ErrorIs(t, err, ErrVerifyFailed)
		})
	}
}

// The result recorded and the fingerprints beside it are of the same bytes, also
// when a file is briefly something else while it is checked.
func TestSweepValidation_AFileThatIsBrieflyOtherDuringTheCheckIsCheckedAgain(t *testing.T) {
	for name, stage := range map[string]struct {
		dir     string
		briefly func(t *testing.T, path string)
	}{
		"canonical gone":      {"canonical", func(t *testing.T, path string) {}},
		"canonical malformed": {"canonical", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("junk\n"), 0o600)) }},
		"raw gone":            {"raw", func(t *testing.T, path string) {}},
		"raw malformed":       {"raw", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("junk\n"), 0o600)) }},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			forget(t)
			checks := 0
			checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
				if checks++; checks > 1 {
					return verifyMonth(ctx, log, symbol, interval, ms)
				}
				path := monthPath(t, stage.dir, "EURUSD")
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.NoError(t, os.Rename(path, path+".kept"))
				stage.briefly(t, path)
				res := verifyMonth(ctx, log, symbol, interval, ms)
				require.NoError(t, os.Rename(path+".kept", path))
				require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				return res
			}
			defer func() { checkMonth = verifyMonth }()

			_, err := swept(t, SweepRequest{})

			require.NoError(t, err)
			assert.Equal(t, 2, checks)
			v, ok := recordFor(t, janKey("EURUSD"))
			require.True(t, ok)
			assert.Equal(t, mdservice.ValidationVerified, v.Result)
		})
	}
}

// The manifest's validation counts and its coverage state come from one reading
// of the record, whatever is committed meanwhile.
func TestBuildManifest_ARowReadsTheRecordOnce(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	v, ok := recordFor(t, janKey("EURUSD"))
	require.True(t, ok)
	reads := 0
	readValidations = func(source, instrument, interval string) (mdservice.Validations, error) {
		got, err := mdservice.ReadValidations(source, instrument, interval)
		if reads++; reads == 1 {
			failed := v
			failed.Result, failed.Error = mdservice.ValidationFailed, "committed by a sweep"
			require.NoError(t, mdservice.WriteValidation(context.Background(), janKey("EURUSD"), failed))
		}
		return got, err
	}
	defer func() { readValidations = mdservice.ReadValidations }()

	d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")

	assert.Equal(t, 1, d.Validation.RawVerified)
	assert.True(t, d.Validation.OK)
	assert.Equal(t, marketdata.CoverageComplete, d.Qualification.State)
}

// A dry run writes nothing and takes no validation lock (ADR-102), and answers as
// the request would.
func TestRequest_ADryRunWritesNothingAndTakesNoValidationLock(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	forget(t)
	release, err := mdservice.LockValidation(context.Background(), SourceOANDA)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	before := files(t)
	sets := []DatasetRequest{{SeriesKey: refreshEURUSD, From: "2024-01-09"}}

	got, err := Request(ctx, nil, RequestConfig{DryRun: true, Refresh: RefreshConfig{Now: utc(2024, 1, 9, 3)}}, "c", sets, nil, nil)

	require.NoError(t, err)
	require.Len(t, got.Answers.Datasets, 1)
	assert.Equal(t, AnswerAvailable, got.Answers.Datasets[0].Answer, got.Answers.Datasets[0].Reason)
	assert.Equal(t, before, files(t))
}

// files is every file under the data root with its content.
func files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(store.Root(), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, rerr := os.ReadFile(path)
		out[path] = string(data)
		return rerr
	}))
	return out
}

// A sweep beside a staged refresh. The refresh publishes while the sweep is
// checking the month, then has to wait for the lock to record it.
func TestSweepValidation_ARefreshPublishingDuringACheckLeavesNoWrongRecord(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
	ctx := context.Background()
	f := &dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), 24)}
	_, err := refreshEnrolled(ctx, nil, oandaOnly(f), "test", "run-1", utc(2024, 1, 3, 0).Add(5*time.Minute), nil, nil)
	require.NoError(t, err)
	forget(t)
	f.series = dlHourly(utc(2024, 1, 2, 0), 36)

	refreshed := make(chan error, 1)
	checks := 0
	checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
		res := verifyMonth(ctx, log, symbol, interval, ms)
		if checks++; checks == 1 {
			old, err := store.Read("oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv")
			require.NoError(t, err)
			go func() {
				_, err := refreshEnrolled(context.Background(), nil, oandaOnly(f), "test", "run-2", refreshNow, nil, nil)
				refreshed <- err
			}()
			require.Eventually(t, func() bool {
				now, err := store.Read("oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv")
				return err == nil && string(now) != string(old)
			}, 10*time.Second, time.Millisecond, "the refresh publishes while the sweep holds the lock")
			// Published and not yet recorded: unknown, never a pass for the old file.
			q := qualificationOf(t, barsReq(utc(2024, 1, 2, 0), utc(2024, 1, 3, 12)))
			assert.Equal(t, marketdata.CoverageUnknown, q.State)
		}
		return res
	}
	defer func() { checkMonth = verifyMonth }()

	_, err = swept(t, SweepRequest{})
	require.NoError(t, err)
	require.NoError(t, <-refreshed)

	k := janKey("EURUSD")
	now, err := mdservice.ReadMonthFiles(k)
	require.NoError(t, err)
	v, ok := recordFor(t, k)
	require.True(t, ok)
	assert.True(t, v.Covers(now))
	assert.Equal(t, mdservice.ValidationVerified, v.Result)
}

// The same under the race detector, unsteered: sweeps run while refreshes extend
// the series.
func TestSweepValidation_BesideRefreshesLeavesNoWrongRecord(t *testing.T) {
	storetest.Root(t)
	enroll(t, refreshEURUSD, "2024-01-02")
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
			if err := SweepValidation(ctx, nil, SweepRequest{Full: true}, nil); err != nil {
				assert.ErrorIs(t, err, ErrVerifyFailed)
			}
		}
	}()
	for n := 12; n <= 36; n += 2 {
		_, err := refreshEnrolled(ctx, nil, oandaOnly(&dlFetcher{series: dlHourly(utc(2024, 1, 2, 0), n)}), "test", "run",
			utc(2024, 1, 2, 0).Add(time.Duration(n)*time.Hour+5*time.Minute), nil, nil)
		assert.NoError(t, err)
	}
	close(stop)
	wg.Wait()

	k := janKey("EURUSD")
	now, err := mdservice.ReadMonthFiles(k)
	require.NoError(t, err)
	v, ok := recordFor(t, k)
	require.True(t, ok)
	assert.True(t, v.Covers(now))
	assert.Equal(t, mdservice.ValidationVerified, v.Result)
}

// envSweepRoot makes the test binary a second sweeping process: it sweeps the
// months from envSweepFrom to envSweepTo under that root.
const (
	envSweepRoot = "TRADER_TEST_SWEEP_ROOT"
	envSweepFrom = "TRADER_TEST_SWEEP_FROM"
	envSweepTo   = "TRADER_TEST_SWEEP_TO"
)

func TestSweepHelperProcess(t *testing.T) {
	root := os.Getenv(envSweepRoot)
	if root == "" {
		t.Skip("run by TestSweepValidation_TwoProcessesLoseNoRecord")
	}
	require.NoError(t, store.SetRoot(root))
	from, err := time.Parse(time.RFC3339, os.Getenv(envSweepFrom))
	require.NoError(t, err)
	to, err := time.Parse(time.RFC3339, os.Getenv(envSweepTo))
	require.NoError(t, err)
	require.NoError(t, SweepValidation(context.Background(), nil, SweepRequest{From: from, To: to, Full: true}, nil))
}

// Two processes writing months of one series' record lose none of them.
func TestSweepValidation_TwoProcessesLoseNoRecord(t *testing.T) {
	root := storetest.Root(t)
	for m := time.January; m <= time.December; m++ {
		putRaw(t, "EURUSD", 2024, m, rec(utc(2024, m, 10, 0), true))
	}
	req := janToMar("EURUSD")
	req.To = utc(2025, 1, 1, 0)
	require.NoError(t, BuildCanonical(context.Background(), nil, req, nil))
	forget(t)
	release, err := mdservice.LockValidation(context.Background(), SourceOANDA)
	require.NoError(t, err)
	var cmds []*exec.Cmd
	var outs []*strings.Builder
	for _, half := range [][2]time.Time{{utc(2024, 1, 1, 0), utc(2024, 7, 1, 0)}, {utc(2024, 7, 1, 0), utc(2025, 1, 1, 0)}} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSweepHelperProcess$", "-test.v")
		cmd.Env = append(os.Environ(), envSweepRoot+"="+root,
			envSweepFrom+"="+half[0].Format(time.RFC3339), envSweepTo+"="+half[1].Format(time.RFC3339))
		out := &strings.Builder{}
		cmd.Stdout, cmd.Stderr = out, out
		require.NoError(t, cmd.Start())
		cmds, outs = append(cmds, cmd), append(outs, out)
	}
	require.NoError(t, release()) // both contend from here
	for i, cmd := range cmds {
		require.NoError(t, cmd.Wait(), outs[i].String())
		assert.Contains(t, outs[i].String(), "--- PASS: TestSweepHelperProcess")
	}

	for m := time.January; m <= time.December; m++ {
		k := janKey("EURUSD")
		k.Month = m
		v, ok := recordFor(t, k)
		require.True(t, ok, m.String())
		assert.Equal(t, mdservice.ValidationVerified, v.Result)
	}
}

func TestChecked(t *testing.T) {
	both := mdservice.MonthFiles{RawFingerprint: "r", CanonicalFingerprint: "c"}
	with := func(raw, canon string) mdservice.MonthFiles {
		return mdservice.MonthFiles{RawFingerprint: raw, CanonicalFingerprint: canon}
	}
	ok := PartitionVerification{State: VerifyOK, RawFingerprint: "r", Digest: "c"}
	for name, tt := range map[string]struct {
		res           PartitionVerification
		before, after mdservice.MonthFiles
		want          bool
	}{
		"the files read":                 {ok, both, both, true},
		"changed between":                {ok, with("r", "x"), both, false},
		"read other raw":                 {PartitionVerification{State: VerifyOK, RawFingerprint: "x", Digest: "c"}, both, both, false},
		"read other canonical":           {PartitionVerification{State: VerifyOK, RawFingerprint: "r", Digest: "x"}, both, both, false},
		"saw no canonical, one there":    {PartitionVerification{State: VerifyNoCanonical, RawFingerprint: "r"}, both, both, false},
		"no canonical":                   {PartitionVerification{State: VerifyNoCanonical, RawFingerprint: "r"}, with("r", ""), with("r", ""), true},
		"saw no raw, one there":          {PartitionVerification{State: VerifyNoRaw}, both, both, false},
		"no raw":                         {PartitionVerification{State: VerifyNoRaw}, with("", "c"), with("", "c"), true},
		"neither file":                   {PartitionVerification{State: VerifyNoRaw}, with("", ""), with("", ""), false},
		"raw that cannot be parsed":      {PartitionVerification{State: VerifyBad, RawUnreadable: true, RawFingerprint: "r"}, both, both, true},
		"raw that cannot be read":        {PartitionVerification{State: VerifyBad, RawUnreadable: true}, with(mdservice.UnreadableFingerprint, "c"), with(mdservice.UnreadableFingerprint, "c"), true},
		"raw could not be read, can now": {PartitionVerification{State: VerifyBad, RawUnreadable: true}, both, both, false},
	} {
		assert.Equal(t, tt.want, checked(tt.res, tt.before, tt.after), name)
	}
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
func TestValidates_ChecksRawItselfAndRecordsNothing(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	forget(t)
	inv, err := mdservice.InventorySeries(context.Background(), SourceOANDA, "EURUSD", "h1", manifestNow)
	require.NoError(t, err)

	ok, why, err := validates(context.Background(), nil, inv, manifestNow)

	require.NoError(t, err)
	assert.True(t, ok, why)
}

// unwritable makes EURUSD's record directory refuse new files while its record
// stays readable, and returns how to undo it.
func unwritable(t *testing.T) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes regardless of permissions")
	}
	dir := filepath.Join(store.Root(), "oanda", "validation", "EURUSD")
	require.NoError(t, os.Chmod(dir, 0o500))
	restore := func() { require.NoError(t, os.Chmod(dir, 0o700)) }
	t.Cleanup(restore)
	return restore
}

// duringCheck runs do after each check of a month, before its result is saved.
func duringCheck(t *testing.T, do func()) {
	t.Helper()
	checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
		res := verifyMonth(ctx, log, symbol, interval, ms)
		do()
		return res
	}
	t.Cleanup(func() { checkMonth = verifyMonth })
}

// mismatched is a recorded pass whose raw has since changed under it.
func mismatched(t *testing.T) {
	t.Helper()
	threeHours(t)
	replaceRaw(t, time.January, rec(utc(2024, 1, 9, 0), true))
}

func requireNoPass(t *testing.T) {
	t.Helper()
	q := qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
	d := datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")
	assert.Equal(t, marketdata.CoverageUnknown, q.State)
	assert.True(t, q.ValidatedAt.IsZero())
	assert.Equal(t, marketdata.CoverageUnknown, d.Qualification.State)
	assert.False(t, d.Validation.OK)
}

func TestSweepValidation_AMismatchItCannotSaveLeavesNoPass(t *testing.T) {
	storetest.Root(t)
	mismatched(t)
	var restore func()
	duringCheck(t, func() { restore = unwritable(t) })

	got, err := swept(t, SweepRequest{})

	require.ErrorIs(t, err, ErrVerifyFailed)
	assert.Error(t, got["EURUSD h1 2024-01"].Err)
	assert.False(t, got["EURUSD h1 2024-01"].NotChecked, "it was checked; only saving failed")
	restore()
	requireNoPass(t)

	checkMonth = verifyMonth
	next, err := swept(t, SweepRequest{})

	require.ErrorIs(t, err, ErrVerifyFailed)
	assert.False(t, next["EURUSD h1 2024-01"].Skipped)
	q := qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
	assert.Equal(t, marketdata.CoverageInvalid, q.State)
}

// If the pass cannot even be withdrawn, the month is not checked: there is no
// known mismatch behind the pass that stays.
func TestSweepValidation_APassItCannotWithdrawIsNotCheckedOn(t *testing.T) {
	storetest.Root(t)
	mismatched(t)
	restore := unwritable(t)
	checks := 0
	duringCheck(t, func() { checks++ })

	got, err := swept(t, SweepRequest{})

	require.ErrorIs(t, err, ErrVerifyFailed)
	assert.Zero(t, checks)
	month := got["EURUSD h1 2024-01"]
	assert.Equal(t, VerifyBad, month.State)
	assert.True(t, month.NotChecked)
	assert.ErrorContains(t, month.Err, "cannot be withdrawn")
	assert.Empty(t, month.Findings)
	restore()
}

// The month reads unknown while it is being checked, and only it: months not yet
// reached keep their record. Cancellation then leaves it unknown.
func TestSweepValidation_OnlyTheMonthBeingCheckedIsUnknown(t *testing.T) {
	storetest.Root(t)
	buildHours(t, "EURUSD", utc(2024, 1, 31, 23), 2) // January and February
	feb := janKey("EURUSD")
	feb.Month = time.February
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	duringCheck(t, func() {
		_, january := recordFor(t, janKey("EURUSD"))
		_, february := recordFor(t, feb)
		assert.False(t, january, "withdrawn before it is checked")
		assert.True(t, february, "not yet reached")
		cancel()
	})

	err := SweepValidation(ctx, nil, SweepRequest{Full: true}, nil)

	require.ErrorIs(t, err, context.Canceled)
	_, january := recordFor(t, janKey("EURUSD"))
	_, february := recordFor(t, feb)
	assert.False(t, january)
	assert.True(t, february)
}

// A failure stays on record while its month is checked again: unknown would be
// the better claim.
func TestSweepValidation_AFailureStaysOnRecordWhileCheckedAgain(t *testing.T) {
	storetest.Root(t)
	mismatched(t)
	_, err := swept(t, SweepRequest{})
	require.ErrorIs(t, err, ErrVerifyFailed)
	duringCheck(t, func() {
		v, ok := recordFor(t, janKey("EURUSD"))
		assert.True(t, ok)
		assert.Equal(t, mdservice.ValidationFailed, v.Result)
	})

	_, err = swept(t, SweepRequest{Full: true})

	require.ErrorIs(t, err, ErrVerifyFailed)
}

// A build that rechecks a month whose canonical file is unchanged, and cannot
// save, leaves no pass for it either.
func TestBuildCanonical_AResultItCannotSaveLeavesNoPass(t *testing.T) {
	storetest.Root(t)
	threeHours(t)
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(monthPath(t, "raw", "EURUSD"), later, later))
	var restore func()
	duringCheck(t, func() { restore = unwritable(t) })

	_, err := run(t, janToMar("EURUSD"))

	require.ErrorIs(t, err, ErrNotValidated)
	restore()
	requireNoPass(t)
}

// A published month whose validation fails is not an error of the build (owner
// decision): the record says failed and reads say invalid.
func TestBuildCanonical_AFailedValidationStillSucceeds(t *testing.T) {
	storetest.Root(t)
	checkMonth = func(ctx context.Context, log *slog.Logger, symbol string, interval oanda.RawInterval, ms time.Time) PartitionVerification {
		res := verifyMonth(ctx, log, symbol, interval, ms)
		if res.State == VerifyOK {
			res.State, res.Findings = VerifyBad, []Finding{{Kind: "mismatch", Detail: "injected"}}
		}
		return res
	}
	defer func() { checkMonth = verifyMonth }()

	threeHours(t)

	q := qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
	assert.Equal(t, marketdata.CoverageInvalid, q.State)
}
