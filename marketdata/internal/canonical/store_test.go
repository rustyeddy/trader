package canonical

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteRead_RoundTripsThroughTheLayoutPath(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	f.Bad = []BadRecord{{Time: utc(2024, 1, 2, 9), Reason: ReasonCrossed, RawRow: 4}}

	require.NoError(t, Write(context.Background(), f))
	got, err := Read(context.Background(), f.Key)

	require.NoError(t, err)
	assert.Len(t, got.Bars, 3)
	assert.Equal(t, "EURUSD", got.Bars[0].Instrument, "Read names the bars from the key")
	assert.Len(t, got.Bad, 1)
	assert.False(t, got.Clean())
	path, _ := f.Key.Path()
	path = filepath.Join(root, path)
	assert.FileExists(t, path)
}

func TestWrite_ReplacesAnExistingFileAndLeavesNoTemporaryFile(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	require.NoError(t, Write(context.Background(), f))
	f.Bars = f.Bars[:1]
	f.Meta.RawFingerprint = "sha256:changed"

	require.NoError(t, Write(context.Background(), f))

	got, err := Read(context.Background(), f.Key)
	require.NoError(t, err)
	assert.Len(t, got.Bars, 1)
	assert.Equal(t, "sha256:changed", got.Meta.RawFingerprint)
	path, _ := f.Key.Path()
	path = filepath.Join(root, path)
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only the file itself remains")
}

func TestWrite_RefusesAnInvalidFileBeforeCreatingAnything(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	f.Bars[0].Volume = -1

	err := Write(context.Background(), f)

	assert.ErrorIs(t, err, ErrMalformedData)
	entries, rerr := os.ReadDir(root)
	require.NoError(t, rerr)
	assert.Empty(t, entries)

	f = goodFile(t)
	f.Key.Symbol = "../escape"
	assert.Error(t, Write(context.Background(), f))
}

func TestWrite_CancelledBeforeTheCommitKeepsTheExistingFile(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	require.NoError(t, Write(context.Background(), f))
	path, _ := f.Key.Path()
	path = filepath.Join(root, path)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.Bars = f.Bars[:1]

	assert.ErrorIs(t, Write(ctx, f), context.Canceled)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestWrite_ReportsAnUnwritableDirectory(t *testing.T) {
	root := storetest.Root(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "oanda"), []byte("a file, not a directory"), 0o644))

	err := Write(context.Background(), goodFile(t))

	require.Error(t, err)
}

func TestRead_AMissingPartitionNamesThePathLookedUp(t *testing.T) {
	root := storetest.Root(t)

	_, err := Read(context.Background(), jan24H1())

	require.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	path, _ := jan24H1().Path()
	path = filepath.Join(root, path)
	assert.Contains(t, err.Error(), path)
}

func TestRead_ThePathIsAuthoritative(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	require.NoError(t, Write(context.Background(), f))
	// Move the January file to where February's would be.
	feb := f.Key
	feb.Month = 2
	from, _ := f.Key.Path()
	from = filepath.Join(root, from)
	to, _ := feb.Path()
	to = filepath.Join(root, to)
	require.NoError(t, os.MkdirAll(filepath.Dir(to), 0o755))
	require.NoError(t, os.Rename(from, to))

	_, err := Read(context.Background(), feb)

	require.ErrorIs(t, err, ErrMalformedData)
	assert.Contains(t, err.Error(), "path names")
}

func TestRead_RefusesBadInput(t *testing.T) {
	root := storetest.Root(t)
	path, _ := jan24H1().Path()
	path = filepath.Join(root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("not a canonical file\n"), 0o644))

	_, err := Read(context.Background(), jan24H1())
	assert.ErrorIs(t, err, ErrMalformedData)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Read(ctx, jan24H1())
	assert.ErrorIs(t, err, context.Canceled)

	bad := jan24H1()
	bad.Interval = "w1"
	_, err = Read(context.Background(), bad)
	assert.ErrorIs(t, err, ErrUnsupportedInterval)
}

func TestRead_ReportsAnUnreadablePath(t *testing.T) {
	root := storetest.Root(t)
	path, _ := jan24H1().Path()
	path = filepath.Join(root, path)
	require.NoError(t, os.MkdirAll(path, 0o755)) // a directory where the file should be

	_, err := Read(context.Background(), jan24H1())

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)
}

func TestWrite_ReportsARenameFailureAndCleansUp(t *testing.T) {
	root := storetest.Root(t)
	f := goodFile(t)
	path, _ := f.Key.Path()
	path = filepath.Join(root, path)
	require.NoError(t, os.MkdirAll(filepath.Join(path, "keep"), 0o755)) // a non-empty directory where the file goes

	err := Write(context.Background(), f)

	require.Error(t, err)
	entries, rerr := os.ReadDir(filepath.Dir(path))
	require.NoError(t, rerr)
	assert.Len(t, entries, 1, "the temporary file is removed")
}

func TestPublish_BuildsThenLeavesAnIdenticalBuildAlone(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	f := goodFile(t)

	first, err := Publish(ctx, f)
	require.NoError(t, err)
	path, _ := f.Key.Path()
	before, err := os.Stat(filepath.Join(root, path))
	require.NoError(t, err)
	f.Meta.BuiltAt = f.Meta.BuiltAt.Add(time.Hour) // provenance only: not part of the build
	second, err := Publish(ctx, f)

	require.NoError(t, err)
	assert.Equal(t, Built, first)
	assert.Equal(t, Unchanged, second)
	after, err := os.Stat(filepath.Join(root, path))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "an unchanged build rewrites nothing")
	got, err := Read(ctx, f.Key)
	require.NoError(t, err)
	assert.Equal(t, goodFile(t).Meta.BuiltAt, got.Meta.BuiltAt, "the file keeps its original build time")
}

func TestPublish_ReplacesAfterEachInputToTheBuildChanges(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	for name, mutate := range map[string]func(*Meta){
		"raw fingerprint":   func(m *Meta) { m.RawFingerprint = "sha256:other" },
		"builder version":   func(m *Meta) { m.BuilderVersion = "builder-v2" },
		"validator version": func(m *Meta) { m.ValidatorVersion = "validator-v2" },
		// A policy this validator does not know is not checked bar by bar, so the
		// same bars are valid under it.
		"availability policy": func(m *Meta) { m.AvailabilityPolicy = "scheduled-close-v0" },
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			f := goodFile(t)
			_, err := Publish(ctx, f)
			require.NoError(t, err)
			mutate(&f.Meta)

			got, err := Publish(ctx, f)

			require.NoError(t, err)
			assert.Equal(t, Replaced, got)
			back, err := Read(ctx, f.Key)
			require.NoError(t, err)
			assert.True(t, back.Meta.SameBuild(f.Meta), "the file now records the new build")
		})
	}
}

func TestPublish_ReplacesAFileThatIsNotCanonicalV2(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	f := goodFile(t)
	path, _ := f.Key.Path()
	require.NoError(t, store.Write(ctx, path, []byte("# schema=canonical-v1\nold,format\n")))

	got, err := Publish(ctx, f)

	require.NoError(t, err)
	assert.Equal(t, Replaced, got)
	_, err = Read(ctx, f.Key)
	assert.NoError(t, err, "the replacement reads back")
}

func TestPublish_RejectsAnInvalidFileAndWritesNothing(t *testing.T) {
	storetest.Root(t)
	f := goodFile(t)
	f.Bars[0].AvailableAt = f.Bars[0].Time // not what the policy gives

	_, err := Publish(context.Background(), f)

	require.ErrorIs(t, err, ErrMalformedData)
	_, rerr := Read(context.Background(), f.Key)
	assert.ErrorIs(t, rerr, ErrNotFound)
}

func TestPublish_CancelledLeavesTheFileAsItWas(t *testing.T) {
	storetest.Root(t)
	f := goodFile(t)
	_, err := Publish(context.Background(), f)
	require.NoError(t, err)
	f.Meta.RawFingerprint = "sha256:other"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = Publish(ctx, f)

	require.ErrorIs(t, err, context.Canceled)
	got, rerr := Read(context.Background(), f.Key)
	require.NoError(t, rerr)
	assert.Equal(t, "sha256:abc", got.Meta.RawFingerprint)
}

func TestPublish_OverlappingPublishesOfOneBuildWriteOnce(t *testing.T) {
	storetest.Root(t)
	var wg sync.WaitGroup
	outcomes := make(chan Outcome, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := Publish(context.Background(), goodFile(t))
			assert.NoError(t, err)
			outcomes <- got
		}()
	}
	wg.Wait()
	close(outcomes)

	counts := map[Outcome]int{}
	for o := range outcomes {
		counts[o]++
	}
	assert.Equal(t, 1, counts[Built], "exactly one publisher builds the file")
	assert.Equal(t, 7, counts[Unchanged], "the others find the same build already there")
}

func TestReadHeader_ReturnsTheBuildAndTheDeclaredCountsWithoutTheRows(t *testing.T) {
	storetest.Root(t)
	f := goodFile(t)
	f.Bad = []BadRecord{{Time: utc(2024, 1, 2, 9), Reason: ReasonCrossed, RawRow: 4}}
	require.NoError(t, Write(context.Background(), f))

	got, err := ReadHeader(context.Background(), f.Key)

	require.NoError(t, err)
	assert.Equal(t, Header{Key: f.Key, Meta: f.Meta, Bars: 3, Bad: 1, FirstBar: utc(2024, 1, 2, 0), LastBar: utc(2024, 1, 2, 2)}, got)
}

func TestReadHeader_AFileWithNoBarsHasNoFirstOrLastBar(t *testing.T) {
	storetest.Root(t)
	f := File{Key: jan24H1(), Meta: testMeta(), Bad: []BadRecord{{Time: utc(2024, 1, 2, 9), Reason: ReasonCrossed, RawRow: 1}}}
	require.NoError(t, Write(context.Background(), f))

	got, err := ReadHeader(context.Background(), f.Key)

	require.NoError(t, err)
	assert.Equal(t, 0, got.Bars)
	assert.Equal(t, 1, got.Bad)
	assert.True(t, got.FirstBar.IsZero())
	assert.True(t, got.LastBar.IsZero())
}

// TestReadHeader_DoesNotReadTheRows proves only the header is read: a file whose
// rows are damaged after its column header still gives its header.
func TestReadHeader_DoesNotReadTheRows(t *testing.T) {
	storetest.Root(t)
	path, err := jan24H1().Path()
	require.NoError(t, err)
	require.NoError(t, store.Write(context.Background(), path, []byte(encode(t, goodFile(t))+"not,a,row\n")))
	_, err = Read(context.Background(), jan24H1())
	require.ErrorIs(t, err, ErrMalformedData, "Read checks the rows")

	got, err := ReadHeader(context.Background(), jan24H1())

	require.NoError(t, err)
	assert.Equal(t, 3, got.Bars)
}

func TestReadHeader_RefusesWhatIsMissingOrMalformed(t *testing.T) {
	ctx := context.Background()
	good := encode(t, goodFile(t))
	lines := strings.SplitAfter(good, "\n")
	for name, content := range map[string]string{
		"not canonical":      "time,open\n",
		"no column header":   lines[0] + lines[1],
		"no counts":          strings.Replace(good, `"bar_count":3,`, "", 1),
		"first bar not UTC":  strings.Replace(good, `"first_bar":"2024-01-02T00:00:00Z"`, `"first_bar":"2024-01-02T00:00:00+01:00"`, 1),
		"last bar malformed": strings.Replace(good, `"last_bar":"2024-01-02T02:00:00Z"`, `"last_bar":"yesterdayZ"`, 1),
		"another partition":  strings.Replace(good, "month=01", "month=02", 1),
		// What only the header can show about its declared counts and bars (#787):
		"negative bar_count":          strings.Replace(good, `"bar_count":3`, `"bar_count":-1`, 1),
		"negative bad_count":          strings.Replace(good, `"bad_count":0`, `"bad_count":-1`, 1),
		"bad_count without bad lines": strings.Replace(good, `"bad_count":0`, `"bad_count":1`, 1),
		"bar_count 0 with bars":       strings.Replace(good, `"bar_count":3`, `"bar_count":0`, 1),
		"bar_count 1, two bars":       strings.Replace(good, `"bar_count":3`, `"bar_count":1`, 1),
		"bars but no last bar":        strings.Replace(good, `,"last_bar":"2024-01-02T02:00:00Z"`, "", 1),
		"last before first":           strings.Replace(good, `"last_bar":"2024-01-02T02:00:00Z"`, `"last_bar":"2024-01-01T23:00:00Z"`, 1),
		"first and last equal":        strings.Replace(good, `"last_bar":"2024-01-02T02:00:00Z"`, `"last_bar":"2024-01-02T00:00:00Z"`, 1),
		"first before the month":      strings.Replace(good, `"first_bar":"2024-01-02T00:00:00Z"`, `"first_bar":"2023-12-31T23:00:00Z"`, 1),
		"last after the month":        strings.Replace(good, `"last_bar":"2024-01-02T02:00:00Z"`, `"last_bar":"2024-02-01T00:00:00Z"`, 1),
		"last off the boundary":       strings.Replace(good, `"last_bar":"2024-01-02T02:00:00Z"`, `"last_bar":"2024-01-02T02:30:00Z"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			path, err := jan24H1().Path()
			require.NoError(t, err)
			require.NoError(t, store.Write(ctx, path, []byte(content)))

			_, err = ReadHeader(ctx, jan24H1())

			assert.ErrorIs(t, err, ErrMalformedData)
		})
	}

	t.Run("missing", func(t *testing.T) {
		storetest.Root(t)
		_, err := ReadHeader(ctx, jan24H1())
		assert.ErrorIs(t, err, ErrNotFound)
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})
	t.Run("invalid key", func(t *testing.T) {
		k := jan24H1()
		k.Interval = "m1"
		_, err := ReadHeader(ctx, k)
		assert.ErrorIs(t, err, ErrUnsupportedInterval)
	})
	t.Run("cancelled", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := ReadHeader(cctx, jan24H1())
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// monthFiles are valid H1 files for January and February 2024, one series.
func monthFiles(t *testing.T) []File {
	t.Helper()
	jan := goodFile(t)
	feb := File{Key: jan.Key, Meta: testMeta()}
	feb.Key.Month = time.February
	for i := range 3 {
		feb.Bars = append(feb.Bars, goodBar(t, utc(2024, 2, 2, i)))
	}
	return []File{jan, feb}
}

// unwritable makes the directory of k's file unwritable for the test, so
// publishing k fails while the files there stay readable.
func unwritable(t *testing.T, root string, k Key) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	path, err := k.Path()
	require.NoError(t, err)
	dir := filepath.Join(root, filepath.Dir(path))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestPublishSeries_PublishesEveryMonthAndLeavesAnIdenticalBuildAlone(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	files := monthFiles(t)

	first, err := PublishSeries(ctx, files)
	require.NoError(t, err)
	files[1].Meta.RawFingerprint = "sha256:other"
	second, err := PublishSeries(ctx, files)

	require.NoError(t, err)
	assert.Equal(t, []Outcome{Built, Built}, first)
	assert.Equal(t, []Outcome{Unchanged, Replaced}, second)
	got, err := Read(ctx, files[1].Key)
	require.NoError(t, err)
	assert.Equal(t, "sha256:other", got.Meta.RawFingerprint)
}

func TestPublishSeries_AFailedMonthPutsBackTheMonthsBeforeIt(t *testing.T) {
	for name, onDisk := range map[string]bool{"a replaced month is restored": true, "a new month is removed": false} {
		t.Run(name, func(t *testing.T) {
			root := storetest.Root(t)
			ctx := context.Background()
			files := monthFiles(t)
			janPath, err := files[0].Key.Path()
			require.NoError(t, err)
			var before []byte
			if onDisk {
				_, err := PublishSeries(ctx, files)
				require.NoError(t, err)
				before, err = store.Read(janPath)
				require.NoError(t, err)
				for i := range files {
					files[i].Meta.RawFingerprint = "sha256:next"
				}
			}
			unwritable(t, root, files[1].Key)

			got, err := PublishSeries(ctx, files)

			require.Error(t, err)
			assert.ErrorContains(t, err, "2024-02")
			assert.Equal(t, []Outcome{"", ""}, got, "nothing is left published")
			after, rerr := store.Read(janPath)
			if onDisk {
				require.NoError(t, rerr)
				assert.Equal(t, before, after, "January is put back byte for byte")
			} else {
				assert.ErrorIs(t, rerr, fs.ErrNotExist, "January had no file and has none again")
			}
		})
	}
}

func TestPublishSeries_ValidatesEveryMonthBeforeWritingAny(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	files := monthFiles(t)
	files[1].Bars[0].AvailableAt = files[1].Bars[0].Time // not what the policy gives

	got, err := PublishSeries(ctx, files)

	require.ErrorIs(t, err, ErrMalformedData)
	assert.Nil(t, got)
	_, rerr := Read(ctx, files[0].Key)
	assert.ErrorIs(t, rerr, ErrNotFound, "January was not written")
}

func TestPublishSeries_CancelledWritesNothing(t *testing.T) {
	storetest.Root(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	files := monthFiles(t)

	_, err := PublishSeries(ctx, files)

	require.ErrorIs(t, err, context.Canceled)
	_, rerr := Read(context.Background(), files[0].Key)
	assert.ErrorIs(t, rerr, ErrNotFound)
}
