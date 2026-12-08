package canonical

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

var publishedAt = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// publish resolves the series of files and publishes them as its next version.
func publish(t *testing.T, files []File, snapshot string, at time.Time) Publication {
	t.Helper()
	k := files[0].Key
	from, err := Current(k.Source, k.Symbol, k.Interval)
	require.NoError(t, err)
	got, err := PublishVersion(context.Background(), from, files, snapshot, at)
	require.NoError(t, err)
	return got
}

// current resolves the series of monthFiles.
func current(t *testing.T) Series {
	t.Helper()
	s, err := Current("oanda", "EURUSD", H1)
	require.NoError(t, err)
	return s
}

// rebuilt is files from another build.
func rebuilt(files []File, fingerprint string) []File {
	out := make([]File, len(files))
	for i, f := range files {
		f.Meta.RawFingerprint = fingerprint
		out[i] = f
	}
	return out
}

func TestPublishVersion_PublishesAVersionAndLeavesAnIdenticalBuildAlone(t *testing.T) {
	root := storetest.Root(t)
	files := monthFiles(t)

	first := publish(t, files, "sha256:0123456789abcdef", publishedAt)

	assert.Equal(t, []Outcome{Built, Built}, first.Outcomes)
	assert.Empty(t, first.Previous)
	assert.Equal(t, "20261207T120000.000000000Z-0123456789ab", first.Version)
	s := current(t)
	assert.Equal(t, first.Version, s.Version)
	assert.Equal(t, filepath.Join("oanda", "versions", "EURUSD", "h1", first.Version, "2024", "02", "EURUSD-2024-02-h1.csv"), first.Paths[1])
	months, err := s.Months()
	require.NoError(t, err)
	assert.Equal(t, []Key{files[0].Key, files[1].Key}, months)
	got, err := s.Read(context.Background(), files[1].Key)
	require.NoError(t, err)
	assert.Len(t, got.Bars, 3)
	assert.FileExists(t, filepath.Join(root, "oanda", "versions", "EURUSD", "h1", first.Version, "manifest.json"))
	_, err = Read(context.Background(), files[0].Key)
	assert.ErrorIs(t, err, ErrNotFound, "nothing is written where a series with no version is read")

	again := publish(t, files, "sha256:0123456789abcdef", publishedAt.Add(time.Hour))

	assert.Equal(t, []Outcome{Unchanged, Unchanged}, again.Outcomes)
	assert.Equal(t, first.Version, again.Version, "no new version")
	assert.Equal(t, first.Paths, again.Paths)
	versions, err := store.Subdirs(filepath.Join("oanda", "versions", "EURUSD", "h1"))
	require.NoError(t, err)
	assert.Len(t, versions, 1)
}

func TestPublishVersion_ANewBuildIsANewVersionAndThePreviousOneIsKept(t *testing.T) {
	storetest.Root(t)
	files := monthFiles(t)
	first := publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)
	next := rebuilt(files[1:], "sha256:other") // February only, from another build

	second := publish(t, next, "sha256:bbbbbbbbbbbbbbbb", publishedAt.Add(time.Hour))

	assert.Equal(t, []Outcome{Replaced}, second.Outcomes)
	assert.Equal(t, first.Version, second.Previous)
	months, err := current(t).Months()
	require.NoError(t, err)
	assert.Equal(t, []Key{files[1].Key}, months, "a version is the whole series: January is not carried over")
	old := Series{Source: "oanda", Symbol: "EURUSD", Interval: H1, Version: first.Version}
	f, err := old.Read(context.Background(), files[0].Key)
	require.NoError(t, err, "the previous version stays whole")
	assert.Equal(t, "sha256:abc", f.Meta.RawFingerprint)
}

// TestPublishVersion_AReaderThatResolvedBeforeASwitchReadsOneVersion is a load
// that overlaps a publication: it resolved the series, read January, then the
// series was switched, then it read February. Both months are the version it
// resolved.
func TestPublishVersion_AReaderThatResolvedBeforeASwitchReadsOneVersion(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	files := monthFiles(t)
	publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)

	reader := current(t)
	jan, err := reader.Read(ctx, files[0].Key)
	require.NoError(t, err)
	publish(t, rebuilt(files, "sha256:next"), "sha256:bbbbbbbbbbbbbbbb", publishedAt.Add(time.Hour))
	feb, err := reader.Read(ctx, files[1].Key)
	require.NoError(t, err)

	assert.Equal(t, jan.Meta.RawFingerprint, feb.Meta.RawFingerprint, "one version")
	assert.Equal(t, "sha256:abc", feb.Meta.RawFingerprint)
	after, err := current(t).Read(ctx, files[1].Key)
	require.NoError(t, err)
	assert.Equal(t, "sha256:next", after.Meta.RawFingerprint, "a reader that resolves afterwards reads the new version")
}

// failingCreate makes the n-th store write of a publication fail, as a process
// that stops there would: PublishVersion cleans nothing up on a failure, so what
// it leaves is what an exit at that point leaves.
func failingCreate(t *testing.T, n int) {
	t.Helper()
	calls := 0
	createFile = func(ctx context.Context, path string, data []byte) error {
		calls++
		if calls == n {
			return errors.New("the process stopped here")
		}
		return store.Create(ctx, path, data)
	}
	t.Cleanup(func() { createFile = store.Create })
}

// TestPublishVersion_AnInterruptedSwitchLeavesTheSeriesReadableAndRecovers stops
// a publication at each of its steps: after the first month is written, before
// the manifest, and at the pointer's switch. Each time the series still reads as
// the previous version, whole; the next publication removes what was left
// incomplete and switches.
func TestPublishVersion_AnInterruptedSwitchLeavesTheSeriesReadableAndRecovers(t *testing.T) {
	for name, stop := range map[string]func(t *testing.T){
		"after the first month": func(t *testing.T) { failingCreate(t, 2) },
		"before the manifest":   func(t *testing.T) { failingCreate(t, 3) },
		"at the pointer's switch": func(t *testing.T) {
			switchPointer = func(context.Context, string, func([]byte, bool) ([]byte, error)) error {
				return errors.New("the process stopped here")
			}
			t.Cleanup(func() {
				switchPointer = func(ctx context.Context, path string, fn func([]byte, bool) ([]byte, error)) error {
					return store.Update(ctx, path, fn)
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			ctx := context.Background()
			files := monthFiles(t)
			first := publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)
			stop(t)

			from := current(t)
			_, err := PublishVersion(ctx, from, rebuilt(files, "sha256:next"), "sha256:bbbbbbbbbbbbbbbb", publishedAt.Add(time.Hour))

			require.Error(t, err)
			s := current(t)
			assert.Equal(t, first.Version, s.Version, "the pointer still names the previous version")
			for _, f := range files {
				got, err := s.Read(ctx, f.Key)
				require.NoError(t, err)
				assert.Equal(t, "sha256:abc", got.Meta.RawFingerprint)
			}

			createFile = store.Create
			switchPointer = func(ctx context.Context, path string, fn func([]byte, bool) ([]byte, error)) error {
				return store.Update(ctx, path, fn)
			}
			third := publish(t, rebuilt(files, "sha256:third"), "sha256:cccccccccccccccc", publishedAt.Add(2*time.Hour))

			assert.Equal(t, first.Version, third.Previous)
			got, err := current(t).Read(ctx, files[1].Key)
			require.NoError(t, err)
			assert.Equal(t, "sha256:third", got.Meta.RawFingerprint)
			versions, err := store.Subdirs(filepath.Join("oanda", "versions", "EURUSD", "h1"))
			require.NoError(t, err)
			for _, v := range versions {
				ok, err := store.Exists(filepath.Join("oanda", "versions", "EURUSD", "h1", v, manifestName))
				require.NoError(t, err)
				assert.True(t, ok, "%s: no incomplete version is left", v)
			}
		})
	}
}

// TestPublishVersion_RecoveryRemovesOnlyIncompleteVersions: an abandoned
// directory with no manifest is removed; the current version and a complete
// version that was never switched to are kept.
func TestPublishVersion_RecoveryRemovesOnlyIncompleteVersions(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	files := monthFiles(t)
	first := publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)
	dir := filepath.Join("oanda", "versions", "EURUSD", "h1")
	require.NoError(t, store.Write(ctx, filepath.Join(dir, "20261207T130000.000000000Z-dead", "2024", "01", "EURUSD-2024-01-h1.csv"), []byte("partial")))
	require.NoError(t, store.Write(ctx, filepath.Join(dir, "20261207T140000.000000000Z-orphan", manifestName), []byte("{}\n")))
	// A pointer replacement that stopped before its rename leaves a temporary file.
	require.NoError(t, os.WriteFile(filepath.Join(root, dir, ".current.json.tmp-123"), []byte("{"), 0o644))
	assert.Equal(t, first.Version, current(t).Version, "a stopped pointer write is not the pointer")

	publish(t, rebuilt(files, "sha256:next"), "sha256:bbbbbbbbbbbbbbbb", publishedAt.Add(time.Hour))

	assert.NoDirExists(t, filepath.Join(root, dir, "20261207T130000.000000000Z-dead"))
	assert.DirExists(t, filepath.Join(root, dir, "20261207T140000.000000000Z-orphan"))
	assert.DirExists(t, filepath.Join(root, dir, first.Version))
}

func TestPublishVersion_RefusesToSwitchAPointerThatMoved(t *testing.T) {
	storetest.Root(t)
	files := monthFiles(t)
	stale := current(t) // no version yet
	publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)

	_, err := PublishVersion(context.Background(), stale, rebuilt(files, "sha256:next"), "sha256:bbbbbbbbbbbbbbbb", publishedAt.Add(time.Hour))

	require.ErrorIs(t, err, ErrPublishConflict)
	got, err := current(t).Read(context.Background(), files[0].Key)
	require.NoError(t, err)
	assert.Equal(t, "sha256:abc", got.Meta.RawFingerprint)
}

func TestPublishVersion_RefusesFilesThatAreNotOneSeriesBeforeWriting(t *testing.T) {
	root := storetest.Root(t)
	files := monthFiles(t)
	files[1].Key.Symbol = "GBPUSD"

	_, err := PublishVersion(context.Background(), current(t), files, "", publishedAt)

	require.ErrorIs(t, err, ErrMalformedData)
	assert.NoDirExists(t, filepath.Join(root, "oanda"))
}

func TestCurrent_WithoutAPointerReadsTheLayoutBeforeVersions(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	f := goodFile(t)
	require.NoError(t, Write(ctx, f))

	s := current(t)

	assert.Empty(t, s.Version)
	path, err := s.Path(f.Key)
	require.NoError(t, err)
	want, err := f.Key.Path()
	require.NoError(t, err)
	assert.Equal(t, want, path)
	got, err := s.Read(ctx, f.Key)
	require.NoError(t, err)
	assert.Len(t, got.Bars, len(f.Bars))
	listed, err := Versioned("oanda")
	require.NoError(t, err)
	assert.Empty(t, listed)
}

func TestCurrent_RefusesAPointerItCannotFollow(t *testing.T) {
	ctx := context.Background()
	pointerPath := filepath.Join("oanda", "versions", "EURUSD", "h1", pointerName)
	for name, content := range map[string]string{
		"not JSON":            "{",
		"no version":          `{"version":""}`,
		"a path":              `{"version":"../x"}`,
		"a version not there": `{"version":"20261207T120000.000000000Z-x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			require.NoError(t, store.Write(ctx, pointerPath, []byte(content)))

			_, err := Current("oanda", "EURUSD", H1)

			assert.ErrorIs(t, err, ErrVersion)
		})
	}
}

func TestVersioned_ListsTheSeriesWithAPointer(t *testing.T) {
	storetest.Root(t)
	publish(t, monthFiles(t), "sha256:aaaaaaaaaaaaaaaa", publishedAt)

	got, err := Versioned("oanda")

	require.NoError(t, err)
	assert.Equal(t, [][2]string{{"EURUSD", "h1"}}, got)
}

// TestSeries_AVersionsMonthsAreItsManifests: a month whose file is gone is still
// a month of the version, and reads as ErrNotFound; an unreadable manifest is
// ErrVersion.
func TestSeries_AVersionsMonthsAreItsManifests(t *testing.T) {
	root := storetest.Root(t)
	files := monthFiles(t)
	pub := publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)
	require.NoError(t, os.Remove(filepath.Join(root, pub.Paths[0])))
	s := current(t)

	months, err := s.Months()

	require.NoError(t, err)
	assert.Equal(t, []Key{files[0].Key, files[1].Key}, months, "January is listed though its file is gone")
	_, err = s.Read(context.Background(), files[0].Key)
	assert.ErrorIs(t, err, ErrNotFound)
	snapshots, err := s.RecordedSnapshots()
	require.NoError(t, err)
	assert.Equal(t, []string{"sha256:aaaaaaaaaaaaaaaa"}, snapshots, "from the manifest, though a file is gone")

	require.NoError(t, os.WriteFile(filepath.Join(root, "oanda", "versions", "EURUSD", "h1", pub.Version, manifestName), []byte("{"), 0o644))
	_, err = s.Months()
	assert.ErrorIs(t, err, ErrVersion)
}

// TestSeries_ReadRefusesAFileItsManifestDoesNotRecord: a month changed after
// publication still decodes, but is ErrDigest (and ErrMalformedData), whether the
// series came from Current or was named directly; a series with no version is
// not checked.
func TestSeries_ReadRefusesAFileItsManifestDoesNotRecord(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	files := monthFiles(t)
	pub := publish(t, files, "sha256:aaaaaaaaaaaaaaaa", publishedAt)
	changed := files[0]
	changed.Bars = changed.Bars[1:]
	require.NoError(t, changed.Validate())
	var buf bytes.Buffer
	require.NoError(t, Encode(ctx, &buf, changed))
	require.NoError(t, store.Write(ctx, pub.Paths[0], buf.Bytes()))

	for name, s := range map[string]Series{
		"resolved": current(t),
		"named":    {Source: "oanda", Symbol: "EURUSD", Interval: H1, Version: pub.Version},
	} {
		_, err := s.Read(ctx, files[0].Key)
		assert.ErrorIs(t, err, ErrDigest, name)
		assert.ErrorIs(t, err, ErrMalformedData, name)
		_, err = s.Read(ctx, files[1].Key)
		assert.NoError(t, err, "%s: an untouched month reads", name)
	}

	require.NoError(t, Write(ctx, changed))
	got, err := Read(ctx, changed.Key)
	require.NoError(t, err, "a series with no version has no manifest to check")
	assert.Len(t, got.Bars, 2)
}
