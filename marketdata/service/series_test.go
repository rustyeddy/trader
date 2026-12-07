package service

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
)

func day(m time.Month, d int) time.Time { return utc(2024, m, d, 0) }

func tradeRow(n int, date time.Time) marketdata.SourceRow {
	return marketdata.SourceRow{Row: n, Complete: true, Bar: marketdata.Bar{Instrument: "SPY", Time: date, Volume: 1000,
		Trade: marketdata.OHLC{Open: px("500.1234"), High: px("501"), Low: px("499"), Close: px("500.5")}}}
}

// snapshotOf groups rows into monthly partitions as a provider would; name makes
// the input bytes, and so the snapshot, distinct.
func snapshotOf(name string, rows ...marketdata.SourceRow) Snapshot {
	s := Snapshot{Data: []byte(name), AsOf: "2026-09-10", File: name}
	index := map[time.Month]int{}
	for m := time.January; m <= time.December; m++ {
		for _, r := range rows {
			if r.Bar.Time.Month() != m {
				continue
			}
			i, ok := index[m]
			if !ok {
				i = len(s.Partitions)
				index[m] = i
				s.Partitions = append(s.Partitions, marketdata.SourcePartition{Source: "stooq", Instrument: "SPY", Interval: "d1",
					Year: 2024, Month: m, Fingerprint: name + strconv.Itoa(int(m))})
			}
			s.Partitions[i].Rows = append(s.Partitions[i].Rows, r)
		}
	}
	return s
}

// days is a snapshot with one good row per date, numbered in the order given.
func days(name string, dates ...time.Time) Snapshot {
	var rows []marketdata.SourceRow
	for i, d := range dates {
		rows = append(rows, tradeRow(i+1, d))
	}
	return snapshotOf(name, rows...)
}

func spyFile(t *testing.T, m time.Month) canonical.File {
	t.Helper()
	f, err := canonical.Read(context.Background(), canonical.Key{Source: "stooq", Symbol: "SPY", Interval: canonical.D1, Year: 2024, Month: m})
	require.NoError(t, err)
	return f
}

func TestBuildSeries_WritesSessionTimesProvenanceAndTheArchive(t *testing.T) {
	storetest.Root(t)
	s := days("one", day(time.March, 8), day(time.March, 11), day(time.November, 29))
	s.Member, s.ArchiveSHA256 = "m", "sha256:zip"

	got, err := BuildSeries(context.Background(), s, builtAt)

	require.NoError(t, err)
	assert.Equal(t, canonical.Fingerprint([]byte("one")), got.Fingerprint)
	assert.Equal(t, "2026-09-10", got.AsOf)
	require.Len(t, got.Months, 2)
	assert.Equal(t, Result{Source: "stooq", Instrument: "SPY", Interval: "d1", Year: 2024, Month: time.March,
		Path: "stooq/canonical/SPY/2024/03/SPY-2024-03-d1.csv", Action: Built, Good: 2}, got.Months[0])
	raw, err := store.Read(got.SnapshotPath)
	require.NoError(t, err)
	assert.Equal(t, "one", string(raw))

	march := spyFile(t, time.March)
	assert.Equal(t, canonical.Meta{RawFingerprint: "one3", BuilderVersion: TradeBuilderVersion, ValidatorVersion: TradeValidatorVersion,
		AvailabilityPolicy: "us-equity-close-v2", BuiltAt: builtAt, Trade: &canonical.TradeMeta{
			PriceBasis: "trade", Currency: "USD", VolumeUnit: "shares", Adjustment: "total-return", AdjustmentEvidence: "observed",
			SnapshotFingerprint: got.Fingerprint, SnapshotAsOf: "2026-09-10", Calendar: "us-equity-calendar-v3",
		}}, march.Meta)
	assert.Equal(t, utc(2024, 3, 8, 14).Add(30*time.Minute), march.Bars[0].Time, "09:30 New York, standard time")
	assert.Equal(t, utc(2024, 3, 8, 21), march.Bars[0].AvailableAt)
	assert.Equal(t, utc(2024, 3, 11, 20), march.Bars[1].AvailableAt, "daylight time")
	assert.Equal(t, utc(2024, 11, 29, 18), spyFile(t, time.November).Bars[0].AvailableAt, "early close")
	assert.Equal(t, s.Partitions[0].Rows[0].Bar.Trade, march.Bars[0].Trade)
	assert.True(t, march.Bars[0].Mid.IsZero() && march.Bars[0].Bid.IsZero() && march.Bars[0].Ask.IsZero())
}

func TestBuildSeries_ClassifiesEveryRejectionOverTheWholeHistory(t *testing.T) {
	storetest.Root(t)
	rows := []marketdata.SourceRow{
		tradeRow(1, day(time.March, 4)),
		tradeRow(2, day(time.March, 29)), // Good Friday
		tradeRow(3, day(time.March, 30)), // Saturday
		tradeRow(4, day(time.April, 2)),
		tradeRow(5, day(time.March, 5)), // earlier than the row before, in another month
		tradeRow(6, day(time.April, 2)), // later than row 5, and a repeat
		tradeRow(7, day(time.April, 3)),
		tradeRow(8, day(time.April, 4)),
		tradeRow(9, day(time.April, 5)),
		tradeRow(10, day(time.April, 8)),
	}
	rows[6].Unrepresentable, rows[6].Bar.Trade, rows[6].Bar.Volume = true, marketdata.OHLC{}, 0
	rows[7].Bar.Trade.High = px("1") // impossible shape
	rows[8].Complete = false
	rows[9].Bar.Bid = rows[9].Bar.Trade // a quote has no place in a trade file

	got, err := BuildSeries(context.Background(), snapshotOf("bad", rows...), builtAt)

	require.NoError(t, err)
	reasons := map[int]canonical.Reason{}
	good := 0
	for _, m := range []time.Month{time.March, time.April} {
		f := spyFile(t, m)
		good += len(f.Bars)
		for _, b := range f.Bad {
			reasons[b.RawRow] = b.Reason
		}
	}
	assert.Equal(t, map[int]canonical.Reason{2: "non-session", 3: "non-session", 5: "out-of-order", 6: "duplicate",
		7: "invalid", 8: "invalid", 9: "incomplete", 10: "invalid"}, reasons)
	assert.Equal(t, 2, good)
	assert.Equal(t, len(rows), good+len(reasons), "no row is lost silently")
	assert.Equal(t, 3, got.Months[0].Bad)
}

func TestBuildSeries_ARerunIsUnchangedAndKeepsTheRecordedDate(t *testing.T) {
	storetest.Root(t)
	s := days("one", day(time.March, 4))
	_, err := BuildSeries(context.Background(), s, builtAt)
	require.NoError(t, err)

	for _, asOf := range []string{"", "2027-01-01"} {
		s.AsOf = asOf
		got, err := BuildSeries(context.Background(), s, builtAt.Add(time.Hour))

		require.NoError(t, err)
		assert.Equal(t, Unchanged, got.Months[0].Action)
		assert.Equal(t, "2026-09-10", got.AsOf)
	}
}

func TestBuildSeries_ANewSnapshotReplacesEveryMonth(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 4)), builtAt)
	require.NoError(t, err)

	got, err := BuildSeries(ctx, days("two", day(time.March, 4), day(time.April, 1)), builtAt)

	require.NoError(t, err)
	assert.Equal(t, []Action{Replaced, Built}, []Action{got.Months[0].Action, got.Months[1].Action})
	assert.Equal(t, got.Fingerprint, spyFile(t, time.March).Meta.Trade.SnapshotFingerprint)
	old, err := store.List("stooq/snapshots/SPY")
	require.NoError(t, err)
	assert.Len(t, old, 4, "both snapshots stay archived")
}

func TestBuildSeries_RefusesASnapshotThatWouldLeaveAnOldMonthBehind(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.April, 1)), builtAt)
	require.NoError(t, err)
	before, err := store.List("stooq")
	require.NoError(t, err)

	_, err = BuildSeries(ctx, days("two", day(time.April, 1)), builtAt)

	assert.ErrorIs(t, err, ErrSnapshotConflict)
	assert.ErrorContains(t, err, "2024-03")
	after, lerr := store.List("stooq")
	require.NoError(t, lerr)
	assert.Equal(t, before, after, "nothing is written")
	assert.Equal(t, canonical.Fingerprint([]byte("one")), spyFile(t, time.April).Meta.Trade.SnapshotFingerprint)
}

func TestBuildSeries_RefusalsWriteNothing(t *testing.T) {
	good := func() Snapshot { return days("one", day(time.March, 4), day(time.April, 1)) }
	for name, tc := range map[string]struct {
		mutate func(*Snapshot)
		want   error
	}{
		"no bytes":               {func(s *Snapshot) { s.Data = nil }, ErrInvalidRequest},
		"no partitions":          {func(s *Snapshot) { s.Partitions = nil }, ErrInvalidRequest},
		"another symbol":         {func(s *Snapshot) { s.Partitions[0].Instrument = "IWM" }, ErrUnsupportedSeries},
		"another source":         {func(s *Snapshot) { s.Partitions[0].Source = "alpaca" }, ErrUnsupportedSeries},
		"mixed series":           {func(s *Snapshot) { s.Partitions[1].Interval = "h1" }, marketdata.ErrInvalidSource},
		"months unordered":       {func(s *Snapshot) { s.Partitions[0], s.Partitions[1] = s.Partitions[1], s.Partitions[0] }, marketdata.ErrInvalidSource},
		"no fingerprint":         {func(s *Snapshot) { s.Partitions[0].Fingerprint = "" }, marketdata.ErrInvalidSource},
		"row used twice":         {func(s *Snapshot) { s.Partitions[1].Rows[0].Row = 1 }, marketdata.ErrInvalidSource},
		"row of another month":   {func(s *Snapshot) { s.Partitions[0].Rows[0].Bar.Time = day(time.May, 1) }, marketdata.ErrInvalidSource},
		"row with a time of day": {func(s *Snapshot) { s.Partitions[0].Rows[0].Bar.Time = utc(2024, 3, 4, 9) }, marketdata.ErrInvalidSource},
		"outside the calendar": {func(s *Snapshot) {
			s.Partitions = s.Partitions[:1]
			s.Partitions[0].Year, s.Partitions[0].Rows[0].Bar.Time = 2029, utc(2029, 3, 5, 0)
		}, canonical.ErrOutsideCalendar},
		"no date":              {func(s *Snapshot) { s.AsOf = "" }, ErrSnapshotDate},
		"malformed date":       {func(s *Snapshot) { s.AsOf = "yesterday" }, ErrSnapshotDate},
		"date before the data": {func(s *Snapshot) { s.AsOf = "2024-03-31" }, ErrSnapshotDate},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			s := good()
			tc.mutate(&s)

			_, err := BuildSeries(context.Background(), s, builtAt)

			assert.ErrorIs(t, err, tc.want)
			files, lerr := store.List("")
			require.NoError(t, lerr)
			assert.Empty(t, files)
		})
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := BuildSeries(cancelled, good(), builtAt)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestBuildSeries_CountsTheBarsThatChangedWereAddedOrRemoved(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	first, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.March, 5), day(time.March, 6)), builtAt)
	require.NoError(t, err)
	assert.Empty(t, first.Previous, "nothing was on disk")
	assert.Equal(t, Changes{Added: 3}, first.Changes)

	next := days("two", day(time.March, 4), day(time.March, 5), day(time.April, 1))
	next.Partitions[0].Rows[0].Bar.Trade.Close = px("500") // re-adjusted
	next.Partitions[0].Rows[1].Bar.Volume = 7
	got, err := BuildSeries(ctx, next, builtAt)

	require.NoError(t, err)
	assert.Equal(t, first.Fingerprint, got.Previous)
	assert.Equal(t, Changes{Changed: 2, Added: 1, Removed: 1, NewGaps: 17}, got.Changes, "March 6 to 29 are missing")
	assert.Equal(t, utc(2024, 4, 1, 13).Add(30*time.Minute), got.LastBar)

	again, err := BuildSeries(ctx, next, builtAt)
	require.NoError(t, err)
	assert.Equal(t, got.Fingerprint, again.Previous)
	assert.Equal(t, Changes{KeptGaps: 17}, again.Changes, "the same snapshot changes nothing")
}

func TestBuildSeries_AMonthOnDiskThatCannotBeReadIsCountedNotCompared(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.April, 1)), builtAt)
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, "stooq/canonical/SPY/2024/03/SPY-2024-03-d1.csv", []byte("not canonical\n")))

	got, err := BuildSeries(ctx, days("two", day(time.March, 4), day(time.April, 1)), builtAt)

	require.NoError(t, err)
	assert.Equal(t, Changes{Added: 1, Unreadable: 1, NewGaps: 18}, got.Changes)
	assert.Equal(t, Replaced, got.Months[0].Action, "the unreadable file is replaced")
}

func TestBuildSeries_RecordsWhereAndWhenADownloadWasRetrieved(t *testing.T) {
	storetest.Root(t)
	s := days("one", day(time.March, 4))
	s.URL, s.RetrievedAt = "https://stooq.example/q/d/l/?s=spy.us&i=d", time.Date(2026, 9, 10, 21, 5, 0, 0, time.FixedZone("x", 3600))

	got, err := BuildSeries(context.Background(), s, builtAt)

	require.NoError(t, err)
	rec, err := store.Read(strings.TrimSuffix(got.SnapshotPath, ".raw") + ".json")
	require.NoError(t, err)
	var record canonical.SnapshotRecord
	require.NoError(t, json.Unmarshal(rec, &record))
	assert.Equal(t, s.URL, record.URL)
	assert.Equal(t, "2026-09-10T20:05:00Z", record.RetrievedAt, "in UTC")
}

func TestBuildSeries_StrictArchivesButDoesNotPublishABadSnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		next func() Snapshot
		want string
	}{
		"bad records": {func() Snapshot {
			return days("two", day(time.March, 4), day(time.March, 5), day(time.March, 9)) // a Saturday
		}, "1 bad records"},
		"bars removed": {func() Snapshot { return days("two", day(time.March, 4)) }, "lacks 1 bars"},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			ctx := context.Background()
			first, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.March, 5)), builtAt)
			require.NoError(t, err)
			before, err := store.Read(first.Months[0].Path)
			require.NoError(t, err)
			next := tc.next()
			next.Strict = true

			got, err := BuildSeries(ctx, next, builtAt)

			require.ErrorIs(t, err, ErrNotPublished)
			assert.ErrorContains(t, err, tc.want)
			assert.Empty(t, got.Months)
			assert.Equal(t, first.Fingerprint, got.Previous)
			after, err := store.Read(first.Months[0].Path)
			require.NoError(t, err)
			assert.Equal(t, before, after, "the last good series stays in place")
			raw, err := store.Read(got.SnapshotPath)
			require.NoError(t, err)
			assert.Equal(t, "two", string(raw), "the download is kept as received")
		})
	}
}

func TestBuildSeries_StrictPublishesAGoodSnapshot(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 4)), builtAt)
	require.NoError(t, err)
	next := days("two", day(time.March, 4), day(time.March, 5))
	next.Strict = true

	got, err := BuildSeries(ctx, next, builtAt)

	require.NoError(t, err)
	assert.Equal(t, Replaced, got.Months[0].Action)
	assert.Equal(t, got.Fingerprint, spyFile(t, time.March).Meta.Trade.SnapshotFingerprint)
}

// loadSPY reads the SPY series from March 2024 through the month last through
// the normal, strict reader.
func loadSPY(t *testing.T, last time.Month) (LoadResult, error) {
	t.Helper()
	return Load(context.Background(), LoadRequest{Source: "stooq", Instrument: "SPY", Interval: "d1",
		From: utc(2024, time.March, 1, 0), To: utc(2024, last+1, 1, 0)})
}

// readOnly makes the root-relative directory dir unwritable for the test, so a
// write into it fails; the files in it stay readable.
func readOnly(t *testing.T, root, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	abs := filepath.Join(root, dir)
	require.NoError(t, os.MkdirAll(abs, 0o755))
	require.NoError(t, os.Chmod(abs, 0o555))
	t.Cleanup(func() { _ = os.Chmod(abs, 0o755) })
}

func TestBuildSeries_AFailedMonthPutsBackTheMonthsAlreadyPublished(t *testing.T) {
	// March 29 2024 is Good Friday, so March 28 and April 1 are consecutive
	// sessions and the series on disk has no gap: the strict reader accepts it.
	for name, tc := range map[string]struct {
		old, next []time.Time
		failDir   string
	}{
		"the second month fails": {
			old:     []time.Time{day(time.March, 28), day(time.April, 1)},
			next:    []time.Time{day(time.March, 27), day(time.March, 28), day(time.April, 1), day(time.April, 2)},
			failDir: "stooq/canonical/SPY/2024/04",
		},
		"a month new to the disk is removed": {
			old:     []time.Time{day(time.March, 28)},
			next:    []time.Time{day(time.March, 28), day(time.April, 1), day(time.May, 1)},
			failDir: "stooq/canonical/SPY/2024/05",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			ctx := context.Background()
			first, err := BuildSeries(ctx, days("one", tc.old...), builtAt)
			require.NoError(t, err)
			last := tc.old[len(tc.old)-1].Month()
			before, err := loadSPY(t, last)
			require.NoError(t, err)
			march, err := store.Read(first.Months[0].Path)
			require.NoError(t, err)
			readOnly(t, root, tc.failDir)

			got, err := BuildSeries(ctx, days("two", tc.next...), builtAt)

			require.Error(t, err)
			assert.Empty(t, got.Months, "nothing is left published")
			after, err := loadSPY(t, last)
			require.NoError(t, err, "the previous series is still readable")
			assert.Equal(t, first.Fingerprint, after.Data.SnapshotFingerprint)
			assert.Equal(t, before.Series.Bars, after.Series.Bars)
			back, err := store.Read(first.Months[0].Path)
			require.NoError(t, err)
			assert.Equal(t, march, back, "March is put back byte for byte")
			_, err = store.Read("stooq/canonical/SPY/2024/04/SPY-2024-04-d1.csv")
			if len(first.Months) == 1 {
				assert.ErrorIs(t, err, fs.ErrNotExist, "a month that had no file has none again")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestBuildSeries_AFailedPublicationLeavesNoMonthOfTheNewSnapshot(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, days("one", day(time.March, 28), day(time.April, 1)), builtAt)
	require.NoError(t, err)
	readOnly(t, root, "stooq/canonical/SPY/2024/04")
	next := days("two", day(time.March, 28), day(time.April, 1))
	next.Strict = true

	got, err := BuildSeries(ctx, next, builtAt)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotPublished, "it was a publication that failed")
	assert.ErrorContains(t, err, "2024-04")
	assert.Empty(t, got.Months)
	assert.NotEqual(t, got.Fingerprint, spyFile(t, time.March).Meta.Trade.SnapshotFingerprint)
}

func TestBuildSeries_StrictRefusesASnapshotThatIntroducesAGap(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// The history ends on Tuesday March 5; the download keeps it and adds
	// Thursday the 7th but not Wednesday the 6th.
	first, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.March, 5)), builtAt)
	require.NoError(t, err)
	next := days("two", day(time.March, 4), day(time.March, 5), day(time.March, 7))
	next.Strict = true

	got, err := BuildSeries(ctx, next, builtAt)

	require.ErrorIs(t, err, ErrNotPublished)
	assert.ErrorContains(t, err, "1 sessions missing")
	assert.Equal(t, Changes{Added: 1, NewGaps: 1}, got.Changes)
	assert.Empty(t, got.Months)
	after, err := loadSPY(t, time.March)
	require.NoError(t, err, "the strict reader still reads the last good series")
	assert.Equal(t, first.Fingerprint, after.Data.SnapshotFingerprint)
}

func TestBuildSeries_StrictKeepsAGapTheSeriesOnDiskAlreadyHas(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// The series on disk lacks Tuesday March 5 to Thursday March 7, as SPY's
	// history lacks 2011-02-17; the download fills the 6th only and adds the 11th.
	_, err := BuildSeries(ctx, days("one", day(time.March, 4), day(time.March, 8)), builtAt)
	require.NoError(t, err)
	next := days("two", day(time.March, 4), day(time.March, 6), day(time.March, 8), day(time.March, 11))
	next.Strict = true

	got, err := BuildSeries(ctx, next, builtAt)

	require.NoError(t, err)
	assert.Equal(t, Changes{Added: 2, KeptGaps: 2}, got.Changes)
	_, err = loadSPY(t, time.March)
	var incomplete *IncompleteError
	require.ErrorAs(t, err, &incomplete, "a kept gap is still a gap, not a known hole")
	require.Len(t, incomplete.Gaps, 2)
	for _, g := range incomplete.Gaps {
		assert.Equal(t, Unexplained, g.Kind)
	}
}

func TestBuildSeries_StrictRefusesWhenAMonthOnDiskCannotBeRead(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	// Good Friday (March 29) makes March 28 and April 1 consecutive sessions, so
	// the snapshot below introduces no gap: only the unreadable month stops it.
	first, err := BuildSeries(ctx, days("one", day(time.March, 26), day(time.March, 27), day(time.March, 28), day(time.April, 1)), builtAt)
	require.NoError(t, err)
	corrupt := []byte("not canonical\n")
	require.NoError(t, store.Write(ctx, first.Months[0].Path, corrupt))
	next := days("two", day(time.March, 28), day(time.April, 1)) // fewer sessions
	next.Strict = true

	got, err := BuildSeries(ctx, next, builtAt)

	require.ErrorIs(t, err, ErrNotPublished)
	assert.ErrorContains(t, err, "1 months on disk could not be read")
	assert.Equal(t, Changes{Added: 1, Unreadable: 1}, got.Changes, "the lost March sessions cannot be counted")
	assert.Empty(t, got.Months)
	after, err := store.Read(first.Months[0].Path)
	require.NoError(t, err)
	assert.Equal(t, corrupt, after, "the month is left for the operator, not overwritten")
}

func TestSupportedInstruments(t *testing.T) {
	assert.Equal(t, []string{"QQQ", "SPY"}, SupportedInstruments("stooq", "d1"))
	assert.Empty(t, SupportedInstruments("stooq", "h1"))
	assert.Empty(t, SupportedInstruments("oanda", "d1"))
}

func TestChanges_String(t *testing.T) {
	assert.Equal(t, "bars changed 1, added 2, removed 0", Changes{Changed: 1, Added: 2}.String())
	assert.Equal(t, "bars changed 0, added 0, removed 3, months not compared (unreadable) 1, new missing sessions 2, missing sessions kept 1",
		Changes{Removed: 3, Unreadable: 1, NewGaps: 2, KeptGaps: 1}.String())
}

// alpacaSnapshot is days as an alpaca SIP snapshot, strict.
func alpacaSnapshot(name string, dates ...time.Time) Snapshot {
	s := days(name, dates...)
	for i := range s.Partitions {
		s.Partitions[i].Source = "alpaca"
	}
	s.Feed, s.Strict, s.AsOf = "sip", true, "2026-12-06"
	return s
}

func alpacaKey(m time.Month) canonical.Key {
	return canonical.Key{Source: "alpaca", Symbol: "SPY", Interval: canonical.D1, Year: 2024, Month: m}
}

func loadAlpaca(t *testing.T, from, to time.Time) LoadResult {
	t.Helper()
	got, err := Load(context.Background(), LoadRequest{Source: "alpaca", Instrument: "SPY", Interval: "d1", From: from, To: to})
	require.NoError(t, err)
	return got
}

// TestBuildSeries_AlpacaBarsAreFinalAt20NewYorkAndRecordTheFeed builds an early
// close and a normal day: the bars open at 09:30 like Stooq's, are available at
// 20:00 New York, when the daily volume stops counting extended-hours trades, and
// the files record the feed and the documented adjustment.
func TestBuildSeries_AlpacaBarsAreFinalAt20NewYorkAndRecordTheFeed(t *testing.T) {
	storetest.Root(t)

	got, err := BuildSeries(context.Background(), alpacaSnapshot("a", day(time.November, 27), day(time.November, 29)), builtAt)

	require.NoError(t, err)
	assert.Equal(t, []Result{{Source: "alpaca", Instrument: "SPY", Interval: "d1", Year: 2024, Month: time.November,
		Path: "alpaca/canonical/SPY/2024/11/SPY-2024-11-d1.csv", Action: Built, Good: 2}}, got.Months)
	f, err := canonical.Read(context.Background(), alpacaKey(time.November))
	require.NoError(t, err)
	assert.Equal(t, canonical.PolicyUSEquityExtendedV1, f.Meta.AvailabilityPolicy)
	assert.Equal(t, "sip", f.Meta.Trade.Feed)
	assert.Equal(t, canonical.AdjustmentTotalReturn, f.Meta.Trade.Adjustment)
	assert.Equal(t, canonical.EvidenceDocumented, f.Meta.Trade.AdjustmentEvidence)
	assert.Equal(t, utc(2024, 11, 27, 14).Add(30*time.Minute), f.Bars[0].Time)
	assert.Equal(t, utc(2024, 11, 28, 1), f.Bars[0].AvailableAt, "20:00 EST")
	assert.Equal(t, utc(2024, 11, 29, 14).Add(30*time.Minute), f.Bars[1].Time)
	assert.Equal(t, utc(2024, 11, 30, 1), f.Bars[1].AvailableAt, "an early close is final at 20:00 too")

	loaded := loadAlpaca(t, day(time.November, 1), day(time.December, 1))
	require.Len(t, loaded.Series.Bars, 2)
	assert.Equal(t, "sip", loaded.Data.Feed)
	assert.Equal(t, canonical.PolicyUSEquityExtendedV1, loaded.Data.AvailabilityPolicy)
}

// TestBuildSeries_ADateAfterTheCalendarFailsAndKeepsTheSeries: a bar dated after
// us-equity-calendar-v3 ends (2028-12-31) fails the build with
// ErrOutsideCalendar before anything is archived or published.
func TestBuildSeries_ADateAfterTheCalendarFailsAndKeepsTheSeries(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := BuildSeries(ctx, alpacaSnapshot("good", day(time.March, 1)), builtAt)
	require.NoError(t, err)
	next := alpacaSnapshot("2029", day(time.March, 1))
	next.Partitions = append(next.Partitions, marketdata.SourcePartition{Source: "alpaca", Instrument: "SPY", Interval: "d1",
		Year: 2029, Month: time.January, Fingerprint: "jan", Rows: []marketdata.SourceRow{tradeRow(2, utc(2029, 1, 3, 0))}})
	next.AsOf = "2029-01-05"

	_, err = BuildSeries(ctx, next, builtAt)

	assert.ErrorIs(t, err, canonical.ErrOutsideCalendar)
	assert.Len(t, loadAlpaca(t, day(time.March, 1), day(time.April, 1)).Series.Bars, 1, "the last good series stays")
	exists, err := store.Exists("alpaca/snapshots/SPY/" + canonical.Fingerprint([]byte("2029"))[7:] + ".raw")
	require.NoError(t, err)
	assert.False(t, exists, "nothing archived")
}

func TestBuildSeries_RefusesASnapshotOfAnotherFeed(t *testing.T) {
	storetest.Root(t)
	for _, feed := range []string{"", "iex"} {
		s := alpacaSnapshot("a", day(time.March, 1))
		s.Feed = feed
		_, err := BuildSeries(context.Background(), s, builtAt)
		assert.ErrorIs(t, err, ErrUnsupportedSeries, feed)
	}
	s := days("s", day(time.March, 1))
	s.Feed = "sip"
	_, err := BuildSeries(context.Background(), s, builtAt)
	assert.ErrorIs(t, err, ErrUnsupportedSeries, "stooq has no feed")
	exists, err := store.Exists("alpaca")
	require.NoError(t, err)
	assert.False(t, exists, "nothing written")
}

// TestBuildSeries_ADividendRevisionIsPublishedAsOneVersion is the refresh after a
// dividend: the new download rewrote bars already published and added a session.
// The revised history replaces every month at once, and the version it replaced
// is kept whole, with its snapshot archived, for the runs that used it.
func TestBuildSeries_ADividendRevisionIsPublishedAsOneVersion(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	first := alpacaSnapshot("before the dividend", day(time.February, 28), day(time.February, 29), day(time.March, 1))
	before, err := BuildSeries(ctx, first, builtAt)
	require.NoError(t, err)

	revised := alpacaSnapshot("after the dividend", day(time.February, 28), day(time.February, 29), day(time.March, 1), day(time.March, 4))
	for i := range revised.Partitions {
		for j := range revised.Partitions[i].Rows {
			revised.Partitions[i].Rows[j].Bar.Trade.Close = px("499.25") // every earlier close adjusted down
		}
	}
	after, err := BuildSeries(ctx, revised, builtAt)

	require.NoError(t, err)
	assert.Equal(t, []Action{Replaced, Replaced}, []Action{after.Months[0].Action, after.Months[1].Action})
	loaded := loadAlpaca(t, day(time.February, 1), day(time.April, 1))
	require.Len(t, loaded.Series.Bars, 4)
	for _, b := range loaded.Series.Bars {
		assert.Equal(t, px("499.25"), b.Trade.Close, "one adjustment basis throughout")
	}
	assert.Equal(t, after.Fingerprint, loaded.Data.SnapshotFingerprint)

	raw, err := store.Read(before.SnapshotPath)
	require.NoError(t, err)
	assert.Equal(t, "before the dividend", string(raw), "and its input stays archived")
}
