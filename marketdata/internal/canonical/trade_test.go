package canonical

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSnapshot = "sha256:54b64bba890d89495bc2108824ba378a3f7f92349d5021595499bbc47696ee6b"

func tradeBar(t *testing.T, y int, m time.Month, d int) marketdata.Bar {
	t.Helper()
	s, err := USEquitySession(y, m, d)
	require.NoError(t, err)
	return marketdata.Bar{Time: s.Open, AvailableAt: s.Available, Volume: 78064486,
		Trade: marketdata.OHLC{Open: px("501.028"), High: px("505.27"), Low: px("500.614"), Close: px("504.838")}}
}

// tradeFile is a synthetic March 2024 SPY file with the metadata of ADR-095's
// example.
func tradeFile(t *testing.T) File {
	t.Helper()
	last := tradeBar(t, 2024, 3, 28)
	last.Trade = marketdata.OHLC{Open: px("516.63500001"), High: px("518.018"), Low: px("516.212"), Close: px("516.498")}
	last.Volume = 0
	return File{
		Key: Key{Source: "stooq", Symbol: "SPY", Interval: D1, Year: 2024, Month: time.March},
		Meta: Meta{RawFingerprint: "sha256:month", BuilderVersion: "builder-v1", ValidatorVersion: "validator-v1",
			AvailabilityPolicy: PolicyUSEquityCloseV2, BuiltAt: utc(2026, 11, 26, 12),
			Trade: &TradeMeta{PriceBasis: PriceBasisTrade, Currency: "USD", VolumeUnit: VolumeShares,
				Adjustment: AdjustmentTotalReturn, AdjustmentEvidence: EvidenceObserved,
				SnapshotFingerprint: testSnapshot, SnapshotAsOf: "2026-09-10", Calendar: CalendarUSEquityV3}},
		Bars: []marketdata.Bar{tradeBar(t, 2024, 3, 1), last},
	}
}

const tradeText = `# schema=canonical-trade-v1 provider=stooq symbol=SPY interval=d1 year=2024 month=03
# meta {"raw_fingerprint":"sha256:month","builder_version":"builder-v1","validator_version":"validator-v1","availability_policy":"us-equity-close-v2","calendar":"us-equity-calendar-v3","built_at":"2026-11-26T12:00:00Z","bar_count":2,"bad_count":1,"first_bar":"2024-03-01T14:30:00Z","last_bar":"2024-03-28T13:30:00Z","price_basis":"trade","currency":"USD","volume_unit":"shares","adjustment":"total-return","adjustment_evidence":"observed","snapshot_fingerprint":"sha256:54b64bba890d89495bc2108824ba378a3f7f92349d5021595499bbc47696ee6b","snapshot_as_of":"2026-09-10"}
# bad time=2024-03-29T13:30:00Z reason=non-session raw_row=21
time,available_at,trade_o,trade_h,trade_l,trade_c,volume
2024-03-01T14:30:00Z,2024-03-01T21:00:00Z,501.02800000,505.27000000,500.61400000,504.83800000,78064486
2024-03-28T13:30:00Z,2024-03-28T20:00:00Z,516.63500001,518.01800000,516.21200000,516.49800000,0
`

func TestTradeFile_RoundTripsExactly(t *testing.T) {
	f := tradeFile(t)
	f.Bad = []BadRecord{{Time: minute(2024, 3, 29, 13, 30), Reason: ReasonNonSession, RawRow: 21}}

	assert.Equal(t, SchemaTrade, f.Schema())
	assert.Equal(t, tradeText, encode(t, f))

	got, err := Decode(strings.NewReader(tradeText))
	require.NoError(t, err)
	assert.Equal(t, f.Key, got.Key)
	assert.Equal(t, f.Meta, got.Meta)
	assert.Equal(t, f.Bad, got.Bad)
	require.Len(t, got.Bars, 2)
	for i, b := range got.Bars {
		want := f.Bars[i]
		want.Instrument = "SPY" // named from the key
		assert.Equal(t, want, b)
		assert.Equal(t, b.Trade, b.OHLC(), "the trade series is the preferred price")
		assert.True(t, b.Bid.IsZero() && b.Ask.IsZero() && b.Mid.IsZero(), "nothing is derived")
	}
}

func TestTradeFile_PublishesAndReads(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	f := tradeFile(t)

	outcome, err := Publish(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, Built, outcome)
	outcome, err = Publish(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, Unchanged, outcome)

	got, err := Read(ctx, f.Key)
	require.NoError(t, err)
	assert.Equal(t, *f.Meta.Trade, *got.Meta.Trade)

	next := tradeFile(t)
	next.Meta.Trade.SnapshotFingerprint = "sha256:" + strings.Repeat("a", 64)
	outcome, err = Publish(ctx, next)
	require.NoError(t, err)
	assert.Equal(t, Replaced, outcome, "another snapshot is another build")
}

func TestMetaSameBuild_ComparesTradeMeta(t *testing.T) {
	base := tradeFile(t).Meta
	assert.True(t, base.SameBuild(tradeFile(t).Meta), "equal values, distinct pointers")
	assert.False(t, base.SameBuild(Meta{RawFingerprint: base.RawFingerprint, BuilderVersion: base.BuilderVersion,
		ValidatorVersion: base.ValidatorVersion, AvailabilityPolicy: base.AvailabilityPolicy}))
	for name, change := range map[string]func(*TradeMeta){
		"basis": func(m *TradeMeta) { m.PriceBasis = "x" }, "currency": func(m *TradeMeta) { m.Currency = "EUR" },
		"unit": func(m *TradeMeta) { m.VolumeUnit = "x" }, "adjustment": func(m *TradeMeta) { m.Adjustment = AdjustmentSplit },
		"evidence": func(m *TradeMeta) { m.AdjustmentEvidence = EvidenceDocumented },
		"snapshot": func(m *TradeMeta) { m.SnapshotFingerprint = "x" }, "as of": func(m *TradeMeta) { m.SnapshotAsOf = "x" },
		"calendar": func(m *TradeMeta) { m.Calendar = "x" }, "feed": func(m *TradeMeta) { m.Feed = "sip" },
		"composition": func(m *TradeMeta) { m.Composition = testComposition() },
		"composition factor": func(m *TradeMeta) {
			m.Composition = testComposition()
			m.Composition.Factor = "1.5"
		},
	} {
		o := tradeFile(t).Meta
		change(o.Trade)
		assert.False(t, base.SameBuild(o), name)
		assert.False(t, o.SameBuild(base), name)
	}
}

func TestTradeFile_RoundTripsEveryAdjustment(t *testing.T) {
	for _, a := range []Adjustment{AdjustmentTotalReturn, AdjustmentSplit, AdjustmentUnadjusted, AdjustmentUnknown} {
		for _, e := range []Evidence{EvidenceObserved, EvidenceDocumented, EvidenceUnverified} {
			f := tradeFile(t)
			f.Meta.Trade.Adjustment, f.Meta.Trade.AdjustmentEvidence = a, e
			got, err := Decode(strings.NewReader(encode(t, f)))
			require.NoError(t, err)
			assert.Equal(t, f.Meta.Trade, got.Meta.Trade)
		}
	}
}

// TestTradeFile_RecordsTheFeedOnlyWhenThereIsOne writes a source's feed as the last
// meta field and reads it back, and leaves a file without one byte for byte as
// before (the Stooq files on disk).
func TestTradeFile_RecordsTheFeedOnlyWhenThereIsOne(t *testing.T) {
	plain := tradeFile(t)
	assert.NotContains(t, encode(t, plain), `"feed"`, "a source with one feed writes none")

	f := tradeFile(t)
	f.Key.Source, f.Meta.Trade.Feed = "alpaca", "sip"
	text := encode(t, f)
	assert.Contains(t, text, `"snapshot_as_of":"2026-09-10","feed":"sip"}`)
	got, err := Decode(strings.NewReader(text))
	require.NoError(t, err)
	assert.Equal(t, "sip", got.Meta.Trade.Feed)
	assert.Equal(t, *f.Meta.Trade, *got.Meta.Trade)
}

// testComposition is a composed series' identity (ADR-100).
func testComposition() Composition {
	return Composition{Cutover: "2022-07-05",
		Before: CompositionInput{Source: "stooq", Snapshot: testSnapshot, Version: "20261208T032121.335425356Z-54b64bba890d"},
		From: CompositionInput{Source: "alpaca", Feed: "sip", Snapshot: "sha256:" + strings.Repeat("d", 64),
			Version: "20261207T171023.434073024Z-d6472a92a46c"},
		Rebase: "before-ohlc-times-close-ratio-at-cutover-v1", Factor: "0.98363647"}
}

// TestTradeFile_RecordsACompositionOnlyForAComposedSeries writes a composed
// series' identity as the last meta field and reads it back whole; a file from
// one provider writes none, byte for byte as before.
func TestTradeFile_RecordsACompositionOnlyForAComposedSeries(t *testing.T) {
	assert.NotContains(t, encode(t, tradeFile(t)), `"composition"`)

	f := tradeFile(t)
	f.Key.Source, f.Meta.Trade.Composition = "composite", testComposition()
	text := encode(t, f)
	assert.Contains(t, text, `"snapshot_as_of":"2026-09-10","composition":{"cutover":"2022-07-05","before":{"source":"stooq","snapshot":"`+testSnapshot+`",`)
	got, err := Decode(strings.NewReader(text))
	require.NoError(t, err)
	assert.Equal(t, *f.Meta.Trade, *got.Meta.Trade)
}

func TestComposition_Check(t *testing.T) {
	require.NoError(t, testComposition().Check())
	for name, change := range map[string]func(*Composition){
		"no cutover":           func(c *Composition) { c.Cutover = "" },
		"cutover not a date":   func(c *Composition) { c.Cutover = "2022-02-30" },
		"no before source":     func(c *Composition) { c.Before.Source = "" },
		"upper-case source":    func(c *Composition) { c.From.Source = "Alpaca" },
		"upper-case feed":      func(c *Composition) { c.From.Feed = "SIP" },
		"bad snapshot":         func(c *Composition) { c.Before.Snapshot = "sha256:abc" },
		"no version":           func(c *Composition) { c.From.Version = "" },
		"a version with a /":   func(c *Composition) { c.From.Version = "a/b" },
		"one source twice":     func(c *Composition) { c.From.Source = "stooq" },
		"no rule":              func(c *Composition) { c.Rebase = "" },
		"no factor":            func(c *Composition) { c.Factor = "" },
		"zero factor":          func(c *Composition) { c.Factor = "0" },
		"too precise a factor": func(c *Composition) { c.Factor = "0.983636471" },
	} {
		c := testComposition()
		change(&c)
		err := c.Check()
		assert.ErrorIs(t, err, ErrMalformedData, name)
		f := tradeFile(t)
		f.Meta.Trade.Composition = c
		assert.Error(t, f.Validate(), name)
	}
}

func TestTradeFile_RequiresCompleteMetadata(t *testing.T) {
	for name, change := range map[string]func(*File){
		"interval h1":        func(f *File) { f.Key.Interval = H1 },
		"FX policy":          func(f *File) { f.Meta.AvailabilityPolicy = PolicyScheduledCloseV1 },
		"retired calendar":   func(f *File) { f.Meta.Trade.Calendar = "us-equity-calendar-v1" },
		"calendar v2":        func(f *File) { f.Meta.Trade.Calendar = "us-equity-calendar-v2" },
		"price basis":        func(f *File) { f.Meta.Trade.PriceBasis = "mid" },
		"no currency":        func(f *File) { f.Meta.Trade.Currency = "" },
		"bad currency":       func(f *File) { f.Meta.Trade.Currency = "usd" },
		"volume unit":        func(f *File) { f.Meta.Trade.VolumeUnit = "ticks" },
		"no adjustment":      func(f *File) { f.Meta.Trade.Adjustment = "" },
		"no evidence":        func(f *File) { f.Meta.Trade.AdjustmentEvidence = "" },
		"unknown evidence":   func(f *File) { f.Meta.Trade.AdjustmentEvidence = "assumed" },
		"no snapshot":        func(f *File) { f.Meta.Trade.SnapshotFingerprint = "" },
		"short snapshot":     func(f *File) { f.Meta.Trade.SnapshotFingerprint = "sha256:abc" },
		"upper-case digest":  func(f *File) { f.Meta.Trade.SnapshotFingerprint = "sha256:" + strings.Repeat("A", 64) },
		"digest, no prefix":  func(f *File) { f.Meta.Trade.SnapshotFingerprint = strings.Repeat("a", 64) },
		"no as-of date":      func(f *File) { f.Meta.Trade.SnapshotAsOf = "" },
		"as-of not a date":   func(f *File) { f.Meta.Trade.SnapshotAsOf = "2026-02-30" },
		"no raw fingerprint": func(f *File) { f.Meta.RawFingerprint = "" },
		"upper-case feed":    func(f *File) { f.Meta.Trade.Feed = "SIP" },
		"feed with a space":  func(f *File) { f.Meta.Trade.Feed = "s ip" },
	} {
		f := tradeFile(t)
		change(&f)
		assert.Error(t, f.Validate(), name)
	}
}

func TestTradeFile_RefusesAnInvalidCombination(t *testing.T) {
	for name, change := range map[string]func(*File){
		"another calendar": func(f *File) { f.Meta.Trade.Calendar = "cme-equity-index-v1" },
		"contracts":        func(f *File) { f.Meta.Trade.VolumeUnit = "contracts" },
		"calendar and contracts": func(f *File) {
			f.Meta.Trade.Calendar, f.Meta.Trade.VolumeUnit = "cme-equity-index-v1", "contracts"
		},
		"interval h1": func(f *File) { f.Key.Interval = H1 },
		"FX policy":   func(f *File) { f.Meta.AvailabilityPolicy = PolicyScheduledCloseV1 },
	} {
		f := tradeFile(t)
		change(&f)
		assert.ErrorIs(t, f.Validate(), ErrMalformedData, name)
	}

	good := encode(t, tradeFile(t))
	for from, to := range map[string]string{
		`"volume_unit":"shares"`:             `"volume_unit":"contracts"`,
		`"calendar":"us-equity-calendar-v3"`: `"calendar":"cme-equity-index-v1"`,
	} {
		require.Contains(t, good, from)
		_, err := Decode(strings.NewReader(strings.Replace(good, from, to, 1)))
		assert.ErrorIs(t, err, ErrMalformedData, to)
	}
}

func TestTradeFile_RefusesBarsItCannotHold(t *testing.T) {
	quote := marketdata.OHLC{Open: px("1"), High: px("1"), Low: px("1"), Close: px("1")}
	for name, change := range map[string]func(*marketdata.Bar){
		"a bid":                func(b *marketdata.Bar) { b.Bid = quote },
		"an ask":               func(b *marketdata.Bar) { b.Ask = quote },
		"a mid":                func(b *marketdata.Bar) { b.Mid = quote },
		"no trade series":      func(b *marketdata.Bar) { b.Trade, b.Mid = marketdata.OHLC{}, quote },
		"high below the close": func(b *marketdata.Bar) { b.Trade.High = px("500") },
		"a zero price":         func(b *marketdata.Bar) { b.Trade.Low = px("0") },
		"negative volume":      func(b *marketdata.Bar) { b.Volume = -1 },
		"late availability":    func(b *marketdata.Bar) { b.AvailableAt = b.AvailableAt.Add(time.Second) },
		"early availability":   func(b *marketdata.Bar) { b.AvailableAt = b.AvailableAt.Add(-3 * time.Hour) },
		"the FX open": func(b *marketdata.Bar) {
			b.Time = minute(2024, 3, 1, 22, 0)
			b.AvailableAt = b.Time.Add(24 * time.Hour)
		},
		"another instrument": func(b *marketdata.Bar) { b.Instrument = "QQQ" },
		"a closed day":       func(b *marketdata.Bar) { b.Time, b.AvailableAt = minute(2024, 3, 2, 14, 30), minute(2024, 3, 2, 21, 0) },
		"another month than file": func(b *marketdata.Bar) {
			b.Time, b.AvailableAt = minute(2024, 2, 29, 14, 30), minute(2024, 2, 29, 21, 0)
		},
	} {
		f := tradeFile(t)
		change(&f.Bars[0])
		assert.ErrorIs(t, f.Validate(), ErrMalformedData, name)
	}

	f := tradeFile(t)
	f.Bars[1] = f.Bars[0]
	assert.ErrorIs(t, f.Validate(), ErrMalformedData, "repeated bar")
}

func TestTradeFile_RefusesADateOutsideTheCalendar(t *testing.T) {
	f := tradeFile(t)
	f.Key.Year, f.Key.Month = 2029, time.January
	f.Bars = f.Bars[:1]
	f.Bars[0].Time, f.Bars[0].AvailableAt = minute(2029, 1, 2, 14, 30), minute(2029, 1, 2, 21, 0)

	err := f.Validate()

	assert.ErrorIs(t, err, ErrOutsideCalendar)
	assert.ErrorIs(t, err, ErrMalformedData)
}

func TestQuoteFile_RefusesNonSession(t *testing.T) {
	f := goodFile(t)
	assert.Equal(t, Schema, f.Schema())
	f.Bad = []BadRecord{{Time: utc(2024, 1, 2, 9), Reason: ReasonNonSession, RawRow: 4}}

	assert.ErrorIs(t, f.Validate(), ErrMalformedData)
}

func TestDecode_RejectsMalformedTradeFiles(t *testing.T) {
	good := encode(t, tradeFile(t))
	quotes := encode(t, goodFile(t))
	swap := func(text, old, new string) string {
		require.Contains(t, text, old)
		return strings.Replace(text, old, new, 1)
	}
	for name, text := range map[string]string{
		"nine decimals":              swap(good, "501.02800000", "501.028000001"),
		"too few decimals":           swap(good, "501.02800000", "501.028"),
		"above the price range":      swap(good, "505.27000000", "99999999999.00000000"),
		"fractional volume":          swap(good, ",78064486", ",78064486.5"),
		"an absent trade series":     swap(good, "501.02800000,505.27000000,500.61400000,504.83800000", ",,,"),
		"a partial series":           swap(good, "501.02800000,", ","),
		"the quote schema's name":    swap(good, "schema=canonical-trade-v1", "schema=canonical-v2"),
		"the trade schema on quotes": swap(quotes, "schema=canonical-v2", "schema=canonical-trade-v1"),
		"an unknown schema":          swap(good, "schema=canonical-trade-v1", "schema=canonical-trade-v2"),
		"quote columns":              swap(good, "trade_o", "bid_o"),
		"an extra column":            swap(good, "volume\n", "volume,vwap\n"),
		"a missing meta field":       swap(good, `,"currency":"USD"`, ""),
		"an unknown meta field":      swap(good, `"currency":"USD"`, `"currency":"USD","exchange":"X"`),
		"a trade field in a quote":   swap(quotes, `"built_at"`, `"calendar":"","built_at"`),
		"a wrong bar count":          swap(good, `"bar_count":2`, `"bar_count":3`),
		"a wrong available time":     swap(good, "2024-03-01T21:00:00Z", "2024-03-01T18:00:00Z"),
		"a non-UTC time":             swap(good, "2024-03-01T14:30:00Z,", "2024-03-01T09:30:00-05:00,"),
	} {
		_, err := Decode(strings.NewReader(text))
		assert.ErrorIs(t, err, ErrMalformedData, name)
	}
}

// TestTradeFile_TheOvernightPolicyMakesABarAvailableAt0415TheNextDay checks a bar
// against the policy its file names: under us-equity-overnight-v1 the stock close
// and 20:00 New York are too early, on an early-close day too, and 04:15 New York
// the next day is right.
func TestTradeFile_TheOvernightPolicyMakesABarAvailableAt0415TheNextDay(t *testing.T) {
	f := tradeFile(t)
	f.Key.Month = time.November
	f.Meta.AvailabilityPolicy = PolicyUSEquityOvernightV1
	early := tradeBar(t, 2024, 11, 29) // an early close: v2 gives 13:00 New York
	f.Bars = []marketdata.Bar{early}
	assert.ErrorIs(t, f.Validate(), ErrMalformedData, "the stock close is too early under the overnight policy")
	f.Bars[0].AvailableAt = minute(2024, 11, 30, 1, 0) // 20:00 EST, the cutoff before overnight trading
	assert.ErrorIs(t, f.Validate(), ErrMalformedData, "20:00 New York is too early")

	f.Bars[0].AvailableAt = minute(2024, 11, 30, 9, 15) // 04:15 EST on Saturday
	require.NoError(t, f.Validate())
	got, err := Decode(strings.NewReader(encode(t, f)))
	require.NoError(t, err)
	assert.Equal(t, PolicyUSEquityOvernightV1, got.Meta.AvailabilityPolicy)
	assert.Equal(t, minute(2024, 11, 30, 9, 15), got.Bars[0].AvailableAt)

	f.Meta.AvailabilityPolicy = PolicyScheduledCloseV1
	assert.ErrorIs(t, f.Validate(), ErrMalformedData, "an FX policy is not a trade policy")
}
