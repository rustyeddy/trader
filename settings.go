package trader

import (
	"errors"
	"slices"

	"github.com/rustyeddy/trader/num"
)

// The values of Settings.MarginPolicy.
const (
	// MarginPolicyDefault is the engine's own liquidation rules: below the closeout
	// level, one position at a time, the worst loser first.
	MarginPolicyDefault = "default"
	// MarginPolicyCustom is a broker with any of those rules replaced. No run option
	// does that; only code inside the engine, such as its tests, can.
	MarginPolicyCustom = "custom"
)

// The values of Settings.EntryPolicy.
const (
	// EntryPolicyPriceBound sizes an open with its instrument's entry buffer and
	// rejects a fill past the price bound.
	EntryPolicyPriceBound = "price_bound"
	// EntryPolicyCustom is a run with a market that bypasses the bound. No run
	// option does that; only code inside the engine, such as its tests, can.
	EntryPolicyCustom = "custom"
)

// How a run caps leverage (Settings.LeveragePolicy).
const (
	// LeveragePolicyCaps caps each open's notional, and the account's gross
	// notional, at a multiple of equity (#747).
	LeveragePolicyCaps = "caps"
	// LeveragePolicyUncapped is a run that bypasses the caps. No run option does
	// that; only code inside the engine, such as its tests, can.
	LeveragePolicyUncapped = "uncapped"
)

// How a run limits aggregate risk (Settings.AggregateRiskPolicy).
const (
	// AggregateRiskPolicyLimit limits what the account's positions risk to their
	// stops and its pending opens reserve, together, to a fraction of equity (#748).
	AggregateRiskPolicyLimit = "limit"
	// AggregateRiskPolicyUnlimited is a run that bypasses the limit: its research
	// policy disables ControlAggregateRisk.
	AggregateRiskPolicyUnlimited = "unlimited"
)

// StoplessPolicyMarginOnly is the value of Settings.StoplessPolicy: a long open
// of an equity or an ETF may carry its own quantity and no stop, and is then
// admitted as at a broker, on the
// margin, the instrument's unit limits, the order notional limit and the price
// bound alone, without the risk per trade, the leverage caps or the aggregate risk
// limit, and leaves its position out of the aggregate risk (ADR-097).
const StoplessPolicyMarginOnly = "margin_only"

// FillPricePolicyTradingSide is the value of Settings.FillPricePolicy: on a bar
// with both a bid and an ask, every order triggers, fills and trails on the side
// it trades, a buy on the ask and a sell on the bid (#761). That covers entries,
// strategy closes, resting exits and margin closeouts; a market open is sized from
// the decision bar's close on its side. Marks and equity stay on the mid. A bar
// without both quotes trades everything on its own series. Fills are rounded to
// whole ticks against the order (market.executable). No financing or slippage is
// modelled. A fee a market states per unit per side (InstrumentLimits.FeePerSide)
// is charged apart from the fill price.
//
// Runs made between #750 and #761 recorded exit_price_policy "exit_side": only
// resting exits traded on their side, and everything else on the mid.
const FillPricePolicyTradingSide = "trading_side"

// MarkingPolicyLastTrade is the value of Settings.MarkingPolicy: a futures
// position is marked at the last trade of each bar, with no daily settlement
// (ADR-105).
const MarkingPolicyLastTrade = "last_trade"

// ExpiryPolicyThirdFridayMonday is the value of Settings.ExpiryPolicy. It names
// the rule of ADR-105 section 6, the exit of a position before its contract's
// third Friday, from the Monday of that week. The exit is not yet implemented,
// and no run can open a futures position until it is enabled.
const ExpiryPolicyThirdFridayMonday = "third_friday_week_monday"

// Settings are the risk and account settings a run is sized and admitted under,
// read from the account, broker and markets the engine uses, and the source of
// the bars it traded. They are facts about the run: a client may ask for a
// research policy (ResolvePolicy), but writes none of them.
type Settings struct {
	// Source is the provider the run's bars came from (marketdata.Series.Source,
	// for example "oanda"): one per run. It is empty in the record of a run made
	// before it was recorded.
	Source string `json:"source,omitempty"`
	// RiskPerTrade is the fraction of equity ("0.01" is 1%) an open is sized to lose
	// at its stop. It is planned risk, not a cap on the loss. Absent when the run's
	// policy disables ControlPerTradeRisk.
	RiskPerTrade num.Rate `json:"risk_per_trade,omitzero"`
	// Policy is the research policy the run was sized under, absent for a run with
	// none: SizingStopRisk with no control disabled.
	Policy *RunPolicy `json:"policy,omitempty"`
	// MaxOrderNotional is the largest notional one opening order may have.
	MaxOrderNotional num.Money `json:"max_order_notional"`
	// LeveragePolicy says whether the leverage caps apply. It is empty in the
	// record of a run made before there were caps.
	LeveragePolicy string `json:"leverage_policy"`
	// MaxOrderLeverage is the largest notional one open may have, and
	// MaxGrossLeverage the largest gross notional of the account's positions and
	// pending opens with it, as multiples of equity ("5" is 5x). Absent under
	// LeveragePolicyCaps means unset: opens are refused.
	MaxOrderLeverage *num.Rate `json:"max_order_leverage,omitempty"`
	MaxGrossLeverage *num.Rate `json:"max_gross_leverage,omitempty"`
	// AggregateRiskPolicy says whether the aggregate risk limit applies. It is
	// empty in the record of a run made before there was a limit.
	AggregateRiskPolicy string `json:"aggregate_risk_policy"`
	// MaxAggregateRisk is the most the account's positions may risk from their
	// marks to their stops, with its pending opens at their price bounds and the
	// open, as a fraction of equity ("0.03" is 3%). Absent under
	// AggregateRiskPolicyLimit means unset: opens are refused.
	MaxAggregateRisk *num.Rate `json:"max_aggregate_risk,omitempty"`
	// MarginPolicy says whether the broker liquidates by the engine's default rules
	// (MarginPolicyDefault) or not (MarginPolicyCustom).
	MarginPolicy string `json:"margin_policy"`
	// MarginCloseoutLevel is the margin level, equity as a fraction of the margin in
	// use, below which the broker liquidates (and refuses opens decided on that
	// frame). It is absent when the broker decides that by a policy of its own, which
	// no single level describes.
	MarginCloseoutLevel *num.Rate `json:"margin_closeout_level,omitempty"`
	// FillPricePolicy says which prices orders trade on (FillPricePolicyTradingSide).
	// It is empty in the record of a run made before it was recorded.
	FillPricePolicy string `json:"fill_price_policy"`
	// EntryPolicy says how entry prices are bounded. It is empty in the record of
	// a run made before there was a bound.
	EntryPolicy string `json:"entry_policy"`
	// StoplessPolicy says how an open without a stop is admitted
	// (StoplessPolicyMarginOnly). It is empty in the record of a run made before
	// such opens were allowed, when every open needed a stop.
	StoplessPolicy string `json:"stopless_policy,omitempty"`
	// ConversionPolicy says how amounts in another currency than the account's
	// are converted (ConversionPolicySide, ADR-096). It is empty in the record of a
	// run made before there was conversion.
	ConversionPolicy string `json:"conversion_policy,omitempty"`
	// MarkingPolicy and ExpiryPolicy say how futures positions are marked
	// (MarkingPolicyLastTrade) and left before expiry
	// (ExpiryPolicyThirdFridayMonday). Both are absent for a run with no future.
	MarkingPolicy string `json:"marking_policy,omitempty"`
	ExpiryPolicy  string `json:"expiry_policy,omitempty"`
	// Instruments are the limits of every market the run's engine could size an
	// order for, in instrument order; it can hold more than the run's instruments.
	Instruments []InstrumentLimits `json:"instruments"`
}

// InstrumentLimits are one market's limits on the size of an order.
type InstrumentLimits struct {
	Instrument string `json:"instrument"`
	// MarginRate is the fraction of a position's notional held as margin.
	MarginRate num.Rate `json:"margin_rate"`
	// MinUnits is the smallest size an open may have and UnitStep the step a size is
	// rounded down to.
	MinUnits num.Quantity `json:"min_units"`
	UnitStep num.Quantity `json:"unit_step"`
	// MaxUnits is the largest size of one order, absent when there is no limit.
	MaxUnits num.Quantity `json:"max_units,omitzero"`
	// EntryBuffer is the price distance a market or stop entry may fill past its
	// sizing price. "0" allows none. Absent under EntryPolicyPriceBound means
	// unset: such entries are refused. A limit entry's buffer is always zero.
	EntryBuffer *num.Price `json:"entry_buffer,omitempty"`
	// EntryBufferRate is the entry buffer of a market that sets it as a fraction
	// of the sizing price ("0.02" is 2%; ADR-099) instead of a price distance.
	// Absent for a market with an EntryBuffer.
	EntryBufferRate *num.Rate `json:"entry_buffer_rate,omitempty"`
	// QuoteCurrency is the currency the instrument's prices are in, and
	// Conversion how the account values them: ConversionNone when it is the
	// account's currency, ConversionInverseOwnQuotes for a pair whose base is
	// (ADR-096). Both are empty in the record of a run made before they were
	// recorded.
	QuoteCurrency num.Currency `json:"quote_currency,omitzero"`
	Conversion    string       `json:"conversion,omitempty"`
	// StopSpreadAllowance is the spread a converted market's short stop is
	// assumed to fill with when its planned loss is converted (ADR-096). Absent for
	// a market whose amounts need no conversion.
	StopSpreadAllowance *num.Price `json:"stop_spread_allowance,omitempty"`
	// Multiplier is a future's money per unit of price and contract, and Tick its
	// price tick (ADR-105). Both are absent for a market that is not a future.
	Multiplier num.Rate  `json:"multiplier,omitzero"`
	Tick       num.Price `json:"tick,omitzero"`
	// FeePerSide is the USD fee of each fill per unit. "0" is an explicit zero;
	// absent means no fee is modelled.
	FeePerSide *num.Price `json:"fee_per_side,omitempty"`
}

// RunSettings returns the settings of a RunSeries run on the FX markets (an
// OANDA run), read from a broker and account built as the run builds its own. It
// needs no bars, so a caller can record them before a run starts, and keep them if
// it fails or is cancelled. Source is left empty: it is the bars' source, which the
// caller resolves and sets, as the run's summary does from the series it replays.
// RunSettingsFor is the same for a run on another source's markets.
func RunSettings() (Settings, error) {
	return RunSettingsFor("")
}

// RunSettingsFor is RunSettings for a run on bars from source: a Stooq or a
// composite run trades the US share markets, the ETFs SPY, QQQ, SH and PSQ and
// the stock NVDA (ADR-099, ADR-100), and any other run the FX markets. Like RunSettings it leaves Source empty for
// the caller to set.
func RunSettingsFor(source string) (Settings, error) {
	return RunSettingsWith(source, nil)
}

// RunSettingsWith is RunSettingsFor for a run under a research policy
// (RunOptions.Policy).
func RunSettingsWith(source string, policy *Policy) (Settings, error) {
	br, act, err := newRunBroker(source)
	if err != nil {
		return Settings{}, err
	}
	if err := policy.applyTo(act); err != nil {
		return Settings{}, err
	}
	return settingsOf(br, act), nil
}

// settingsOf reads the settings in effect for the account on the broker.
func settingsOf(br *broker, act *account) Settings {
	s := Settings{
		RiskPerTrade:        act.riskPct,
		MaxOrderNotional:    act.maxOrderNotional,
		LeveragePolicy:      LeveragePolicyCaps,
		AggregateRiskPolicy: AggregateRiskPolicyLimit,
		MarginPolicy:        MarginPolicyDefault,
		EntryPolicy:         EntryPolicyPriceBound,
		FillPricePolicy:     FillPricePolicyTradingSide,
		ConversionPolicy:    ConversionPolicySide,
		StoplessPolicy:      StoplessPolicyMarginOnly,
		Instruments:         []InstrumentLimits{},
	}
	if act.riskUncapped {
		s.RiskPerTrade = num.Rate{}
	}
	if p := act.policy; p != nil {
		copied := *p // a caller cannot change the account through the settings
		copied.Disabled, copied.Overridden = slices.Clone(p.Disabled), slices.Clone(p.Overridden)
		if f := p.EquityFraction; f != nil {
			fraction := *f
			copied.EquityFraction = &fraction
		}
		s.Policy = &copied
	}
	if act.leverageUncapped {
		s.LeveragePolicy = LeveragePolicyUncapped
	} else {
		if r := act.maxOrderLeverage; r != nil {
			copied := *r // a caller cannot change the account through the settings
			s.MaxOrderLeverage = &copied
		}
		if r := act.maxGrossLeverage; r != nil {
			copied := *r
			s.MaxGrossLeverage = &copied
		}
	}
	if act.aggregateRiskUnlimited {
		s.AggregateRiskPolicy = AggregateRiskPolicyUnlimited
	} else if r := act.maxAggregateRisk; r != nil {
		copied := *r
		s.MaxAggregateRisk = &copied
	}
	if br.margin != nil || br.closeout != nil || br.completeCloseout {
		s.MarginPolicy = MarginPolicyCustom
	}
	if br.margin == nil { // the broker applies defaultMarginPolicy
		level := defaultCloseoutLevel
		s.MarginCloseoutLevel = &level
	}
	for _, key := range act.markets.keys() {
		m := act.markets.byKey[key]
		if m.rules.unbounded {
			s.EntryPolicy = EntryPolicyCustom
		}
		var buffer *num.Price
		if b := m.rules.entryBuffer; b != nil {
			copied := *b // a caller cannot change the catalog through the settings
			buffer = &copied
		}
		var bufferRate *num.Rate
		if b := m.rules.entryBufferRate; b != nil {
			copied := *b
			bufferRate = &copied
		}
		var allowance *num.Price
		if a := m.rules.stopSpreadAllowance; a != nil && m.converted(act.currency) {
			copied := *a
			allowance = &copied
		}
		var multiplier num.Rate
		var tick num.Price
		if m.isFuture() {
			multiplier, tick = m.multiplier, m.tick
			s.MarkingPolicy, s.ExpiryPolicy = MarkingPolicyLastTrade, ExpiryPolicyThirdFridayMonday
		}
		var fee *num.Price
		if f := m.rules.fee; f != nil {
			copied := *f
			fee = &copied
		}
		s.Instruments = append(s.Instruments, InstrumentLimits{
			Instrument: key,
			Multiplier: multiplier,
			Tick:       tick,
			FeePerSide: fee,
			MarginRate: m.rules.marginRate,
			MinUnits:   m.minUnits(),
			UnitStep:   m.unitStep,
			MaxUnits:   m.rules.maxUnits,

			EntryBuffer:         buffer,
			EntryBufferRate:     bufferRate,
			QuoteCurrency:       m.quote,
			Conversion:          m.conversionOf(act.currency),
			StopSpreadAllowance: allowance,
		})
	}
	return s
}

// EvidenceResearchOnly is the class of a run whose result is not evidence of
// executable performance (ADR-095): a pipeline check or a study of returns.
const EvidenceResearchOnly = "research-only"

// Why a run is research-only (Evidence.Reasons).
const (
	// ReasonAdjustedPrices: the prices were adjusted after the fact (for
	// dividends), so past prices, share counts and notionals are not what traded.
	ReasonAdjustedPrices = "adjusted-prices"
	// ReasonNoBidOrAsk: the bars hold trade prices only, with no bid or ask, so
	// no fill paid a spread.
	ReasonNoBidOrAsk = "no-bid-or-ask"
	// ReasonNoQuotes is the former name of ReasonNoBidOrAsk.
	//
	// Deprecated: use ReasonNoBidOrAsk.
	ReasonNoQuotes = ReasonNoBidOrAsk
	// ReasonCostsNone: no commission, spread or slippage was charged.
	ReasonCostsNone = "costs-none"
	// ReasonComposedSources: the bars join two providers' series at a cutover,
	// the earlier rebased onto the later's prices (ADR-100), so no one provider
	// published the whole history.
	ReasonComposedSources = "composed-sources"
	// ReasonAssumedMargin: the margin rate is Trader's assumption, not the
	// exchange's or a broker's margin requirement (ADR-105).
	ReasonAssumedMargin = "assumed-margin"
	// ReasonNoDailySettlement: futures positions are marked at trade prices, with
	// no daily settlement or variation margin (ADR-105).
	ReasonNoDailySettlement = "no-daily-settlement"
)

// ErrResearchOnly reports a run whose result can only be research-only
// (RunEvidence) that its caller did not accept as such (RunOptions.ResearchOnly).
var ErrResearchOnly = errors.New("a research-only run was not accepted")

// Evidence is what a run's result is evidence of, when the engine knows it is
// limited (ADR-095). The engine sets it from the markets of the run; no caller
// sets or clears it. A run without it is not thereby certified executable.
type Evidence struct {
	Class   string   `json:"class"`   // EvidenceResearchOnly
	Reasons []string `json:"reasons"` // in a fixed order
}

// RunEvidence returns the Evidence of a RunSeries run on bars from source, or nil
// when the engine records none (an FX run). It needs no bars, so a caller can
// record it as a run starts and keep it if the run fails.
func RunEvidence(source string) (*Evidence, error) {
	markets, err := catalogFor(source)
	if err != nil {
		return nil, err
	}
	return markets.evidence(), nil
}

// evidence is the Evidence of a run on c, or nil.
func (c *catalog) evidence() *Evidence {
	if len(c.researchOnly) == 0 {
		return nil
	}
	return &Evidence{Class: EvidenceResearchOnly, Reasons: slices.Clone(c.researchOnly)}
}
