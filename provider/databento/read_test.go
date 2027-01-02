package databento

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/num"
)

// rawSnapshot writes the raw files of barsBody, retrieved at at, and reads them
// back as one snapshot.
func rawSnapshot(t *testing.T, at time.Time) []byte {
	t.Helper()
	storetest.Root(t)
	_, err := WriteRaw(context.Background(), save(t, SchemaBars, barsBody, at), []byte(barsBody))
	require.NoError(t, err)
	data, err := ReadRaw(context.Background(), contract(t, "ESH2024"))
	require.NoError(t, err)
	return data
}

func TestReadRaw_JoinsTheBarMonthsInOrderWithoutTheOtherFiles(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	c := contract(t, "ESH2024")
	_, err := ReadRaw(ctx, c)
	assert.ErrorIs(t, err, ErrNoRaw)

	_, err = WriteRaw(ctx, save(t, SchemaDefinition, definitionBody, retrieved), []byte(definitionBody))
	require.NoError(t, err)
	_, err = ReadRaw(ctx, c)
	assert.ErrorIs(t, err, ErrNoRaw, "a definition is not a bar month")

	_, err = WriteRaw(ctx, save(t, SchemaBars, barsBody, retrieved), []byte(barsBody))
	require.NoError(t, err)
	data, err := ReadRaw(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, read(t, novPath)+read(t, decPath)+read(t, marPath), string(data))
}

func TestParse_MakesOnePartitionPerMonth(t *testing.T) {
	data := rawSnapshot(t, retrieved)

	h, parts, err := Parse(contract(t, "ESH2024"), data)

	require.NoError(t, err)
	assert.Equal(t, retrieved, h.Retrieved)
	require.Len(t, parts, 3)
	for i, want := range []struct {
		year  int
		month time.Month
		path  string
	}{{2023, time.November, novPath}, {2023, time.December, decPath}, {2024, time.March, marPath}} {
		p := parts[i]
		require.NoError(t, p.Validate())
		assert.Equal(t, []any{Source, "ESH2024", "h1", want.year, want.month},
			[]any{p.Source, p.Instrument, p.Interval, p.Year, p.Month})
		assert.Equal(t, "sha256:"+checksum([]byte(read(t, want.path))), p.Fingerprint)
		require.Len(t, p.Rows, 1)
		assert.Equal(t, i+1, p.Rows[0].Row)
		assert.True(t, p.Rows[0].Complete)
	}
	bar := parts[2].Rows[0].Bar
	assert.Equal(t, time.Date(2024, 3, 15, 13, 0, 0, 0, time.UTC), bar.Time)
	assert.True(t, bar.AvailableAt.IsZero())
	assert.Equal(t, int64(5000), bar.Volume)
	assert.Equal(t, num.MustParsePrice("5175"), bar.Trade.Open)
	assert.Equal(t, num.MustParsePrice("5180"), bar.Trade.High)
	assert.Equal(t, num.MustParsePrice("5170"), bar.Trade.Low)
	assert.Equal(t, num.MustParsePrice("5171.5"), bar.Trade.Close)
}

func TestParse_ARowIsCompleteOnceItsHourHasEnded(t *testing.T) {
	data := rawSnapshot(t, time.Date(2024, 3, 15, 13, 59, 59, 0, time.UTC))

	_, parts, err := Parse(contract(t, "ESH2024"), data)

	require.NoError(t, err)
	assert.True(t, parts[0].Rows[0].Complete)
	assert.False(t, parts[2].Rows[0].Complete)
}

func TestParse_Refusals(t *testing.T) {
	data := string(rawSnapshot(t, retrieved))
	march := data[strings.LastIndex(data, "# "):]
	swap := func(old, new string) string {
		require.Contains(t, data, old)
		return strings.Replace(data, old, new, 1)
	}
	for name, text := range map[string]string{
		"empty":                  "",
		"no final newline":       strings.TrimSuffix(data, "\n"),
		"a row before a header":  barNov + data,
		"another schema":         swap("schema=databento-csv-v1", "schema=databento-csv-v2"),
		"another source":         swap("source=databento", "source=alpaca"),
		"another dataset":        swap("dataset=GLBX.MDP3", "dataset=XNAS"),
		"another data schema":    swap("databento_schema=ohlcv-1h", "databento_schema=status"),
		"another symbol":         swap("symbol=ESH2024", "symbol=ESM2024"),
		"another raw symbol":     swap("raw_symbol=ESH4", "raw_symbol=ESM4"),
		"a bad month":            swap("month=2023-11", "month=2023-13"),
		"a missing field":        swap(" retrieved="+retrieved.Format(time.RFC3339), ""),
		"mixed retrieval times":  strings.Replace(data, march, strings.Replace(march, "retrieved=2024-04-01T12", "retrieved=2024-04-02T12", 1), 1),
		"months out of order":    march + data[:len(data)-len(march)],
		"a row in another month": swap("month=2023-12", "month=2024-01"),
		"no column":              swap("volume,symbol", "size,symbol"),
		"an empty month":         swap(barNov, ""),
	} {
		_, _, err := Parse(contract(t, "ESH2024"), []byte(text))
		assert.ErrorIs(t, err, ErrMalformedData, name)
	}

	// ESH2014 is ESH4 too: the symbol and the range keep them apart.
	_, _, err := Parse(contract(t, "ESH2014"), []byte(data))
	assert.ErrorIs(t, err, ErrMalformedData)
	_, _, err = Parse(contract(t, "ESH2014"), []byte(strings.ReplaceAll(data, "symbol=ESH2024", "symbol=ESH2014")))
	assert.ErrorIs(t, err, ErrMalformedData, "outside the contract's range")
}
