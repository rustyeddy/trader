package databento

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/marketdata/layout"
	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

var retrieved = time.Date(2024, 4, 1, 12, 0, 0, 0, time.UTC)

const (
	novPath = "databento/raw/ESH2024/2023/11/ESH2024-2023-11-h1.csv"
	decPath = "databento/raw/ESH2024/2023/12/ESH2024-2023-12-h1.csv"
	marPath = "databento/raw/ESH2024/2024/03/ESH2024-2024-03-h1.csv"
)

func save(t *testing.T, schema, body string, at time.Time) Record {
	t.Helper()
	c := contract(t, "ESH2024")
	start, end := SchemaRange(c, schema)
	r, err := SaveResponse(context.Background(), Request{Contract: c, Schema: schema, Start: start, End: end},
		"0.5", at, Response{Body: []byte(body), Status: 200, Warnings: []string{"degraded"}})
	require.NoError(t, err)
	return r
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := store.Read(path)
	require.NoError(t, err)
	return string(data)
}

func list(t *testing.T, dir string) []string {
	t.Helper()
	files, err := store.List(dir)
	if err != nil {
		return nil
	}
	return files
}

func TestSaveResponse_KeepsTheBytesAndARecord(t *testing.T) {
	storetest.Root(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)

	r, err := SaveResponse(ctx, Request{Contract: c, Schema: SchemaBars, Start: start, End: end}, "1.250",
		retrieved, Response{Body: []byte("not even CSV"), Status: 206, Warnings: []string{"w"}})

	require.NoError(t, err, "a cancelled context does not lose paid data")
	path, _, err := layout.Response(Source, "ESH2024", checksum([]byte("not even CSV")))
	require.NoError(t, err)
	assert.Equal(t, "not even CSV", read(t, path))
	files := list(t, "databento/responses/ESH2024")
	require.Len(t, files, 2)
	var recordPath string
	for _, f := range files {
		if filepath.Ext(f) == ".json" {
			recordPath = f
		}
	}
	encoded := read(t, recordPath)
	assert.Equal(t, checksum([]byte(encoded))+".json", filepath.Base(recordPath))
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(encoded), &got))
	assert.Equal(t, map[string]any{
		"dataset": "GLBX.MDP3", "databento_schema": "ohlcv-1h", "symbol": "ESH2024", "raw_symbol": "ESH4",
		"stype_in": "raw_symbol", "start": "2023-11-30T22:00:00Z", "end": "2024-03-16T00:00:00Z", "quote_usd": "1.250",
		"http_status": float64(206), "warnings": []any{"w"}, "response_sha256": r.SHA256, "retrieved": "2024-04-01T12:00:00Z",
	}, got)
}

func TestSaveResponse_TwoEmptyResponsesDoNotCollide(t *testing.T) {
	storetest.Root(t)

	save(t, SchemaStatus, statusHeader, retrieved)
	save(t, SchemaStatus, statusHeader, retrieved)
	save(t, SchemaStatus, statusHeader, retrieved.Add(time.Hour))

	assert.Len(t, list(t, "databento/responses/ESH2024"), 3, "one data file, two records")
}

func TestFindResponse(t *testing.T) {
	storetest.Root(t)
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)

	_, held, err := FindResponse(c, SchemaBars, start, end)
	require.NoError(t, err)
	assert.False(t, held)

	save(t, SchemaBars, barsBody, retrieved)
	later := save(t, SchemaBars, barsHeader+barDec, retrieved.Add(time.Hour))

	got, held, err := FindResponse(c, SchemaBars, start, end)
	require.NoError(t, err)
	require.True(t, held)
	assert.Equal(t, later.SHA256, got.Record.SHA256, "the latest retrieved")
	assert.Equal(t, barsHeader+barDec, string(got.Body))
	_, held, err = FindResponse(c, SchemaBars, start, end.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, held, "not covered")
	_, held, err = FindResponse(c, SchemaDefinition, start, end)
	require.NoError(t, err)
	assert.False(t, held, "another schema")

	path, _, err := layout.Response(Source, "ESH2024", later.SHA256)
	require.NoError(t, err)
	require.NoError(t, store.Remove(context.Background(), path))
	got, held, err = FindResponse(c, SchemaBars, start, end)
	require.NoError(t, err)
	require.True(t, held, "the earlier one still has its data")
	assert.Equal(t, barsBody, string(got.Body))

	require.NoError(t, store.Write(context.Background(), path, []byte("tampered")))
	_, _, err = FindResponse(c, SchemaBars, start, end)
	assert.ErrorIs(t, err, ErrCorrupt)
}

func TestFindResponse_ACorruptRecordIsAnError(t *testing.T) {
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)
	for name, content := range map[string]struct{ name, data string }{
		"wrong name": {strings.Repeat("a", 64), "{}\n"},
		"not JSON":   {checksum([]byte("x")), "x"},
		"not ours":   {checksum([]byte("{}\n")), "{}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			require.NoError(t, store.Write(context.Background(), "databento/responses/ESH2024/"+content.name+".json", []byte(content.data)))

			_, _, err := FindResponse(c, SchemaBars, start, end)

			assert.ErrorIs(t, err, ErrCorrupt)
		})
	}
}

func TestFindResponse_ACorruptResponseIsAnErrorWhateverItCovers(t *testing.T) {
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)
	for name, tc := range map[string]struct {
		end time.Time
		at  time.Time
	}{
		"an earlier live response that no longer covers": {start.Add(48 * time.Hour), retrieved},
		"an older one behind a usable one":               {end, retrieved.Add(-time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			r, err := SaveResponse(context.Background(), Request{Contract: c, Schema: SchemaBars, Start: start, End: tc.end},
				"1", tc.at, Response{Body: []byte("old"), Status: 200})
			require.NoError(t, err)
			save(t, SchemaBars, barsBody, retrieved)
			path, _, err := layout.Response(Source, "ESH2024", r.SHA256)
			require.NoError(t, err)
			require.NoError(t, store.Write(context.Background(), path, []byte("tampered")))

			_, _, err = FindResponse(c, SchemaBars, start, end)

			assert.ErrorIs(t, err, ErrCorrupt)
		})
	}
}

func TestFindResponse_AnIncompleteRecordIsAnError(t *testing.T) {
	c := contract(t, "ESH2024")
	start, end := ContractRange(c)
	for field, wrong := range map[string]any{
		"dataset": "X", "databento_schema": "trades", "symbol": "ESM2024", "raw_symbol": "ESM4", "stype_in": "parent",
		"start": "0001-01-01T00:00:00Z", "end": "2000-01-01T00:00:00Z", "quote_usd": "-1", "http_status": 500,
		"warnings": 1, "response_sha256": "abc", "retrieved": "0001-01-01T00:00:00Z",
	} {
		for name, change := range map[string]func(map[string]any){
			"missing": func(m map[string]any) { delete(m, field) },
			"wrong":   func(m map[string]any) { m[field] = wrong },
		} {
			t.Run(field+" "+name, func(t *testing.T) {
				storetest.Root(t)
				r := save(t, SchemaBars, barsBody, retrieved)
				encoded, err := json.Marshal(r)
				require.NoError(t, err)
				var m map[string]any
				require.NoError(t, json.Unmarshal(encoded, &m))
				change(m)
				encoded, err = json.Marshal(m)
				require.NoError(t, err)
				_, path, err := layout.Response(Source, "ESH2024", checksum(encoded))
				require.NoError(t, err)
				require.NoError(t, store.Write(context.Background(), path, encoded))

				// Another schema's lookup reads it too, and does not skip it.
				for _, schema := range []string{SchemaBars, SchemaDefinition} {
					_, _, err = FindResponse(c, schema, start, end)
					assert.ErrorIs(t, err, ErrCorrupt)
				}
			})
		}
	}
}

func TestFindOverlap(t *testing.T) {
	storetest.Root(t)
	c := contract(t, "ESH2024")
	day := func(d int) time.Time { return time.Date(2024, 1, d, 0, 0, 0, 0, time.UTC) }
	_, err := SaveResponse(context.Background(), Request{Contract: c, Schema: SchemaStatus, Start: day(5), End: day(10)},
		"0", retrieved, Response{Body: []byte(statusHeader), Status: 200})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		from, to int
		want     bool
	}{"before": {1, 5, false}, "after": {10, 12, false}, "the start": {4, 6, true}, "the end": {9, 11, true}, "around": {1, 20, true}} {
		_, got, err := FindOverlap(c, SchemaStatus, day(tc.from), day(tc.to))
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, name)
	}
}

func TestWriteRaw_SplitsTheBarsByMonthWithTheRowsUnchanged(t *testing.T) {
	storetest.Root(t)
	r := save(t, SchemaBars, barsBody, retrieved)

	got, err := WriteRaw(context.Background(), r, []byte(barsBody))

	require.NoError(t, err)
	assert.Equal(t, []RawFile{{Path: novPath, Rows: 1, Action: RawAdded}, {Path: decPath, Rows: 1, Action: RawAdded},
		{Path: marPath, Rows: 1, Action: RawAdded}}, got)
	assert.Equal(t, "# schema=databento-csv-v1 source=databento dataset=GLBX.MDP3 databento_schema=ohlcv-1h symbol=ESH2024 raw_symbol=ESH4 month=2023-11 retrieved=2024-04-01T12:00:00Z\n"+
		barsHeader+barNov, read(t, novPath))

	again, err := WriteRaw(context.Background(), r, []byte(barsBody))

	require.NoError(t, err)
	for _, f := range again {
		assert.Equal(t, RawSame, f.Action)
	}
	assert.Empty(t, list(t, "databento/snapshots"), "nothing was replaced")
}

// rawHeader is the first line of a raw bar file of month, as retrieved.
func rawHeader(month string) string {
	return "# schema=databento-csv-v1 source=databento dataset=GLBX.MDP3 databento_schema=ohlcv-1h symbol=ESH2024 raw_symbol=ESH4 month=" +
		month + " retrieved=2024-04-01T12:00:00Z\n"
}

func TestWriteRaw_KeepsAndCountsWrongRows(t *testing.T) {
	storetest.Root(t)
	at := func(hour, row string) string { return strings.Replace(row, "T00:", "T"+hour+":", 1) }
	contradictory := strings.Replace(barDec, "4586.000000000", "4584.500000000", 1)
	// A contradictory row, its next hour twice, then hours 3 and 2.
	rows := contradictory + at("01", barDec) + at("01", barDec) + at("03", barDec) + at("02", barDec)
	body := barsHeader + barNov + rows
	r := save(t, SchemaBars, body, retrieved)

	got, err := WriteRaw(context.Background(), r, []byte(body))

	require.NoError(t, err)
	assert.Equal(t, []RawFile{{Path: novPath, Rows: 1, Action: RawAdded}, {Path: decPath, Rows: 5, Action: RawAdded, Bad: 3}}, got)
	assert.Equal(t, rawHeader("2023-12")+barsHeader+rows, read(t, decPath))

	data, err := ReadRaw(context.Background(), contract(t, "ESH2024"))
	require.NoError(t, err)
	_, parts, err := Parse(contract(t, "ESH2024"), data)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	var hours []int
	for _, p := range parts[1].Rows {
		hours = append(hours, p.Bar.Time.Hour())
	}
	assert.Equal(t, []int{0, 1, 1, 3, 2}, hours)
}

func TestWriteRaw_InterleavedMonthsAreOneFileEach(t *testing.T) {
	storetest.Root(t)
	laterNov := strings.Replace(barNov, "T23:", "T22:", 1)
	body := barsHeader + barNov + barDec + laterNov
	r := save(t, SchemaBars, body, retrieved)

	got, err := WriteRaw(context.Background(), r, []byte(body))

	require.NoError(t, err)
	assert.Equal(t, []RawFile{{Path: novPath, Rows: 2, Action: RawAdded, Bad: 1}, {Path: decPath, Rows: 1, Action: RawAdded}}, got)
	assert.Equal(t, rawHeader("2023-11")+barsHeader+barNov+laterNov, read(t, novPath))
	assert.Equal(t, rawHeader("2023-12")+barsHeader+barDec, read(t, decPath))
}

func TestWriteRaw_ArchivesTheOldBytesBeforeReplacingThem(t *testing.T) {
	storetest.Root(t)
	_, err := WriteRaw(context.Background(), save(t, SchemaBars, barsBody, retrieved), []byte(barsBody))
	require.NoError(t, err)
	old := read(t, novPath) + read(t, decPath) + read(t, marPath)
	revised := strings.Replace(barsBody, ",900,", ",901,", 1)

	got, err := WriteRaw(context.Background(), save(t, SchemaBars, revised, retrieved.Add(time.Hour)), []byte(revised))

	require.NoError(t, err)
	assert.Equal(t, RawChanged, got[1].Action)
	path, _, err := layout.Snapshot(Source, "ESH2024", checksum([]byte(old)))
	require.NoError(t, err)
	assert.Equal(t, old, read(t, path))
	assert.Contains(t, read(t, decPath), ",901,")
}

func TestWriteRaw_ReplacesNothingWhenTheArchiveFails(t *testing.T) {
	storetest.Root(t)
	_, err := WriteRaw(context.Background(), save(t, SchemaBars, barsBody, retrieved), []byte(barsBody))
	require.NoError(t, err)
	before := read(t, decPath)
	path, _, err := layout.Snapshot(Source, "ESH2024", checksum([]byte(read(t, novPath)+before+read(t, marPath))))
	require.NoError(t, err)
	require.NoError(t, store.Write(context.Background(), path, []byte("something else")))
	revised := strings.Replace(barsBody, ",900,", ",901,", 1)

	_, err = WriteRaw(context.Background(), save(t, SchemaBars, revised, retrieved), []byte(revised))

	require.ErrorIs(t, err, ErrCorrupt)
	assert.Equal(t, before, read(t, decPath))
}

func TestWriteRaw_RefusesToLeaveAMonthBehind(t *testing.T) {
	storetest.Root(t)
	_, err := WriteRaw(context.Background(), save(t, SchemaBars, barsBody, retrieved), []byte(barsBody))
	require.NoError(t, err)
	before := read(t, decPath)
	shorter := barsHeader + barDec + barMar

	_, err = WriteRaw(context.Background(), save(t, SchemaBars, shorter, retrieved.Add(time.Hour)), []byte(shorter))

	require.ErrorIs(t, err, ErrRawConflict)
	assert.Equal(t, before, read(t, decPath))
}

func TestWriteRaw_DefinitionAndStatusAreOneFileInTheContractMonth(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	const definition = "databento/raw/ESH2024/2024/03/ESH2024-2024-03-h1-definition.csv"
	const status = "databento/raw/ESH2024/2024/03/ESH2024-2024-03-h1-status-20231130-20240316.csv"

	_, err := WriteRaw(ctx, save(t, SchemaDefinition, definitionBody, retrieved), []byte(definitionBody))
	require.NoError(t, err)
	c := contract(t, "ESH2024")
	start, end := SchemaRange(c, SchemaDefinition)
	r, err := SaveResponse(ctx, Request{Contract: c, Schema: SchemaStatus, Start: start, End: end}, "0", retrieved,
		Response{Body: []byte(statusHeader), Status: 200})
	require.NoError(t, err)
	got, err := WriteRaw(ctx, r, []byte(statusHeader))
	require.NoError(t, err)

	assert.Equal(t, []RawFile{{Path: status, Rows: 0, Action: RawAdded}}, got)
	assert.Contains(t, read(t, definition), "databento_schema=definition symbol=ESH2024 raw_symbol=ESH4 month=2024-03 ")
	assert.True(t, strings.HasSuffix(read(t, definition), definitionBody))
	assert.True(t, strings.HasSuffix(read(t, status), statusHeader))

	old := read(t, definition)
	_, err = WriteRaw(ctx, save(t, SchemaDefinition, definitionBody, retrieved.Add(time.Hour)), []byte(definitionBody))
	require.NoError(t, err)
	path, _, err := layout.Snapshot(Source, "ESH2024", checksum([]byte(old)))
	require.NoError(t, err)
	assert.Equal(t, old, read(t, path))

	// Bar months are not confused with the files beside them.
	_, err = WriteRaw(ctx, save(t, SchemaBars, barsBody, retrieved), []byte(barsBody))
	assert.NoError(t, err)
}

func TestWriteRaw_AResponseThatCannotBeUsedWritesNothing(t *testing.T) {
	storetest.Root(t)
	bad := strings.Replace(definitionBody, "USD", "EUR", 1)

	_, err := WriteRaw(context.Background(), save(t, SchemaDefinition, bad, retrieved), []byte(bad))

	require.ErrorIs(t, err, ErrDefinitionMismatch)
	assert.Empty(t, list(t, "databento/raw"))
	_, err = WriteRaw(context.Background(), Record{Symbol: "nonsense"}, nil)
	assert.ErrorIs(t, err, ErrCorrupt)
}
