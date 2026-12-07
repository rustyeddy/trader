package alpaca

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// The raw files.
const (
	// Schema names the raw format, in each file's first line.
	Schema = "alpaca-bars-v1"
	// Variant is the raw files' name suffix: the feed and the adjustment.
	Variant = "sip-split-dividend"
	// columns is each file's second line.
	columns = "t,o,h,l,c,v,n,vw"
	// interval is the only one kept.
	interval = "d1"
)

var (
	// ErrMalformedData reports raw bytes that are not this format, or that are not
	// one download.
	ErrMalformedData = errors.New("alpaca: malformed raw data")
	// ErrNoRaw reports a symbol with no raw files of this feed and adjustment.
	ErrNoRaw = errors.New("alpaca: no raw files")
	// ErrIncomplete reports a bar that is not final at the retrieval time.
	ErrIncomplete = errors.New("alpaca: bar not final")
	// ErrRawConflict reports raw months on disk that a download does not have:
	// they would stay behind from another download.
	ErrRawConflict = errors.New("alpaca: the download does not cover the raw months on disk")
)

// RawAction is what WriteRaw did to one month's file.
type RawAction string

// The actions.
const (
	// RawAdded: there was no file.
	RawAdded RawAction = "added"
	// RawChanged: the file's bars differed (a revision, a new session).
	RawChanged RawAction = "changed"
	// RawSame: the bars were the same; the retrieval time was rewritten.
	RawSame RawAction = "same"
)

// RawMonth is what WriteRaw did for one month.
type RawMonth struct {
	Year  int
	Month time.Month
	// Path is relative to the data root.
	Path   string
	Bars   int
	Action RawAction
}

// RawPath is the root-relative path of a symbol's raw month of this feed and
// adjustment.
func RawPath(symbol string, year int, month time.Month) (string, error) {
	return layout.Partition{Source: Source, Stage: layout.Raw, Instrument: symbol, Year: year, Month: month, Interval: interval}.VariantPath(Variant)
}

// SessionDate returns the New York session date of a bar stamp, as UTC midnight.
// Alpaca stamps a daily bar at midnight New York, 05:00Z in standard time and
// 04:00Z in daylight time; any other stamp is ErrMalformedData.
func SessionDate(stamp string) (time.Time, time.Time, error) {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil || !strings.HasSuffix(stamp, "Z") {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: stamp %q is not RFC 3339 UTC", ErrMalformedData, stamp)
	}
	if h := t.Hour(); h != 4 && h != 5 || t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: stamp %s is not midnight New York", ErrMalformedData, stamp)
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), t, nil
}

// WriteRaw keeps one download of symbol, retrieved at retrieved, as its raw
// months: every month the bars touch is written whole, and every file records
// the retrieval time. Every bar must be complete at retrieved (ErrIncomplete) and
// stamped as SessionDate expects, in time order. A month on disk that the download
// lacks is refused (ErrRawConflict). All is checked before anything is written; a
// failure while writing leaves months of two downloads, which ReadRaw refuses
// until a download succeeds.
func WriteRaw(ctx context.Context, symbol string, retrieved time.Time, bars []Bar) ([]RawMonth, error) {
	if len(bars) == 0 {
		return nil, fmt.Errorf("%w: no bars for %s", ErrMalformedData, symbol)
	}
	retrieved = retrieved.UTC().Truncate(time.Second)
	type month struct {
		year  int
		month time.Month
		rows  []string
	}
	var months []*month
	var prev time.Time
	for _, b := range bars {
		date, stamp, err := SessionDate(b.T)
		if err != nil {
			return nil, err
		}
		if !stamp.After(prev) {
			return nil, fmt.Errorf("%w: bar %s does not follow %s", ErrMalformedData, b.T, prev.Format(time.RFC3339))
		}
		prev = stamp
		if retrieved.Before(stamp.Add(FinalAfter)) {
			return nil, fmt.Errorf("%w: %s at %s", ErrIncomplete, b.T, retrieved.Format(time.RFC3339))
		}
		fields := []string{b.T, b.O, b.H, b.L, b.C, b.V, b.N, b.VW}
		for _, f := range fields {
			if strings.ContainsAny(f, ",\r\n") {
				return nil, fmt.Errorf("%w: field %q", ErrMalformedData, f)
			}
		}
		n := len(months) - 1
		if n < 0 || months[n].year != date.Year() || months[n].month != date.Month() {
			months = append(months, &month{year: date.Year(), month: date.Month()})
			n++
		}
		months[n].rows = append(months[n].rows, strings.Join(fields, ","))
	}
	onDisk, err := rawPaths(symbol)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	paths := make([]string, len(months))
	for i, m := range months {
		if paths[i], err = RawPath(symbol, m.year, m.month); err != nil {
			return nil, fmt.Errorf("alpaca: %w", err)
		}
		have[paths[i]] = true
	}
	for _, p := range onDisk {
		if !have[p] {
			return nil, fmt.Errorf("%w: %s", ErrRawConflict, p)
		}
	}
	out := make([]RawMonth, 0, len(months))
	for i, m := range months {
		header := fmt.Sprintf("# schema=%s source=%s symbol=%s timeframe=%s feed=%s adjustment=%s year=%04d month=%02d retrieved=%s\n",
			Schema, Source, symbol, Timeframe, Feed, Adjustment, m.year, int(m.month), retrieved.Format(time.RFC3339))
		body := strings.Join(m.rows, "\n") + "\n"
		action := RawAdded
		old, err := store.Read(paths[i])
		switch {
		case err == nil:
			action = RawChanged
			if _, rest, ok := bytes.Cut(old, []byte("\n")); ok && string(rest) == columns+"\n"+body {
				action = RawSame
			}
		case !errors.Is(err, fs.ErrNotExist):
			return out, fmt.Errorf("alpaca: %w", err)
		}
		if err := store.Write(ctx, paths[i], []byte(header+columns+"\n"+body)); err != nil {
			return out, fmt.Errorf("alpaca: %w", err)
		}
		out = append(out, RawMonth{Year: m.year, Month: m.month, Path: paths[i], Bars: len(m.rows), Action: action})
	}
	return out, nil
}

// rawPaths lists a symbol's raw months of this feed and adjustment, in month
// order. Any other file (the IEX partitions) is left alone.
func rawPaths(symbol string) ([]string, error) {
	dir, err := layout.StageDir(Source, layout.Raw)
	if err != nil {
		return nil, fmt.Errorf("alpaca: %w", err)
	}
	files, err := store.List(filepath.Join(dir, symbol))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("alpaca: %w", err)
	}
	suffix := "-" + interval + "-" + Variant + ".csv"
	var out []string
	for _, f := range files {
		if store.IsTemp(f) || !strings.HasSuffix(f, suffix) {
			continue
		}
		parts := strings.Split(filepath.ToSlash(f), "/")
		y, yerr := strconv.Atoi(parts[len(parts)-3])
		m, merr := strconv.Atoi(parts[len(parts)-2])
		want := ""
		if yerr == nil && merr == nil && m >= 1 && m <= 12 {
			want, _ = RawPath(symbol, y, time.Month(m))
		}
		if want != f {
			return nil, fmt.Errorf("%w: %s is not where a raw month of %s belongs", ErrMalformedData, f, symbol)
		}
		out = append(out, f)
	}
	slices.Sort(out) // YYYY/MM sorts in time order
	return out, nil
}

// ReadRaw returns a symbol's raw months, joined in month order: the bytes of one
// download, its snapshot. It does not check them; Parse does.
func ReadRaw(ctx context.Context, symbol string) ([]byte, error) {
	paths, err := rawPaths(symbol)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: %s of feed %s, adjustment %s", ErrNoRaw, symbol, Feed, Adjustment)
	}
	var buf bytes.Buffer
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := store.Read(p)
		if err != nil {
			return nil, fmt.Errorf("alpaca: %w", err)
		}
		buf.Write(data)
	}
	return buf.Bytes(), nil
}

// Header is what a snapshot's files say about it.
type Header struct {
	Symbol, Feed, Adjustment string
	// Retrieved is when the download was made.
	Retrieved time.Time
}

// Parse reads raw months joined as ReadRaw joins them into one partition per
// month. Every month must name symbol, Feed, Adjustment and the same retrieval
// time, in month order, with its rows in that month (ErrMalformedData). A row's
// time is its session date (SessionDate) at UTC midnight; it is complete when it
// was final at the retrieval time. A price or volume that cannot be represented
// exactly is passed on as Unrepresentable. A partition's fingerprint is its
// month's bytes; row numbers count data rows across the snapshot.
func Parse(symbol string, data []byte) (Header, []marketdata.SourcePartition, error) {
	var h Header
	lines := bytes.SplitAfter(data, []byte("\n"))
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}
	var parts []marketdata.SourcePartition
	var section []byte
	row := 0
	flush := func() {
		if n := len(parts); n > 0 {
			sum := sha256.Sum256(section)
			parts[n-1].Fingerprint = "sha256:" + hex.EncodeToString(sum[:])
		}
		section = nil
	}
	for i := 0; i < len(lines); i++ {
		line := string(lines[i])
		if !strings.HasSuffix(line, "\n") {
			return Header{}, nil, fmt.Errorf("%w: line %d does not end with a newline", ErrMalformedData, i+1)
		}
		text := strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(text, "# ") {
			flush()
			year, month, retrieved, err := parseHeader(symbol, text)
			if err != nil {
				return Header{}, nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			if len(parts) == 0 {
				h = Header{Symbol: symbol, Feed: Feed, Adjustment: Adjustment, Retrieved: retrieved}
			} else if !retrieved.Equal(h.Retrieved) {
				return Header{}, nil, fmt.Errorf("%w: line %d: a month of the download retrieved %s among those of %s: download again",
					ErrMalformedData, i+1, retrieved.Format(time.RFC3339), h.Retrieved.Format(time.RFC3339))
			}
			if n := len(parts); n > 0 && !time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).After(time.Date(parts[n-1].Year, parts[n-1].Month, 1, 0, 0, 0, 0, time.UTC)) {
				return Header{}, nil, fmt.Errorf("%w: line %d: %04d-%02d is not after the month before", ErrMalformedData, i+1, year, int(month))
			}
			if i+1 >= len(lines) || string(lines[i+1]) != columns+"\n" {
				return Header{}, nil, fmt.Errorf("%w: line %d is not %s", ErrMalformedData, i+2, columns)
			}
			section = append(section, lines[i]...)
			section = append(section, lines[i+1]...)
			i++
			parts = append(parts, marketdata.SourcePartition{Source: Source, Instrument: symbol, Interval: interval, Year: year, Month: month})
			continue
		}
		if len(parts) == 0 {
			return Header{}, nil, fmt.Errorf("%w: line %d comes before a header", ErrMalformedData, i+1)
		}
		row++
		r, err := parseRow(symbol, text, h.Retrieved)
		if err != nil {
			return Header{}, nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		p := &parts[len(parts)-1]
		if r.Bar.Time.Year() != p.Year || r.Bar.Time.Month() != p.Month {
			return Header{}, nil, fmt.Errorf("%w: line %d is dated %s, not in %04d-%02d", ErrMalformedData, i+1,
				r.Bar.Time.Format(time.DateOnly), p.Year, int(p.Month))
		}
		r.Row = row
		p.Rows = append(p.Rows, r)
		section = append(section, lines[i]...)
	}
	flush()
	if len(parts) == 0 {
		return Header{}, nil, fmt.Errorf("%w: no months", ErrMalformedData)
	}
	for _, p := range parts {
		if len(p.Rows) == 0 {
			return Header{}, nil, fmt.Errorf("%w: %04d-%02d has no bars", ErrMalformedData, p.Year, int(p.Month))
		}
	}
	return h, parts, nil
}

// parseHeader reads a month's first line.
func parseHeader(symbol, line string) (int, time.Month, time.Time, error) {
	fields := strings.Fields(strings.TrimPrefix(line, "# "))
	want := []string{"schema", "source", "symbol", "timeframe", "feed", "adjustment", "year", "month", "retrieved"}
	if len(fields) != len(want) {
		return 0, 0, time.Time{}, fmt.Errorf("%w: header %q", ErrMalformedData, line)
	}
	v := map[string]string{}
	for i, f := range fields {
		key, value, ok := strings.Cut(f, "=")
		if !ok || key != want[i] {
			return 0, 0, time.Time{}, fmt.Errorf("%w: header %q: field %d is not %s", ErrMalformedData, line, i+1, want[i])
		}
		v[key] = value
	}
	for key, value := range map[string]string{"schema": Schema, "source": Source, "symbol": symbol, "timeframe": Timeframe, "feed": Feed, "adjustment": Adjustment} {
		if v[key] != value {
			return 0, 0, time.Time{}, fmt.Errorf("%w: header has %s=%s, want %s", ErrMalformedData, key, v[key], value)
		}
	}
	year, yerr := strconv.Atoi(v["year"])
	month, merr := strconv.Atoi(v["month"])
	retrieved, rerr := time.Parse(time.RFC3339, v["retrieved"])
	if yerr != nil || merr != nil || rerr != nil || len(v["year"]) != 4 || len(v["month"]) != 2 || month < 1 || month > 12 {
		return 0, 0, time.Time{}, fmt.Errorf("%w: header %q: year, month or retrieved", ErrMalformedData, line)
	}
	return year, time.Month(month), retrieved.UTC(), nil
}

// parseRow reads one data row.
func parseRow(symbol, line string, retrieved time.Time) (marketdata.SourceRow, error) {
	f := strings.Split(line, ",")
	if len(f) != 8 {
		return marketdata.SourceRow{}, fmt.Errorf("%w: %d fields, want 8", ErrMalformedData, len(f))
	}
	date, stamp, err := SessionDate(f[0])
	if err != nil {
		return marketdata.SourceRow{}, err
	}
	r := marketdata.SourceRow{Complete: !retrieved.Before(stamp.Add(FinalAfter)), Bar: marketdata.Bar{Instrument: symbol, Time: date}}
	var prices [4]num.Price
	for k := range prices {
		p, err := num.ParsePrice(f[1+k])
		switch {
		case errors.Is(err, num.ErrPrecision), errors.Is(err, num.ErrRange), errors.Is(err, num.ErrNegative):
			r.Unrepresentable = true
		case err != nil:
			return marketdata.SourceRow{}, fmt.Errorf("%w: price %q: %w", ErrMalformedData, f[1+k], err)
		}
		prices[k] = p
	}
	if f[5] == "" || strings.Trim(f[5], "0123456789") != "" {
		if _, ferr := strconv.ParseFloat(f[5], 64); ferr != nil {
			return marketdata.SourceRow{}, fmt.Errorf("%w: volume %q is not a number", ErrMalformedData, f[5])
		}
		r.Unrepresentable = true // a fraction or an exponent
	}
	volume, verr := strconv.ParseInt(f[5], 10, 64)
	if verr != nil {
		r.Unrepresentable = true
	}
	if r.Unrepresentable {
		return r, nil
	}
	r.Bar.Volume = volume
	r.Bar.Trade = marketdata.OHLC{Open: prices[0], High: prices[1], Low: prices[2], Close: prices[3]}
	return r, nil
}
