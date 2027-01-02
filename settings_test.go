package trader

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The whole JSON, with the values a run of the engine uses: what a client reads.
func TestRunSeries_SummaryReportsTheSettingsTheRunUsed(t *testing.T) {
	captureLogs(t)

	res, err := RunSeries(context.Background(), "x", time.Time{}, wave("EURUSD", 1, upThenDown...))
	require.NoError(t, err)
	got, err := json.Marshal(res.Summary().Settings)
	require.NoError(t, err)

	assert.JSONEq(t, `{
		"source": "test",
		"risk_per_trade": "0.01",
		"stopless_policy": "margin_only",
		"max_order_notional": {"amount": "50000000", "currency": "USD"},
		"leverage_policy": "caps",
		"max_order_leverage": "5",
		"max_gross_leverage": "10",
		"aggregate_risk_policy": "limit",
		"max_aggregate_risk": "0.03",
		"margin_policy": "default",
		"margin_closeout_level": "0.5",
		"entry_policy": "price_bound",
		"fill_price_policy": "trading_side",
		"conversion_policy": "inverse_own_quotes_side",
		"instruments": [
			{"instrument": "AUDUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0003",
			 "quote_currency": "USD", "conversion": "none"},
			{"instrument": "EURUSD", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0002",
			 "quote_currency": "USD", "conversion": "none"},
			{"instrument": "GBPUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0003",
			 "quote_currency": "USD", "conversion": "none"},
			{"instrument": "NZDUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
			 "quote_currency": "USD", "conversion": "none"},
			{"instrument": "USDCAD", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
			 "quote_currency": "CAD", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.0015"},
			{"instrument": "USDCHF", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
			 "quote_currency": "CHF", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.0015"},
			{"instrument": "USDJPY", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.03",
			 "quote_currency": "JPY", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.1"}
		]
	}`, string(got))
}

func TestSettingsOf_RecordsAFuturesRunsTerms(t *testing.T) {
	c, err := futuresCatalog(feesPerSide("2.50", "0"), contracts(t, "ESH2024", "MESH2024")...)
	require.NoError(t, err)
	br := newBroker("sim", c)
	act := br.addAccount("a", usd(100000))

	s := settingsOf(br, act)

	assert.Equal(t, MarkingPolicyLastTrade, s.MarkingPolicy)
	assert.Equal(t, ExpiryPolicyThirdFridayMonday, s.ExpiryPolicy)
	got, err := json.Marshal(s.Instruments)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"instrument": "ESH2024", "margin_rate": "0.1", "min_units": "1", "unit_step": "1", "quote_currency": "USD",
		 "conversion": "none", "multiplier": "50", "tick": "0.25", "fee_per_side": "2.5"},
		{"instrument": "MESH2024", "margin_rate": "0.1", "min_units": "1", "unit_step": "1", "quote_currency": "USD",
		 "conversion": "none", "multiplier": "5", "tick": "0.25", "fee_per_side": "0"}
	]`, string(got))

	*s.Instruments[0].FeePerSide = num.Price{}
	assert.Equal(t, num.MustParsePrice("2.50"), *c.byKey["ESH2024"].rules.fee, "the settings hold a copy")
}

func TestRunSettings_AnFXRunRecordsNoFuturesSettings(t *testing.T) {
	s, err := RunSettings()
	require.NoError(t, err)

	got, err := json.Marshal(s)
	require.NoError(t, err)

	for _, key := range []string{"marking_policy", "expiry_policy", "multiplier", `"tick"`, "fee_per_side"} {
		assert.NotContains(t, string(got), key)
	}
}

// What a caller records before a run is what the run's summary then says.
func TestRunSettings_AreTheOnesTheSummaryReports(t *testing.T) {
	captureLogs(t)

	before, err := RunSettings()
	require.NoError(t, err)
	assert.Empty(t, before.Source, "the source is the caller's to set")
	before.Source = "test" // what the caller resolves for wave's series
	res, err := RunSeries(context.Background(), "x", time.Time{}, wave("EURUSD", 1, upThenDown...))
	require.NoError(t, err)

	assert.Equal(t, res.Summary().Settings, before)
}

// Non-default settings are the ones reported, because they are read from what
// sizes the order.
func TestSettingsOf_ReportsNonDefaultSettings(t *testing.T) {
	captureLogs(t)
	br := newBroker("sim", testMarkets())
	act := br.addAccount("a", usd(10000))
	act.riskPct = num.MustParseRate("0.002")
	act.maxOrderNotional = usd(1_000_000)
	m := act.markets.byKey["EURUSD"]
	m.rules.minUnits, m.rules.maxUnits = num.Quantity{}, qty(500_000)
	o := brokerOpen("a")
	require.NoError(t, br.submit(context.Background(), o))

	got := settingsOf(br, act)

	assert.Equal(t, num.MustParseRate("0.002"), got.RiskPerTrade)
	assert.Equal(t, usd(1_000_000), got.MaxOrderNotional)
	require.Len(t, got.Instruments, 7) // in key order: AUDUSD, EURUSD, GBPUSD, NZDUSD, USDCAD, USDCHF, USDJPY
	assert.Equal(t, InstrumentLimits{Instrument: "EURUSD", MarginRate: rateTwoPercent,
		MinUnits: oneUnit, UnitStep: oneUnit, MaxUnits: qty(500_000),
		QuoteCurrency: usdCurrency, Conversion: ConversionNone}, got.Instruments[1])
	// 0.2% of 10,000 is 20, and 20 over the 0.011 stop distance is 1818.18 units;
	// the default 1% would have sized 9090.
	assert.Equal(t, qty(1818), o.units, "the order was sized by the reported risk")
}

func TestSettingsOf_NamesTheMarginPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*broker)
		policy string
		level  bool // the default level is the one applied
	}{
		"default":            {func(*broker) {}, MarginPolicyDefault, true},
		"custom trigger":     {func(br *broker) { br.margin = marginLevelPolicy(rateOne, rateOne) }, MarginPolicyCustom, false},
		"custom selector":    {func(br *broker) { br.closeout = closeLargestMargin }, MarginPolicyCustom, true},
		"complete liquidate": {func(br *broker) { br.completeCloseout = true }, MarginPolicyCustom, true},
	} {
		t.Run(name, func(t *testing.T) {
			br := newBroker("sim", testMarkets())
			act := br.addAccount("a", usd(10000))
			tc.change(br)

			data, err := json.Marshal(settingsOf(br, act))
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(data, &got))

			assert.Equal(t, tc.policy, got["margin_policy"])
			if tc.level {
				assert.Equal(t, "0.5", got["margin_closeout_level"])
			} else {
				assert.NotContains(t, got, "margin_closeout_level", "the default level is not the one applied")
			}
		})
	}
}

// A bypassed bound is reported as such, and a zero buffer as set, not absent.
func TestSettingsOf_ReportsTheEntryPolicy(t *testing.T) {
	br := newBroker("sim", testMarkets())
	got := settingsOf(br, br.addAccount("a", usd(10000)))
	assert.Equal(t, EntryPolicyCustom, got.EntryPolicy)

	br = newBroker("sim", boundedMarkets())
	zero := num.Price{}
	br.markets.byKey["GBPUSD"].rules.entryBuffer = &zero
	got = settingsOf(br, br.addAccount("a", usd(10000)))
	assert.Equal(t, EntryPolicyPriceBound, got.EntryPolicy)
	encoded, err := json.Marshal(got.Instruments[2]) // GBPUSD
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"entry_buffer":"0"`)

	*got.Instruments[1].EntryBuffer = num.Price{} // EURUSD
	assert.Equal(t, px(20), *br.markets.byKey["EURUSD"].rules.entryBuffer, "the settings are a copy")
}

// The leverage caps are reported as set, absent when unset, and the policy says
// when a run bypasses them; the settings are a copy.
func TestSettingsOf_ReportsTheLeverageCaps(t *testing.T) {
	br := newBroker("sim", boundedMarkets())
	act := br.addAccount("a", usd(10000))

	got := settingsOf(br, act)
	assert.Equal(t, LeveragePolicyCaps, got.LeveragePolicy)
	require.NotNil(t, got.MaxOrderLeverage)
	require.NotNil(t, got.MaxGrossLeverage)
	assert.Equal(t, rt(5_000_000), *got.MaxOrderLeverage, "5x")
	assert.Equal(t, rt(10_000_000), *got.MaxGrossLeverage, "10x")
	*got.MaxOrderLeverage = rateOne
	assert.Equal(t, rt(5_000_000), *act.maxOrderLeverage, "the settings are a copy")

	act.maxOrderLeverage, act.maxGrossLeverage = nil, nil
	unset := settingsOf(br, act)
	assert.Equal(t, LeveragePolicyCaps, unset.LeveragePolicy)
	assert.Nil(t, unset.MaxOrderLeverage, "unset: opens are refused")
	assert.Nil(t, unset.MaxGrossLeverage)

	act.leverageUncapped = true
	assert.Equal(t, LeveragePolicyUncapped, settingsOf(br, act).LeveragePolicy)
}

// The aggregate risk limit is reported as set, absent when unset, and the policy
// says when a run bypasses it; the settings are a copy.
func TestSettingsOf_ReportsTheAggregateRiskLimit(t *testing.T) {
	br := newBroker("sim", boundedMarkets())
	act := br.addAccount("a", usd(10000))

	got := settingsOf(br, act)
	assert.Equal(t, AggregateRiskPolicyLimit, got.AggregateRiskPolicy)
	require.NotNil(t, got.MaxAggregateRisk)
	assert.Equal(t, rt(30_000), *got.MaxAggregateRisk, "3%")
	*got.MaxAggregateRisk = rateOne
	assert.Equal(t, rt(30_000), *act.maxAggregateRisk, "the settings are a copy")

	act.maxAggregateRisk = nil
	unset := settingsOf(br, act)
	assert.Equal(t, AggregateRiskPolicyLimit, unset.AggregateRiskPolicy)
	assert.Nil(t, unset.MaxAggregateRisk, "unset: opens are refused")

	act.aggregateRiskUnlimited = true
	assert.Equal(t, AggregateRiskPolicyUnlimited, settingsOf(br, act).AggregateRiskPolicy)
}

// A settings record made before conversion was recorded (#771), exactly as
// RunSettings encoded it on main at cedc0f7, decodes and encodes back byte for
// byte: no field is gained, and the absent quote currency is not an error.
func TestSettings_APreConversionRecordRoundTrips(t *testing.T) {
	const legacy = `{"risk_per_trade":"0.01","max_order_notional":{"amount":"50000000","currency":"USD"},` +
		`"leverage_policy":"caps","max_order_leverage":"5","max_gross_leverage":"10","aggregate_risk_policy":"limit",` +
		`"max_aggregate_risk":"0.03","margin_policy":"default","margin_closeout_level":"0.5",` +
		`"fill_price_policy":"trading_side","entry_policy":"price_bound","instruments":[` +
		`{"instrument":"AUDUSD","margin_rate":"0.05","min_units":"1","unit_step":"1","entry_buffer":"0.0003"},` +
		`{"instrument":"EURUSD","margin_rate":"0.02","min_units":"1","unit_step":"1","entry_buffer":"0.0002"},` +
		`{"instrument":"GBPUSD","margin_rate":"0.05","min_units":"1","unit_step":"1","entry_buffer":"0.0003"}]}`
	var s Settings
	require.NoError(t, json.Unmarshal([]byte(legacy), &s))

	got, err := json.Marshal(s)

	require.NoError(t, err)
	assert.Equal(t, legacy, string(got))
}

// A Stooq run records the US ETFs' and NVDA's limits and is research-only; an FX
// run records none of them, and no evidence.
func TestRunSettingsForAndEvidence_OfAStooqRun(t *testing.T) {
	settings, err := RunSettingsFor("stooq")
	require.NoError(t, err)
	assert.Empty(t, settings.Source, "the source is the caller's to set")
	got, err := json.Marshal(settings.Instruments)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"instrument": "NVDA", "margin_rate": "1", "min_units": "1", "unit_step": "1",
		"entry_buffer_rate": "0.02", "quote_currency": "USD", "conversion": "none"},
		{"instrument": "PSQ", "margin_rate": "1", "min_units": "1", "unit_step": "1",
		"entry_buffer_rate": "0.02", "quote_currency": "USD", "conversion": "none"},
		{"instrument": "QQQ", "margin_rate": "1", "min_units": "1", "unit_step": "1",
		"entry_buffer_rate": "0.02", "quote_currency": "USD", "conversion": "none"},
		{"instrument": "SH","margin_rate": "1", "min_units": "1", "unit_step": "1",
		"entry_buffer_rate": "0.02", "quote_currency": "USD", "conversion": "none"},
		{"instrument": "SPY", "margin_rate": "1", "min_units": "1", "unit_step": "1",
		"entry_buffer_rate": "0.02", "quote_currency": "USD", "conversion": "none"}]`, string(got))
	assert.Equal(t, EntryPolicyPriceBound, settings.EntryPolicy)

	evidence, err := RunEvidence("stooq")
	require.NoError(t, err)
	assert.Equal(t, &Evidence{Class: "research-only", Reasons: []string{"adjusted-prices", "no-bid-or-ask", "costs-none"}}, evidence)

	composite, err := RunSettingsFor("composite")
	require.NoError(t, err)
	assert.Equal(t, settings, composite, "the composed series trades the same markets")
	evidence, err = RunEvidence("composite")
	require.NoError(t, err)
	assert.Equal(t, &Evidence{Class: "research-only", Reasons: []string{"adjusted-prices", "no-bid-or-ask", "costs-none", "composed-sources"}}, evidence)

	for _, source := range []string{"", "oanda"} {
		evidence, err := RunEvidence(source)
		require.NoError(t, err)
		assert.Nil(t, evidence, source)
		fx, err := RunSettingsFor(source)
		require.NoError(t, err)
		assert.Len(t, fx.Instruments, 7, "no ETF in an FX run's settings")
		plain, err := RunSettings()
		require.NoError(t, err)
		assert.Equal(t, plain, fx, "RunSettings is an FX run's")
	}
}
