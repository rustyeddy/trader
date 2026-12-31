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
	assert.Contains(t, string(data), `"policy":{"name":"cash_equity","version":"1","sizing":"equity_fraction",`+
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

// The long is decided at 104 with a stop of 102.96 and a 2% buffer, 2.08. All of
// 10000 at 106.08 is 94.27 shares, so 94; it fills at 104.5 and its stop fills
// at the 101 open: 94 x 3.5 = 329 lost, far over the disabled 1%.
func TestRunSeriesWith_ACashEquityEntryIsProtectedAndItsStopFills(t *testing.T) {
	captureLogs(t)
	res, lines := runSPYUnder(t, cashConfig(), PolicySelection{Name: "cash_equity"})

	sized := lineOf(t, lines, "sized")
	assert.Equal(t, "94", sized["units"])
	assert.Equal(t, "94", sized["target_units"])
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
	assert.Equal(t, "94", sized["target_units"])
}

// Buying power is checked again at the fill: an order sized within its equity is
// rejected, not resized, when the margin it needs is no longer there.
func TestAccount_ApplyFill_AnEquityFractionOpenNeedsBuyingPowerAtTheFill(t *testing.T) {
	captureLogs(t)
	a := newAccount("a", usd(10000), testMarkets())
	a.riskUncapped, a.equityFraction, a.aggregateRiskUnlimited = true, ratePtr("1"), true
	o := brokerOpen("a")
	o.instrument = "EURUSD"
	require.NoError(t, a.size(o, reserving(cents(0))))
	require.False(t, o.units.IsZero())
	a.balance = usd(100) // equity fell before the fill

	err := a.applyFill(o, o.price, o.Time, reserving(cents(0)))

	require.ErrorIs(t, err, errInsufficientMargin)
}
