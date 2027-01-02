package databento

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

var (
	// ErrMalformedData reports a response that is not the CSV asked for.
	ErrMalformedData = errors.New("databento: malformed data")
	// ErrDefinitionMismatch reports a contract definition that disagrees with
	// Trader's table of roots.
	ErrDefinitionMismatch = errors.New("databento: definition disagrees with Trader's table")
)

// RawSymbol is Databento's name of the contract, CME's: the root, the month code
// and the last digit of the year (ESH2024 is ESH4). It repeats every ten years,
// and the request's date range says which is meant. It is empty when c is not a
// contract.
func RawSymbol(c marketdata.FuturesContract) string {
	symbol := c.Symbol()
	if c.Root.Root == "" || len(symbol) < 4 {
		return ""
	}
	return symbol[:len(symbol)-4] + symbol[len(symbol)-1:]
}

// ContractRange is what is downloaded of a contract's bars, [start, end): from
// the opening of the first trade date of the month of the previous quarterly
// expiry to the end of the last trade date.
//
// start is 22:00 UTC on the day before that month's first day, which includes the
// 18:00 New York opening in standard and in daylight time, and is never before
// DatasetStart.
func ContractRange(c marketdata.FuturesContract) (start, end time.Time) {
	year, month := c.Year, c.Root.ExpiryMonths[len(c.Root.ExpiryMonths)-1]
	if i := slices.Index(c.Root.ExpiryMonths, c.Month); i > 0 {
		month = c.Root.ExpiryMonths[i-1]
	} else {
		year--
	}
	start = time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Add(-2 * time.Hour)
	if start.Before(DatasetStart) {
		start = DatasetStart
	}
	return start, c.LastTradeDate().AddDate(0, 0, 1)
}

// SchemaRange is ContractRange for one schema. Only bars start inside a day. A
// definition request starts at midnight UTC: otherwise Databento leaves out that
// day's snapshot records, and may overstate the cost. Status is asked for by
// whole UTC days.
func SchemaRange(c marketdata.FuturesContract, schema string) (start, end time.Time) {
	start, end = ContractRange(c)
	if schema != SchemaBars {
		start = start.Truncate(24 * time.Hour)
	}
	return start, end
}

// data is a parsed response: its column line and its rows, unchanged and without
// their newlines.
type data struct {
	columns string
	rows    []row
}

// row is one data row. time is the bar's, and zero for the other schemas. invalid
// reports a bar whose high and low do not bound its open and close.
type row struct {
	time    time.Time
	invalid bool
	text    string
}

// wanted are the columns each schema is read by, by name.
var wanted = map[string][]string{
	SchemaBars:       {"ts_event", "open", "high", "low", "close", "volume", "symbol"},
	SchemaDefinition: {"raw_symbol", "min_price_increment", "unit_of_measure_qty", "currency", "expiration", "symbol"},
	SchemaStatus:     {"ts_event", "action", "reason", "trading_event", "symbol"},
}

// parse reads the response to a request of schema for c over [start, end) and
// checks that its rows can be read and trusted. It does not judge them: a bar
// with contradictory prices, a repeated hour or an hour out of order is kept, and
// BuildSeries records it as a bad record. Errors name the line.
func parse(c marketdata.FuturesContract, schema string, start, end time.Time, body []byte) (data, error) {
	names, ok := wanted[schema]
	if !ok {
		return data{}, fmt.Errorf("%w: schema %q", ErrMalformedData, schema)
	}
	text := string(body)
	if text == "" {
		return data{}, fmt.Errorf("%w: line 1: the response is empty", ErrMalformedData)
	}
	lines := strings.Split(text, "\n")
	if last := len(lines) - 1; lines[last] != "" {
		return data{}, fmt.Errorf("%w: line %d does not end with a newline", ErrMalformedData, last+1)
	}
	lines = lines[:len(lines)-1]
	header, err := fields(lines[0])
	if err != nil {
		return data{}, fmt.Errorf("%w: line 1: %v", ErrMalformedData, err)
	}
	column := map[string]int{}
	for i, name := range header {
		if _, dup := column[name]; dup {
			return data{}, fmt.Errorf("%w: line 1: column %q twice", ErrMalformedData, name)
		}
		column[name] = i
	}
	for _, name := range names {
		if _, ok := column[name]; !ok {
			return data{}, fmt.Errorf("%w: line 1: no column %q", ErrMalformedData, name)
		}
	}
	raw := RawSymbol(c)
	out := data{columns: lines[0]}
	for i, line := range lines[1:] {
		n := i + 2
		values, err := fields(line)
		if err != nil {
			return data{}, fmt.Errorf("%w: line %d: %v", ErrMalformedData, n, err)
		}
		if len(values) != len(header) {
			return data{}, fmt.Errorf("%w: line %d has %d fields, want %d", ErrMalformedData, n, len(values), len(header))
		}
		get := func(name string) string { return values[column[name]] }
		if get("symbol") != raw {
			return data{}, fmt.Errorf("%w: line %d is of symbol %q, asked for %q", ErrMalformedData, n, get("symbol"), raw)
		}
		r := row{text: line}
		switch schema {
		case SchemaBars:
			r.time, r.invalid, err = checkBar(get)
			if err == nil && (r.time.Before(start) || !r.time.Before(end)) {
				err = fmt.Errorf("%w: %s is outside the requested range", ErrMalformedData, r.time.Format(time.RFC3339))
			}
		case SchemaDefinition:
			err = checkDefinition(c, raw, get)
		case SchemaStatus:
			_, _, err = stamp(get("ts_event"))
		}
		if err != nil {
			return data{}, fmt.Errorf("line %d: %w", n, err)
		}
		out.rows = append(out.rows, r)
	}
	if len(out.rows) == 0 && schema != SchemaStatus {
		return data{}, fmt.Errorf("%w: line 2: %s has no rows", ErrMalformedData, schema)
	}
	return out, nil
}

// fields splits one CSV line. No field of Databento's spans lines.
func fields(line string) ([]string, error) {
	if line == "" {
		return nil, errors.New("empty line")
	}
	r := csv.NewReader(strings.NewReader(line))
	r.FieldsPerRecord = -1
	return r.Read()
}

// rfc3339 is RFC 3339's date-time, which time.Parse reads more loosely. Its group
// is the fraction of a second.
var rfc3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.(\d+))?(?:[Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

// stamp reads an RFC 3339 time, in UTC. finer reports a fraction of a second
// beyond the nanoseconds a time.Time holds, which is cut from the time.
func stamp(s string) (t time.Time, finer bool, err error) {
	m := rfc3339.FindStringSubmatch(s)
	if m != nil {
		t, err = time.Parse(time.RFC3339Nano, strings.ToUpper(s))
	}
	if m == nil || err != nil {
		return time.Time{}, false, fmt.Errorf("%w: time %q is not RFC 3339", ErrMalformedData, s)
	}
	finer = len(m[1]) > 9 && strings.Trim(m[1][9:], "0") != ""
	return t.UTC(), finer, nil
}

// checkBar reads one hourly bar and returns its time. invalid reports a high or
// low that contradicts the other prices, which is not an error: the row can be
// read.
func checkBar(get func(string) string) (t time.Time, invalid bool, err error) {
	t, finer, err := stamp(get("ts_event"))
	if err != nil {
		return time.Time{}, false, err
	}
	if finer || !t.Equal(t.Truncate(time.Hour)) {
		return time.Time{}, false, fmt.Errorf("%w: %s is not on the hour", ErrMalformedData, get("ts_event"))
	}
	var prices [4]num.Price
	for i, name := range []string{"open", "high", "low", "close"} {
		if prices[i], err = num.ParsePrice(get(name)); err != nil {
			return time.Time{}, false, fmt.Errorf("%w: %s %q: %w", ErrMalformedData, name, get(name), err)
		}
	}
	open, high, low, closing := prices[0], prices[1], prices[2], prices[3]
	invalid = high.Cmp(open) < 0 || high.Cmp(closing) < 0 || low.Cmp(open) > 0 || low.Cmp(closing) > 0
	volume := get("volume")
	if volume == "" || strings.Trim(volume, "0123456789") != "" {
		return time.Time{}, false, fmt.Errorf("%w: volume %q is not a non-negative integer", ErrMalformedData, volume)
	}
	if _, err := strconv.ParseInt(volume, 10, 64); err != nil {
		return time.Time{}, false, fmt.Errorf("%w: volume %q is out of range", ErrMalformedData, volume)
	}
	return t, invalid, nil
}

var decimal = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// checkDefinition checks one definition record against Trader's table.
func checkDefinition(c marketdata.FuturesContract, raw string, get func(string) string) error {
	if get("raw_symbol") != raw {
		return fmt.Errorf("%w: raw_symbol %q, asked for %q", ErrMalformedData, get("raw_symbol"), raw)
	}
	mismatch := func(field, got, want string) error {
		return fmt.Errorf("%w: %s: %s is %s, Trader has %s", ErrDefinitionMismatch, c.Symbol(), field, got, want)
	}
	tick, err := num.ParsePrice(get("min_price_increment"))
	if err != nil {
		return fmt.Errorf("%w: min_price_increment %q: %w", ErrMalformedData, get("min_price_increment"), err)
	}
	if !tick.Equal(c.Root.Tick) {
		return mismatch("min_price_increment", get("min_price_increment"), c.Root.Tick.String())
	}
	// contract_multiplier is not used: CME equity futures leave it unset.
	qty := get("unit_of_measure_qty")
	if !decimal.MatchString(qty) {
		return fmt.Errorf("%w: unit_of_measure_qty %q is not a number", ErrMalformedData, qty)
	}
	if got, ok := new(big.Rat).SetString(qty); !ok || got.Cmp(big.NewRat(int64(c.Root.Multiplier), 1)) != 0 {
		return mismatch("unit_of_measure_qty", qty, strconv.Itoa(c.Root.Multiplier))
	}
	if get("currency") != c.Root.Currency.String() {
		return mismatch("currency", get("currency"), c.Root.Currency.String())
	}
	expiration, _, err := stamp(get("expiration"))
	if err != nil {
		return err
	}
	// The day before covers a third Friday that is an exchange holiday.
	last := c.LastTradeDate()
	if day := expiration.Truncate(24 * time.Hour); !day.Equal(last) && !day.Equal(last.AddDate(0, 0, -1)) {
		return mismatch("expiration", get("expiration"), last.Format(time.DateOnly))
	}
	return nil
}
