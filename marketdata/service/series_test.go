package service

import (
	"bytes"
	"context"
	"encoding/json"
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

// spyKey is the stooq SPY d1 month m of 2024.
func spyKey(m time.Month) canonical.Key {
	return canonical.Key{Source: "stooq", Symbol: "SPY", Interval: canonical.D1, Year: 2024, Month: m}
}

// spyPath is where the current version of the stooq SPY series keeps month m.
func spyPath(t *testing.T, m time.Month) string {
	t.Helper()
	s, err := canonical.Current("stooq", "SPY", canonical.D1)
	require.NoError(t, err)
	path, err := s.Path(spyKey(m))
	require.NoError(t, err)
	return path
}

// spyFile reads month m of the current version of the stooq SPY series.
func spyFile(t *testing.T, m time.Month) canonical.File {
	t.Helper()
	s, err := canonical.Current("stooq", "SPY", canonical.D1)
	require.NoError(t, err)
	f, err := s.Read(context.Background(), spyKey(m))
	require.NoError(t, err)
	return f
}

// tamper replaces f's month in the current version of its series and records
// its digest in the version's manifest, as if the version had been published
// with that file: it is how these tests make a version that the reader's own
// checks (one series, the build in force) must refuse. Nothing in Trader changes
// a published version; a file changed without its manifest is ErrDigest
// (TestBuildSeries_StrictRefusesAMonthThatIsNotTheOnePublished).
func tamper(t *testing.T, f canonical.File) {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, canonical.Encode(context.Background(), &buf, f))
	rewrite(t, f.Key, buf.Bytes())
}

// rewrite replaces month k of the current version with data and records its
// digest in the manifest, as tamper does.
func rewrite(t *testing.T, k canonical.Key, data []byte) {
	t.Helper()
	ctx := context.Background()
	s, err := canonical.Current(k.Source, k.Symbol, k.Interval)
	require.NoError(t, err)
	path, err := s.Path(k)
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, path, data))
	dir, err := s.Dir()
	require.NoError(t, err)
	manifest := filepath.Join(dir, "manifest.json")
	text, err := store.Read(manifest)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(text, &m))
	rel, err := filepath.Rel(dir, path)
	require.NoError(t, err)
	m["files"].(map[string]any)[rel] = canonical.Fingerprint(data)
	text, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, manifest, text))
}

func TestBuildSeries_EveryRowBehindTheLastGoodBarIsOutOfOrder(t *testing.T) {
	storetest.Root(t)
	var rows []marketdata.SourceRow
	for i, d := range []int{4, 7, 5, 6} {
		rows = append(rows, tradeRow(i+1, day(time.March, d)))
	}

	got, err := BuildSeries(context.Background(), snapshotOf("misplaced", rows...), builtAt)

	require.NoError(t, err)
	require.Len(t, got.Months, 1)
	assert.Equal(t, 2, got.Months[0].Good)
	f := spyFile(t, time.March)
	assert.Len(t, f.Bars, 2)
	assert.Equal(t, []canonical.BadRecord{
		{Time: day(time.March, 5), Reason: canonical.ReasonOutOfOrder, RawRow: 3},
		{Time: day(time.March, 6), Reason: canonical.ReasonOutOfOrder, RawRow: 4},
	}, f.Bad)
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
		Path: spyPath(t, time.March), Action: Built, Good: 2}, got.Months[0])
	assert.Equal(t, "stooq/versions/SPY/d1/"+got.Version+"/2024/03/SPY-2024-03-d1.csv", got.Months[0].Path)
	assert.Empty(t, got.PreviousVersion)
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

func TestBuildSeries_AnUnknownCalendarPublishesNothing(t *testing.T) {
	storetest.Root(t)
	setProfileCalendar(t, seriesID{"stooq", "SPY", "d1"}, "no-such-calendar")

	_, err := BuildSeries(context.Background(), days("one", day(time.March, 8)), builtAt)

	require.ErrorIs(t, err, canonical.ErrUnknownCalendar)
	exists, err := store.Exists("stooq")
	require.NoError(t, err)
	assert.False(t, exists, "neither archived nor published")
}

func TestSeriesProfiles_EveryOneNamesTheUSEquityCalendarAndShares(t *testing.T) {
	require.NotEmpty(t, profiles)
	for id, p := range profiles {
		assert.Equal(t, canonical.CalendarUSEquityV3, p.calendar, "%v", id)
		assert.Equal(t, canonical.VolumeShares, p.volumeUnit, "%v", id)
	}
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
		"another symbol":         {func(s *Snapshot) { s.Partitions[0].Instrument = "DIA" }, ErrUnsupportedSeries},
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
	require.NoError(t, store.Write(ctx, spyPath(t, time.March), []byte("not canonical\n")))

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

// TestBuildSeries_AFailedPublicationKeepsThePreviousVersion: the new version
// cannot be written, so nothing is switched and every reader still reads the
// previous version, whole.
func TestBuildSeries_AFailedPublicationKeepsThePreviousVersion(t *testing.T) {
	for name, strict := range map[string]bool{"a build": false, "a strict refresh": true} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			ctx := context.Background()
			// March 29 2024 is Good Friday, so March 28 and April 1 are consecutive
			// sessions and the series has no gap: the strict reader accepts it.
			first, err := BuildSeries(ctx, days("one", day(time.March, 28), day(time.April, 1)), builtAt)
			require.NoError(t, err)
			before, err := loadSPY(t, time.April)
			require.NoError(t, err)
			readOnly(t, root, "stooq/versions/SPY/d1")
			next := days("two", day(time.March, 27), day(time.March, 28), day(time.April, 1), day(time.April, 2))
			next.Strict = strict

			got, err := BuildSeries(ctx, next, builtAt.Add(time.Hour))

			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrNotPublished, "it was a publication that failed")
			assert.Empty(t, got.Months)
			assert.Empty(t, got.Version)
			after, err := loadSPY(t, time.April)
			require.NoError(t, err, "the previous version is still readable")
			assert.Equal(t, first.Fingerprint, after.Data.SnapshotFingerprint)
			assert.Equal(t, before.Series.Bars, after.Series.Bars)
		})
	}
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
	funds := []string{"EFA", "GLD", "IWM", "NVDA", "PSQ", "QQQ", "SH", "SHY", "SPY", "TLT", "XLB", "XLE", "XLF", "XLI", "XLK", "XLP", "XLU", "XLV", "XLY"}
	for _, source := range []string{"stooq", "alpaca"} {
		assert.Equal(t, funds, SupportedInstruments(source, "d1"), source)
		for _, symbol := range funds {
			assert.True(t, SupportsSeries(source, symbol, "d1"), "%s %s", source, symbol)
			assert.False(t, SupportsSeries(source, symbol, "h1"), "%s %s h1", source, symbol)
		}
		assert.False(t, SupportsSeries(source, "DIA", "d1"), source)
	}
	for _, symbol := range funds {
		assert.True(t, SupportsSeries(SourceComposite, symbol, "d1"), "composite %s", symbol)
		assert.True(t, Composes(SourceComposite, symbol, "d1"), "composes %s", symbol)
	}
	assert.Equal(t, funds, SupportedInstruments(SourceComposite, "d1"))
	assert.False(t, Composes(SourceComposite, "DIA", "d1"))

	for _, symbol := range funds {
		want := canonical.EvidenceUnverified
		if symbol == "SPY" || symbol == "QQQ" {
			want = canonical.EvidenceObserved
		}
		assert.Equal(t, want, profiles[seriesID{"stooq", symbol, "d1"}].evidence, symbol)
		assert.Equal(t, want, profiles[seriesID{SourceComposite, symbol, "d1"}].evidence, "composite %s", symbol)
		assert.Equal(t, canonical.EvidenceDocumented, profiles[seriesID{"alpaca", symbol, "d1"}].evidence, symbol)
	}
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

// TestBuildSeries_AlpacaBarsAreAvailableAt0415TheNextDayAndRecordTheFeed builds an
// early close and a normal day: the bars open at 09:30 like Stooq's, are available
// at 04:15 New York the next day, after the overnight session and the free feed's
// delay (us-equity-overnight-v1), and the files record the feed and the documented
// adjustment.
func TestBuildSeries_AlpacaBarsAreAvailableAt0415TheNextDayAndRecordTheFeed(t *testing.T) {
	storetest.Root(t)

	got, err := BuildSeries(context.Background(), alpacaSnapshot("a", day(time.November, 27), day(time.November, 29)), builtAt)

	require.NoError(t, err)
	assert.Equal(t, []Result{{Source: "alpaca", Instrument: "SPY", Interval: "d1", Year: 2024, Month: time.November,
		Path: "alpaca/versions/SPY/d1/" + got.Version + "/2024/11/SPY-2024-11-d1.csv", Action: Built, Good: 2}}, got.Months)
	s, err := canonical.Current("alpaca", "SPY", canonical.D1)
	require.NoError(t, err)
	f, err := s.Read(context.Background(), alpacaKey(time.November))
	require.NoError(t, err)
	assert.Equal(t, canonical.PolicyUSEquityOvernightV1, f.Meta.AvailabilityPolicy)
	assert.Equal(t, "sip", f.Meta.Trade.Feed)
	assert.Equal(t, canonical.AdjustmentTotalReturn, f.Meta.Trade.Adjustment)
	assert.Equal(t, canonical.EvidenceDocumented, f.Meta.Trade.AdjustmentEvidence)
	assert.Equal(t, utc(2024, 11, 27, 14).Add(30*time.Minute), f.Bars[0].Time)
	assert.Equal(t, utc(2024, 11, 28, 9).Add(15*time.Minute), f.Bars[0].AvailableAt, "04:15 EST the next day")
	assert.Equal(t, utc(2024, 11, 29, 14).Add(30*time.Minute), f.Bars[1].Time)
	assert.Equal(t, utc(2024, 11, 30, 9).Add(15*time.Minute), f.Bars[1].AvailableAt, "an early close too, on Saturday")

	loaded := loadAlpaca(t, day(time.November, 1), day(time.December, 1))
	require.Len(t, loaded.Series.Bars, 2)
	assert.Equal(t, "sip", loaded.Data.Feed)
	assert.Equal(t, canonical.PolicyUSEquityOvernightV1, loaded.Data.AvailabilityPolicy)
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
	assert.Equal(t, before.Version, after.PreviousVersion)
	kept := canonical.Series{Source: "alpaca", Symbol: "SPY", Interval: canonical.D1, Version: before.Version}
	f, err := kept.Read(context.Background(), alpacaKey(time.February))
	require.NoError(t, err)
	assert.Equal(t, before.Fingerprint, f.Meta.Trade.SnapshotFingerprint, "the previous version is kept whole")
	assert.Equal(t, px("500.5"), f.Bars[0].Trade.Close)

	raw, err := store.Read(before.SnapshotPath)
	require.NoError(t, err)
	assert.Equal(t, "before the dividend", string(raw), "and its input stays archived")
}

// TestBuildSeries_StrictRefusesWhenTheCurrentVersionLostAMonth is the review's
// fixture (#796): a version of March 28 and April 1 whose March file is gone
// while its manifest still lists it. A strict refresh must count March as a month
// it cannot compare with, whether or not it covers March, and leave the pointer
// where it was.
func TestBuildSeries_StrictRefusesWhenTheCurrentVersionLostAMonth(t *testing.T) {
	for name, next := range map[string][]time.Time{
		"an April-only snapshot":       {day(time.April, 1)},
		"a snapshot that covers March": {day(time.March, 28), day(time.April, 1), day(time.April, 2)},
	} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			ctx := context.Background()
			first, err := BuildSeries(ctx, alpacaSnapshot("one", day(time.March, 28), day(time.April, 1)), builtAt)
			require.NoError(t, err)
			s, err := canonical.Current("alpaca", "SPY", canonical.D1)
			require.NoError(t, err)
			march, err := s.Path(alpacaKey(time.March))
			require.NoError(t, err)
			require.NoError(t, os.Remove(filepath.Join(root, march)))

			_, err = BuildSeries(ctx, alpacaSnapshot("two", next...), builtAt.Add(time.Hour))

			require.Error(t, err)
			after, cerr := canonical.Current("alpaca", "SPY", canonical.D1)
			require.NoError(t, cerr)
			assert.Equal(t, first.Version, after.Version, "the pointer stays on the version it was")
		})
	}
}

// retire rewrites every month of the current version of a series as a calendar
// upgrade leaves it: under a calendar the codec no longer reads.
func retire(t *testing.T, source string) {
	t.Helper()
	s, err := canonical.Current(source, "SPY", canonical.D1)
	require.NoError(t, err)
	months, err := s.Months()
	require.NoError(t, err)
	for _, k := range months {
		path, err := s.Path(k)
		require.NoError(t, err)
		data, err := store.Read(path)
		require.NoError(t, err)
		old := bytes.ReplaceAll(data, []byte(canonical.CalendarUSEquityV3), []byte("us-equity-calendar-v2"))
		require.NoError(t, store.Write(context.Background(), path, old))
	}
}

// rebuild is days(name, dates...) of source, as a Rebuild of its archived bytes.
func rebuild(source, name string, dates ...time.Time) Snapshot {
	s := days(name, dates...)
	if source == "alpaca" {
		s = alpacaSnapshot(name, dates...)
		s.Strict = false
	}
	s.AsOf, s.Rebuild = "", true
	return s
}

// TestBuildSeries_RebuildRepublishesASeriesAnUpgradeMadeUnreadable: after a
// calendar upgrade a strict refresh of the same input refuses (it cannot compare
// with the months on disk); a rebuild from the archived input publishes it again
// as a new version and keeps the previous one.
func TestBuildSeries_RebuildRepublishesASeriesAnUpgradeMadeUnreadable(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	dates := []time.Time{day(time.March, 28), day(time.April, 1)}
	first, err := BuildSeries(ctx, alpacaSnapshot("one", dates...), builtAt)
	require.NoError(t, err)
	retire(t, "alpaca")

	_, err = BuildSeries(ctx, alpacaSnapshot("one", dates...), builtAt.Add(time.Hour))
	require.ErrorIs(t, err, ErrNotPublished, "a strict refresh stays fail-closed")
	assert.ErrorContains(t, err, "could not be read")

	got, err := BuildSeries(ctx, rebuild("alpaca", "one", dates...), builtAt.Add(2*time.Hour))

	require.NoError(t, err)
	assert.Equal(t, first.Fingerprint, got.Fingerprint)
	assert.Equal(t, first.Version, got.PreviousVersion)
	assert.NotEqual(t, first.Version, got.Version)
	assert.Equal(t, Changes{Added: 2, Unreadable: 2}, got.Changes)
	loaded := loadAlpaca(t, day(time.March, 1), day(time.May, 1))
	assert.Len(t, loaded.Series.Bars, 2)
	assert.Equal(t, got.Version, loaded.Data.Version)
	kept := canonical.Series{Source: "alpaca", Symbol: "SPY", Interval: canonical.D1, Version: first.Version}
	months, err := kept.Months()
	require.NoError(t, err)
	assert.Len(t, months, 2, "the previous version is kept whole")
	_, err = kept.Read(ctx, alpacaKey(time.March))
	assert.ErrorIs(t, err, canonical.ErrMalformedData, "as it was: a calendar the codec no longer reads")
}

// TestBuildSeries_RebuildPublishesTheFirstVersionOfASeriesBuiltBeforeVersions is
// the Stooq series on /srv/data: months in the old layout, under a retired
// calendar, which record their snapshot in their meta line.
func TestBuildSeries_RebuildPublishesTheFirstVersionOfASeriesBuiltBeforeVersions(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	dates := []time.Time{day(time.March, 28), day(time.April, 1)}
	first, err := BuildSeries(ctx, days("one", dates...), builtAt)
	require.NoError(t, err)
	// Move the version to the old layout and forget it, as a series built before versions.
	for _, m := range []time.Month{time.March, time.April} {
		data, err := store.Read(spyPath(t, m))
		require.NoError(t, err)
		legacy, err := spyKey(m).Path()
		require.NoError(t, err)
		require.NoError(t, store.Write(ctx, legacy, bytes.ReplaceAll(data, []byte(canonical.CalendarUSEquityV3), []byte("us-equity-calendar-v2"))))
	}
	require.NoError(t, os.RemoveAll(filepath.Join(root, "stooq", "versions")))
	_, err = Load(ctx, spyLoad(day(time.March, 1), day(time.May, 1)))
	require.ErrorIs(t, err, ErrIncomplete, "stale under the new calendar")

	got, err := BuildSeries(ctx, rebuild("stooq", "one", dates...), builtAt.Add(time.Hour))

	require.NoError(t, err)
	assert.Empty(t, got.PreviousVersion, "it had no version")
	assert.Equal(t, first.Fingerprint, got.Fingerprint)
	loaded, err := Load(ctx, spyLoad(day(time.March, 1), day(time.May, 1)))
	require.NoError(t, err)
	assert.Equal(t, got.Version, loaded.Data.Version)
	legacy, err := spyKey(time.March).Path()
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(root, legacy), "the old files are left where they were")
}

// TestBuildSeries_ARefusedRebuildLeavesThePointer covers each check of a
// rebuild: the series stays on the version it was, or on none.
func TestBuildSeries_ARefusedRebuildLeavesThePointer(t *testing.T) {
	dates := []time.Time{day(time.March, 28), day(time.April, 1)}
	for name, tc := range map[string]struct {
		setup func(t *testing.T) // publishes what is on disk
		next  Snapshot
		want  string
	}{
		"bytes never archived": {
			setup: func(t *testing.T) {
				_, err := BuildSeries(context.Background(), days("one", dates...), builtAt)
				require.NoError(t, err)
			},
			next: rebuild("stooq", "other", dates...), want: "not an archived snapshot",
		},
		"another archived snapshot than the series was built from": {
			setup: func(t *testing.T) {
				ctx := context.Background()
				_, err := BuildSeries(ctx, days("one", dates...), builtAt)
				require.NoError(t, err)
				two := days("two", day(time.March, 28), day(time.March, 30), day(time.April, 1)) // archived, refused: a Saturday
				two.Strict = true
				_, err = BuildSeries(ctx, two, builtAt)
				require.ErrorIs(t, err, ErrNotPublished)
			},
			next: rebuild("stooq", "two", day(time.March, 28), day(time.March, 30), day(time.April, 1)), want: "was built from sha256:",
		},
		"no published series": {
			setup: func(t *testing.T) {
				_, _, err := canonical.ArchiveSnapshot(context.Background(), "stooq", "SPY", []byte("one"), canonical.SnapshotRecord{AsOf: "2026-09-10"})
				require.NoError(t, err)
			},
			next: rebuild("stooq", "one", dates...), want: "no published series",
		},
		"bad records": {
			setup: func(t *testing.T) {
				_, err := BuildSeries(context.Background(), days("bad", day(time.March, 28), day(time.March, 30)), builtAt) // a Saturday
				require.NoError(t, err)
			},
			next: rebuild("stooq", "bad", day(time.March, 28), day(time.March, 30)), want: "1 bad records",
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			tc.setup(t)
			before, err := canonical.Current("stooq", "SPY", canonical.D1)
			require.NoError(t, err)

			got, err := BuildSeries(context.Background(), tc.next, builtAt.Add(time.Hour))

			require.ErrorIs(t, err, ErrNotPublished)
			assert.ErrorContains(t, err, tc.want)
			assert.Empty(t, got.Months)
			after, err := canonical.Current("stooq", "SPY", canonical.D1)
			require.NoError(t, err)
			assert.Equal(t, before.Version, after.Version, "the pointer is unchanged")
		})
	}
	bad := rebuild("stooq", "one", dates...)
	bad.Strict = true
	_, err := BuildSeries(context.Background(), bad, builtAt)
	assert.ErrorIs(t, err, ErrInvalidRequest)
}

// TestBuildSeries_StrictRefusesAMonthThatIsNotTheOnePublished is the review's
// fixture (#796): March 27 and 28 and April 1 published, then the March file
// replaced by a valid canonical file of March 28 alone, with the snapshot's own
// metadata, the manifest untouched. It still decodes, but it is not the file the
// manifest records, so a strict refresh that would drop March 27 cannot compare
// with it and refuses, leaving the pointer. The rebuild from the archived input
// the series records then restores March 27 as a new version.
func TestBuildSeries_StrictRefusesAMonthThatIsNotTheOnePublished(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	dates := []time.Time{day(time.March, 27), day(time.March, 28), day(time.April, 1)}
	first, err := BuildSeries(ctx, alpacaSnapshot("one", dates...), builtAt)
	require.NoError(t, err)
	s, err := canonical.Current("alpaca", "SPY", canonical.D1)
	require.NoError(t, err)
	march, err := s.Read(ctx, alpacaKey(time.March))
	require.NoError(t, err)
	march.Bars = march.Bars[1:] // March 28 alone, its build and snapshot as published
	var buf bytes.Buffer
	require.NoError(t, canonical.Encode(ctx, &buf, march))
	path, err := s.Path(alpacaKey(time.March))
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, path, buf.Bytes()))
	_, err = canonical.Decode(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err, "the replacement is valid canonical data")
	_, err = s.Read(ctx, alpacaKey(time.March))
	require.ErrorIs(t, err, canonical.ErrDigest)
	require.ErrorIs(t, err, canonical.ErrMalformedData)

	got, err := BuildSeries(ctx, alpacaSnapshot("two", day(time.March, 28), day(time.April, 1)), builtAt.Add(time.Hour))

	require.ErrorIs(t, err, ErrNotPublished)
	assert.ErrorContains(t, err, "could not be read")
	assert.Equal(t, 1, got.Changes.Unreadable)
	after, err := canonical.Current("alpaca", "SPY", canonical.D1)
	require.NoError(t, err)
	assert.Equal(t, first.Version, after.Version, "the pointer stays on the published history")
	_, err = Load(ctx, LoadRequest{Source: "alpaca", Instrument: "SPY", Interval: "d1", From: day(time.March, 1), To: day(time.May, 1)})
	require.ErrorIs(t, err, ErrIncomplete, "a reader does not serve the changed month either")

	restored, err := BuildSeries(ctx, rebuild("alpaca", "one", dates...), builtAt.Add(2*time.Hour))

	require.NoError(t, err)
	assert.Equal(t, first.Version, restored.PreviousVersion)
	assert.Equal(t, Changes{Added: 2, Unreadable: 1}, restored.Changes)
	loaded := loadAlpaca(t, day(time.March, 1), day(time.May, 1))
	require.Len(t, loaded.Series.Bars, 3, "March 27 is back")
	assert.Equal(t, restored.Version, loaded.Data.Version)
}

// TestKnownHoles_EveryFundHasItsStooqHoleAndTheCompositeCarriesIt (#878): the
// reviewed list has, for SPY and each of usFunds, the one session Stooq's archive
// lacks, under stooq and composite; the sessions beside it are not excused. SH
// and PSQ (#884) have none: their data has not been reviewed.
func TestKnownHoles_EveryFundHasItsStooqHoleAndTheCompositeCarriesIt(t *testing.T) {
	for _, symbol := range append([]string{"SPY"}, usFunds...) {
		if symbol == "SH" || symbol == "PSQ" {
			for _, source := range []string{"stooq", SourceComposite} {
				holes, err := KnownHolesIn(source, symbol, "d1", true, day2(1999, time.January, 1), day2(2026, time.January, 1))
				require.NoError(t, err)
				assert.Empty(t, holes, "%s %s", source, symbol)
			}
			continue
		}
		missing := day2(2011, time.February, 17)
		if symbol == "QQQ" {
			missing = day2(1999, time.November, 16)
		}
		for _, source := range []string{"stooq", SourceComposite} {
			holes, err := KnownHolesIn(source, symbol, "d1", true, day2(1999, time.January, 1), day2(2026, time.January, 1))
			require.NoError(t, err)
			require.Len(t, holes, 1, "%s %s", source, symbol)
			assert.Equal(t, KnownHole, holes[0].Kind)
			assert.Equal(t, missing.Format(time.DateOnly), holes[0].Start.Format(time.DateOnly), "%s %s", source, symbol)
			assert.Equal(t, 1, holes[0].Bars, "%s %s", source, symbol)
			for _, beside := range []time.Time{missing.AddDate(0, 0, -1), missing.AddDate(0, 0, 1)} {
				session, err := canonical.USEquitySession(beside.Year(), beside.Month(), beside.Day())
				require.NoError(t, err)
				known, err := canonical.InKnownHole(source, symbol, canonical.D1, session.Open)
				require.NoError(t, err)
				assert.False(t, known, "%s %s %s", source, symbol, beside)
			}
		}
	}
}

// NVDA (#892) has no reviewed known holes: its data has not been reviewed.
func TestKnownHoles_NVDAHasNone(t *testing.T) {
	for _, source := range []string{"stooq", SourceComposite} {
		holes, err := KnownHolesIn(source, "NVDA", "d1", true, day2(1999, time.January, 1), day2(2026, time.January, 1))
		require.NoError(t, err)
		assert.Empty(t, holes, source)
	}
}

func day2(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
