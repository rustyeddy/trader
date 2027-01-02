package databento

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// ErrNoRaw reports a contract with no raw bar months.
var ErrNoRaw = errors.New("databento: no raw files")

// headerKeys are the fields of a raw file's first line, in the order WriteRaw
// writes them.
var headerKeys = []string{"schema", "source", "dataset", "databento_schema", "symbol", "raw_symbol", "month", "retrieved"}

// ReadRaw returns the contract's raw bar months joined in month order, each whole
// and unchanged: the snapshot a series is built from. The definition and status
// files are not part of it. A contract with no bar month is ErrNoRaw.
func ReadRaw(ctx context.Context, c marketdata.FuturesContract) ([]byte, error) {
	paths, err := barMonths(c.Symbol())
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoRaw, c.Symbol())
	}
	var buf bytes.Buffer
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := store.Read(p)
		if err != nil {
			return nil, fmt.Errorf("databento: %w", err)
		}
		buf.Write(data)
	}
	return buf.Bytes(), nil
}

// Header is what a snapshot's files say about it.
type Header struct {
	// Retrieved is when the download was made.
	Retrieved time.Time
}

// rawSection is one month of a snapshot: its header line's month and its bytes.
type rawSection struct {
	year  int
	month time.Month
	line  int // the header's line in the snapshot, from 1
	data  []byte
}

// Parse reads the contract's raw months joined as ReadRaw joins them into one h1
// partition per month. Every month must be of c's bars, in month order, with one
// retrieval time and with its rows in that month and inside ContractRange(c)
// (ErrMalformedData). Databento's symbol repeats every ten years, and the Trader
// symbol and the range keep two such contracts apart. A row's time is its
// ts_event and its prices are the trade series; it is complete when its hour had
// ended at the retrieval time. No session or availability rule is applied, and
// rows that are wrong (contradictory prices, a repeated or out-of-order hour) are
// passed on in the partitions for BuildSeries to classify. A
// partition's fingerprint is its month's bytes; row numbers count data rows
// across the snapshot.
func Parse(c marketdata.FuturesContract, data []byte) (Header, []marketdata.SourcePartition, error) {
	var h Header
	fail := func(line int, format string, args ...any) (Header, []marketdata.SourcePartition, error) {
		return Header{}, nil, fmt.Errorf("%w: line %d: %s", ErrMalformedData, line, fmt.Sprintf(format, args...))
	}
	if len(data) == 0 {
		return fail(1, "the snapshot is empty")
	}
	if data[len(data)-1] != '\n' {
		return fail(bytes.Count(data, []byte("\n"))+1, "does not end with a newline")
	}
	var sections []rawSection
	offset := 0
	for n, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(line, []byte("# ")) {
			year, month, retrieved, err := parseHeader(c, strings.TrimSuffix(string(line), "\n"))
			if err != nil {
				return fail(n+1, "%v", err)
			}
			if k := len(sections); k == 0 {
				h.Retrieved = retrieved
			} else {
				prev := sections[k-1]
				if !retrieved.Equal(h.Retrieved) {
					return fail(n+1, "a month of the download retrieved %s among those of %s: download again",
						retrieved.Format(time.RFC3339), h.Retrieved.Format(time.RFC3339))
				}
				if !time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).After(time.Date(prev.year, prev.month, 1, 0, 0, 0, 0, time.UTC)) {
					return fail(n+1, "%04d-%02d is not after the month before", year, int(month))
				}
			}
			sections = append(sections, rawSection{year: year, month: month, line: n + 1, data: data[offset : offset+len(line)]})
		} else {
			if len(sections) == 0 {
				return fail(n+1, "comes before a header")
			}
			s := &sections[len(sections)-1]
			s.data = s.data[:len(s.data)+len(line)]
		}
		offset += len(line)
	}

	start, end := ContractRange(c)
	parts := make([]marketdata.SourcePartition, 0, len(sections))
	row := 0
	for _, s := range sections {
		_, body, _ := bytes.Cut(s.data, []byte("\n"))
		parsed, err := parse(c, SchemaBars, start, end, body)
		if err != nil {
			return Header{}, nil, fmt.Errorf("%04d-%02d, whose header is line %d: %w", s.year, int(s.month), s.line, err)
		}
		names, err := fields(parsed.columns)
		if err != nil {
			return fail(s.line+1, "%v", err)
		}
		column := map[string]int{}
		for i, name := range names {
			column[name] = i
		}
		p := marketdata.SourcePartition{Source: Source, Instrument: c.Symbol(), Interval: interval,
			Year: s.year, Month: s.month, Fingerprint: "sha256:" + checksum(s.data)}
		for i, r := range parsed.rows {
			line := s.line + 2 + i
			if r.time.Year() != s.year || r.time.Month() != s.month {
				return fail(line, "%s is not in %04d-%02d", r.time.Format(time.RFC3339), s.year, int(s.month))
			}
			bar, err := barOf(r, column)
			if err != nil {
				return fail(line, "%v", err)
			}
			bar.Instrument = c.Symbol()
			row++
			p.Rows = append(p.Rows, marketdata.SourceRow{Row: row, Bar: bar, Complete: !h.Retrieved.Before(r.time.Add(time.Hour))})
		}
		parts = append(parts, p)
	}
	return h, parts, nil
}

// barOf maps a checked row to a bar, reading its columns by name.
func barOf(r row, column map[string]int) (marketdata.Bar, error) {
	values, err := fields(r.text)
	if err != nil {
		return marketdata.Bar{}, err
	}
	var prices [4]num.Price
	for i, name := range []string{"open", "high", "low", "close"} {
		if prices[i], err = num.ParsePrice(values[column[name]]); err != nil {
			return marketdata.Bar{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	volume, err := strconv.ParseInt(values[column["volume"]], 10, 64)
	if err != nil {
		return marketdata.Bar{}, fmt.Errorf("volume: %w", err)
	}
	return marketdata.Bar{Time: r.time, Volume: volume,
		Trade: marketdata.OHLC{Open: prices[0], High: prices[1], Low: prices[2], Close: prices[3]}}, nil
}

// parseHeader reads a raw file's first line and checks that it is of c's bars.
func parseHeader(c marketdata.FuturesContract, line string) (year int, month time.Month, retrieved time.Time, err error) {
	parts := strings.Split(strings.TrimPrefix(line, "# "), " ")
	if len(parts) != len(headerKeys) {
		return 0, 0, time.Time{}, fmt.Errorf("a header has the fields %s", strings.Join(headerKeys, ", "))
	}
	got := map[string]string{}
	for i, part := range parts {
		key, value, ok := strings.Cut(part, "=")
		if !ok || key != headerKeys[i] {
			return 0, 0, time.Time{}, fmt.Errorf("header field %q, want %s=", part, headerKeys[i])
		}
		got[key] = value
	}
	for _, want := range [][2]string{
		{"schema", Schema}, {"source", Source}, {"dataset", Dataset}, {"databento_schema", SchemaBars},
		{"symbol", c.Symbol()}, {"raw_symbol", RawSymbol(c)},
	} {
		if got[want[0]] != want[1] {
			return 0, 0, time.Time{}, fmt.Errorf("header %s %q, want %q", want[0], got[want[0]], want[1])
		}
	}
	m, err := time.Parse("2006-01", got["month"])
	if err != nil {
		return 0, 0, time.Time{}, fmt.Errorf("header month %q is not YYYY-MM", got["month"])
	}
	at, err := time.Parse(time.RFC3339, got["retrieved"])
	if err != nil {
		return 0, 0, time.Time{}, fmt.Errorf("header retrieved %q is not RFC 3339", got["retrieved"])
	}
	return m.Year(), m.Month(), at.UTC(), nil
}
