package alpaca

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

func bar(stamp, close string) Bar {
	return Bar{T: stamp, O: "200.49", H: "201.03", L: "198.59", C: close, V: "225903783", N: "655489", VW: "199.753436"}
}

// retrieved is a Sunday, long after every fixture bar is final.
var retrieved = time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)

const iexFile = "# schema=raw-v1 source=alpaca instrument=SPY tf=d1 year=2024 month=02 feed=iex\ndate,open,high,low,close,volume\n2024-02-29,1,1,1,1,1\n"

func TestWriteRaw_WritesMonthsThatNameTheFeedAdjustmentAndDownload(t *testing.T) {
	root := storetest.Root(t)
	ctx := context.Background()
	require.NoError(t, store.Write(ctx, "alpaca/raw/SPY/2024/02/SPY-2024-02-d1.csv", []byte(iexFile)))
	bars := []Bar{bar("2024-02-29T05:00:00Z", "508.08"), bar("2024-03-01T05:00:00Z", "512.85"), bar("2024-03-11T04:00:00Z", "511.28")}

	got, err := WriteRaw(ctx, "SPY", retrieved.Add(123*time.Millisecond), bars)

	require.NoError(t, err)
	assert.Equal(t, []RawMonth{
		{Year: 2024, Month: time.February, Path: filepath.Join("alpaca", "raw", "SPY", "2024", "02", "SPY-2024-02-d1-sip-split-dividend.csv"), Bars: 1, Action: RawAdded},
		{Year: 2024, Month: time.March, Path: filepath.Join("alpaca", "raw", "SPY", "2024", "03", "SPY-2024-03-d1-sip-split-dividend.csv"), Bars: 2, Action: RawAdded},
	}, got)
	march, err := os.ReadFile(filepath.Join(root, got[1].Path))
	require.NoError(t, err)
	assert.Equal(t, "# schema=alpaca-bars-v1 source=alpaca symbol=SPY timeframe=1Day feed=sip adjustment=split,dividend year=2024 month=03 retrieved=2026-12-06T15:04:05Z\n"+
		"t,o,h,l,c,v,n,vw\n"+
		"2024-03-01T05:00:00Z,200.49,201.03,198.59,512.85,225903783,655489,199.753436\n"+
		"2024-03-11T04:00:00Z,200.49,201.03,198.59,511.28,225903783,655489,199.753436\n", string(march))
	iex, err := os.ReadFile(filepath.Join(root, "alpaca/raw/SPY/2024/02/SPY-2024-02-d1.csv"))
	require.NoError(t, err)
	assert.Equal(t, iexFile, string(iex), "the IEX file is untouched")

	revised := []Bar{bar("2024-02-29T05:00:00Z", "506.5"), bar("2024-03-01T05:00:00Z", "512.85"), bar("2024-03-11T04:00:00Z", "511.28")}
	got, err = WriteRaw(ctx, "SPY", retrieved.Add(24*time.Hour), revised)
	require.NoError(t, err)
	assert.Equal(t, []RawAction{RawChanged, RawSame}, []RawAction{got[0].Action, got[1].Action})
	data, err := ReadRaw(ctx, "SPY")
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(data), "retrieved=2026-12-07T15:04:05Z"), "every month is of the new download")
}

func TestWriteRaw_Refusals(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		bars []Bar
		want error
	}{
		"no bars":                   {nil, ErrMalformedData},
		"not midnight New York":     {[]Bar{bar("2024-03-01T14:30:00Z", "1")}, ErrMalformedData},
		"not UTC":                   {[]Bar{bar("2024-03-01T00:00:00-05:00", "1")}, ErrMalformedData},
		"out of order":              {[]Bar{bar("2024-03-04T05:00:00Z", "1"), bar("2024-03-01T05:00:00Z", "1")}, ErrMalformedData},
		"a duplicate":               {[]Bar{bar("2024-03-01T05:00:00Z", "1"), bar("2024-03-01T05:00:00Z", "1")}, ErrMalformedData},
		"a comma in a field":        {[]Bar{{T: "2024-03-01T05:00:00Z", O: "1,2", H: "1", L: "1", C: "1", V: "1"}}, ErrMalformedData},
		"before 04:15 the next day": {[]Bar{bar("2026-12-06T05:00:00Z", "1")}, ErrIncomplete},
		"a stamp off midnight":      {[]Bar{bar("2026-12-05T19:04:06Z", "1")}, ErrMalformedData},
		"the session still forming": {[]Bar{bar("2026-12-05T05:00:00Z", "1"), bar("2026-12-06T05:00:00Z", "1")}, ErrIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			_, err := WriteRaw(ctx, "SPY", retrieved, tc.bars)
			assert.ErrorIs(t, err, tc.want)
			exists, eerr := store.Exists("alpaca")
			require.NoError(t, eerr)
			assert.False(t, exists, "nothing written")
		})
	}
}

// TestWriteRaw_TheAvailabilityCutoff: a bar stamped midnight New York is taken as
// final at 04:15 New York the next day, after the overnight session that follows
// it and the free feed's delay, an early close too, and not a second before.
func TestWriteRaw_TheAvailabilityCutoff(t *testing.T) {
	ctx := context.Background()
	early := bar("2024-11-29T05:00:00Z", "602.55") // the day after Thanksgiving, closed at 13:00
	final := time.Date(2024, 11, 30, 9, 15, 0, 0, time.UTC)
	storetest.Root(t)
	_, err := WriteRaw(ctx, "SPY", final.Add(-time.Second), []Bar{early})
	assert.ErrorIs(t, err, ErrIncomplete, "04:14:59 New York on Saturday")
	_, err = WriteRaw(ctx, "SPY", time.Date(2024, 11, 30, 1, 0, 0, 0, time.UTC), []Bar{early})
	assert.ErrorIs(t, err, ErrIncomplete, "20:00 New York, the cutoff before the overnight session, is too early")
	got, err := WriteRaw(ctx, "SPY", final, []Bar{early})
	require.NoError(t, err)
	assert.Equal(t, 1, got[0].Bars)
}

func TestWriteRaw_RefusesToLeaveAnOlderMonthBehind(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := WriteRaw(ctx, "SPY", retrieved, []Bar{bar("2024-02-29T05:00:00Z", "1"), bar("2024-03-01T05:00:00Z", "1")})
	require.NoError(t, err)
	before, err := store.Read("alpaca/raw/SPY/2024/03/SPY-2024-03-d1-sip-split-dividend.csv")
	require.NoError(t, err)

	_, err = WriteRaw(ctx, "SPY", retrieved.Add(time.Hour), []Bar{bar("2024-03-01T05:00:00Z", "2")})

	assert.ErrorIs(t, err, ErrRawConflict)
	after, err := store.Read("alpaca/raw/SPY/2024/03/SPY-2024-03-d1-sip-split-dividend.csv")
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing written")
}

func TestReadRawAndParse_AreOneSnapshotOfMonthlyPartitions(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	require.NoError(t, store.Write(ctx, "alpaca/raw/SPY/2024/02/SPY-2024-02-d1.csv", []byte(iexFile)))
	_, err := WriteRaw(ctx, "SPY", retrieved, []Bar{bar("2024-02-29T05:00:00Z", "508.08"), bar("2024-03-01T05:00:00Z", "512.85"), bar("2024-03-11T04:00:00Z", "511.28")})
	require.NoError(t, err)

	data, err := ReadRaw(ctx, "SPY")
	require.NoError(t, err)
	h, parts, err := Parse("SPY", data)

	require.NoError(t, err)
	assert.NotContains(t, string(data), "feed=iex", "the IEX file is not read")
	assert.Equal(t, Header{Symbol: "SPY", Feed: "sip", Adjustment: "split,dividend", Retrieved: retrieved}, h)
	require.Len(t, parts, 2)
	feb, err := store.Read("alpaca/raw/SPY/2024/02/SPY-2024-02-d1-sip-split-dividend.csv")
	require.NoError(t, err)
	assert.Equal(t, fingerprint(feb), parts[0].Fingerprint, "a month's fingerprint is its file's bytes")
	assert.Equal(t, []any{"alpaca", "SPY", "d1", 2024, time.March}, []any{parts[1].Source, parts[1].Instrument, parts[1].Interval, parts[1].Year, parts[1].Month})
	assert.Equal(t, marketdata.SourceRow{Row: 3, Complete: true, Bar: marketdata.Bar{Instrument: "SPY",
		Time: time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC), Volume: 225903783,
		Trade: marketdata.OHLC{Open: num.MustParsePrice("200.49"), High: num.MustParsePrice("201.03"),
			Low: num.MustParsePrice("198.59"), Close: num.MustParsePrice("511.28")}}}, parts[1].Rows[1],
		"a daylight-time stamp (04:00Z) is its New York date")
	for _, p := range parts {
		require.NoError(t, p.Validate())
	}
}

func TestReadRaw_NoFilesAndStrayFiles(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	_, err := ReadRaw(ctx, "SPY")
	assert.ErrorIs(t, err, ErrNoRaw)
	require.NoError(t, store.Write(ctx, "alpaca/raw/SPY/2024/02/SPY-2024-02-d1.csv", []byte(iexFile)))
	_, err = ReadRaw(ctx, "SPY")
	assert.ErrorIs(t, err, ErrNoRaw, "IEX files are not this feed")
	require.NoError(t, store.Write(ctx, "alpaca/raw/SPY/2024/02/SPY-2024-03-d1-sip-split-dividend.csv", []byte("x")))
	_, err = ReadRaw(ctx, "SPY")
	assert.ErrorIs(t, err, ErrMalformedData, "a month in another month's directory")
}

func fingerprint(b []byte) string { return sum(string(b)) }

func month(m string, retrieved string, rows ...string) string {
	return "# schema=alpaca-bars-v1 source=alpaca symbol=SPY timeframe=1Day feed=sip adjustment=split,dividend year=2024 month=" + m +
		" retrieved=" + retrieved + "\nt,o,h,l,c,v,n,vw\n" + strings.Join(rows, "")
}

const r1 = "2024-03-01T05:00:00Z,10,11,9,10.5,100,1,10\n"

func TestParse_PassesUnrepresentableAndIncompleteRowsOn(t *testing.T) {
	for name, tc := range map[string]struct {
		row             string
		unrepresentable bool
		complete        bool
	}{
		"nine decimals":     {"2024-03-01T05:00:00Z,10.123456789,11,9,10,100,1,10\n", true, true},
		"negative":          {"2024-03-01T05:00:00Z,10,11,-9,10,100,1,10\n", true, true},
		"fractional volume": {"2024-03-01T05:00:00Z,10,11,9,10,100.5,1,10\n", true, true},
		"volume exponent":   {"2024-03-01T05:00:00Z,10,11,9,10,1e3,1,10\n", true, true},
		"huge volume":       {"2024-03-01T05:00:00Z,10,11,9,10,99999999999999999999,1,10\n", true, true},
		"not final":         {"2024-03-01T05:00:00Z,10,11,9,10,100,1,10\n", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			at := "2026-12-06T00:00:00Z"
			if !tc.complete {
				at = "2024-03-02T00:59:59Z"
			}
			_, parts, err := Parse("SPY", []byte(month("03", at, tc.row)))
			require.NoError(t, err)
			r := parts[0].Rows[0]
			assert.Equal(t, tc.unrepresentable, r.Unrepresentable)
			assert.Equal(t, tc.complete, r.Complete)
			if tc.unrepresentable {
				assert.True(t, r.Bar.Trade.IsZero())
			}
		})
	}
}

func TestParse_RejectsWhatIsNotOneDownload(t *testing.T) {
	const at = "2026-12-06T00:00:00Z"
	feb := "2024-02-29T05:00:00Z,10,11,9,10.5,100,1,10\n"
	for name, data := range map[string]string{
		"empty":                "",
		"IEX raw-v1":           iexFile,
		"no final newline":     strings.TrimSuffix(month("03", at, r1), "\n"),
		"another symbol":       strings.Replace(month("03", at, r1), "symbol=SPY", "symbol=QQQ", 1),
		"the IEX feed":         strings.Replace(month("03", at, r1), "feed=sip", "feed=iex", 1),
		"adjustment all":       strings.Replace(month("03", at, r1), "adjustment=split,dividend", "adjustment=all", 1),
		"columns":              strings.Replace(month("03", at, r1), "t,o,h,l,c,v,n,vw", "t,o,h,l,c,v", 1),
		"two downloads":        month("02", at, feb) + month("03", "2026-12-07T00:00:00Z", r1),
		"months out of order":  month("03", at, r1) + month("02", at, feb),
		"a row in another":     month("02", at, r1),
		"an empty month":       month("03", at),
		"field count":          month("03", at, "2024-03-01T05:00:00Z,10,11,9,10.5,100,1\n"),
		"price text":           month("03", at, "2024-03-01T05:00:00Z,ten,11,9,10.5,100,1,10\n"),
		"volume text":          month("03", at, "2024-03-01T05:00:00Z,10,11,9,10.5,many,1,10\n"),
		"a stamp at the open":  month("03", at, "2024-03-01T14:30:00Z,10,11,9,10.5,100,1,10\n"),
		"a row before a month": r1,
		"bad retrieved":        strings.Replace(month("03", at, r1), at, "yesterday", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, parts, err := Parse("SPY", []byte(data))
			assert.ErrorIs(t, err, ErrMalformedData)
			assert.Nil(t, parts)
		})
	}
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}
