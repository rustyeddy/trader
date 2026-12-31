package trader

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ratePtr(s string) *num.Rate { r := num.MustParseRate(s); return &r }

func strPtr(s string) *string { return &s }

// cashEquity is the research preset of docs/research-policy.md.
func cashEquity() NamedPolicy {
	return NamedPolicy{Version: "1", PolicySettings: PolicySettings{
		Sizing: SizingEquityFraction, EquityFraction: ratePtr("1"),
		Disable: []string{ControlPerTradeRisk, ControlAggregateRisk},
	}}
}

func cashConfig() PolicyConfig {
	return PolicyConfig{Policies: map[string]NamedPolicy{"cash_equity": cashEquity()}}
}

func overrides(s PolicySettings) PolicySelection { return PolicySelection{Overrides: &s} }

// resolved is the settings of a Stooq run under the selection.
func resolved(t *testing.T, cfg PolicyConfig, sel PolicySelection) Settings {
	t.Helper()
	p, err := ResolvePolicy(cfg, sel)
	require.NoError(t, err)
	s, err := RunSettingsWith("stooq", p)
	require.NoError(t, err)
	return s
}

func TestResolvePolicy_NothingConfiguredOrSelectedIsNoPolicy(t *testing.T) {
	for _, sel := range []PolicySelection{{}, overrides(PolicySettings{})} {
		p, err := ResolvePolicy(cashConfig(), sel)
		require.NoError(t, err)
		assert.Nil(t, p)
	}
}

func TestResolvePolicy_Precedence(t *testing.T) {
	cfg := PolicyConfig{
		Account:  PolicySettings{RiskPerTrade: ratePtr("0.02"), MaxOrderLeverage: ratePtr("3")},
		Policies: map[string]NamedPolicy{"p": {Version: "7", PolicySettings: PolicySettings{RiskPerTrade: ratePtr("0.015")}}},
	}

	account := resolved(t, cfg, PolicySelection{})
	assert.Equal(t, *ratePtr("0.02"), account.RiskPerTrade)
	assert.Equal(t, *ratePtr("3"), *account.MaxOrderLeverage)
	require.NotNil(t, account.Policy)
	assert.Empty(t, account.Policy.Name)

	named := resolved(t, cfg, PolicySelection{Name: "p"})
	assert.Equal(t, *ratePtr("0.015"), named.RiskPerTrade)
	assert.Equal(t, *ratePtr("3"), *named.MaxOrderLeverage, "omitted fields inherit")
	assert.Equal(t, "p", named.Policy.Name)
	assert.Equal(t, "7", named.Policy.Version)

	only := resolved(t, cfg, overrides(PolicySettings{RiskPerTrade: ratePtr("0.005")}))
	assert.Equal(t, *ratePtr("0.005"), only.RiskPerTrade)
	assert.Equal(t, []string{"risk_per_trade"}, only.Policy.Overridden)

	both := resolved(t, cfg, PolicySelection{Name: "p", Overrides: &PolicySettings{MaxOrderLeverage: ratePtr("2")}})
	assert.Equal(t, *ratePtr("0.015"), both.RiskPerTrade)
	assert.Equal(t, *ratePtr("2"), *both.MaxOrderLeverage)
}

func TestResolvePolicy_Refuses(t *testing.T) {
	with := func(change func(*PolicyConfig)) PolicyConfig {
		cfg := cashConfig()
		change(&cfg)
		return cfg
	}
	for name, tc := range map[string]struct {
		cfg PolicyConfig
		sel PolicySelection
	}{
		"unknown name":   {cashConfig(), PolicySelection{Name: "nope"}},
		"unknown sizing": {cashConfig(), overrides(PolicySettings{Sizing: "kelly"})},
		"zero":           {cashConfig(), overrides(PolicySettings{RiskPerTrade: ratePtr("0")})},
		"negative":       {cashConfig(), overrides(PolicySettings{MaxGrossLeverage: ratePtr("-1")})},
		"fraction above one": {cashConfig(), PolicySelection{Name: "cash_equity",
			Overrides: &PolicySettings{EquityFraction: ratePtr("1.5")}}},
		"bad notional":       {cashConfig(), overrides(PolicySettings{MaxOrderNotional: strPtr("lots")})},
		"empty notional":     {cashConfig(), overrides(PolicySettings{MaxOrderNotional: strPtr("")})},
		"unknown control":    {cashConfig(), overrides(PolicySettings{Disable: []string{"margin"}})},
		"set and disabled":   {cashConfig(), overrides(PolicySettings{RiskPerTrade: ratePtr("0.01"), Disable: []string{ControlPerTradeRisk}})},
		"unused fraction":    {cashConfig(), overrides(PolicySettings{EquityFraction: ratePtr("0.5")})},
		"looser risk":        {cashConfig(), overrides(PolicySettings{RiskPerTrade: ratePtr("0.02")})},
		"looser aggregate":   {cashConfig(), overrides(PolicySettings{MaxAggregateRisk: ratePtr("0.5")})},
		"looser leverage":    {cashConfig(), overrides(PolicySettings{MaxOrderLeverage: ratePtr("6")})},
		"looser notional":    {cashConfig(), overrides(PolicySettings{MaxOrderNotional: strPtr("50000001")})},
		"unauthorized rule":  {cashConfig(), overrides(PolicySettings{Sizing: SizingEquityFraction, EquityFraction: ratePtr("1")})},
		"unauthorized off":   {cashConfig(), overrides(PolicySettings{Disable: []string{ControlAggregateRisk}})},
		"required cap off":   {cashConfig(), overrides(PolicySettings{Disable: []string{ControlPerTradeRisk}})},
		"stop_risk, no risk": {cashConfig(), PolicySelection{Name: "cash_equity", Overrides: &PolicySettings{Sizing: SizingStopRisk}}},
		"order above gross":  {cashConfig(), overrides(PolicySettings{MaxGrossLeverage: ratePtr("2")})},
		"no version": {with(func(c *PolicyConfig) { c.Policies["x"] = NamedPolicy{} }),
			PolicySelection{}},
		"a bad preset not selected": {with(func(c *PolicyConfig) {
			c.Policies["x"] = NamedPolicy{Version: "1", PolicySettings: PolicySettings{Sizing: SizingEquityFraction}}
		}), PolicySelection{}},
		"a bad authorization": {with(func(c *PolicyConfig) { c.Authorized.MayDisable = []string{"margin"} }),
			PolicySelection{}},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := ResolvePolicy(tc.cfg, tc.sel)
			require.ErrorIs(t, err, ErrPolicy)
			assert.Nil(t, p)
		})
	}
}

func TestResolvePolicy_AnAuthorizedOverrideMayLoosen(t *testing.T) {
	cfg := PolicyConfig{Authorized: PolicyAuthorization{
		Sizing:            []string{SizingEquityFraction},
		MaxRiskPerTrade:   ratePtr("0.02"),
		MaxEquityFraction: ratePtr("0.5"),
		MayDisable:        []string{ControlAggregateRisk},
	}}

	got := resolved(t, cfg, overrides(PolicySettings{
		Sizing: SizingEquityFraction, EquityFraction: ratePtr("0.5"), RiskPerTrade: ratePtr("0.02"),
		Disable: []string{ControlAggregateRisk},
	}))

	assert.Equal(t, *ratePtr("0.02"), got.RiskPerTrade)
	assert.Equal(t, AggregateRiskPolicyUnlimited, got.AggregateRiskPolicy)
	assert.Nil(t, got.MaxAggregateRisk)
	assert.Equal(t, *ratePtr("0.5"), *got.Policy.EquityFraction)

	_, err := ResolvePolicy(cfg, overrides(PolicySettings{Sizing: SizingEquityFraction, EquityFraction: ratePtr("0.6")}))
	require.ErrorIs(t, err, ErrPolicy)
}

func TestResolvePolicy_TheRecordDoesNotFollowTheConfiguration(t *testing.T) {
	cfg := cashConfig()
	p, err := ResolvePolicy(cfg, PolicySelection{Name: "cash_equity"})
	require.NoError(t, err)

	*cfg.Policies["cash_equity"].EquityFraction = *ratePtr("0.1")
	s, err := RunSettingsWith("stooq", p)
	require.NoError(t, err)

	data, err := json.Marshal(s)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "risk_per_trade", "a disabled control has no value")
	assert.NotContains(t, string(data), "max_aggregate_risk\":")
	assert.Contains(t, string(data), `"policy":{"schema_version":1,"name":"cash_equity","version":"1","sizing":"equity_fraction",`+
		`"equity_fraction":"1","target_price_basis":"sizing_price_plus_entry_buffer",`+
		`"disabled":["per_trade_risk","aggregate_risk"]}`)
}

func TestParsePolicySelection(t *testing.T) {
	got, err := ParsePolicySelection("p", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, PolicySelection{Name: "p"}, got)

	got, err = ParsePolicySelection("", map[string]string{
		"sizing": SizingEquityFraction, "equity_fraction": "0.5", "max_order_notional": "100",
	}, []string{ControlAggregateRisk})
	require.NoError(t, err)
	assert.Equal(t, overrides(PolicySettings{Sizing: SizingEquityFraction, EquityFraction: ratePtr("0.5"),
		MaxOrderNotional: strPtr("100"), Disable: []string{ControlAggregateRisk}}), got)

	for name, values := range map[string]map[string]string{
		"empty":   {"risk_per_trade": ""},
		"not one": {"risk_per_trade": "lots"},
		"unknown": {"kelly": "1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParsePolicySelection("", values, nil)
			require.ErrorIs(t, err, ErrPolicy)
		})
	}
}

// runSPYUnder runs spyScenario under the selection and returns its journal.
func runSPYUnder(t *testing.T, cfg PolicyConfig, sel PolicySelection) (*Result, []map[string]any) {
	t.Helper()
	p, err := ResolvePolicy(cfg, sel)
	require.NoError(t, err)
	var journal bytes.Buffer
	res, err := RunSeriesWith(context.Background(),
		RunOptions{Journal: &journal, ResearchOnly: true, Policy: p}, "spy", time.Time{}, spyScenario)
	require.NoError(t, err)
	return res, journalLines(t, journal.String())
}

func lineOf(t *testing.T, lines []map[string]any, state string) map[string]any {
	t.Helper()
	for _, l := range lines {
		if l["state"] == state {
			return l
		}
	}
	t.Fatalf("no %s line", state)
	return nil
}

func TestResolvePolicy_EveryFormIsVersioned(t *testing.T) {
	cfg := PolicyConfig{Account: PolicySettings{RiskPerTrade: ratePtr("0.01")}}

	for _, sel := range []PolicySelection{{}, overrides(PolicySettings{RiskPerTrade: ratePtr("0.005")})} {
		got := resolved(t, cfg, sel)
		require.NotNil(t, got.Policy)
		assert.Equal(t, RunPolicySchemaVersion, got.Policy.SchemaVersion)
		assert.Empty(t, got.Policy.Version, "no named policy was selected")
	}
}

// A control the selected policy turned off comes back only within the owner's
// ceiling.
func TestResolvePolicy_ReEnablingAControlStaysUnderItsCeiling(t *testing.T) {
	cfg := cashConfig()
	cfg.Authorized = PolicyAuthorization{MaxRiskPerTrade: ratePtr("0.02"), MaxAggregateRisk: ratePtr("0.05")}
	with := func(s PolicySettings) PolicySelection { return PolicySelection{Name: "cash_equity", Overrides: &s} }

	for _, s := range []PolicySettings{{RiskPerTrade: ratePtr("0.5")}, {MaxAggregateRisk: ratePtr("0.5")}} {
		_, err := ResolvePolicy(cfg, with(s))
		require.ErrorIs(t, err, ErrPolicy)
	}
	got := resolved(t, cfg, with(PolicySettings{RiskPerTrade: ratePtr("0.02"), MaxAggregateRisk: ratePtr("0.05")}))
	assert.Equal(t, *ratePtr("0.02"), got.RiskPerTrade)
	assert.Equal(t, *ratePtr("0.05"), *got.MaxAggregateRisk)
}

// An override that switches back to equity_fraction cannot bring a fraction a
// lower layer left unused past the owner's ceiling.
func TestResolvePolicy_ADormantEquityFractionNeedsAuthorization(t *testing.T) {
	cfg := PolicyConfig{
		Account:  PolicySettings{Sizing: SizingEquityFraction, EquityFraction: ratePtr("1")},
		Policies: map[string]NamedPolicy{"stop": {Version: "1", PolicySettings: PolicySettings{Sizing: SizingStopRisk}}},
		Authorized: PolicyAuthorization{
			Sizing: []string{SizingEquityFraction}, MaxEquityFraction: ratePtr("0.5"),
		},
	}
	back := PolicySelection{Name: "stop", Overrides: &PolicySettings{Sizing: SizingEquityFraction}}

	_, err := ResolvePolicy(cfg, back)
	require.ErrorIs(t, err, ErrPolicy)

	back.Overrides.EquityFraction = ratePtr("0.5")
	assert.Equal(t, *ratePtr("0.5"), *resolved(t, cfg, back).Policy.EquityFraction)
}

// The long is decided at 104 with a stop of 102.96 and a 2% buffer, 2.08. All of
// 10000 at 106.08 is 94.27 shares, so 94; it fills at 104.5 and its stop fills
// at the 101 open: 94 x 3.5 = 329 lost, far over the disabled 1%.
func TestRunSeriesWith_ACashEquityEntryIsProtectedAndItsStopFills(t *testing.T) {
	captureLogs(t)
	res, lines := runSPYUnder(t, cashConfig(), PolicySelection{Name: "cash_equity"})

	sized := lineOf(t, lines, "sized")
	assert.Equal(t, "94", sized["units"])
	assert.Equal(t, allOf10000At("106.08"), sized["target_units"], "before rounding to whole shares")
	assert.Equal(t, "equity_fraction", sized["binding_limit"])
	assert.NotNil(t, sized["planned_risk"], "planned risk is still reported")

	sum := res.Summary()
	assert.Equal(t, 1, sum.Trades)
	assert.Equal(t, usd(-329), sum.Realized)
}

func TestRunSeriesWith_AnEnabledCapBindsUnderEquityFraction(t *testing.T) {
	captureLogs(t)
	cfg := PolicyConfig{Policies: map[string]NamedPolicy{"capped": {Version: "1", PolicySettings: PolicySettings{
		Sizing: SizingEquityFraction, EquityFraction: ratePtr("1"),
	}}}}

	_, lines := runSPYUnder(t, cfg, PolicySelection{Name: "capped"})

	sized := lineOf(t, lines, "sized")
	assert.Equal(t, "risk", sized["binding_limit"])
	assert.Equal(t, "32", sized["units"], "1% of 10000 over 1.04 + 2.08")
	assert.Equal(t, allOf10000At("106.08"), sized["target_units"])
}

// allOf10000At is the unrounded units 10000 buys at p.
func allOf10000At(p string) string {
	return must1(usd(10000).DivPrice(num.MustParsePrice(p))).String()
}

// Each of the other limits binds on its own under equity_fraction, with the
// per-trade control off so it cannot bind first. The entry is decided at 104 with
// a stop of 102.96 and a 2.08 buffer: all of 10000 targets 94.27 shares.
func TestRunSeriesWith_EachLimitBindsUnderEquityFraction(t *testing.T) {
	for name, tc := range map[string]struct {
		limit          PolicySettings
		units, binding string
	}{
		// 100 of planned loss over 1.04 + 2.08.
		"aggregate risk": {PolicySettings{MaxAggregateRisk: ratePtr("0.01")}, "32", "aggregate_risk"},
		// 5000 over 104.
		"notional": {PolicySettings{MaxOrderNotional: strPtr("5000")}, "48", "notional"},
		// 0.5 x 10000 over 106.08.
		"leverage": {PolicySettings{MaxOrderLeverage: ratePtr("0.5")}, "47", "order_leverage"},
	} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			s := tc.limit
			s.Sizing, s.EquityFraction, s.Disable = SizingEquityFraction, ratePtr("1"), []string{ControlPerTradeRisk}
			cfg := PolicyConfig{Policies: map[string]NamedPolicy{"p": {Version: "1", PolicySettings: s}}}

			_, lines := runSPYUnder(t, cfg, PolicySelection{Name: "p"})

			sized := lineOf(t, lines, "sized")
			assert.Equal(t, tc.binding, sized["binding_limit"])
			assert.Equal(t, tc.units, sized["units"])
			assert.Equal(t, allOf10000At("106.08"), sized["target_units"])
		})
	}
}

// A target under one unit step is recorded, and a calculated zero is not the same
// as no target.
func TestAccount_Size_TheTargetIsRecordedBeforeRounding(t *testing.T) {
	p, err := ResolvePolicy(cashConfig(), PolicySelection{Name: "cash_equity"})
	require.NoError(t, err)

	for _, tc := range []struct {
		balance money
		zero    bool
	}{
		{usd(100), false}, // under one share at 510, not zero
		{usd(0), true},
	} {
		act := newAccount("a", tc.balance, must1(stooqCatalog()))
		require.NoError(t, p.applyTo(act))
		o := spyOpen(long)

		require.Error(t, act.size(o, noOthers()))

		require.NotNil(t, o.risk.target, "balance %s", tc.balance)
		assert.Equal(t, tc.zero, o.risk.target.IsZero(), "balance %s", tc.balance)
	}
}

// A protected SPY open under the preset, on a 0.01 tick: the 2% buffer of 104.25
// is 2.085, rounded up to 2.09, and 10000 over 106.34 is 94.04 shares, so 94.
// Buying power is checked again at the fill: 94 at 104.5 needs 9823, so the order
// is rejected, not resized, when only 9800 is left.
func TestAccount_ApplyFill_ACashEquityOpenNeedsBuyingPowerAtTheFill(t *testing.T) {
	captureLogs(t)
	p, err := ResolvePolicy(cashConfig(), PolicySelection{Name: "cash_equity"})
	require.NoError(t, err)
	act := newAccount("a", usd(10000), must1(stooqCatalog()))
	require.NoError(t, p.applyTo(act))
	spy, ok := act.markets.lookup("SPY")
	require.True(t, ok)
	spy.tick = num.MustParsePrice("0.01")
	o := spyOpen(long)
	o.price, o.stopLoss = num.MustParsePrice("104.25"), num.MustParsePrice("103.21")

	require.NoError(t, act.size(o, noOthers()))

	assert.Equal(t, num.MustParsePrice("2.09"), o.entryBuffer)
	assert.Equal(t, num.MustParsePrice("106.34"), o.priceBound)
	require.NotNil(t, o.risk.target)
	assert.Equal(t, allOf10000At("106.34"), o.risk.target.String())
	assert.Equal(t, qty(94), o.units)
	act.balance = usd(9800) // equity fell before the fill

	err = act.applyFill(o, num.MustParsePrice("104.5"), o.Time, noOthers())

	require.ErrorIs(t, err, errInsufficientMargin)
	assert.Equal(t, qty(94), o.units)
}
