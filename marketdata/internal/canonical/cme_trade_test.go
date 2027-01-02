package canonical

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/marketdata"
)

// cmeTradeBar is a bar of the New York hour h of a date in 2024.
func cmeTradeBar(t *testing.T, m time.Month, d, h int) marketdata.Bar {
	t.Helper()
	open := cmeHour(t, m, d, h)
	return marketdata.Bar{Time: open, AvailableAt: open.Add(time.Hour), Volume: 1200,
		Trade: marketdata.OHLC{Open: px("5100.25"), High: px("5102"), Low: px("5099.5"), Close: px("5101.75")}}
}

// cmeTradeFile is a synthetic March 2024 ESH2024 file.
func cmeTradeFile(t *testing.T) File {
	t.Helper()
	return File{
		Key: Key{Source: "databento", Symbol: "ESH2024", Interval: H1, Year: 2024, Month: time.March},
		Meta: Meta{RawFingerprint: "sha256:month", BuilderVersion: "builder-v1", ValidatorVersion: "validator-v1",
			AvailabilityPolicy: PolicyScheduledCloseV1, BuiltAt: utc(2026, 11, 26, 12),
			Trade: &TradeMeta{PriceBasis: PriceBasisTrade, Currency: "USD", VolumeUnit: VolumeContracts,
				Adjustment: AdjustmentUnadjusted, AdjustmentEvidence: EvidenceDocumented,
				SnapshotFingerprint: testSnapshot, SnapshotAsOf: "2024-04-01", Calendar: CalendarCMEEquityIndexV1}},
		Bars: []marketdata.Bar{cmeTradeBar(t, time.March, 1, 9), cmeTradeBar(t, time.March, 15, 9)},
	}
}

func TestCMETradeFile_RoundTrips(t *testing.T) {
	f := cmeTradeFile(t)
	f.Bad = []BadRecord{{Time: cmeHour(t, time.March, 15, 10), Reason: ReasonNonSession, RawRow: 3}}
	text := encode(t, f)

	got, err := Decode(strings.NewReader(text))

	require.NoError(t, err)
	assert.Equal(t, f.Key, got.Key)
	assert.Equal(t, f.Meta, got.Meta)
	assert.Equal(t, f.Bad, got.Bad)
	require.Len(t, got.Bars, 2)
	for i, b := range got.Bars {
		want := f.Bars[i]
		want.Instrument = "ESH2024"
		assert.Equal(t, want, b)
	}
	assert.Equal(t, text, encode(t, got))
}

// cmeDailyFile is a synthetic March 2024 ESH2024 daily file: trade date
// 2024-03-04, which opens on Sunday, and the expiry day.
func cmeDailyFile(t *testing.T) File {
	t.Helper()
	bar := func(open, available time.Time) marketdata.Bar {
		return marketdata.Bar{Time: open, AvailableAt: available, Volume: 27600,
			Trade: marketdata.OHLC{Open: px("5100.25"), High: px("5102"), Low: px("5099.5"), Close: px("5101.75")}}
	}
	f := cmeTradeFile(t)
	f.Key.Interval = D1
	f.Meta.AvailabilityPolicy = PolicyCMESessionCloseV1
	f.Meta.Trade.DerivedFrom = Derivation{Interval: "h1", Version: "20261126T120000.000000000Z-54b64bba890d"}
	f.Bars = []marketdata.Bar{
		bar(cmeHour(t, time.March, 3, 18), cmeHour(t, time.March, 4, 17)),
		bar(cmeHour(t, time.March, 14, 18), cmeHour(t, time.March, 15, 10)),
	}
	return f
}

func TestCMEDailyTradeFile_RoundTrips(t *testing.T) {
	f := cmeDailyFile(t)
	text := encode(t, f)

	got, err := Decode(strings.NewReader(text))

	require.NoError(t, err)
	assert.Equal(t, f.Meta, got.Meta)
	require.Len(t, got.Bars, 2)
	assert.Equal(t, text, encode(t, got))
	assert.Contains(t, text, `,"derived_from":{"interval":"h1","version":"20261126T120000.000000000Z-54b64bba890d"}}`+"\n",
		"written last")
	assert.NotContains(t, encode(t, cmeTradeFile(t)), "derived_from", "an h1 file is as before")
	assert.NotContains(t, encode(t, tradeFile(t)), "derived_from", "an equity file is as before")
}

func TestCMEDailyTradeFile_Refusals(t *testing.T) {
	require.NoError(t, cmeDailyFile(t).Validate())
	for name, change := range map[string]func(*File){
		"hourly policy":   func(f *File) { f.Meta.AvailabilityPolicy = PolicyScheduledCloseV1 },
		"no derivation":   func(f *File) { f.Meta.Trade.DerivedFrom = Derivation{} },
		"derived from d1": func(f *File) { f.Meta.Trade.DerivedFrom.Interval = "d1" },
		"no version":      func(f *File) { f.Meta.Trade.DerivedFrom.Version = "" },
		"a path version":  func(f *File) { f.Meta.Trade.DerivedFrom.Version = "../x" },
		"not a session open": func(f *File) {
			f.Bars[0].Time = f.Bars[0].Time.Add(time.Hour)
		},
		"the hourly availability": func(f *File) { f.Bars[0].AvailableAt = f.Bars[0].Time.Add(time.Hour) },
		"available at the close":  func(f *File) { f.Bars[1].AvailableAt = cmeHour(t, time.March, 15, 9) },
	} {
		f := cmeDailyFile(t)
		change(&f)
		assert.ErrorIs(t, f.Validate(), ErrMalformedData, name)
	}

	equity := tradeFile(t)
	equity.Meta.Trade.DerivedFrom = Derivation{Interval: "h1", Version: "v1"}
	assert.ErrorIs(t, equity.Validate(), ErrMalformedData, "an equity series is not derived")
}

func TestCMETradeFile_Refusals(t *testing.T) {
	for name, change := range map[string]func(*File){
		"d1 hourly policy":   func(f *File) { f.Key.Interval = D1 },
		"d1 underived":       func(f *File) { f.Key.Interval, f.Meta.AvailabilityPolicy = D1, PolicyCMESessionCloseV1 },
		"h1 daily policy":    func(f *File) { f.Meta.AvailabilityPolicy = PolicyCMESessionCloseV1 },
		"derived h1":         func(f *File) { f.Meta.Trade.DerivedFrom = Derivation{Interval: "h1", Version: "v1"} },
		"equity policy":      func(f *File) { f.Meta.AvailabilityPolicy = PolicyUSEquityCloseV2 },
		"equity calendar":    func(f *File) { f.Meta.Trade.Calendar = CalendarUSEquityV3 },
		"shares":             func(f *File) { f.Meta.Trade.VolumeUnit = VolumeShares },
		"not a contract":     func(f *File) { f.Key.Symbol = "SPY" },
		"unknown root":       func(f *File) { f.Key.Symbol = "NQH2024" },
		"the daily break":    func(f *File) { f.Bars[0] = cmeTradeBar(t, time.March, 1, 17) },
		"after last trade":   func(f *File) { f.Bars[1] = cmeTradeBar(t, time.March, 15, 10) },
		"a holiday":          func(f *File) { f.Bars[1] = cmeTradeBar(t, time.March, 29, 9) },
		"late availability":  func(f *File) { f.Bars[0].AvailableAt = f.Bars[0].AvailableAt.Add(time.Second) },
		"early availability": func(f *File) { f.Bars[0].AvailableAt = f.Bars[0].AvailableAt.Add(-time.Second) },
		"off the hour": func(f *File) {
			f.Bars[0].Time = f.Bars[0].Time.Add(time.Minute)
		},
	} {
		f := cmeTradeFile(t)
		change(&f)
		assert.ErrorIs(t, f.Validate(), ErrMalformedData, name)
	}
}

func TestCMEDispatch_GapsSpanAndUnknownInstrument(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	bars := cmeBars(cmeHour(t, time.March, 5, 16), cmeHour(t, time.March, 5, 19))
	gaps, err := TradeGapsWith(cal, "ESH2024", H1, bars, nil)
	require.NoError(t, err)
	want, err := CMEEquityIndexGapsWith(CMEContract{Year: 2024, Month: time.March}, bars, nil)
	require.NoError(t, err)
	assert.Equal(t, want, gaps)
	require.Len(t, gaps, 1)
	assert.Equal(t, 1, gaps[0].Bars, "the 18:00 hour; 17:00 is the daily break")

	from, to, err := TradeCalendarSpan(cal)
	require.NoError(t, err)
	assert.Equal(t, cmeTime(t, 2023, time.November, 30, 18, 0), from)
	assert.Equal(t, cmeTime(t, 2024, time.December, 31, 18, 0), to)

	_, err = TradeGapsWith(cal, "SPY", H1, nil, nil)
	assert.ErrorIs(t, err, marketdata.ErrFuturesSymbol)
}

func TestCMEDispatch_CountAndFirst(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	later := utc(2026, 1, 1, 0)
	count := func(from, to, now time.Time) int {
		n, err := CountTradeExpected(cal, "ESH2024", H1, PolicyUSEquityCloseV2, from, to, now, nil)
		require.NoError(t, err)
		return n
	}

	// 2024-03-15: the hours 00:00 to 09:00 New York, then the contract is over.
	day := cmeHour(t, time.March, 15, 0)
	assert.Equal(t, 10, count(day, utc(2030, 1, 1, 0), later))
	assert.Equal(t, 0, count(cmeHour(t, time.March, 15, 10), utc(2030, 1, 1, 0), later), "nothing after expiry")
	assert.Equal(t, 9, count(day, later, cmeHour(t, time.March, 15, 9).Add(59*time.Minute)), "the 09:00 hour is not over")
	assert.Equal(t, 9, count(day.Add(time.Minute), later, later), "from is an opening time")

	known, err := CountTradeExpected(cal, "ESH2024", H1, "", day, later, later, func(h time.Time) (bool, error) {
		return h.Equal(day), nil
	})
	require.NoError(t, err)
	assert.Equal(t, 9, known)

	first, ok, err := FirstTradeSessionIn(cal, "ESH2024", H1, "", cmeHour(t, time.March, 28, 0), later, later)
	require.NoError(t, err)
	assert.False(t, ok, "expired: %v", first)

	// A holiday, Good Friday: nothing from Thursday's break to Sunday evening.
	first, ok, err = FirstTradeSessionIn(cal, "ESM2024", H1, "", cmeHour(t, time.March, 28, 17), later, later)
	require.NoError(t, err)
	require.True(t, ok)
	open := cmeHour(t, time.March, 31, 18)
	assert.Equal(t, Session{Open: open, Close: open.Add(time.Hour), Available: open.Add(time.Hour)}, first)

	for _, from := range []time.Time{utc(2023, 11, 1, 0), utc(2025, 1, 2, 12)} {
		_, err = CountTradeExpected(cal, "ESH2025", H1, "", from, from.Add(48*time.Hour), later, nil)
		assert.ErrorIs(t, err, ErrOutsideCalendar, "%s", from)
		_, _, err = FirstTradeSessionIn(cal, "ESH2025", H1, "", from, from.Add(48*time.Hour), later)
		assert.ErrorIs(t, err, ErrOutsideCalendar, "%s", from)
	}
	// A contract far past the calendar is not taken to have expired.
	_, err = CountTradeExpected(cal, "ESH2030", H1, "", utc(2025, 6, 2, 12), utc(2025, 6, 3, 12), later, nil)
	assert.ErrorIs(t, err, ErrOutsideCalendar)

	// Wholly after a contract past the calendar expired, there is nothing to ask.
	from, to := utc(2030, 6, 3, 0), utc(2030, 7, 1, 0)
	n, err := CountTradeExpected(cal, "ESH2030", H1, "", from, to, utc(2031, 1, 1, 0), nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	_, ok, err = FirstTradeSessionIn(cal, "ESH2030", H1, "", from, to, utc(2031, 1, 1, 0))
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCMEDispatch_Latest(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	last := cmeHour(t, time.March, 15, 9)
	for _, now := range []time.Time{last.Add(time.Hour), cmeHour(t, time.March, 20, 12), utc(2026, 6, 1, 0)} {
		s, err := LatestTradeSession(cal, "ESH2024", H1, PolicyUSEquityCloseV2, now)
		require.NoError(t, err)
		assert.Equal(t, Session{Open: last, Close: last.Add(time.Hour), Available: last.Add(time.Hour)}, s, "%s", now)
	}
	s, err := LatestTradeSession(cal, "ESM2024", H1, "", cmeHour(t, time.March, 5, 18).Add(30*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, cmeHour(t, time.March, 5, 16), s.Open, "the running hour is not over; 17:00 has no bar")

	_, err = LatestTradeSession(cal, "ESH2025", H1, "", utc(2025, 2, 3, 12))
	assert.ErrorIs(t, err, ErrOutsideCalendar, "a live time past the end")
	// Also when the walk back would pass the daily break into the span.
	_, err = LatestTradeSession(cal, "ESH2025", H1, "", cmeTime(t, 2024, time.December, 31, 18, 30))
	assert.ErrorIs(t, err, ErrOutsideCalendar)
	s, err = LatestTradeSession(cal, "ESH2025", H1, "", cmeTime(t, 2024, time.December, 31, 18, 0))
	require.NoError(t, err)
	assert.Equal(t, cmeTime(t, 2024, time.December, 31, 16, 0), s.Open, "at the end, not past it")
}

func TestCMEDispatch_NextOpening(t *testing.T) {
	const cal = CalendarCMEEquityIndexV1
	next := func(instrument string, at time.Time) time.Time {
		got, err := NextTradeOpening(cal, instrument, H1, at)
		require.NoError(t, err)
		return got
	}
	assert.Equal(t, cmeHour(t, time.March, 5, 18), next("ESM2024", cmeHour(t, time.March, 5, 17)))
	assert.Equal(t, cmeHour(t, time.March, 31, 18), next("ESM2024", cmeHour(t, time.March, 29, 0)), "a holiday")
	// Outside the span only the regular week is known.
	assert.Equal(t, cmeTime(t, 2025, time.March, 2, 18, 0), next("ESM2025", cmeTime(t, 2025, time.March, 1, 0, 0)))
	assert.Equal(t, cmeTime(t, 2025, time.March, 4, 18, 0), next("ESM2025", cmeTime(t, 2025, time.March, 4, 17, 0)))
	for _, at := range []time.Time{cmeHour(t, time.March, 15, 10), utc(2027, 1, 1, 0)} {
		assert.Equal(t, 9999, next("ESH2024", at).Year(), "no bar after expiry")
	}
	assert.Equal(t, 9999, next("ESH2030", utc(2030, 6, 3, 0)).Year(), "no bar after expiry past the calendar")
}
