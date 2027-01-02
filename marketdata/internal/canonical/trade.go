package canonical

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// PriceBasisTrade is the price basis of a canonical-trade-v1 file: traded prices.
const PriceBasisTrade = "trade"

// VolumeShares is the volume unit of a canonical-trade-v1 file of US equities:
// whole shares.
const VolumeShares = "shares"

// VolumeContracts is the volume unit of a canonical-trade-v1 file of futures:
// whole contracts.
const VolumeContracts = "contracts"

// Adjustment says how a source rewrote past prices for corporate actions.
type Adjustment string

// The adjustments (ADR-095).
const (
	// AdjustmentTotalReturn: adjusted for splits and dividends.
	AdjustmentTotalReturn Adjustment = "total-return"
	// AdjustmentSplit: adjusted for splits only.
	AdjustmentSplit Adjustment = "split"
	// AdjustmentUnadjusted: the prices as traded.
	AdjustmentUnadjusted Adjustment = "unadjusted"
	// AdjustmentUnknown: not established.
	AdjustmentUnknown Adjustment = "unknown"
)

// Evidence says how the adjustment of a source is known.
type Evidence string

// The kinds of evidence.
const (
	// EvidenceObserved: inferred by comparing data.
	EvidenceObserved Evidence = "observed"
	// EvidenceDocumented: stated by the source.
	EvidenceDocumented Evidence = "documented"
	// EvidenceUnverified: the adjustment has not been verified for this series; it
	// is assumed from what is known of the source's other symbols.
	EvidenceUnverified Evidence = "unverified"
)

// TradeMeta is what a canonical-trade-v1 file records about its data beyond the
// build. Every field but Feed is required; the builder sets them and a reader
// never infers one. It is comparable, and all of it is part of Meta.SameBuild.
type TradeMeta struct {
	// PriceBasis is PriceBasisTrade.
	PriceBasis string
	// Currency is the quote currency of the prices, such as "USD".
	Currency string
	// VolumeUnit is what the volume counts, such as VolumeShares. It must be
	// valid for the file's interval, availability policy and Calendar.
	VolumeUnit string
	// Adjustment and AdjustmentEvidence say how past prices were rewritten and
	// how that is known.
	Adjustment         Adjustment
	AdjustmentEvidence Evidence
	// SnapshotFingerprint identifies the exact bytes of the one whole-history
	// input the series came from ("sha256:" and 64 lower-case hex digits). The
	// months of one series share it.
	SnapshotFingerprint string
	// SnapshotAsOf is the date those bytes were obtained, as YYYY-MM-DD.
	SnapshotAsOf string
	// Calendar names the date table the bar times come from, such as
	// CalendarUSEquityV3.
	Calendar string
	// Feed names the provider's data feed the prices come from, such as "sip"
	// (Alpaca's consolidated feed), for a source that offers more than one. It is
	// empty for a source with a single feed (stooq), and then not written.
	Feed string
	// Composition says how a series composed from two published series was
	// joined (ADR-100): the zero value for a series from one provider, and then
	// not written.
	Composition Composition
	// DerivedFrom names the published series of the same instrument that this one
	// was computed from, and is required for CME daily bars (ADR-103): the zero
	// value otherwise, and then not written.
	DerivedFrom Derivation
}

// Derivation is the published series a derived series was computed from: its
// interval, such as "h1", and its version (ADR-098). It is comparable, so it is
// part of TradeMeta's equality and of Meta.SameBuild.
type Derivation struct {
	Interval string `json:"interval"`
	Version  string `json:"version"`
}

// IsZero reports whether d is the zero Derivation: a series not derived from
// another.
func (d Derivation) IsZero() bool { return d == Derivation{} }

// Composition is the identity of a series composed from two published trade-price
// series of one instrument and interval (ADR-100): the sessions before Cutover
// come from Before, rebased, and those from Cutover on from From, unchanged.
// Every field but the inputs' Feed is required in a composed series. It is
// comparable, so it is part of TradeMeta's equality and of Meta.SameBuild.
type Composition struct {
	// Cutover is the first session From supplies, YYYY-MM-DD (New York).
	Cutover string `json:"cutover"`
	// Before and From are the two inputs, each as its published version.
	Before CompositionInput `json:"before"`
	From   CompositionInput `json:"from"`
	// Rebase names the rule that put Before's prices on From's basis, and Factor
	// is the factor it gave, an exact decimal: Before's open, high, low and close
	// were each multiplied by it.
	Rebase string `json:"rebase"`
	Factor string `json:"factor"`
}

// CompositionInput is one published input of a Composition.
type CompositionInput struct {
	// Source is the input's source, such as "stooq", and Feed its feed when the
	// source has more than one ("sip" for alpaca).
	Source string `json:"source"`
	Feed   string `json:"feed,omitempty"`
	// Snapshot is the fingerprint of the input's snapshot and Version the
	// published version that was read (ADR-098).
	Snapshot string `json:"snapshot"`
	Version  string `json:"version"`
}

// IsZero reports whether c is the zero Composition: a series from one provider.
func (c Composition) IsZero() bool { return c == Composition{} }

// Check reports what makes a Composition unusable in a composed series, or nil.
func (c Composition) Check() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: composition: %s", ErrMalformedData, fmt.Sprintf(format, args...))
	}
	if _, err := time.Parse(time.DateOnly, c.Cutover); err != nil {
		return bad("cutover %q is not a YYYY-MM-DD date", c.Cutover)
	}
	for _, in := range []struct {
		name string
		CompositionInput
	}{{"before", c.Before}, {"from", c.From}} {
		switch {
		case in.Source == "" || strings.Trim(in.Source, lowerDigits) != "":
			return bad("%s source %q is not lower-case letters and digits", in.name, in.Source)
		case strings.Trim(in.Feed, lowerDigits) != "":
			return bad("%s feed %q is not lower-case letters and digits", in.name, in.Feed)
		case !validFingerprint(in.Snapshot):
			return bad("%s snapshot %q is not sha256:<64 hex digits>", in.name, in.Snapshot)
		case validVersion(in.Version) != nil:
			return bad("%s version %q is not a version", in.name, in.Version)
		}
	}
	if c.Before.Source == c.From.Source {
		return bad("both inputs are %s", c.Before.Source)
	}
	if c.Rebase == "" {
		return bad("no rebase rule")
	}
	if f, err := num.ParseRate(c.Factor); err != nil || f.Sign() <= 0 {
		return bad("factor %q is not a positive decimal", c.Factor)
	}
	return nil
}

// lowerDigits are the characters of a source or feed name.
const lowerDigits = "abcdefghijklmnopqrstuvwxyz0123456789"

// validFingerprint reports whether s is "sha256:" and 64 lower-case hex digits.
func validFingerprint(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	return ok && len(h) == 64 && strings.Trim(h, "0123456789abcdef") == ""
}

// tradeCombination is one set of values a canonical-trade-v1 file may declare
// together.
type tradeCombination struct {
	interval   Interval
	policy     string
	calendar   string
	volumeUnit string
}

// tradeCombinations are the valid combinations: US equity daily bars, and CME
// equity-index futures hourly and daily bars (ADR-103).
var tradeCombinations = []tradeCombination{
	{D1, PolicyUSEquityCloseV2, CalendarUSEquityV3, VolumeShares},
	{D1, PolicyUSEquityOvernightV1, CalendarUSEquityV3, VolumeShares},
	{H1, PolicyScheduledCloseV1, CalendarCMEEquityIndexV1, VolumeContracts},
	{D1, PolicyCMESessionCloseV1, CalendarCMEEquityIndexV1, VolumeContracts},
}

// checkTradeMeta holds the file-level rules of canonical-trade-v1.
func (f File) checkTradeMeta() error {
	m := f.Meta.Trade
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrMalformedData, SchemaTrade, fmt.Sprintf(format, args...))
	}
	got := tradeCombination{f.Key.Interval, f.Meta.AvailabilityPolicy, m.Calendar, m.VolumeUnit}
	if !slices.Contains(tradeCombinations, got) {
		return bad("interval %q, availability policy %q, calendar %q and volume unit %q are not a valid combination",
			string(got.interval), got.policy, got.calendar, got.volumeUnit)
	}
	if m.Calendar == CalendarCMEEquityIndexV1 {
		if _, err := marketdata.ParseFuturesContract(f.Key.Symbol); err != nil {
			return bad("%v", err)
		}
	}
	if m.PriceBasis != PriceBasisTrade {
		return bad("price basis %q, want %s", m.PriceBasis, PriceBasisTrade)
	}
	if _, err := num.ParseCurrency(m.Currency); err != nil {
		return bad("currency %q: %v", m.Currency, err)
	}
	switch m.Adjustment {
	case AdjustmentTotalReturn, AdjustmentSplit, AdjustmentUnadjusted, AdjustmentUnknown:
	default:
		return bad("adjustment %q", string(m.Adjustment))
	}
	switch m.AdjustmentEvidence {
	case EvidenceObserved, EvidenceDocumented, EvidenceUnverified:
	default:
		return bad("adjustment evidence %q", string(m.AdjustmentEvidence))
	}
	if !validFingerprint(m.SnapshotFingerprint) {
		return bad("snapshot fingerprint %q is not sha256:<64 hex digits>", m.SnapshotFingerprint)
	}
	if _, err := time.Parse(time.DateOnly, m.SnapshotAsOf); err != nil {
		return bad("snapshot as-of %q is not a YYYY-MM-DD date", m.SnapshotAsOf)
	}
	if strings.Trim(m.Feed, lowerDigits) != "" {
		return bad("feed %q is not lower-case letters and digits", m.Feed)
	}
	if m.Calendar == CalendarCMEEquityIndexV1 && f.Key.Interval == D1 {
		if d := m.DerivedFrom; d.Interval != string(H1) || validVersion(d.Version) != nil {
			return bad("a CME daily series is derived from a version of the h1 series, not from interval %q version %q",
				d.Interval, d.Version)
		}
	} else if !m.DerivedFrom.IsZero() {
		return bad("only a CME daily series records what it is derived from")
	}
	if !m.Composition.IsZero() {
		return m.Composition.Check()
	}
	return nil
}

// checkTradeBar holds the rules of canonical-trade-v1 for one bar: the trade
// series alone, opening and available when its session does. Under the CME
// calendar an hourly bar opens at an expected hour of the contract and is
// available when it ends, and a daily bar opens at a session open and is
// available when the session's last expected hour ends.
func (f File) checkTradeBar(b marketdata.Bar) error {
	at := b.Time.UTC().Format(time.RFC3339)
	if !b.Bid.IsZero() || !b.Ask.IsZero() || !b.Mid.IsZero() {
		return fmt.Errorf("%w: bar %s has a bid, ask or mid series, which %s does not store", ErrMalformedData, at, SchemaTrade)
	}
	if f.Meta.Trade.Calendar == CalendarCMEEquityIndexV1 {
		if f.Key.Interval == D1 {
			return f.checkCMEDailyBar(b)
		}
		return f.checkCMEBar(b)
	}
	s, err := TradeSessionAt(f.Meta.Trade.Calendar, b.Time)
	if err != nil {
		return fmt.Errorf("%w: bar %s: %w", ErrMalformedData, at, err)
	}
	available, err := TradeAvailable(f.Meta.AvailabilityPolicy, s)
	if err != nil {
		return err
	}
	if !b.AvailableAt.Equal(available) {
		return fmt.Errorf("%w: bar %s is available at %s, but %s gives %s", ErrMalformedData, at,
			b.AvailableAt.UTC().Format(time.RFC3339), f.Meta.AvailabilityPolicy, available.Format(time.RFC3339))
	}
	return nil
}

// checkCMEDailyBar holds the calendar rules of a daily futures bar.
func (f File) checkCMEDailyBar(b marketdata.Bar) error {
	at := b.Time.UTC().Format(time.RFC3339)
	c, err := cmeContractOf(f.Key.Symbol)
	if err != nil {
		return err
	}
	s, err := cmeSessionAt(c, b.Time)
	if err != nil {
		return fmt.Errorf("%w: bar %s: %w", ErrMalformedData, at, err)
	}
	if !b.AvailableAt.Equal(s.Available) {
		return fmt.Errorf("%w: bar %s is available at %s, but %s gives %s", ErrMalformedData, at,
			b.AvailableAt.UTC().Format(time.RFC3339), f.Meta.AvailabilityPolicy, s.Available.UTC().Format(time.RFC3339))
	}
	return nil
}

// checkCMEBar holds the calendar rules of an hourly futures bar.
func (f File) checkCMEBar(b marketdata.Bar) error {
	at := b.Time.UTC().Format(time.RFC3339)
	c, err := cmeContractOf(f.Key.Symbol)
	if err != nil {
		return err
	}
	expected, err := CMEEquityIndexExpected(c, b.Time)
	if err != nil {
		return fmt.Errorf("%w: bar %s: %w", ErrMalformedData, at, err)
	}
	if !expected {
		return fmt.Errorf("%w: bar %s: no bar is expected then under %s", ErrMalformedData, at, CalendarCMEEquityIndexV1)
	}
	available, err := AvailableAt(H1, b.Time)
	if err != nil {
		return fmt.Errorf("%w: bar %s: %w", ErrMalformedData, at, err)
	}
	if !b.AvailableAt.Equal(available) {
		return fmt.Errorf("%w: bar %s is available at %s, but %s gives %s", ErrMalformedData, at,
			b.AvailableAt.UTC().Format(time.RFC3339), f.Meta.AvailabilityPolicy, available.UTC().Format(time.RFC3339))
	}
	return nil
}
