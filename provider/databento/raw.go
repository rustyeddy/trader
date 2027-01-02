package databento

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata"
)

// interval is the raw files': the partitions the hourly bars are kept in.
const interval = "h1"

var (
	// ErrCorrupt reports a stored response or record that is not what was saved.
	ErrCorrupt = errors.New("databento: corrupt stored response")
	// ErrRawConflict reports raw bar months on disk that a download does not have:
	// they would stay behind from another download.
	ErrRawConflict = errors.New("databento: the download does not cover the raw months on disk")
)

// Record describes one billed response kept as received. It holds no key.
type Record struct {
	Dataset   string    `json:"dataset"`
	Schema    string    `json:"databento_schema"`
	Symbol    string    `json:"symbol"`
	RawSymbol string    `json:"raw_symbol"`
	StypeIn   string    `json:"stype_in"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	// Quote is the quoted cost in US dollars, as Databento wrote it.
	Quote    string   `json:"quote_usd"`
	Status   int      `json:"http_status"`
	Warnings []string `json:"warnings"`
	// SHA256 is the response's, which names its file.
	SHA256    string    `json:"response_sha256"`
	Retrieved time.Time `json:"retrieved"`
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SaveResponse keeps one billed response exactly as received, and a record beside
// it. Call it before parsing. A cancelled ctx does not stop it: once Fetch has
// returned, the data is paid for.
func SaveResponse(ctx context.Context, req Request, quote string, retrieved time.Time, resp Response) (Record, error) {
	ctx = context.WithoutCancel(ctx)
	r := Record{
		Dataset: Dataset, Schema: req.Schema, Symbol: req.Contract.Symbol(), RawSymbol: RawSymbol(req.Contract), StypeIn: stypeIn,
		Start: req.Start.UTC(), End: req.End.UTC(), Quote: quote, Status: resp.Status, Warnings: resp.Warnings,
		SHA256: checksum(resp.Body), Retrieved: retrieved.UTC(),
	}
	path, _, err := layout.Response(Source, r.Symbol, r.SHA256)
	if err != nil {
		return Record{}, fmt.Errorf("databento: %w", err)
	}
	if err := keep(ctx, path, resp.Body); err != nil {
		return Record{}, fmt.Errorf("databento: save the response: %w", err)
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		return Record{}, fmt.Errorf("databento: %w", err)
	}
	encoded = append(encoded, '\n')
	// The record is named by its own bytes: two empty responses share a data file
	// and not a record.
	_, path, err = layout.Response(Source, r.Symbol, checksum(encoded))
	if err != nil {
		return Record{}, fmt.Errorf("databento: %w", err)
	}
	if err := keep(ctx, path, encoded); err != nil {
		return Record{}, fmt.Errorf("databento: save the record: %w", err)
	}
	return r, nil
}

// keep writes a file that is never replaced. One already there with the same
// bytes is fine.
func keep(ctx context.Context, path string, data []byte) error {
	err := store.Create(ctx, path, data)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	old, rerr := store.Read(path)
	if rerr != nil {
		return rerr
	}
	if !bytes.Equal(old, data) {
		return fmt.Errorf("%w: %s holds other bytes", ErrCorrupt, path)
	}
	return nil
}

// Stored is a saved response: its record and its bytes.
type Stored struct {
	Record Record
	Body   []byte
}

// records reads every record of a contract's schema, latest retrieved first.
func records(c marketdata.FuturesContract, schema string) ([]Record, error) {
	symbol := c.Symbol()
	// The record path of any hash names the directory.
	_, probe, err := layout.Response(Source, symbol, strings.Repeat("0", sha256.Size*2))
	if err != nil {
		return nil, fmt.Errorf("databento: %w", err)
	}
	files, err := store.List(filepath.Dir(probe))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("databento: %w", err)
	}
	var out []Record
	for _, f := range files {
		if store.IsTemp(f) || filepath.Ext(f) != ".json" {
			continue
		}
		encoded, err := store.Read(f)
		if err != nil {
			return nil, fmt.Errorf("databento: %w", err)
		}
		if _, want, err := layout.Response(Source, symbol, checksum(encoded)); err != nil || want != f {
			return nil, fmt.Errorf("%w: record %s does not match its name", ErrCorrupt, f)
		}
		var r Record
		if err := json.Unmarshal(encoded, &r); err != nil {
			return nil, fmt.Errorf("%w: record %s: %v", ErrCorrupt, f, err)
		}
		if r.Dataset != Dataset || r.Symbol != symbol || r.RawSymbol != RawSymbol(c) {
			return nil, fmt.Errorf("%w: record %s is not of %s", ErrCorrupt, f, symbol)
		}
		// Before the schema is filtered by: a record without one is not skipped.
		if field := invalidField(r, encoded); field != "" {
			return nil, fmt.Errorf("%w: record %s: %s is missing or wrong", ErrCorrupt, f, field)
		}
		if r.Schema == schema {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b Record) int { return b.Retrieved.Compare(a.Retrieved) })
	return out, nil
}

// invalidField names a field of a record that SaveResponse would not have
// written, and is empty when there is none. encoded is the record as stored.
func invalidField(r Record, encoded []byte) string {
	var fields map[string]json.RawMessage
	// warnings is null when there are none, so only its presence can be checked.
	if err := json.Unmarshal(encoded, &fields); err != nil || fields["warnings"] == nil {
		return "warnings"
	}
	switch {
	case r.Schema != SchemaBars && r.Schema != SchemaDefinition && r.Schema != SchemaStatus:
		return "databento_schema"
	case r.StypeIn != stypeIn:
		return "stype_in"
	case r.Start.IsZero():
		return "start"
	case !r.End.After(r.Start):
		return "end"
	case !jsonAmount.MatchString(r.Quote):
		return "quote_usd"
	case r.Status != http.StatusOK && r.Status != http.StatusPartialContent:
		return "http_status"
	case len(r.SHA256) != sha256.Size*2 || strings.Trim(r.SHA256, "0123456789abcdef") != "":
		return "response_sha256"
	case r.Retrieved.IsZero():
		return "retrieved"
	}
	return ""
}

// body reads a record's response and checks it. A missing file is held false.
func body(r Record) (data []byte, held bool, err error) {
	path, _, err := layout.Response(Source, r.Symbol, r.SHA256)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	data, err = store.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("databento: %w", err)
	}
	if checksum(data) != r.SHA256 {
		return nil, false, fmt.Errorf("%w: %s does not match its checksum", ErrCorrupt, path)
	}
	return data, true, nil
}

// FindResponse returns the latest retrieved stored response of c's schema that
// covers [start, end), and false when none is held. A corrupt record or response
// of that schema is an error, whatever range it covers.
func FindResponse(c marketdata.FuturesContract, schema string, start, end time.Time) (Stored, bool, error) {
	return find(c, schema, func(r Record) bool { return !r.Start.After(start) && !r.End.Before(end) })
}

// find returns the latest retrieved held response of c's schema that match
// accepts. Every response of the schema is checked, so a corrupt one is never
// passed over and bought again.
func find(c marketdata.FuturesContract, schema string, match func(Record) bool) (Stored, bool, error) {
	all, err := records(c, schema)
	if err != nil {
		return Stored{}, false, err
	}
	var out Stored
	found := false
	for _, r := range all {
		data, held, err := body(r)
		if err != nil {
			return Stored{}, false, err
		}
		if held && !found && match(r) {
			out, found = Stored{Record: r, Body: data}, true
		}
	}
	return out, found, nil
}

// FindOverlap returns the record of a stored response of c's schema that shares
// any time with [start, end), and false when there is none.
func FindOverlap(c marketdata.FuturesContract, schema string, start, end time.Time) (Record, bool, error) {
	stored, found, err := find(c, schema, func(r Record) bool { return r.Start.Before(end) && start.Before(r.End) })
	return stored.Record, found, err
}

// RawAction is what WriteRaw did to one file.
type RawAction string

// The actions.
const (
	// RawAdded: there was no file.
	RawAdded RawAction = "added"
	// RawChanged: the file differed; what it held is archived as a snapshot.
	RawChanged RawAction = "changed"
	// RawSame: the file already held these bytes and was left alone.
	RawSame RawAction = "same"
)

// RawFile is what WriteRaw did for one file.
type RawFile struct {
	// Path is relative to the data root.
	Path   string
	Rows   int
	Action RawAction
	// Bad counts the bar rows kept although wrong in themselves: contradictory
	// prices, or a time not after that of every row before it in the file. It is a
	// notice to the operator only: the build decides what each row is, and also
	// finds rows at closed hours, which need the calendar. It is 0 for a
	// definition or status file.
	Bad int
}

// rawFile is one file a download is to leave behind.
type rawFile struct {
	path      string
	data, old []byte
	rows      int
	onDisk    bool
	year      int
	month     time.Month
	lines     []string
	// latest is the latest bar time among lines, and bad counts the rows of
	// RawFile.Bad.
	latest time.Time
	bad    int
}

// WriteRaw writes the raw files of one stored response: a month of bars per file,
// or one file of definitions or status messages in the contract month. The rows
// are Databento's, unchanged. The response is parsed and checked first, so one
// with a row that cannot be read or trusted writes nothing. Rows that can be read
// but are wrong (contradictory prices, a repeated or out-of-order hour) are kept
// unchanged and counted (RawFile.Bad).
//
// Bar rows are filed by their UTC month, in the response's order within it. A row
// displaced across a month boundary therefore goes to its own month's file and is
// judged by its position within that month; the stored response keeps the
// original order.
//
// Bytes that are replaced are first archived
// as a snapshot (all bar months joined, or the one file), and if that fails
// nothing is replaced. A bar month on disk that the response lacks is refused
// (ErrRawConflict).
func WriteRaw(ctx context.Context, r Record, response []byte) ([]RawFile, error) {
	c, err := marketdata.ParseFuturesContract(r.Symbol)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	parsed, err := parse(c, r.Schema, r.Start, r.End, response)
	if err != nil {
		return nil, err
	}

	var files []*rawFile
	partition := layout.Partition{Source: Source, Stage: layout.Raw, Instrument: r.Symbol, Year: c.Year, Month: c.Month, Interval: interval}
	if r.Schema == SchemaBars {
		for _, row := range parsed.rows {
			year, month := row.time.Year(), row.time.Month()
			i := slices.IndexFunc(files, func(f *rawFile) bool { return f.year == year && f.month == month })
			if i < 0 {
				partition.Year, partition.Month = year, month
				path, err := partition.Path()
				if err != nil {
					return nil, fmt.Errorf("databento: %w", err)
				}
				i = len(files)
				files = append(files, &rawFile{path: path, year: year, month: month})
			}
			f := files[i]
			f.lines = append(f.lines, row.text)
			if row.invalid || !row.time.After(f.latest) {
				f.bad++
			}
			if row.time.After(f.latest) {
				f.latest = row.time
			}
		}
		slices.SortFunc(files, func(a, b *rawFile) int {
			return cmp.Or(cmp.Compare(a.year, b.year), cmp.Compare(a.month, b.month))
		})
	} else {
		variant := SchemaDefinition
		if r.Schema == SchemaStatus {
			variant = fmt.Sprintf("%s-%s-%s", SchemaStatus, r.Start.Format("20060102"), r.End.Format("20060102"))
		}
		path, err := partition.VariantPath(variant)
		if err != nil {
			return nil, fmt.Errorf("databento: %w", err)
		}
		f := &rawFile{path: path, year: c.Year, month: c.Month}
		for _, row := range parsed.rows {
			f.lines = append(f.lines, row.text)
		}
		files = []*rawFile{f}
	}

	for _, f := range files {
		var b strings.Builder
		fmt.Fprintf(&b, "# schema=%s source=%s dataset=%s databento_schema=%s symbol=%s raw_symbol=%s month=%04d-%02d retrieved=%s\n",
			Schema, Source, r.Dataset, r.Schema, r.Symbol, r.RawSymbol, f.year, int(f.month), r.Retrieved.UTC().Format(time.RFC3339))
		b.WriteString(parsed.columns + "\n")
		for _, line := range f.lines {
			b.WriteString(line + "\n")
		}
		f.data, f.rows = []byte(b.String()), len(f.lines)
		old, err := store.Read(f.path)
		switch {
		case err == nil:
			f.old, f.onDisk = old, true
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("databento: %w", err)
		}
	}
	replaces := slices.ContainsFunc(files, func(f *rawFile) bool { return f.onDisk && !bytes.Equal(f.old, f.data) })

	var old []byte
	if r.Schema == SchemaBars {
		onDisk, err := barMonths(r.Symbol)
		if err != nil {
			return nil, err
		}
		for _, p := range onDisk {
			if !slices.ContainsFunc(files, func(f *rawFile) bool { return f.path == p }) {
				return nil, fmt.Errorf("%w: %s", ErrRawConflict, p)
			}
		}
		for _, p := range onDisk {
			month, err := store.Read(p)
			if err != nil {
				return nil, fmt.Errorf("databento: %w", err)
			}
			old = append(old, month...)
		}
	} else {
		old = files[0].old
	}
	if replaces {
		path, _, err := layout.Snapshot(Source, r.Symbol, checksum(old))
		if err != nil {
			return nil, fmt.Errorf("databento: %w", err)
		}
		if err := keep(ctx, path, old); err != nil {
			return nil, fmt.Errorf("databento: archive the raw files being replaced: %w", err)
		}
	}

	out := make([]RawFile, 0, len(files))
	for _, f := range files {
		action := RawAdded
		switch {
		case f.onDisk && bytes.Equal(f.old, f.data):
			action = RawSame
		case f.onDisk:
			action = RawChanged
		}
		if action != RawSame {
			if err := store.Write(ctx, f.path, f.data); err != nil {
				return out, fmt.Errorf("databento: %w", err)
			}
		}
		out = append(out, RawFile{Path: f.path, Rows: f.rows, Action: action, Bad: f.bad})
	}
	return out, nil
}

// barMonths lists a contract's raw bar months on disk, in month order. The
// definition and status files beside them are not partitions.
func barMonths(symbol string) ([]string, error) {
	dir, err := layout.StageDir(Source, layout.Raw)
	if err != nil {
		return nil, fmt.Errorf("databento: %w", err)
	}
	files, err := store.List(filepath.Join(dir, symbol))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("databento: %w", err)
	}
	var out []string
	for _, f := range files {
		if store.IsTemp(f) {
			continue
		}
		if p, err := layout.Parse(f); err == nil && p.Interval == interval {
			out = append(out, f)
		}
	}
	slices.Sort(out) // YYYY/MM sorts in time order
	return out, nil
}
