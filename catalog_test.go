package trader

import (
	"context"
	"slices"
	"testing"
	"time"

	instr "github.com/rustyeddy/trader/instrument"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRate_Constants(t *testing.T) {
	assert.Equal(t, rt(10_000), rateOnePercent, "1%")
	assert.Equal(t, rt(20_000), rateTwoPercent, "2%")
	assert.Equal(t, rt(50_000), rateFivePercent, "5%")
	assert.Equal(t, rt(1_000_000), rateOne, "100%")
	assert.Equal(t, rt(500_000), num.Half, "50%")
}

// rawFuture is a dated ES or MES contract on its root's terms, at 10% margin.
func rawFuture(key, root string, year int, month time.Month) rawMarket {
	r := goodRaw(key)
	r.other = must1(instr.NewFuture(root, time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)))
	r.tick, r.multiplier = "0.25", rt(50_000_000)
	if root == "MES" {
		r.multiplier = rt(5_000_000)
	}
	r.rules.marginRate = rt(100_000)
	r.rules.unbounded = false  // a future may not bypass the price bound
	r.rules.fee = &num.Price{} // an explicit zero: a future must state its fee
	return r
}

func TestNewCatalog_RefusesAFutureThatBypassesThePriceBound(t *testing.T) {
	r := rawFuture("ESH2024", "ES", 2024, time.March)
	r.rules.unbounded = true

	c, err := newCatalog(r.config(t))

	require.ErrorIs(t, err, errCatalog)
	assert.Nil(t, c)
}

func TestMarket_PerContract_AppliesTheMultiplier(t *testing.T) {
	futures := futuresMarkets(t)
	for _, tc := range []struct {
		m    *market
		want string
	}{
		{futures.byKey["ESH2024"], "550"},
		{futures.byKey["MESH2024"], "55"},
		{testMarkets().byKey["EURUSD"], "11"},
	} {
		got, err := tc.m.perContract(num.MustParsePrice("11"))

		require.NoError(t, err)
		assert.Equal(t, num.MustParsePrice(tc.want), got, tc.m.key)
	}
}

func TestMarket_RiskToStop_AppliesTheMultiplier(t *testing.T) {
	futures := futuresMarkets(t)
	entry, stop := num.MustParsePrice("5000"), num.MustParsePrice("4990")

	es, err := futures.byKey["ESH2024"].riskToStop(long, qty(1), entry, stop)
	require.NoError(t, err)
	mes, err := futures.byKey["MESH2024"].riskToStop(long, qty(1), entry, stop)
	require.NoError(t, err)
	past, err := futures.byKey["ESH2024"].riskToStop(short, qty(1), entry, stop)
	require.NoError(t, err)

	assert.Equal(t, usd(500), es)
	assert.Equal(t, usd(50), mes)
	assert.Equal(t, usd(0), past, "a short entered beyond its stop")
}

// contracts are the futures contracts the symbols name.
func contracts(t *testing.T, symbols ...string) []marketdata.FuturesContract {
	t.Helper()
	var out []marketdata.FuturesContract
	for _, s := range symbols {
		c, err := marketdata.ParseFuturesContract(s)
		require.NoError(t, err)
		out = append(out, c)
	}
	return out
}

// feesPerSide are ES's and MES's fees per contract per side.
func feesPerSide(es, mes string) map[string]num.Price {
	return map[string]num.Price{"ES": num.MustParsePrice(es), "MES": num.MustParsePrice(mes)}
}

func TestNewCatalog_ChecksTheFee(t *testing.T) {
	fee := num.MustParsePrice("0.001")

	future := rawFuture("ESH2024", "ES", 2024, time.March)
	future.rules.fee = nil
	_, err := newCatalog(future.config(t))
	require.ErrorIs(t, err, errCatalog, "no silent zero fee for a future")

	cad := goodRaw("USDCAD")
	cad.base, cad.quote, cad.settle = "USD", "CAD", "CAD"
	cad.rules.fee = &fee
	_, err = newCatalog(cad.config(t))
	require.ErrorIs(t, err, errCatalog, "a fee is in USD")

	eur := goodRaw("EURUSD")
	eur.rules.fee = &fee
	_, err = newCatalog(eur.config(t))
	require.NoError(t, err)
}

func TestFuturesCatalog_NeedsAFeeForESAndForMESOnly(t *testing.T) {
	zero := num.Price{}
	for _, tc := range []struct {
		name  string
		fees  map[string]num.Price
		names string
	}{
		{"nil", nil, "for ES"},
		{"empty", map[string]num.Price{}, "for ES"},
		{"ES only", map[string]num.Price{"ES": zero}, "for MES"},
		{"MES only", map[string]num.Price{"MES": zero}, "for ES"},
		{"another root", map[string]num.Price{"ES": zero, "MES": zero, "CL": zero}, `"CL"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := futuresCatalog(tc.fees, contracts(t, "ESH2024")...)

			require.ErrorIs(t, err, errCatalog)
			assert.Contains(t, err.Error(), tc.names)
			assert.Nil(t, c)
		})
	}
}

func TestFuturesCatalog_HoldsTheContractsAndIsResearchOnly(t *testing.T) {
	base := []string{ReasonNoBidOrAsk, ReasonAssumedMargin, ReasonNoDailySettlement}
	for _, tc := range []struct {
		name, es, mes string
		reasons       []string
	}{
		{"both charged", "2.50", "0.62", base},
		{"ES zero", "0", "0.62", base},
		{"MES zero", "2.50", "0", base},
		{"both zero", "0", "0", append(slices.Clone(base), ReasonCostsNone)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := futuresCatalog(feesPerSide(tc.es, tc.mes), contracts(t, "ESH2024", "MESH2024")...)

			require.NoError(t, err)
			assert.Equal(t, tc.reasons, c.researchOnly)
			assert.Equal(t, []string{"ESH2024", "MESH2024"}, c.keys())
			for key, want := range map[string]struct {
				root, fee  string
				multiplier rate
			}{
				"ESH2024":  {"ES", tc.es, rt(50_000_000)},
				"MESH2024": {"MES", tc.mes, rt(5_000_000)},
			} {
				m := c.byKey[key]
				assert.Equal(t, instr.FutureID(want.root, time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)), m.instrument.ID())
				assert.Equal(t, "SIM", m.listing.Provider())
				assert.True(t, m.listing.Tradable())
				assert.Equal(t, want.multiplier, m.multiplier)
				assert.Equal(t, num.MustParsePrice("0.25"), m.tick)
				assert.Equal(t, oneUnit, m.unitStep)
				assert.Equal(t, oneUnit, m.rules.minUnits)
				assert.Equal(t, rt(100_000), m.rules.marginRate)
				require.NotNil(t, m.rules.fee)
				assert.Equal(t, num.MustParsePrice(want.fee), *m.rules.fee)
				assert.Nil(t, m.rules.entryBuffer)
				assert.Nil(t, m.rules.entryBufferRate)
				assert.False(t, m.rules.unbounded)
			}
		})
	}
}

func TestNewCatalog_ValuesADatedESOrMESContract(t *testing.T) {
	for _, tc := range []struct {
		r          rawMarket
		multiplier rate
	}{
		{rawFuture("ESH2024", "ES", 2024, time.March), rt(50_000_000)},
		{rawFuture("ESM2010", "ES", 2010, time.June), rt(50_000_000)},
		{rawFuture("MESH2024", "MES", 2024, time.March), rt(5_000_000)},
		{rawFuture("MESM2019", "MES", 2019, time.June), rt(5_000_000)},
	} {
		t.Run(tc.r.key, func(t *testing.T) {
			c, err := newCatalog(tc.r.config(t))

			require.NoError(t, err)
			m := c.byKey[tc.r.key]
			assert.True(t, m.isFuture())
			assert.Equal(t, tc.multiplier, m.multiplier)
			assert.Equal(t, num.MustParsePrice("0.25"), m.tick)
			assert.Equal(t, oneUnit, m.unitStep)
			assert.Equal(t, usdCurrency, m.quote)
			assert.Equal(t, num.Currency{}, m.base)
		})
	}
	for key, m := range testMarkets().byKey {
		assert.Equal(t, rateOne, m.multiplier, key)
		assert.False(t, m.isFuture(), key)
	}
}

func TestNewCatalog_RefusesAFutureOffItsRootsTerms(t *testing.T) {
	es := func(mutate func(*rawMarket)) rawMarket {
		r := rawFuture("ESH2024", "ES", 2024, time.March)
		mutate(&r)
		return r
	}
	for name, r := range map[string]rawMarket{
		"a multiplier of 1":            es(func(r *rawMarket) { r.multiplier = rateOne }),
		"the other root's multiplier":  es(func(r *rawMarket) { r.multiplier = rt(5_000_000) }),
		"another tick":                 es(func(r *rawMarket) { r.tick = "0.01" }),
		"settled in another currency":  es(func(r *rawMarket) { r.settle = "EUR" }),
		"a unit step of ten":           es(func(r *rawMarket) { r.step = qty(10) }),
		"a fractional unit step":       es(func(r *rawMarket) { r.step = num.MustParseQuantity("0.5") }),
		"an unknown root":              rawFuture("CLH2024", "CL", 2024, time.March),
		"a month that is not listed":   rawFuture("ESF2024", "ES", 2024, time.January),
		"before the first ES contract": rawFuture("ESH2010", "ES", 2010, time.March),
		"before the first MES one":     rawFuture("MESH2019", "MES", 2019, time.March),
	} {
		t.Run(name, func(t *testing.T) {
			c, err := newCatalog(r.config(t))

			require.ErrorIs(t, err, errUnsupportedInstrument)
			assert.Nil(t, c)
		})
	}
}

func TestMarket_CheckOrderPrices_AtTheFuturesTick(t *testing.T) {
	c, err := newCatalog(rawFuture("ESH2024", "ES", 2024, time.March).config(t))
	require.NoError(t, err)
	m := c.byKey["ESH2024"]

	require.NoError(t, m.checkOrderPrices(&order{price: num.MustParsePrice("5000.25")}))
	require.ErrorIs(t, m.checkOrderPrices(&order{price: num.MustParsePrice("5000.10")}), errInvalidOrder)
}

// rawMarket builds one catalog entry with every part adjustable, so a test can
// break exactly one rule.
type rawMarket struct {
	key, symbol  string
	base, quote  string
	settle       string
	multiplier   num.Rate
	tick         string
	step         num.Quantity
	tradable     bool
	rules        tradingRules
	equityTicker string           // when set, the instrument is this equity instead of a pair
	other        instr.Instrument // when set, the instrument instead of a pair or an equity
}

func goodRaw(key string) rawMarket {
	return rawMarket{key: key, symbol: key, base: "EUR", quote: "USD", settle: "USD", multiplier: rateOne,
		tick: "0.00001", step: oneUnit, tradable: true,
		rules: tradingRules{marginRate: rateTwoPercent, minUnits: oneUnit, unbounded: true}}
}

func (r rawMarket) config(t *testing.T) marketConfig {
	t.Helper()
	var ins instr.Instrument
	var err error
	switch {
	case !r.other.ID().IsZero():
		ins = r.other
	case r.equityTicker != "":
		ins, err = instr.NewEquity("NASDAQ", r.equityTicker)
	default:
		ins, err = instr.NewCurrencyPair(num.MustParseCurrency(r.base), num.MustParseCurrency(r.quote))
	}
	require.NoError(t, err)
	spec, err := instr.NewSpec(num.MustParsePrice(r.tick), r.step, r.multiplier, num.MustParseCurrency(r.settle))
	require.NoError(t, err)
	listing, err := instr.NewListing(instr.ListingParams{Instrument: ins, Provider: "TEST", Symbol: r.symbol, Spec: spec, Tradable: r.tradable})
	require.NoError(t, err)
	return marketConfig{key: r.key, instrument: ins, listing: listing, rules: r.rules}
}

func TestDefaultCatalog_HoldsTheSimulatedMarkets(t *testing.T) {
	c := testMarkets()

	assert.Equal(t, []string{"AUDUSD", "EURUSD", "GBPUSD", "NZDUSD", "USDCAD", "USDCHF", "USDJPY"}, c.keys())
	eur, ok := c.lookup("EURUSD")
	require.True(t, ok)
	assert.Equal(t, rateTwoPercent, eur.rules.marginRate)
	assert.Equal(t, px(1), eur.tick)
	assert.Equal(t, oneUnit, eur.unitStep)
	assert.Equal(t, usdCurrency, eur.quote)
	assert.True(t, eur.listing.Tradable())
	assert.Equal(t, instr.CurrencyPairID(num.MustParseCurrency("EUR"), usdCurrency), eur.instrument.ID())
	gbp, ok := c.lookup("GBPUSD")
	require.True(t, ok)
	assert.Equal(t, rateFivePercent, gbp.rules.marginRate)
	aud, ok := c.lookup("AUDUSD")
	require.True(t, ok)
	assert.Equal(t, rateFivePercent, aud.rules.marginRate)
	assert.Equal(t, px(1), aud.tick)
	assert.Equal(t, oneUnit, aud.unitStep)
	assert.Equal(t, usdCurrency, aud.quote)
	assert.True(t, aud.listing.Tradable())
	assert.Equal(t, instr.CurrencyPairID(num.MustParseCurrency("AUD"), usdCurrency), aud.instrument.ID())
	nzd, ok := c.lookup("NZDUSD")
	require.True(t, ok)
	assert.Equal(t, rateFivePercent, nzd.rules.marginRate)
	assert.Equal(t, px(1), nzd.tick)
	assert.Equal(t, oneUnit, nzd.unitStep)
	assert.Equal(t, usdCurrency, nzd.quote)
	assert.True(t, nzd.listing.Tradable())
	assert.Equal(t, instr.CurrencyPairID(num.MustParseCurrency("NZD"), usdCurrency), nzd.instrument.ID())
}

func TestCatalogs_AreIndependent(t *testing.T) {
	a, b := testMarkets(), testMarkets()
	require.NotSame(t, a, b)

	extended := withMarket(t, a, testInstrument("EXTRA"))

	_, inExtended := extended.lookup("EXTRA")
	_, inA := a.lookup("EXTRA")
	_, inB := b.lookup("EXTRA")
	assert.True(t, inExtended)
	assert.False(t, inA, "building a catalog from another never changes it")
	assert.False(t, inB)
}

func TestNewCatalog_RejectsWhatIsInconsistent(t *testing.T) {
	good := goodRaw("EURUSD")
	other := goodRaw("GBPUSD")
	other.base = "GBP"

	mismatched := good.config(t)
	mismatched.listing = other.config(t).listing // lists GBP/USD, not its EUR/USD instrument

	sameIDOtherKey := good
	sameIDOtherKey.key, sameIDOtherKey.symbol = "EUR_USD", "EUR_USD"

	symbolClash := other
	symbolClash.symbol = "EURUSD" // another entry's key

	future := goodRaw("ESZ6")
	future.other = must1(instr.NewFuture("ES", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))

	equityTimesTwo := goodRaw("AAPL")
	equityTimesTwo.equityTicker, equityTimesTwo.multiplier = "AAPL", rt(2_000_000)

	settlesElsewhere := good
	settlesElsewhere.settle = "EUR"

	timesTwo := good
	timesTwo.multiplier = rt(2_000_000)

	noMargin := good
	noMargin.rules.marginRate = num.Rate{}

	negativeMargin := good
	negativeMargin.rules.marginRate = rt(-1)

	minAboveMax := good
	minAboveMax.rules.minUnits, minAboveMax.rules.maxUnits = qty(10), qty(5)

	tests := []struct {
		name    string
		entries []marketConfig
		wantErr error
	}{
		{"no engine key", []marketConfig{func() marketConfig { c := good.config(t); c.key = ""; return c }()}, errCatalog},
		{"no instrument", []marketConfig{{key: "X"}}, errCatalog},
		{"a listing for another instrument", []marketConfig{mismatched}, errCatalog},
		{"one instrument under two keys", []marketConfig{good.config(t), sameIDOtherKey.config(t)}, errCatalog},
		{"one key twice", []marketConfig{good.config(t), good.config(t)}, errCatalog},
		{"a symbol claimed by two entries", []marketConfig{good.config(t), symbolClash.config(t)}, errCatalog},
		{"a future", []marketConfig{future.config(t)}, errUnsupportedInstrument},
		{"an equity with a contract multiplier other than 1", []marketConfig{equityTimesTwo.config(t)}, errUnsupportedInstrument},
		{"settlement is not the quote currency", []marketConfig{settlesElsewhere.config(t)}, errUnsupportedInstrument},
		{"a contract multiplier other than 1", []marketConfig{timesTwo.config(t)}, errUnsupportedInstrument},
		{"no margin rate", []marketConfig{noMargin.config(t)}, errCatalog},
		{"a negative margin rate", []marketConfig{negativeMargin.config(t)}, errCatalog},
		{"a minimum above the maximum", []marketConfig{minAboveMax.config(t)}, errCatalog},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := newCatalog(tt.entries...)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Nil(t, c)
		})
	}

	_, err := newCatalog(good.config(t), other.config(t))
	require.NoError(t, err, "two different instruments are fine")
}

func TestNewCatalog_AMinimumOrMaximumNeedNotBeAMultipleOfTheStep(t *testing.T) {
	r := goodRaw("EURUSD")
	r.step = qty(300)
	r.rules.minUnits, r.rules.maxUnits = qty(100), qty(5000) // sizing rounds down to the step

	_, err := newCatalog(r.config(t))

	require.NoError(t, err)
}

func TestCatalog_LookupIsExactAndKeyForTranslatesProviderSymbols(t *testing.T) {
	// The engine key is EURUSD; this provider spells the pair EUR_USD.
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)

	_, ok := c.lookup("EURUSD")
	assert.True(t, ok)
	_, ok = c.lookup("EUR_USD")
	assert.False(t, ok, "a provider spelling is not an engine key: no fallback")
	_, ok = c.lookup("eurusd")
	assert.False(t, ok)

	for _, symbol := range []string{"EURUSD", "EUR_USD"} {
		key, err := c.keyFor(symbol)
		require.NoError(t, err)
		assert.Equal(t, "EURUSD", key, symbol)
	}
	_, err = c.keyFor("EUR/USD")
	require.ErrorIs(t, err, errUnknownInstrument)
}

func barsOf(instrument string, closes ...int64) *marketdata.Series {
	md := &marketdata.Series{Instrument: instrument, Interval: "d1"}
	for i, p := range closes {
		md.Bars = append(md.Bars, marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, i),
			Mid: marketdata.OHLC{Open: px(p), High: px(p), Low: px(p), Close: px(p)}, AvailableAt: testStart.AddDate(0, 0, i+1)})
	}
	return md
}

func TestCatalog_NormalizeGivesTheEngineOneKeyPerInstrument(t *testing.T) {
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)

	md := barsOf("EUR_USD", 110000, 110100)
	require.NoError(t, c.normalize(md))

	assert.Equal(t, "EURUSD", md.Instrument)
	for _, b := range md.Bars {
		assert.Equal(t, "EURUSD", b.Instrument)
	}
}

func TestCatalog_NormalizeRefusesWhatItCannotPlace(t *testing.T) {
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	r.tick = "0.00005"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)

	require.ErrorIs(t, c.normalize(barsOf("AUDUSD", 110000)), errUnknownInstrument, "no permissive fallback")

	mixed := barsOf("EURUSD", 110000)
	mixed.Bars[0].Instrument = "AUDUSD"
	require.Error(t, c.normalize(mixed), "a bar of another instrument in the set")

}

// A bar is an observation: normalizing gives it the engine key and nothing else.
// A mid between two ticks, which an odd spread gives, and the bid and ask it came
// from all reach the engine exactly as they were (#750).
func TestCatalog_NormalizeKeepsEveryPriceSeriesAsItWas(t *testing.T) {
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)
	b := spreadBar(1, 110000, 110100, 109900, 110000)
	b.Instrument = "EUR_USD"
	b.Ask = marketdata.OHLC{Open: px(109997), High: px(110097), Low: px(109897), Close: px(109997)} // the bid + 7 points
	b.Mid, err = marketdata.MidOf(b.Bid, b.Ask)
	require.NoError(t, err)
	require.Equal(t, num.MustParsePrice("1.099935"), b.Mid.Open, "a seven-point spread: the mid is half a tick")
	md := &marketdata.Series{Source: "t", Instrument: "EUR_USD", Interval: "h1", Bars: []marketdata.Bar{b}}
	require.NoError(t, md.Validate())

	require.NoError(t, c.normalize(md))

	want := b
	want.Instrument = "EURUSD"
	assert.Equal(t, []marketdata.Bar{want}, md.Bars)
	require.NoError(t, md.Validate())
}

func TestCatalog_MarginDiffersByMarketAndRate(t *testing.T) {
	c := testMarkets()

	eur, err := c.marginFor("EURUSD", qty(10000), px(110000), usdCurrency)
	require.NoError(t, err)
	gbp, err := c.marginFor("GBPUSD", qty(10000), px(110000), usdCurrency)
	require.NoError(t, err)

	assert.Equal(t, usd(220), eur, "2%")
	assert.Equal(t, usd(550), gbp, "5%")
	assert.Panics(t, func() { _, _ = c.marginFor("NOPE", qty(1), px(1), usdCurrency) }, "an unknown market is a bug, not a zero")
}

// Two markets with their own tick, unit step, margin rate and limits are sized
// by their own rules, in one account.
func TestAccount_Size_UsesEachMarketsOwnRules(t *testing.T) {
	captureLogs(t)
	wide := testInstrument("WIDE")
	wide.marginRate = rateFivePercent
	wide.unitStep = qty(100)
	wide.minUnits = qty(100)
	cat := withMarket(t, testMarkets(), wide)
	a := newAccount("a", usd(10000), cat)

	eur := openOrderAt("EURUSD", long, eurusd1_10)
	require.NoError(t, a.size(eur, reserving(cents(0))))
	assert.Equal(t, qty(9090), eur.units)

	w := openOrderAt("WIDE", long, eurusd1_10)
	require.NoError(t, a.size(w, reserving(cents(0))))
	assert.Equal(t, qty(9000), w.units, "WIDE's step of 100")
}

func TestAccount_Size_FractionalUnitStep(t *testing.T) {
	captureLogs(t)
	half := testInstrument("HALF")
	half.unitStep = num.MustParseQuantity("0.5")
	half.minUnits = num.MustParseQuantity("1.5")
	half.maxUnits = num.MustParseQuantity("9000.25")
	cat := withMarket(t, testMarkets(), half)

	o := openOrderAt("HALF", long, eurusd1_10)
	require.NoError(t, newAccount("a", usd(10000), cat).size(o, reserving(cents(0))))
	assert.Equal(t, num.MustParseQuantity("9000"), o.units, "the maximum 9000.25 is rounded down to the 0.5 step")

	small := openOrderAt("HALF", long, eurusd1_10)
	err := newAccount("a", usd(1), cat).size(small, reserving(cents(0))) // 0.9 units: below the 1.5 minimum
	require.ErrorIs(t, err, errOrderTooSmall)
	assert.Contains(t, err.Error(), "minimum 1.5")
}

func TestAccount_Size_ANonTradableListingIsRefusedForOrders(t *testing.T) {
	data := testInstrument("DATAONLY")
	data.untradable = true
	cat := withMarket(t, testMarkets(), data)
	o := openOrderAt("DATAONLY", long, eurusd1_10)

	err := newAccount("a", usd(10000), cat).size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errNotTradable)
	assert.False(t, isRejection(err), "a configuration error, not a trading outcome")
	assert.True(t, o.units.IsZero())
}

func TestAccount_Size_ChecksTheMarketFromItsOwnCatalog(t *testing.T) {
	// Another run's markets never leak in: a market only the other catalog has
	// is unknown here.
	other := withMarket(t, testMarkets(), testInstrument("OTHERONLY"))
	o := openOrderAt("OTHERONLY", long, eurusd1_10)

	err := newAccount("a", usd(10000), testMarkets()).size(o, reserving(cents(0)))

	require.ErrorIs(t, err, errUnknownInstrument)
	require.NoError(t, newAccount("a", usd(10000), other).size(openOrderAt("OTHERONLY", long, eurusd1_10), reserving(cents(0))))
}

// The spellings EURUSD and EUR_USD name one instrument. Normalized at the
// boundary they share one position queue, so a long and a short cannot be open
// at once under two spellings (the netting guarantee).
func TestBroker_OneInstrumentCannotHoldTwoPositionsUnderTwoSpellings(t *testing.T) {
	captureLogs(t)
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	cat, err := newCatalog(r.config(t))
	require.NoError(t, err)
	br := newBroker("t", cat)
	act := br.addAccount("a", usd(10000))

	feed := barsOf("EUR_USD", 110000, 110000, 110000)
	require.NoError(t, cat.normalize(feed))
	long1 := openOrderAt("EURUSD", long, px(110000))
	long1.accountID = "a"
	require.NoError(t, br.submit(context.Background(), long1))

	// A second open, this time naming the provider's spelling, is not a second
	// instrument: it is unknown to the engine, never a second queue.
	short1 := openOrderAt("EUR_USD", short, px(110000))
	short1.accountID = "a"
	err = br.submit(context.Background(), short1)
	require.ErrorIs(t, err, errUnknownInstrument)

	require.NoError(t, br.onBar(context.Background(), feed.Bars[1]))
	assert.Len(t, act.positions, 1)
	assert.Contains(t, act.positions, "EURUSD")
	assert.NotContains(t, act.positions, "EUR_USD")
	assert.Equal(t, time.Time{}, act.closedOutAt)
}

func TestEmax_Init_NeedsThePriceTickOfItsInstrument(t *testing.T) {
	err := (&emax{short: 2, long: 4, stopPct: rateOnePercent}).init()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no price tick")
}

func TestEmaxEach_TakesEachInstrumentsTickFromTheCatalog(t *testing.T) {
	coarse := testInstrument("COARSE")
	coarse.tick = "0.0005"
	cat := withMarket(t, testMarkets(), coarse)
	s := &emaxEach{id: "pair", instruments: []string{"EURUSD", "COARSE"}, short: 2, long: 3, stopPct: rateOnePercent, markets: cat}
	require.NoError(t, s.init())

	assert.Equal(t, px(1), s.byInstrument["EURUSD"].tick)
	assert.Equal(t, px(50), s.byInstrument["COARSE"].tick)

	// 1% of 1.10337 is 0.0110337: floored to the market's own tick, and the stop
	// on a whole tick of it.
	entry := px(110337)
	fine, err := s.byInstrument["EURUSD"].stopFor(entry, long)
	require.NoError(t, err)
	assert.Equal(t, px(110337-1103), fine, "1103 points on a 1-point tick")
	wide, err := s.byInstrument["COARSE"].stopFor(entry, long)
	require.NoError(t, err)
	assert.Equal(t, px(109200), wide, "1100 points (22 ticks of 50) below an entry off COARSE's tick: 1.09237, down to 1.09200")

	unknown := &emaxEach{id: "pair", instruments: []string{"NOPE"}, short: 2, long: 3, stopPct: rt(400), markets: cat}
	require.ErrorIs(t, unknown.init(), errUnknownInstrument)
}

// An open's prices must sit on its market's tick: an off-tick stop could
// execute at a price the market cannot trade, so it is refused, never rounded.
func TestAccount_Size_RefusesOrderPricesOffTheMarketsTick(t *testing.T) {
	captureLogs(t)
	coarse := testInstrument("COARSE")
	coarse.tick = "0.0005"
	cat := withMarket(t, testMarkets(), coarse)
	open := func(mutate func(*order)) *order {
		o := &order{Time: testStart, instrument: "COARSE", direction: long, action: open, orderType: marketOrder,
			price: px(110000), stopLoss: px(108900)} // 1.10000 and 1.08900 are whole 0.0005 ticks
		mutate(o)
		return o
	}

	require.NoError(t, newAccount("a", usd(10000), cat).size(open(func(*order) {}), reserving(cents(0))), "on the tick")
	require.NoError(t, newAccount("a", usd(10000), cat).size(open(func(o *order) { o.takeProfit = px(111000); o.trail = px(500) }), reserving(cents(0))))

	for name, mutate := range map[string]func(*order){
		"price":       func(o *order) { o.price = px(110001) },
		"stop loss":   func(o *order) { o.stopLoss = px(108999) },
		"take profit": func(o *order) { o.takeProfit = px(111001) },
		"trail":       func(o *order) { o.trail = px(501) },
	} {
		o := open(mutate)

		err := newAccount("a", usd(10000), cat).size(o, reserving(cents(0)))

		require.ErrorIs(t, err, errInvalidOrder, name)
		assert.False(t, isRejection(err), "an off-tick price is a strategy bug, not a trading outcome")
		assert.True(t, o.units.IsZero(), name)
	}

	// The same prices are fine on a market with a one-point tick.
	fine := open(func(o *order) { o.instrument = "EURUSD"; o.stopLoss = px(108999) })
	require.NoError(t, newAccount("a", usd(10000), cat).size(fine, reserving(cents(0))))
}

// A bar the catalog has not normalized must not reach the engine: it would
// silently miss the queue and the position held under the engine key. The
// frame is refused before the clock or any state moves.
func TestBroker_OnFrame_RefusesABarThatIsNotUnderAnEngineKey(t *testing.T) {
	captureLogs(t)
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	cat, err := newCatalog(r.config(t))
	require.NoError(t, err)
	br := newBroker("t", cat)
	act := br.addAccount("a", usd(10000))
	ctx := context.Background()

	pending := openOrderAt("EURUSD", long, px(110000))
	pending.accountID = "a"
	require.NoError(t, br.submit(ctx, pending))
	require.NoError(t, br.onBar(ctx, barsOf("EURUSD", 110000, 110000).Bars[1]))
	require.Contains(t, act.positions, "EURUSD")
	held := act.positions["EURUSD"].markPrice
	clock := br.clock
	queued := len(br.orders["EURUSD"])

	unnormalized := barsOf("EUR_USD", 111000, 111000).Bars[1]
	err = br.onBar(ctx, unnormalized)

	require.ErrorIs(t, err, errUnknownInstrument)
	assert.Contains(t, err.Error(), "normalize")
	assert.Equal(t, clock, br.clock, "the clock did not advance")
	assert.Equal(t, held, act.positions["EURUSD"].markPrice, "the position was not marked")
	assert.Len(t, br.orders["EURUSD"], queued, "the queues were not touched")

	// An unknown instrument is refused the same way.
	unknown := barsOf("AUDUSD", 100000, 100000).Bars[1]
	require.ErrorIs(t, br.onBar(ctx, unknown), errUnknownInstrument)
	assert.Equal(t, clock, br.clock)

	// The same bar, normalized, is processed.
	md := barsOf("EUR_USD", 111000, 111000, 111000)
	require.NoError(t, cat.normalize(md))
	require.NoError(t, br.onBar(ctx, md.Bars[2]))
	assert.Equal(t, px(111000), act.positions["EURUSD"].markPrice)
}

func TestCatalog_NormalizeChangesNothingWhenAnyBarIsRefused(t *testing.T) {
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)
	md := barsOf("EUR_USD", 110000, 110000, 110000)
	md.Bars[2].Instrument = "AUDUSD" // the last bar is another instrument's

	require.Error(t, c.normalize(md))

	assert.Equal(t, "EUR_USD", md.Instrument, "the set is left as it was")
	for _, b := range md.Bars[:2] {
		assert.Equal(t, "EUR_USD", b.Instrument)
	}
}

// An entry buffer is a whole number of the market's ticks within the engine's
// price bound, zero included; a market cannot both set one and bypass the bound.
// At a 0.001 tick (USDJPY) a pip is 0.01, and a five-decimal distance is off it.
func TestNewCatalog_ChecksTheEntryBuffer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tick      string // "" is 0.00001
		buffer    string
		unbounded bool
		ok        bool
	}{
		{"two pips", "", "0.0002", false, true},
		{"zero", "", "0", false, true},
		{"one tick", "", "0.00001", false, true},
		{"a fraction of a tick", "", "0.000015", false, false},
		{"above the largest price", "", "10000.00001", false, false},
		{"with a bypass", "", "0.0002", true, false},
		{"three pips at a 0.001 tick", "0.001", "0.03", false, true},
		{"one 0.001 tick", "0.001", "0.001", false, true},
		{"four five-decimal pips at a 0.001 tick", "0.001", "0.0004", false, false},
		{"half a 0.001 tick", "0.001", "0.0005", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := goodRaw("EURUSD")
			if tc.tick != "" {
				r.tick = tc.tick
			}
			b := num.MustParsePrice(tc.buffer)
			r.rules.entryBuffer, r.rules.unbounded = &b, tc.unbounded

			_, err := newCatalog(r.config(t))

			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errCatalog)
		})
	}
}

// The simulated markets a run trades: EURUSD allows 2 pips and GBPUSD 3
// (#754), AUDUSD 3 (#770), NZDUSD 4 (#775), USDCAD 4 (#771), USDCHF 4 and
// USDJPY 3 of its 0.01 pips (#775), and none bypasses the bound.
func TestDefaultCatalog_EntryBuffers(t *testing.T) {
	c := boundedMarkets()

	require.NotNil(t, c.byKey["EURUSD"].rules.entryBuffer)
	assert.Equal(t, px(20), *c.byKey["EURUSD"].rules.entryBuffer)
	require.NotNil(t, c.byKey["GBPUSD"].rules.entryBuffer)
	assert.Equal(t, px(30), *c.byKey["GBPUSD"].rules.entryBuffer)
	require.NotNil(t, c.byKey["AUDUSD"].rules.entryBuffer)
	assert.Equal(t, px(30), *c.byKey["AUDUSD"].rules.entryBuffer)
	require.NotNil(t, c.byKey["NZDUSD"].rules.entryBuffer)
	assert.Equal(t, px(40), *c.byKey["NZDUSD"].rules.entryBuffer)
	require.NotNil(t, c.byKey["USDCAD"].rules.entryBuffer)
	assert.Equal(t, px(40), *c.byKey["USDCAD"].rules.entryBuffer)
	require.NotNil(t, c.byKey["USDCHF"].rules.entryBuffer)
	assert.Equal(t, px(40), *c.byKey["USDCHF"].rules.entryBuffer)
	require.NotNil(t, c.byKey["USDJPY"].rules.entryBuffer)
	assert.Equal(t, num.MustParsePrice("0.03"), *c.byKey["USDJPY"].rules.entryBuffer)
	for _, key := range c.keys() {
		assert.False(t, c.byKey[key].rules.unbounded, key)
	}
}

// USDCAD (#771, ADR-096): a USD-base pair quoted and settled in CAD, at 2% margin,
// with a 15-pip stop spread allowance for shorts. Only the USD-base pairs have an
// allowance.
func TestDefaultCatalog_HoldsUSDCAD(t *testing.T) {
	c := boundedMarkets()
	m, ok := c.lookup("USDCAD")
	require.True(t, ok)

	assert.Equal(t, instr.CurrencyPairID(usdCurrency, num.MustParseCurrency("CAD")), m.instrument.ID())
	assert.Equal(t, usdCurrency, m.base)
	assert.Equal(t, num.MustParseCurrency("CAD"), m.quote)
	assert.Equal(t, num.MustParseCurrency("CAD"), m.listing.Spec().SettlementCurrency())
	assert.Equal(t, rateTwoPercent, m.rules.marginRate)
	assert.Equal(t, px(1), m.tick)
	require.NotNil(t, m.rules.stopSpreadAllowance)
	assert.Equal(t, px(150), *m.rules.stopSpreadAllowance)
	for _, key := range []string{"AUDUSD", "EURUSD", "GBPUSD", "NZDUSD"} {
		assert.Nil(t, c.byKey[key].rules.stopSpreadAllowance, key)
		assert.Equal(t, usdCurrency, c.byKey[key].listing.Spec().SettlementCurrency(), key)
	}
}

func TestNewCatalog_ChecksTheStopSpreadAllowance(t *testing.T) {
	for _, tc := range []struct {
		name      string
		quote     string // "" is CAD, at a 0.00001 tick; JPY is at 0.001
		allowance string
		ok        bool
	}{
		{"fifteen pips", "", "0.0015", true},
		{"zero", "", "0", true},
		{"a fraction of a tick", "", "0.000015", false},
		{"above the largest price", "", "10000.00001", false},
		{"ten yen pips", "JPY", "0.10", true},
		{"fifteen five-decimal pips at a 0.001 tick", "JPY", "0.0015", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := goodRaw("USDCAD")
			r.base, r.quote, r.settle = "USD", "CAD", "CAD"
			if tc.quote == "JPY" {
				r.key, r.symbol, r.quote, r.settle, r.tick = "USDJPY", "USDJPY", "JPY", "JPY", "0.001"
			}
			a := num.MustParsePrice(tc.allowance)
			r.rules.stopSpreadAllowance = &a

			_, err := newCatalog(r.config(t))

			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errCatalog)
		})
	}
}

// USDCHF and USDJPY (#775, ADR-096): USD-base pairs quoted and settled in CHF and
// JPY, at 2% margin. USDCHF quotes to five decimals like USDCAD; USDJPY to three,
// so its tick is 0.001, its pip 0.01, its 3-pip entry buffer 0.03 and its 10-pip
// stop spread allowance 0.10. Each is a whole number of its own ticks.
func TestDefaultCatalog_HoldsUSDCHFAndUSDJPY(t *testing.T) {
	c := boundedMarkets()
	for _, tc := range []struct {
		key, quote, tick, buffer, allowance string
	}{
		{"USDCHF", "CHF", "0.00001", "0.0004", "0.0015"},
		{"USDJPY", "JPY", "0.001", "0.03", "0.10"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m, ok := c.lookup(tc.key)
			require.True(t, ok)
			quote := num.MustParseCurrency(tc.quote)
			assert.Equal(t, instr.CurrencyPairID(usdCurrency, quote), m.instrument.ID())
			assert.Equal(t, usdCurrency, m.base)
			assert.Equal(t, quote, m.quote)
			assert.Equal(t, quote, m.listing.Spec().SettlementCurrency())
			assert.Equal(t, rateTwoPercent, m.rules.marginRate)
			assert.Equal(t, oneUnit, m.unitStep)
			assert.Equal(t, num.MustParsePrice(tc.tick), m.tick)
			assert.True(t, m.converted(usdCurrency))
			require.NotNil(t, m.rules.entryBuffer)
			assert.Equal(t, num.MustParsePrice(tc.buffer), *m.rules.entryBuffer)
			require.NotNil(t, m.rules.stopSpreadAllowance)
			assert.Equal(t, num.MustParsePrice(tc.allowance), *m.rules.stopSpreadAllowance)
			for _, p := range []num.Price{*m.rules.entryBuffer, *m.rules.stopSpreadAllowance} {
				whole, err := p.DivisibleBy(m.tick)
				require.NoError(t, err)
				assert.True(t, whole, "%s is a whole number of ticks", p)
			}
		})
	}
	for _, key := range []string{"AUDUSD", "EURUSD", "GBPUSD", "USDCAD", "USDCHF"} {
		assert.Equal(t, px(1), c.byKey[key].tick, "%s quotes to five decimals", key)
	}
}

// An order's prices must be whole ticks of its own market: at USDJPY's 0.001 a
// five-decimal stop such as 149.2505 is refused, never rounded, and 149.251 is
// accepted.
func TestMarket_CheckOrderPrices_AtTheJPYTick(t *testing.T) {
	m := boundedMarkets().byKey["USDJPY"]
	for _, tc := range []struct {
		price, stop string
		ok          bool
	}{
		{"150.000", "149.251", true},
		{"150.000", "149.2505", false},
		{"150.0001", "149.251", false},
		{"150.00", "149.25", true},
	} {
		t.Run(tc.price+"/"+tc.stop, func(t *testing.T) {
			o := &order{instrument: "USDJPY", price: num.MustParsePrice(tc.price), stopLoss: num.MustParsePrice(tc.stop)}

			err := m.checkOrderPrices(o)

			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errInvalidOrder)
			assert.Contains(t, err.Error(), "0.001")
		})
	}
}

// An equity or an ETF is valued in its settlement currency, with a multiplier of 1
// (ADR-099): it has no base currency, so it is never converted, and an account in
// another currency cannot value it.
func TestNewCatalog_ValuesAnEquityOrAnETFInItsSettlementCurrency(t *testing.T) {
	for _, ins := range []instr.Instrument{must1(instr.NewEquity("NASDAQ", "AAPL")), must1(instr.NewETF("ARCX", "SPY"))} {
		t.Run(ins.Kind().String(), func(t *testing.T) {
			r := goodRaw("X")
			r.other = ins

			c, err := newCatalog(r.config(t))

			require.NoError(t, err)
			m := c.byKey["X"]
			assert.True(t, m.isEquity())
			assert.Equal(t, usdCurrency, m.quote)
			assert.Equal(t, num.Currency{}, m.base, "a share has no base currency")
			assert.True(t, m.valuedIn(usdCurrency))
			assert.False(t, m.converted(usdCurrency))
			assert.False(t, m.valuedIn(num.MustParseCurrency("EUR")))
		})
	}
	assert.False(t, testMarkets().byKey["EURUSD"].isEquity())
}

// An entry buffer rate (ADR-099) is in [0, 1); a market sets it or a price buffer,
// not both, and cannot set it and bypass the bound.
func TestNewCatalog_ChecksTheEntryBufferRate(t *testing.T) {
	two := num.MustParsePrice("0.0002")
	for _, tc := range []struct {
		name      string
		rate      string
		buffer    *num.Price
		unbounded bool
		ok        bool
	}{
		{"two percent", "0.02", nil, false, true},
		{"zero", "0", nil, false, true},
		{"negative", "-0.01", nil, false, false},
		{"one hundred percent", "1", nil, false, false},
		{"with a price buffer", "0.02", &two, false, false},
		{"with a bypass", "0.02", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := goodRaw("EURUSD")
			rate := num.MustParseRate(tc.rate)
			r.rules.entryBufferRate, r.rules.entryBuffer, r.rules.unbounded = &rate, tc.buffer, tc.unbounded

			_, err := newCatalog(r.config(t))

			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errCatalog)
		})
	}
}

// A Stooq run's markets: the US ETFs (ADR-095, ADR-099, #884, #886) and the
// stock NVDA (#892).
func TestStooqCatalog_HoldsTheUSETFsAndNVDA(t *testing.T) {
	c := must1(stooqCatalog())

	assert.Equal(t, []string{"NVDA", "PSQ", "QQQ", "SH", "SPY"}, c.keys())
	venues := map[string]string{"NVDA": "XNAS", "PSQ": "ARCX", "QQQ": "XNAS", "SH": "ARCX", "SPY": "ARCX"}
	for _, symbol := range c.keys() {
		m := c.byKey[symbol]
		id := instr.ETFID(venues[symbol], symbol)
		if symbol == "NVDA" {
			id = instr.EquityID(venues[symbol], symbol)
		}
		assert.Equal(t, id, m.instrument.ID(), symbol)
		assert.Equal(t, venues[symbol], m.listing.Venue(), symbol)
		assert.Equal(t, symbol, m.listing.Symbol())
		assert.Equal(t, num.MustParsePrice("0.00000001"), m.tick, "%s: adjusted prices are never rounded", symbol)
		assert.Equal(t, oneUnit, m.unitStep, "%s: whole shares", symbol)
		assert.Equal(t, oneUnit, m.minUnits(), symbol)
		assert.True(t, m.rules.maxUnits.IsZero(), "%s: no maximum", symbol)
		assert.Equal(t, rateOne, m.rules.marginRate, "%s: a cash account", symbol)
		assert.Equal(t, usdCurrency, m.quote, symbol)
		assert.Nil(t, m.rules.entryBuffer, symbol)
		require.NotNil(t, m.rules.entryBufferRate, symbol)
		assert.Equal(t, num.MustParseRate("0.02"), *m.rules.entryBufferRate, symbol)
		assert.True(t, m.listing.Tradable(), symbol)
	}
	assert.NotSame(t, c.byKey["SPY"].rules.entryBufferRate, c.byKey["SH"].rules.entryBufferRate, "each its own copy")
	assert.Equal(t, []string{ReasonAdjustedPrices, ReasonNoBidOrAsk, ReasonCostsNone}, c.researchOnly)
	assert.Empty(t, testMarkets().researchOnly, "an FX run is not research-only by its markets")
}

// A composite run's markets are the Stooq run's (ADR-100), research-only for
// one more reason.
func TestCompositeCatalog_HoldsTheStooqMarketWithOneMoreReason(t *testing.T) {
	c, stooq := must1(compositeCatalog()), must1(stooqCatalog())

	assert.Equal(t, stooq.byKey, c.byKey)
	assert.Equal(t, []string{ReasonAdjustedPrices, ReasonNoBidOrAsk, ReasonCostsNone, ReasonComposedSources}, c.researchOnly)
}

// A Stooq or composite run trades the US ETFs and NVDA; any other source the FX
// markets, as before.
func TestCatalogFor_ChoosesTheMarketsByTheSource(t *testing.T) {
	assert.Equal(t, []string{"NVDA", "PSQ", "QQQ", "SH", "SPY"}, must1(catalogFor("stooq")).keys())
	assert.Equal(t, []string{"NVDA", "PSQ", "QQQ", "SH", "SPY"}, must1(catalogFor("composite")).keys())
	for _, source := range []string{"", "oanda", "test"} {
		assert.Equal(t, testMarkets().keys(), must1(catalogFor(source)).keys(), source)
	}
}

// A gap names its series' instrument, so normalizing the instrument renames the gaps
// too (or the series would no longer validate), on a copy: the caller's are left alone.
func TestCatalog_NormalizeRenamesTheGapsOfASeriesOnACopy(t *testing.T) {
	r := goodRaw("EURUSD")
	r.symbol = "EUR_USD"
	c, err := newCatalog(r.config(t))
	require.NoError(t, err)
	md := barsOf("EUR_USD", 110000, 110100)
	md.Source = "test"
	md.Gaps = []marketdata.Gap{{Instrument: "EUR_USD", Kind: marketdata.GapKnownHole, Start: testStart.AddDate(0, 0, 5), End: testStart.AddDate(0, 0, 6), Bars: 1}}
	callers := md.Gaps

	require.NoError(t, c.normalize(md))

	assert.Equal(t, "EURUSD", md.Gaps[0].Instrument)
	assert.Equal(t, "EUR_USD", callers[0].Instrument, "the caller's slice is untouched")
	assert.NoError(t, md.Validate())
}
