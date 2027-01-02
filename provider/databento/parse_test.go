package databento

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRawSymbol(t *testing.T) {
	assert.Equal(t, "ESH4", RawSymbol(contract(t, "ESH2024")))
	assert.Equal(t, "ESH4", RawSymbol(contract(t, "ESH2014")), "the range of the request tells them apart")
	assert.Equal(t, "MESZ5", RawSymbol(contract(t, "MESZ2025")))
	c := contract(t, "ESH2024")
	c.Month = time.January
	assert.Empty(t, RawSymbol(c))
}

func TestContractRange(t *testing.T) {
	for symbol, want := range map[string][3]string{
		"ESH2024": {"2023-11-30T22:00:00Z", "2023-11-30T00:00:00Z", "2024-03-16T00:00:00Z"},
		"ESM2024": {"2024-02-29T22:00:00Z", "2024-02-29T00:00:00Z", "2024-06-22T00:00:00Z"},
		"ESM2010": {"2010-06-06T00:00:00Z", "2010-06-06T00:00:00Z", "2010-06-19T00:00:00Z"},
		"ESU2010": {"2010-06-06T00:00:00Z", "2010-06-06T00:00:00Z", "2010-09-18T00:00:00Z"},
	} {
		c := contract(t, symbol)

		start, end := ContractRange(c)
		defStart, defEnd := SchemaRange(c, SchemaDefinition)

		assert.Equal(t, want[0], start.Format(time.RFC3339), symbol)
		assert.Equal(t, want[1], defStart.Format(time.RFC3339), symbol)
		assert.Equal(t, want[2], end.Format(time.RFC3339), symbol)
		assert.Equal(t, end, defEnd)
		barStart, _ := SchemaRange(c, SchemaBars)
		assert.Equal(t, start, barStart)
		statusStart, statusEnd := SchemaRange(c, SchemaStatus)
		assert.Equal(t, defStart, statusStart, symbol)
		assert.Equal(t, end, statusEnd, symbol)
	}
}

func parseBody(t *testing.T, schema, body string) (data, error) {
	t.Helper()
	c := contract(t, "ESH2024")
	start, end := SchemaRange(c, schema)
	return parse(c, schema, start, end, []byte(body))
}

func TestParse_KeepsTheRowsUnchanged(t *testing.T) {
	got, err := parseBody(t, SchemaBars, barsBody)

	require.NoError(t, err)
	assert.Equal(t, strings.TrimSuffix(barsHeader, "\n"), got.columns)
	require.Len(t, got.rows, 3)
	assert.Equal(t, strings.TrimSuffix(barNov, "\n"), got.rows[0].text)
	assert.Equal(t, time.Date(2023, 11, 30, 23, 0, 0, 0, time.UTC), got.rows[0].time)
}

func TestParse_ReadsColumnsByName(t *testing.T) {
	body := "symbol,volume,close,low,high,open,ts_event\nESH4,0,2,1,3,2,2023-12-01T00:00:00Z\n"

	got, err := parseBody(t, SchemaBars, body)

	require.NoError(t, err)
	assert.Len(t, got.rows, 1)
}

func TestParse_RefusesMalformedBars(t *testing.T) {
	change := func(old, new string) string { return barsHeader + strings.Replace(barDec, old, new, 1) }
	for name, body := range map[string]string{
		"empty":               "",
		"no rows":             barsHeader,
		"a missing column":    strings.Replace(barsBody, ",volume", ",size", 1),
		"a column twice":      strings.Replace(barsBody, "rtype", "open", 1),
		"no final newline":    strings.TrimSuffix(barsBody, "\n"),
		"a blank line":        barsBody + "\n",
		"field count":         change(",900", ",900,1"),
		"bad price":           change("4586.000000000", "abc"),
		"negative price":      change("4583.250000000", "-1"),
		"excess precision":    change("4586.000000000", "4586.000000001"),
		"fractional volume":   change(",900", ",9.5"),
		"negative volume":     change(",900", ",-9"),
		"huge volume":         change(",900", ",99999999999999999999"),
		"off the hour":        change("00:00:00.000000000Z", "00:30:00.000000000Z"),
		"bad time":            change("2023-12-01T00:00:00.000000000Z", "yesterday"),
		"offset off the hour": change("00.000000000Z", "00+00:30"),
		"offset before range": change("00.000000000Z", "00+03:00"),
		"impossible offset":   change("00.000000000Z", "00+24:00"),
		"no offset":           change("00.000000000Z", "00"),
		"finer than a nano":   change("00.000000000Z", "00.0000000001Z"),
		"comma fraction":      change("00.000000000Z", "00,000Z"),
		"one-digit hour":      change("T00:", "T0:"),
		"before the range":    change("2023-12-01T00", "2023-11-30T21"),
		"after the range":     change("2023-12-01T00", "2024-03-16T00"),
		"contradictory prices and a bad volume": barsHeader + strings.Replace(
			strings.Replace(barDec, "4586.000000000", "4584.500000000", 1), ",900", ",9.5", 1),
		"wrong symbol":        change("ESH4", "ESM4"),
		"an unclosed quote":   change("ESH4", `"ESH4`),
		"a quoted first line": `"` + barsBody,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseBody(t, SchemaBars, body)

			assert.ErrorIs(t, err, ErrMalformedData)
		})
	}
	_, err := parseBody(t, SchemaBars, barsHeader+barNov+strings.Replace(barDec, "ESH4", "ESM4", 1))
	assert.ErrorContains(t, err, "line 3")
	_, err = parseBody(t, "trades", barsBody)
	assert.ErrorIs(t, err, ErrMalformedData)
	_, err = parseBody(t, SchemaBars, "")
	assert.ErrorContains(t, err, "line 1")
	_, err = parseBody(t, SchemaBars, barsHeader)
	assert.ErrorContains(t, err, "line 2")
	_, err = parseBody(t, SchemaDefinition, definitionHeader)
	assert.ErrorContains(t, err, "line 2")
}

func TestParse_KeepsReadableButWrongRows(t *testing.T) {
	highBelowClose := strings.Replace(barDec, "4586.000000000", "4584.500000000", 1)
	lowAboveOpen := strings.Replace(barDec, "4583.250000000", "4584.500000000", 1)
	for name, tc := range map[string]struct {
		rows    []string
		invalid []bool
	}{
		"high below close": {[]string{highBelowClose}, []bool{true}},
		"low above open":   {[]string{lowAboveOpen}, []bool{true}},
		"out of order":     {[]string{barDec, barNov}, []bool{false, false}},
		"repeated":         {[]string{barDec, barDec}, []bool{false, false}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseBody(t, SchemaBars, barsHeader+strings.Join(tc.rows, ""))

			require.NoError(t, err)
			require.Len(t, got.rows, len(tc.rows))
			for i, r := range got.rows {
				assert.Equal(t, strings.TrimSuffix(tc.rows[i], "\n"), r.text)
				assert.Equal(t, tc.invalid[i], r.invalid)
			}
		})
	}
}

func TestParse_NormalizesATimeToUTC(t *testing.T) {
	want := time.Date(2023, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, written := range []string{"2023-12-01T00:00:00+00:00", "2023-11-30T19:00:00-05:00",
		"2023-12-01T05:30:00+05:30", "2023-12-01t00:00:00z", "2023-12-01T00:00:00.0000000000Z"} {
		got, err := parseBody(t, SchemaBars, barsHeader+strings.Replace(barDec, "2023-12-01T00:00:00.000000000Z", written, 1))

		require.NoError(t, err, written)
		assert.Equal(t, want, got.rows[0].time, written)
	}

	// The expiration's date is the one in UTC: this is the 15th.
	_, err := parseBody(t, SchemaDefinition, definitionHeader+
		strings.Replace(definitionRow, "2024-03-15T13:30:00.000000000Z", "2024-03-16T08:30:00+19:00", 1))
	assert.NoError(t, err)
	// And this is the 16th.
	_, err = parseBody(t, SchemaDefinition, definitionHeader+
		strings.Replace(definitionRow, "2024-03-15T13:30:00.000000000Z", "2024-03-15T23:00:00-05:00", 1))
	assert.ErrorIs(t, err, ErrDefinitionMismatch)
}

func TestParse_Definition(t *testing.T) {
	change := func(old, new string) string { return definitionHeader + strings.Replace(definitionRow, old, new, 1) }

	for name, body := range map[string]string{
		"as listed":             definitionBody,
		"written otherwise":     change("50.000000000", "50"),
		"the holiday Thursday":  change("2024-03-15", "2024-03-14"),
		"several rows agreeing": definitionBody + definitionRow,
	} {
		_, err := parseBody(t, SchemaDefinition, body)
		assert.NoError(t, err, name)
	}

	for field, body := range map[string]string{
		"min_price_increment": change("0.250000000", "0.500000000"),
		"unit_of_measure_qty": change("50.000000000", "5.000000000"),
		"currency":            change("USD", "EUR"),
		"expiration":          change("2024-03-15", "2024-03-13"),
	} {
		_, err := parseBody(t, SchemaDefinition, body)
		require.ErrorIs(t, err, ErrDefinitionMismatch, field)
		assert.ErrorContains(t, err, field)
		assert.ErrorContains(t, err, "ESH2024")
	}
	_, err := parseBody(t, SchemaDefinition, definitionBody+strings.Replace(definitionRow, "USD", "EUR", 1))
	assert.ErrorIs(t, err, ErrDefinitionMismatch, "every row must agree")

	for name, body := range map[string]string{
		"no rows":          definitionHeader,
		"raw symbol":       change("ESH4", "ESM4"),
		"bad tick":         change("0.250000000", ""),
		"bad quantity":     change("50.000000000", "1e1"),
		"bad expiration":   change("2024-03-15T13:30:00.000000000Z", ""),
		"missing a column": strings.Replace(definitionBody, "expiration", "expiry", 1),
	} {
		_, err := parseBody(t, SchemaDefinition, body)
		assert.ErrorIs(t, err, ErrMalformedData, name)
	}
}

func TestParse_Status(t *testing.T) {
	for name, body := range map[string]string{"rows": statusBody, "no rows": statusHeader} {
		_, err := parseBody(t, SchemaStatus, body)
		assert.NoError(t, err, name)
	}
	for name, body := range map[string]string{
		"field count":      statusHeader + "2024-01-02T23:00:00Z,7,1,ESH4\n",
		"wrong symbol":     strings.Replace(statusBody, "ESH4", "ESM4", 1),
		"bad time":         statusHeader + "x,7,1,0,ESH4\n",
		"no final newline": strings.TrimSuffix(statusBody, "\n"),
		"a missing column": strings.Replace(statusBody, "reason", "why", 1),
	} {
		_, err := parseBody(t, SchemaStatus, body)
		assert.ErrorIs(t, err, ErrMalformedData, name)
	}
}
