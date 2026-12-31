package trader

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/rustyeddy/trader/num"
)

// The sizing rules of a research policy (PolicySettings.Sizing). A rule says what
// an open with a stop targets; the policy's limits, and the engine's execution
// checks, apply to that target whichever rule made it.
const (
	// SizingStopRisk targets the units that lose RiskPerTrade of equity from the
	// worst permitted entry price (the sizing price plus the entry buffer) to the
	// stop. It is the default, and needs the per-trade risk control enabled.
	SizingStopRisk = "stop_risk"
	// SizingEquityFraction targets a notional of EquityFraction of equity at the
	// sizing price plus the entry buffer (TargetPriceBasisEntryBound). A fill below
	// that price allocates less than the fraction.
	SizingEquityFraction = "equity_fraction"
)

// TargetPriceBasisEntryBound is the price a sizing rule's target is worked out at
// (RunPolicy.TargetPriceBasis): the price the open is sized from, plus its
// instrument's entry buffer (zero for a limit entry).
const TargetPriceBasisEntryBound = "sizing_price_plus_entry_buffer"

// The controls a research policy may turn off (PolicySettings.Disable). No other
// limit and no execution check can be turned off.
const (
	// ControlPerTradeRisk is the planned loss one open may have (RiskPerTrade).
	ControlPerTradeRisk = "per_trade_risk"
	// ControlAggregateRisk is the planned loss the account may have across its
	// positions and pending opens (MaxAggregateRisk).
	ControlAggregateRisk = "aggregate_risk"
)

// ErrPolicy reports a research policy that cannot be run: an unknown name, an
// invalid value, or a run override the owner has not authorized (ADR-093).
var ErrPolicy = errors.New("risk policy refused")

// RunPolicySchemaVersion is the version of the RunPolicy record
// (RunPolicy.SchemaVersion). It changes when the meaning of the record does, not
// when the owner changes a named policy.
const RunPolicySchemaVersion = 1

// PolicySettings is one layer of a research policy: the account's defaults, a
// named policy or a run's overrides. An omitted (nil or empty) field inherits
// from the layer below. Zero is an invalid value, never "disabled": a control is
// turned off by naming it in Disable, and a later layer that gives it a value
// turns it back on. A Go value cannot tell an omitted field from an empty or
// null one, so whatever decodes a layer from text must refuse the latter before
// it gets here (the config file and the strategy protocol do).
type PolicySettings struct {
	// Sizing is SizingStopRisk or SizingEquityFraction.
	Sizing string `json:"sizing,omitempty" yaml:"sizing"`
	// RiskPerTrade is the planned loss of one open as a fraction of equity, in
	// (0, 1]: the sizing budget under SizingStopRisk and a cap under
	// SizingEquityFraction.
	RiskPerTrade *num.Rate `json:"risk_per_trade,omitempty" yaml:"risk_per_trade"`
	// EquityFraction is the target of SizingEquityFraction, in (0, 1]. A layer may
	// set it only when its sizing rule, after that layer, is SizingEquityFraction.
	EquityFraction *num.Rate `json:"equity_fraction,omitempty" yaml:"equity_fraction"`
	// MaxAggregateRisk is Settings.MaxAggregateRisk.
	MaxAggregateRisk *num.Rate `json:"max_aggregate_risk,omitempty" yaml:"max_aggregate_risk"`
	// MaxOrderNotional is Settings.MaxOrderNotional, a decimal in USD.
	MaxOrderNotional *string `json:"max_order_notional,omitempty" yaml:"max_order_notional"`
	// MaxOrderLeverage and MaxGrossLeverage are the Settings fields.
	MaxOrderLeverage *num.Rate `json:"max_order_leverage,omitempty" yaml:"max_order_leverage"`
	MaxGrossLeverage *num.Rate `json:"max_gross_leverage,omitempty" yaml:"max_gross_leverage"`
	// Disable names controls to turn off: ControlPerTradeRisk, ControlAggregateRisk.
	Disable []string `json:"disable,omitempty" yaml:"disable"`
}

// NamedPolicy is a policy the owner defines and a run selects by name.
type NamedPolicy struct {
	// Version identifies this definition in a run's record. It is required; the
	// owner changes it when the settings change.
	Version        string `json:"version" yaml:"version"`
	PolicySettings `yaml:",inline"`
}

// PolicyAuthorization is how far the owner lets a run's overrides loosen the
// settings the run would otherwise have (account defaults, then the selected
// named policy). An override that does not loosen them needs no authorization.
type PolicyAuthorization struct {
	// Sizing are the rules an override may switch to.
	Sizing []string `json:"sizing,omitempty" yaml:"sizing"`
	// The Max fields are the largest values an override may loosen a setting to.
	// They also bound a value that turns a disabled control back on, and the
	// equity fraction an override brings into effect by changing the sizing rule.
	MaxRiskPerTrade   *num.Rate `json:"max_risk_per_trade,omitempty" yaml:"max_risk_per_trade"`
	MaxEquityFraction *num.Rate `json:"max_equity_fraction,omitempty" yaml:"max_equity_fraction"`
	MaxAggregateRisk  *num.Rate `json:"max_aggregate_risk,omitempty" yaml:"max_aggregate_risk"`
	MaxOrderNotional  *string   `json:"max_order_notional,omitempty" yaml:"max_order_notional"`
	MaxOrderLeverage  *num.Rate `json:"max_order_leverage,omitempty" yaml:"max_order_leverage"`
	MaxGrossLeverage  *num.Rate `json:"max_gross_leverage,omitempty" yaml:"max_gross_leverage"`
	// MayDisable are the controls an override may turn off.
	MayDisable []string `json:"may_disable,omitempty" yaml:"may_disable"`
}

// PolicyConfig is the owner's research policy configuration for the simulated
// account. Only the owner writes it. The zero value is the engine's defaults,
// with no named policy and no override allowed to loosen them.
type PolicyConfig struct {
	Account    PolicySettings         `json:"account" yaml:"account"`
	Policies   map[string]NamedPolicy `json:"policies,omitempty" yaml:"policies"`
	Authorized PolicyAuthorization    `json:"authorized" yaml:"authorized"`
}

// PolicySelection is what one run asks for: a named policy, overrides, both or
// neither.
type PolicySelection struct {
	Name      string
	Overrides *PolicySettings
}

// RunPolicy is the record of the research policy a run was sized under
// (Settings.Policy). The effective limits are the Settings' own fields; this adds
// what they do not say. A disabled control's field is absent from the Settings.
type RunPolicy struct {
	// SchemaVersion is RunPolicySchemaVersion, on every record.
	SchemaVersion int `json:"schema_version"`
	// Name and Version identify the selected named policy; both are empty when the
	// run selected none.
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Sizing  string `json:"sizing"`
	// EquityFraction is the target of SizingEquityFraction, absent otherwise.
	EquityFraction   *num.Rate `json:"equity_fraction,omitempty"`
	TargetPriceBasis string    `json:"target_price_basis"`
	Disabled         []string  `json:"disabled,omitempty"`
	// Overridden names the settings the run's own overrides set or disabled.
	Overridden []string `json:"overridden,omitempty"`
}

// Policy is a resolved research policy, fixed for the run it is given to
// (RunOptions.Policy). Only ResolvePolicy makes one, and it holds copies: a later
// change of the configuration does not change it. A nil *Policy is the engine's
// defaults.
type Policy struct {
	name, version string
	sizing        string
	risk          num.Rate // kept while disabled: what an override is compared with
	fraction      num.Rate // zero when never set
	aggregate     num.Rate
	notional      num.Money
	orderLeverage num.Rate
	grossLeverage num.Rate

	noPerTrade, noAggregate bool
	overridden              []string
}

// ResolvePolicy resolves the policy of one run: the engine's defaults, then
// cfg.Account, then the selected named policy, then the overrides. It returns nil
// when cfg.Account and the selection are both empty, which is a run as it was
// before there were policies. The whole configuration is validated, selected or
// not. Every error is ErrPolicy; nothing is clamped or replaced with a default.
func ResolvePolicy(cfg PolicyConfig, sel PolicySelection) (*Policy, error) {
	refuse := func(format string, args ...any) (*Policy, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrPolicy}, args...)...)
	}
	base, err := enginePolicy()
	if err != nil {
		return nil, err
	}
	if err := base.apply(cfg.Account); err != nil {
		return refuse("account defaults: %w", err)
	}
	if err := base.complete(); err != nil {
		return refuse("account defaults: %w", err)
	}
	if err := cfg.Authorized.validate(); err != nil {
		return refuse("authorized: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Policies)) {
		named := cfg.Policies[name]
		if name == "" {
			return refuse("a named policy has no name")
		}
		if named.Version == "" {
			return refuse("policy %q has no version", name)
		}
		p := base
		if err := p.apply(named.PolicySettings); err != nil {
			return refuse("policy %q: %w", name, err)
		}
		if err := p.complete(); err != nil {
			return refuse("policy %q: %w", name, err)
		}
	}
	var overrides PolicySettings
	if sel.Overrides != nil {
		overrides = *sel.Overrides
	}
	if sel.Name == "" && overrides.empty() {
		if cfg.Account.empty() {
			return nil, nil
		}
		return &base, nil
	}
	p := base
	if sel.Name != "" {
		named, ok := cfg.Policies[sel.Name]
		if !ok {
			return refuse("unknown policy %q", sel.Name)
		}
		if err := p.apply(named.PolicySettings); err != nil {
			return refuse("policy %q: %w", sel.Name, err)
		}
		p.name, p.version = sel.Name, named.Version
	}
	if !overrides.empty() {
		before := p
		if err := p.apply(overrides); err != nil {
			return refuse("run overrides: %w", err)
		}
		if err := cfg.Authorized.allow(before, p, overrides); err != nil {
			return refuse("run overrides: %w", err)
		}
		p.overridden = overrides.set()
	}
	if err := p.complete(); err != nil {
		return refuse("%w", err)
	}
	return &p, nil
}

// ParsePolicySelection is the selection of a transport that has its overrides as
// text: values by PolicySettings' JSON names, only those the caller gave, and the
// controls to disable. An empty, unknown or unreadable value is ErrPolicy, never
// read as absent.
func ParsePolicySelection(name string, values map[string]string, disable []string) (PolicySelection, error) {
	o := PolicySettings{Disable: disable}
	rates := map[string]**num.Rate{
		"risk_per_trade":     &o.RiskPerTrade,
		"equity_fraction":    &o.EquityFraction,
		"max_aggregate_risk": &o.MaxAggregateRisk,
		"max_order_leverage": &o.MaxOrderLeverage,
		"max_gross_leverage": &o.MaxGrossLeverage,
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
		if value == "" {
			return PolicySelection{}, fmt.Errorf("%w: %s is empty", ErrPolicy, key)
		}
		switch to, isRate := rates[key]; {
		case isRate:
			rate, err := num.ParseRate(value)
			if err != nil {
				return PolicySelection{}, fmt.Errorf("%w: %s: %w", ErrPolicy, key, err)
			}
			*to = &rate
		case key == "sizing":
			o.Sizing = value
		case key == "max_order_notional":
			o.MaxOrderNotional = &value
		default:
			return PolicySelection{}, fmt.Errorf("%w: unknown setting %q", ErrPolicy, key)
		}
	}
	s := PolicySelection{Name: name}
	if !o.empty() {
		s.Overrides = &o
	}
	return s, nil
}

// enginePolicy is what every account starts with (newAccount).
func enginePolicy() (Policy, error) {
	notional, err := num.ParseMoney(defaultMaxOrderNotional, usdCurrency)
	if err != nil {
		return Policy{}, fmt.Errorf("default order notional: %w", err)
	}
	return Policy{
		sizing:        SizingStopRisk,
		risk:          rateOnePercent,
		aggregate:     defaultMaxAggregateRisk,
		notional:      notional,
		orderLeverage: defaultMaxOrderLeverage,
		grossLeverage: defaultMaxGrossLeverage,
	}, nil
}

// empty reports whether s sets nothing.
func (s PolicySettings) empty() bool { return len(s.set()) == 0 }

// set names what s sets, in a fixed order.
func (s PolicySettings) set() []string {
	var names []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"sizing", s.Sizing != ""},
		{"risk_per_trade", s.RiskPerTrade != nil},
		{"equity_fraction", s.EquityFraction != nil},
		{"max_aggregate_risk", s.MaxAggregateRisk != nil},
		{"max_order_notional", s.MaxOrderNotional != nil},
		{"max_order_leverage", s.MaxOrderLeverage != nil},
		{"max_gross_leverage", s.MaxGrossLeverage != nil},
		{"disable", len(s.Disable) > 0},
	} {
		if f.set {
			names = append(names, f.name)
		}
	}
	return names
}

func knownSizing(s string) error {
	if s != SizingStopRisk && s != SizingEquityFraction {
		return fmt.Errorf("unknown sizing rule %q (%s or %s)", s, SizingStopRisk, SizingEquityFraction)
	}
	return nil
}

func knownControls(names []string) error {
	for i, c := range names {
		if c != ControlPerTradeRisk && c != ControlAggregateRisk {
			return fmt.Errorf("%q cannot be disabled (only %s and %s can)", c, ControlPerTradeRisk, ControlAggregateRisk)
		}
		if slices.Contains(names[:i], c) {
			return fmt.Errorf("%q is listed twice", c)
		}
	}
	return nil
}

// positive refuses a value that is set and not above zero, or above most when
// most is set.
func positive(name string, v *num.Rate, most *num.Rate) error {
	switch {
	case v == nil:
		return nil
	case v.Sign() <= 0:
		return fmt.Errorf("%s must be positive (zero does not disable a control): %s", name, *v)
	case most != nil && v.Cmp(*most) > 0:
		return fmt.Errorf("%s must not be above %s: %s", name, *most, *v)
	}
	return nil
}

func positiveMoney(name, text string) (num.Money, error) {
	m, err := num.ParseMoney(text, usdCurrency)
	if err != nil {
		return num.Money{}, fmt.Errorf("%s: %w", name, err)
	}
	if sign, err := moneySign(m); err != nil {
		return num.Money{}, fmt.Errorf("%s: %w", name, err)
	} else if sign <= 0 {
		return num.Money{}, fmt.Errorf("%s must be positive: %s", name, text)
	}
	return m, nil
}

// apply lays s over p.
func (p *Policy) apply(s PolicySettings) error {
	if s.Sizing != "" {
		if err := knownSizing(s.Sizing); err != nil {
			return err
		}
		p.sizing = s.Sizing
	}
	one := rateOne
	if err := errors.Join(
		positive("risk_per_trade", s.RiskPerTrade, &one),
		positive("equity_fraction", s.EquityFraction, &one),
		positive("max_aggregate_risk", s.MaxAggregateRisk, nil),
		positive("max_order_leverage", s.MaxOrderLeverage, nil),
		positive("max_gross_leverage", s.MaxGrossLeverage, nil),
		knownControls(s.Disable),
	); err != nil {
		return err
	}
	for _, c := range s.Disable {
		switch {
		case c == ControlPerTradeRisk && s.RiskPerTrade != nil,
			c == ControlAggregateRisk && s.MaxAggregateRisk != nil:
			return fmt.Errorf("%s is both set and disabled", c)
		case c == ControlPerTradeRisk:
			p.noPerTrade = true
		default:
			p.noAggregate = true
		}
	}
	if v := s.RiskPerTrade; v != nil {
		p.risk, p.noPerTrade = *v, false
	}
	if v := s.EquityFraction; v != nil {
		if p.sizing != SizingEquityFraction {
			return fmt.Errorf("equity_fraction is set and the sizing rule is %s", p.sizing)
		}
		p.fraction = *v
	}
	if v := s.MaxAggregateRisk; v != nil {
		p.aggregate, p.noAggregate = *v, false
	}
	if v := s.MaxOrderNotional; v != nil {
		m, err := positiveMoney("max_order_notional", *v)
		if err != nil {
			return err
		}
		p.notional = m
	}
	if v := s.MaxOrderLeverage; v != nil {
		p.orderLeverage = *v
	}
	if v := s.MaxGrossLeverage; v != nil {
		p.grossLeverage = *v
	}
	return nil
}

// complete reports whether p can size an order.
func (p *Policy) complete() error {
	switch {
	case p.sizing == SizingStopRisk && p.noPerTrade:
		return fmt.Errorf("sizing rule %s needs a risk_per_trade budget, and %s is disabled", SizingStopRisk, ControlPerTradeRisk)
	case p.sizing == SizingEquityFraction && p.fraction.IsZero():
		return fmt.Errorf("sizing rule %s needs an equity_fraction", SizingEquityFraction)
	case p.orderLeverage.Cmp(p.grossLeverage) > 0:
		return fmt.Errorf("max_order_leverage %s is above max_gross_leverage %s", p.orderLeverage, p.grossLeverage)
	}
	return nil
}

func (a PolicyAuthorization) validate() error {
	for _, s := range a.Sizing {
		if err := knownSizing(s); err != nil {
			return err
		}
	}
	one := rateOne
	errs := []error{
		knownControls(a.MayDisable),
		positive("max_risk_per_trade", a.MaxRiskPerTrade, &one),
		positive("max_equity_fraction", a.MaxEquityFraction, &one),
		positive("max_aggregate_risk", a.MaxAggregateRisk, nil),
		positive("max_order_leverage", a.MaxOrderLeverage, nil),
		positive("max_gross_leverage", a.MaxGrossLeverage, nil),
	}
	if a.MaxOrderNotional != nil {
		_, err := positiveMoney("max_order_notional", *a.MaxOrderNotional)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// allow refuses an override that loosens base, the settings without it, further
// than a authorizes. got is base with the override applied. The overrides are
// already known to be valid (apply).
func (a PolicyAuthorization) allow(base, got Policy, o PolicySettings) error {
	beyond := func(name string, v any) error {
		return fmt.Errorf("%s %v is not authorized", name, v)
	}
	// within reports whether v does not exceed the base value (nil when base has
	// none to compare with) or the authorized ceiling.
	within := func(v num.Rate, have, ceiling *num.Rate) bool {
		return have != nil && v.Cmp(*have) <= 0 || ceiling != nil && v.Cmp(*ceiling) <= 0
	}
	if o.Sizing != "" && o.Sizing != base.sizing && !slices.Contains(a.Sizing, o.Sizing) {
		return beyond("sizing", o.Sizing)
	}
	for _, c := range o.Disable {
		disabled := c == ControlPerTradeRisk && base.noPerTrade || c == ControlAggregateRisk && base.noAggregate
		if !disabled && !slices.Contains(a.MayDisable, c) {
			return beyond("disabling", c)
		}
	}
	// Turning a disabled control back on is tighter than leaving it off, but the
	// owner's ceiling still holds. Without a ceiling, under stop_risk
	// risk_per_trade is also the sizing budget, so it is judged as a value there.
	if v := o.RiskPerTrade; v != nil {
		ok := within(*v, &base.risk, a.MaxRiskPerTrade)
		if base.noPerTrade {
			switch {
			case a.MaxRiskPerTrade != nil:
				ok = v.Cmp(*a.MaxRiskPerTrade) <= 0
			case got.sizing == SizingEquityFraction:
				ok = true
			}
		}
		if !ok {
			return beyond("risk_per_trade", *v)
		}
	}
	if v := o.MaxAggregateRisk; v != nil {
		ok := within(*v, &base.aggregate, a.MaxAggregateRisk)
		if base.noAggregate {
			ok = a.MaxAggregateRisk == nil || v.Cmp(*a.MaxAggregateRisk) <= 0
		}
		if !ok {
			return beyond("max_aggregate_risk", *v)
		}
	}
	// Switching to equity_fraction brings a fraction into effect, which may be
	// one a lower layer left unused: it is authorized like one the override sets.
	if got.sizing == SizingEquityFraction && base.sizing != SizingEquityFraction &&
		!got.fraction.IsZero() && !within(got.fraction, nil, a.MaxEquityFraction) {
		return beyond("equity_fraction", got.fraction)
	}
	if v := o.EquityFraction; v != nil {
		var have *num.Rate
		if base.sizing == SizingEquityFraction {
			have = &base.fraction
		}
		if !within(*v, have, a.MaxEquityFraction) {
			return beyond("equity_fraction", *v)
		}
	}
	if v := o.MaxOrderLeverage; v != nil && !within(*v, &base.orderLeverage, a.MaxOrderLeverage) {
		return beyond("max_order_leverage", *v)
	}
	if v := o.MaxGrossLeverage; v != nil && !within(*v, &base.grossLeverage, a.MaxGrossLeverage) {
		return beyond("max_gross_leverage", *v)
	}
	if v := o.MaxOrderNotional; v != nil {
		m, err := positiveMoney("max_order_notional", *v)
		if err != nil {
			return err
		}
		most := base.notional
		if a.MaxOrderNotional != nil {
			ceiling, err := positiveMoney("max_order_notional", *a.MaxOrderNotional)
			if err != nil {
				return err
			}
			if c, err := ceiling.Cmp(most); err != nil {
				return err
			} else if c > 0 {
				most = ceiling
			}
		}
		if c, err := m.Cmp(most); err != nil {
			return err
		} else if c > 0 {
			return beyond("max_order_notional", *v)
		}
	}
	return nil
}

// applyTo sets act to the policy. A nil policy leaves it as newAccount made it.
func (p *Policy) applyTo(act *account) error {
	if p == nil {
		return nil
	}
	if err := act.setLeverageCaps(p.orderLeverage, p.grossLeverage); err != nil {
		return err
	}
	act.maxOrderNotional = p.notional
	act.riskPct, act.riskUncapped = p.risk, p.noPerTrade
	if p.noAggregate {
		act.maxAggregateRisk, act.aggregateRiskUnlimited = nil, true
	} else if err := act.setAggregateRiskLimit(p.aggregate); err != nil {
		return err
	}
	record := RunPolicy{
		SchemaVersion:    RunPolicySchemaVersion,
		Name:             p.name,
		Version:          p.version,
		Sizing:           p.sizing,
		TargetPriceBasis: TargetPriceBasisEntryBound,
		Overridden:       slices.Clone(p.overridden),
	}
	if p.sizing == SizingEquityFraction {
		fraction := p.fraction
		act.equityFraction = &fraction
		copied := fraction
		record.EquityFraction = &copied
	}
	if p.noPerTrade {
		record.Disabled = append(record.Disabled, ControlPerTradeRisk)
	}
	if p.noAggregate {
		record.Disabled = append(record.Disabled, ControlAggregateRisk)
	}
	act.policy = &record
	return nil
}
