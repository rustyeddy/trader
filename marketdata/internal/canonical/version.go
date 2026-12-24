package canonical

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
)

// A trade-price series (Stooq, Alpaca) is published as versions (ADR-098): each
// publication writes the whole series into a new directory that is never changed
// afterwards, and then switches the series' pointer to it in one atomic rename. A
// reader resolves the pointer once (Current) and reads every month from the
// version it names, so it sees one version whole, never a mix, and never a series
// that is missing, whatever a publisher does meanwhile:
//
//	<source>/versions/<SYMBOL>/<interval>/current.json      the pointer
//	<source>/versions/<SYMBOL>/<interval>/<id>/manifest.json the version's files and their SHA-256
//	<source>/versions/<SYMBOL>/<interval>/<id>/<YYYY>/<MM>/<SYMBOL>-<YYYY>-<MM>-<interval>.csv
//
// A series with no pointer is read where its months were before versions,
// <source>/canonical/<SYMBOL>/... (Key.Path), unchanged: OANDA's quote series
// always, and a Stooq series until it is next published. Nothing moves those files.

// Errors, classifiable with errors.Is.
var (
	// ErrVersion reports a pointer or a version that cannot be read as one: a
	// malformed pointer, or a pointer naming a version with no manifest.
	ErrVersion = errors.New("canonical: unusable series version")
	// ErrDigest reports a month of a version whose bytes are not the ones its
	// manifest records: it was changed after it was published. It also
	// satisfies errors.Is(err, ErrMalformedData), so readers treat the month as
	// unreadable, never as data.
	ErrDigest = errors.New("canonical: the file is not the one its version's manifest records")
	// ErrPublishConflict reports that the series' pointer changed between the
	// comparison a publication was based on and its switch: another publisher
	// published first. Nothing was switched.
	ErrPublishConflict = errors.New("canonical: the series was published meanwhile")
)

// The names inside a series' versions directory.
const (
	versionsDir  = "versions"
	pointerName  = "current.json"
	manifestName = "manifest.json"
)

// Series is one series as a reader resolved it: the version it reads, or the
// pre-version layout when Version is empty. It is a value: resolving again is
// what sees a later publication.
type Series struct {
	Source   string
	Symbol   string
	Interval Interval
	// Version is the id of the version the pointer named, empty for a series
	// with no pointer (read at Key.Path).
	Version string
	// digests are the version's manifest, as Current read it once: each month's
	// path in the version and its "sha256:<hex>". Nil for a Series made without
	// Current, whose Read then reads the manifest itself.
	digests map[string]string
}

// pointer is the content of current.json.
type pointer struct {
	Version     string `json:"version"`
	PublishedAt string `json:"published_at"`
}

// manifest is the content of a version's manifest.json, written last: a
// version directory without one is incomplete and is never named by a pointer.
type manifest struct {
	Source   string            `json:"source"`
	Symbol   string            `json:"symbol"`
	Interval string            `json:"interval"`
	Snapshot string            `json:"snapshot,omitempty"`
	Files    map[string]string `json:"files"` // path in the version -> "sha256:<hex>"
}

// seriesDir is <source>/versions/<SYMBOL>/<interval>.
func seriesDir(source, symbol string, interval Interval) (string, error) {
	k := Key{Source: source, Symbol: symbol, Interval: interval, Year: 2000, Month: time.January}
	if err := k.Validate(); err != nil {
		return "", err
	}
	return filepath.Join(source, versionsDir, symbol, string(interval)), nil
}

// Current resolves the series' pointer once. A series with no pointer is
// returned with an empty Version. A pointer that cannot be read, or that names
// a version without a manifest, is ErrVersion: never a fall back to another
// version or layout.
func Current(source, symbol string, interval Interval) (Series, error) {
	s := Series{Source: source, Symbol: symbol, Interval: interval}
	dir, err := seriesDir(source, symbol, interval)
	if err != nil {
		return s, err
	}
	data, err := store.Read(filepath.Join(dir, pointerName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("canonical: %w", err)
	}
	var p pointer
	if err := json.Unmarshal(data, &p); err != nil || p.Version == "" || validVersion(p.Version) != nil {
		return s, fmt.Errorf("%w: %s/%s is not a pointer to a version", ErrVersion, dir, pointerName)
	}
	s.Version = p.Version
	m, err := s.manifest()
	if err != nil {
		return Series{Source: source, Symbol: symbol, Interval: interval}, fmt.Errorf("%s/%s names %s: %w", dir, pointerName, p.Version, err)
	}
	s.digests = m.Files
	return s, nil
}

// Dir is the root-relative directory the series' months are read from: the
// version's directory, or <source>/canonical/<SYMBOL> with no version.
func (s Series) Dir() (string, error) {
	if s.Version == "" {
		base, err := layout.StageDir(s.Source, layout.Canonical)
		if err != nil {
			return "", fmt.Errorf("canonical: %w", err)
		}
		return filepath.Join(base, s.Symbol), nil
	}
	dir, err := seriesDir(s.Source, s.Symbol, s.Interval)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, s.Version), nil
}

// Path is where the series' month k is read: Key.Path without a version, and the
// same <YYYY>/<MM>/<file> inside the version's directory with one. k must be a
// month of this series.
func (s Series) Path(k Key) (string, error) {
	if k.Source != s.Source || k.Symbol != s.Symbol || k.Interval != s.Interval {
		return "", fmt.Errorf("%w: %+v is not a month of %s %s %s", ErrMalformedData, k, s.Source, s.Symbol, s.Interval)
	}
	path, err := k.Path()
	if err != nil || s.Version == "" {
		return path, err
	}
	dir, err := s.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, monthRel(k)), nil
}

// monthRel is <YYYY>/<MM>/<SYMBOL>-<YYYY>-<MM>-<interval>.csv, the part of
// Key.Path under the instrument's directory.
func monthRel(k Key) string {
	name, _ := k.layout().FileName()
	return filepath.Join(fmt.Sprintf("%04d", k.Year), fmt.Sprintf("%02d", int(k.Month)), name)
}

// Read reads the month k of this series, as the package's Read does. A month
// of a version must also be byte for byte the file its manifest records
// (SHA-256 of the bytes already read, so the check costs one hash): one that is
// not, or that the manifest does not list, is ErrDigest and ErrMalformedData.
func (s Series) Read(ctx context.Context, k Key) (File, error) {
	if err := ctx.Err(); err != nil {
		return File{}, err
	}
	path, err := s.Path(k)
	if err != nil {
		return File{}, err
	}
	data, err := store.Read(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return File{}, fmt.Errorf("%w: %s: %w", ErrNotFound, path, err)
		}
		return File{}, fmt.Errorf("canonical: %w", err)
	}
	// A file that is read and refused still says which bytes it was.
	refused := File{Digest: Fingerprint(data)}
	if err := s.checkDigest(k, path, data); err != nil {
		return refused, err
	}
	f, err := Decode(bytes.NewReader(data))
	if err != nil {
		return refused, fmt.Errorf("%s: %w", path, err)
	}
	if f.Key != k {
		return refused, fmt.Errorf("%w: %s: header names %+v, the path names %+v", ErrMalformedData, path, f.Key, k)
	}
	f.Digest = refused.Digest
	return f, nil
}

// checkDigest is nil for a series with no version, and for a month of a version
// whose bytes, data, hash to what the version's manifest records.
func (s Series) checkDigest(k Key, path string, data []byte) error {
	if s.Version == "" {
		return nil
	}
	digests := s.digests
	if digests == nil {
		m, err := s.manifest()
		if err != nil {
			return err
		}
		digests = m.Files
	}
	want, ok := digests[monthRel(k)]
	switch got := Fingerprint(data); {
	case !ok:
		return fmt.Errorf("%w: %w: %s is not in the manifest of %s", ErrMalformedData, ErrDigest, path, s.Version)
	case got != want:
		return fmt.Errorf("%w: %w: %s is %s, the manifest of %s records %s", ErrMalformedData, ErrDigest, path, got, s.Version, want)
	}
	return nil
}

// ReadHeader reads the header of the month k of this series, as the package's
// ReadHeader does. It reads the header lines only, so it does not check the
// file against the manifest (Read does): the inventory's judgement from headers
// is a summary, and Load, audit, a strict build and a rebuild read whole months.
func (s Series) ReadHeader(ctx context.Context, k Key) (Header, error) {
	if err := ctx.Err(); err != nil {
		return Header{}, err
	}
	path, err := s.Path(k)
	if err != nil {
		return Header{}, err
	}
	file, err := store.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Header{}, fmt.Errorf("%w: %s: %w", ErrNotFound, path, err)
		}
		return Header{}, fmt.Errorf("canonical: %w", err)
	}
	defer func() { _ = file.Close() }() // read only: nothing to lose
	d, err := decodeHeader(&lineReader{br: bufio.NewReader(file)})
	if err != nil {
		return Header{}, fmt.Errorf("%s: %w", path, err)
	}
	if d.key != k {
		return Header{}, fmt.Errorf("%w: %s: header names %+v, the path names %+v", ErrMalformedData, path, d.key, k)
	}
	return Header{Key: k, Meta: d.build, Bars: *d.meta.BarCount, Bad: *d.meta.BadCount, FirstBar: d.first, LastBar: d.last}, nil
}

// Months returns the keys of the months this series has, in time order. A
// version's months are those its manifest lists, whether or not each file is
// still there: a month the manifest names and the disk lacks reads as
// ErrNotFound, never as a month the series does not have. Without a version they
// are the files under Key.Path. A series with no files has no months.
func (s Series) Months() ([]Key, error) {
	var rels []string
	if s.Version != "" {
		m, err := s.manifest()
		if err != nil {
			return nil, err
		}
		for rel := range m.Files {
			rels = append(rels, rel)
		}
	} else {
		dir, err := s.Dir()
		if err != nil {
			return nil, err
		}
		files, err := store.List(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("canonical: %w", err)
		}
		for _, file := range files {
			if !store.IsTemp(file) {
				rels = append(rels, strings.TrimPrefix(file, dir+string(filepath.Separator)))
			}
		}
	}
	base, err := layout.StageDir(s.Source, layout.Canonical)
	if err != nil {
		return nil, fmt.Errorf("canonical: %w", err)
	}
	var keys []Key
	for _, rel := range rels {
		// A version mirrors the instrument's canonical directory, so a file in
		// one parses as the same partition would.
		p, err := layout.Parse(filepath.Join(base, s.Symbol, rel))
		switch {
		case err != nil && s.Version != "":
			return nil, fmt.Errorf("%w: %s's manifest lists %q", ErrVersion, s.Version, rel)
		case err != nil || p.Interval != string(s.Interval) || p.Instrument != s.Symbol:
			continue // another interval's months
		}
		keys = append(keys, Key{Source: s.Source, Symbol: s.Symbol, Interval: s.Interval, Year: p.Year, Month: p.Month})
	}
	slices.SortFunc(keys, func(a, b Key) int {
		return time.Date(a.Year, a.Month, 1, 0, 0, 0, 0, time.UTC).Compare(time.Date(b.Year, b.Month, 1, 0, 0, 0, 0, time.UTC))
	})
	return keys, nil
}

// RecordedSnapshots returns, in order and without repeats, the fingerprints of
// the inputs the series' months record they were built from: a version's
// manifest, or for a series with no version the snapshot_fingerprint of each
// month's meta line, read leniently so that a month the codec no longer reads (a
// retired calendar or policy) still names its input. A month whose meta line
// names none adds "". This is what a rebuild is pinned to.
func (s Series) RecordedSnapshots() ([]string, error) {
	if s.Version != "" {
		m, err := s.manifest()
		if err != nil {
			return nil, err
		}
		if m.Snapshot != "" {
			return []string{m.Snapshot}, nil
		}
	}
	months, err := s.Months()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, k := range months {
		fp, err := s.metaSnapshot(k)
		if err != nil {
			return nil, err
		}
		if !seen[fp] {
			seen[fp] = true
			out = append(out, fp)
		}
	}
	slices.Sort(out)
	return out, nil
}

// metaSnapshot is the snapshot_fingerprint a month's meta line names, "" when
// it names none or the file has no meta line in its first lines.
func (s Series) metaSnapshot(k Key) (string, error) {
	path, err := s.Path(k)
	if err != nil {
		return "", err
	}
	file, err := store.Open(path)
	if err != nil {
		return "", fmt.Errorf("canonical: %w", err)
	}
	defer func() { _ = file.Close() }() // read only
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for n := 0; n < 8 && sc.Scan(); n++ {
		line, ok := strings.CutPrefix(sc.Text(), "# meta ")
		if !ok {
			continue
		}
		var m struct {
			SnapshotFingerprint string `json:"snapshot_fingerprint"`
		}
		if json.Unmarshal([]byte(line), &m) != nil {
			return "", nil
		}
		return m.SnapshotFingerprint, nil
	}
	return "", sc.Err()
}

// manifest reads the version's manifest.
func (s Series) manifest() (manifest, error) {
	dir, err := s.Dir()
	if err != nil {
		return manifest{}, err
	}
	data, err := store.Read(filepath.Join(dir, manifestName))
	if err != nil {
		return manifest{}, fmt.Errorf("%w: %s: %w", ErrVersion, s.Version, err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil || m.Files == nil {
		return manifest{}, fmt.Errorf("%w: %s: the manifest cannot be read", ErrVersion, s.Version)
	}
	return m, nil
}

// Versioned lists, in order, the series of a source that have a pointer, as
// [symbol, interval] pairs.
func Versioned(source string) ([][2]string, error) {
	files, err := store.List(filepath.Join(source, versionsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("canonical: %w", err)
	}
	var out [][2]string
	for _, file := range files {
		parts := strings.Split(filepath.ToSlash(file), "/")
		if len(parts) == 5 && parts[4] == pointerName {
			out = append(out, [2]string{parts[2], parts[3]})
		}
	}
	return out, nil
}

// Publication is what PublishVersion did.
type Publication struct {
	// Outcomes are one per file, in order, against the version it replaced:
	// Built for a month it did not have, Unchanged for one from the same build,
	// Replaced otherwise.
	Outcomes []Outcome
	// Version is the version the pointer names afterwards; Previous is the one
	// it named before, empty when it named none. They are equal when nothing was
	// published because every file was already the current version's.
	Version, Previous string
	// Paths are where each file is read from afterwards, root-relative.
	Paths []string
}

// createFile is store.Create; tests replace it to stop a publication part way.
var createFile = store.Create

// switchPointer is the commit point of PublishVersion; tests replace it to stop
// a publication at its switch.
var switchPointer = func(ctx context.Context, path string, fn func(old []byte, exists bool) ([]byte, error)) error {
	return store.Update(ctx, path, fn)
}

// PublishVersion publishes files, every month of one series, as a new version
// of it and switches the series' pointer to that version, unless the series
// read as from already holds exactly these files from the same build (every
// outcome Unchanged), when nothing is written. from is the series as the caller
// resolved it (Current) to compare the files with; if the pointer has moved
// since, nothing is switched (ErrPublishConflict).
//
// The steps, and what an interruption at each leaves:
//
//  1. Incomplete versions of the series (a directory with no manifest, left by
//     an interrupted publication) are removed. This is the recovery.
//  2. Every file is written into a new version directory, then read back and
//     checked byte for byte, then the manifest is written. Interrupted here, the
//     directory has no manifest; no pointer names it, readers keep reading
//     from's version, and the next publication removes it (step 1).
//  3. The pointer is replaced, atomically (a synced temporary file renamed over
//     it). Interrupted before the rename, the new version is complete but not
//     current and readers keep reading from's version; after it, they read the
//     new one. There is no moment with no pointer.
//
// No version that a pointer has named is ever changed or removed, so a reader
// that resolved the old pointer reads it whole even after the switch. The
// version's name is now's UTC time and the start of snapshot, the input's
// fingerprint, which the manifest records.
//
// The store's locks are process-local and it does not sync directories: two
// processes must not publish one series at once (one publisher per series, as
// for every canonical write), and after a power failure the pointer can be the
// one before the switch, which is still a complete version.
func PublishVersion(ctx context.Context, from Series, files []File, snapshot string, now time.Time) (Publication, error) {
	if err := ctx.Err(); err != nil {
		return Publication{}, err
	}
	if len(files) == 0 {
		return Publication{}, fmt.Errorf("%w: no files to publish", ErrMalformedData)
	}
	dir, err := seriesDir(from.Source, from.Symbol, from.Interval)
	if err != nil {
		return Publication{}, err
	}
	encoded := make([][]byte, len(files))
	seen := map[Key]bool{}
	for i, f := range files {
		if f.Key.Source != from.Source || f.Key.Symbol != from.Symbol || f.Key.Interval != from.Interval || seen[f.Key] {
			return Publication{}, fmt.Errorf("%w: the files are not the months of one series", ErrMalformedData)
		}
		seen[f.Key] = true
		if err := f.Validate(); err != nil {
			return Publication{}, err
		}
		var buf bytes.Buffer
		if err := Encode(ctx, &buf, f); err != nil {
			return Publication{}, err
		}
		encoded[i] = buf.Bytes()
	}
	out := Publication{Previous: from.Version}
	same, err := compareVersion(ctx, from, files, &out)
	if err != nil {
		return Publication{}, err
	}
	if same {
		out.Version = from.Version
		for _, f := range files {
			path, err := from.Path(f.Key)
			if err != nil {
				return Publication{}, err
			}
			out.Paths = append(out.Paths, path)
		}
		return out, nil
	}

	if err := removeIncomplete(ctx, dir, from.Version); err != nil {
		return Publication{}, err
	}
	id := now.UTC().Format("20060102T150405.000000000Z")
	if h := strings.TrimPrefix(snapshot, "sha256:"); len(h) >= 12 {
		id += "-" + h[:12]
	}
	if err := validVersion(id); err != nil {
		return Publication{}, err
	}
	next := Series{Source: from.Source, Symbol: from.Symbol, Interval: from.Interval, Version: id}
	man := manifest{Source: from.Source, Symbol: from.Symbol, Interval: string(from.Interval), Snapshot: snapshot, Files: map[string]string{}}
	for i, f := range files {
		path, err := next.Path(f.Key)
		if err != nil {
			return Publication{}, err
		}
		if err := createFile(ctx, path, encoded[i]); err != nil {
			return Publication{}, fmt.Errorf("canonical: publish %s: %w", id, err)
		}
		out.Paths = append(out.Paths, path)
		sum := sha256.Sum256(encoded[i])
		man.Files[monthRel(f.Key)] = "sha256:" + hex.EncodeToString(sum[:])
	}
	next.digests = man.Files // read back against the manifest about to be written
	for i, f := range files {
		got, err := store.Read(out.Paths[i])
		if err != nil {
			return Publication{}, fmt.Errorf("canonical: publish %s: %w", id, err)
		}
		if !bytes.Equal(got, encoded[i]) {
			return Publication{}, fmt.Errorf("%w: %s does not read back as written", ErrMalformedData, out.Paths[i])
		}
		if _, err := next.Read(ctx, f.Key); err != nil {
			return Publication{}, err
		}
	}
	mdata, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return Publication{}, fmt.Errorf("canonical: %w", err)
	}
	if err := createFile(ctx, filepath.Join(dir, id, manifestName), append(mdata, '\n')); err != nil {
		return Publication{}, fmt.Errorf("canonical: publish %s: %w", id, err)
	}

	pdata, err := json.Marshal(pointer{Version: id, PublishedAt: now.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return Publication{}, fmt.Errorf("canonical: %w", err)
	}
	err = switchPointer(ctx, filepath.Join(dir, pointerName), func(old []byte, exists bool) ([]byte, error) {
		var p pointer
		if exists {
			if err := json.Unmarshal(old, &p); err != nil {
				return nil, fmt.Errorf("%w: %s/%s", ErrVersion, dir, pointerName)
			}
		}
		if p.Version != from.Version {
			return nil, fmt.Errorf("%w: it was %q, it is %q", ErrPublishConflict, from.Version, p.Version)
		}
		return append(pdata, '\n'), nil
	})
	if err != nil {
		return Publication{}, fmt.Errorf("canonical: switch to %s: %w", id, err)
	}
	out.Version = id
	return out, nil
}

// compareVersion sets out.Outcomes from the files against from, and reports
// whether they are exactly from's months, every one from the same build.
func compareVersion(ctx context.Context, from Series, files []File, out *Publication) (bool, error) {
	months, err := from.Months()
	if err != nil {
		return false, err
	}
	onDisk := make(map[Key]bool, len(months))
	for _, k := range months {
		onDisk[k] = true
	}
	same := len(months) == len(files)
	out.Outcomes = make([]Outcome, len(files))
	for i, f := range files {
		out.Outcomes[i] = Built
		if !onDisk[f.Key] {
			same = false
			continue
		}
		out.Outcomes[i] = Replaced
		old, err := from.Read(ctx, f.Key)
		switch {
		case errors.Is(err, ErrMalformedData), errors.Is(err, ErrNotFound):
			same = false
			continue
		case err != nil:
			return false, err
		}
		if old.Meta.SameBuild(f.Meta) {
			out.Outcomes[i] = Unchanged
		} else {
			same = false
		}
	}
	return same, nil
}

// removeIncomplete removes the version directories of the series that have no
// manifest, other than current (which a pointer names, so it has one).
func removeIncomplete(ctx context.Context, dir, current string) error {
	subdirs, err := store.Subdirs(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("canonical: %w", err)
	}
	for _, name := range subdirs {
		if name == current || validVersion(name) != nil {
			continue
		}
		ok, err := store.Exists(filepath.Join(dir, name, manifestName))
		if err != nil {
			return err
		}
		if !ok {
			if err := store.Remove(ctx, filepath.Join(dir, name)); err != nil {
				return fmt.Errorf("canonical: remove the incomplete version %s: %w", name, err)
			}
		}
	}
	return nil
}

// validVersion reports whether id can be a version's directory name.
func validVersion(id string) error {
	if id == "" || id[0] == '.' || strings.ContainsAny(id, `/\`) || id == pointerName {
		return fmt.Errorf("%w: version %q", ErrVersion, id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		allowed := c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '-'
		if !allowed {
			return fmt.Errorf("%w: version %q", ErrVersion, id)
		}
	}
	return nil
}
