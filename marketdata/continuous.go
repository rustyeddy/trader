package marketdata

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rustyeddy/trader/num"
)

// This file describes a continuous futures series (ADR-104): the contracts of one
// root joined when read. Its bars are whole bars of dated contracts with actual
// prices, and each names its contract in Bar.Instrument. Nothing adjusted is
// stored; Continuity says how the prices for indicators are derived from them.

// ErrAdjustment reports a price that cannot be adjusted: a bar of a contract the
// continuity does not hold, or a result that is not a price.
var ErrAdjustment = errors.New("marketdata: cannot adjust the price")

// SwitchRule names when a continuous series changes contract. It is chosen per
// request, apart from the PriceAdjustment.
type SwitchRule string

// SwitchExpiryWeekMondayV1, the default, makes the next quarterly contract
// active from the session of the Monday of the expiring contract's expiry week,
// or the first trade date after it.
const SwitchExpiryWeekMondayV1 SwitchRule = "expiry-week-monday-v1"

// PriceAdjustment names the prices a continuous series gives for indicators. It
// changes no bar, fill or profit.
type PriceAdjustment string

// The price adjustments.
const (
	// AdjustForwardAdditiveV1, the default, subtracts from a contract's prices
	// the sum of the offsets of the rolls from the first contract to it.
	AdjustForwardAdditiveV1 PriceAdjustment = "forward-additive-v1"
	// AdjustNone gives the actual prices, with a step at each switch.
	AdjustNone PriceAdjustment = "none"
)

// PriceDifference is the signed difference of two prices. A num.Price is never
// negative, so the sign is kept beside the size. The zero value is no difference.
type PriceDifference struct {
	size     num.Price
	negative bool
}

// DifferenceOf is to minus from.
func DifferenceOf(from, to num.Price) (PriceDifference, error) {
	d := PriceDifference{negative: to.Cmp(from) < 0}
	if d.negative {
		from, to = to, from
	}
	var err error
	d.size, err = to.Sub(from)
	return d, err
}

// Add is d plus e.
func (d PriceDifference) Add(e PriceDifference) (PriceDifference, error) {
	if d.negative == e.negative {
		size, err := d.size.Add(e.size)
		return PriceDifference{size: size, negative: d.negative && !size.IsZero()}, err
	}
	if d.size.Cmp(e.size) < 0 {
		d, e = e, d
	}
	size, err := d.size.Sub(e.size)
	return PriceDifference{size: size, negative: d.negative && !size.IsZero()}, err
}

// SubtractFrom is p minus d. A result that is not positive is ErrAdjustment.
func (d PriceDifference) SubtractFrom(p num.Price) (num.Price, error) {
	var out num.Price
	var err error
	switch {
	case d.negative:
		out, err = p.Add(d.size)
	case p.Cmp(d.size) > 0:
		out, err = p.Sub(d.size)
	default:
		return num.Price{}, fmt.Errorf("%w: %s minus %s is not a positive price", ErrAdjustment, p, d)
	}
	if err != nil {
		return num.Price{}, fmt.Errorf("%w: %w", ErrAdjustment, err)
	}
	return out, nil
}

// String is the decimal text, with a leading minus when negative.
func (d PriceDifference) String() string {
	if d.negative {
		return "-" + d.size.String()
	}
	return d.size.String()
}

// MarshalText writes the text of String.
func (d PriceDifference) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText reads the text of String.
func (d *PriceDifference) UnmarshalText(text []byte) error {
	s, negative := strings.CutPrefix(string(text), "-")
	size, err := num.ParsePrice(s)
	if err != nil {
		return err
	}
	*d = PriceDifference{size: size, negative: negative && !size.IsZero()}
	return nil
}

// RollOffset is the price difference of one roll and what it was taken from.
type RollOffset struct {
	// MeasuredAt opens the hourly bar both closes come from: the latest both
	// contracts have in the trade date before the switch.
	MeasuredAt time.Time `json:"measured_at"`
	FromClose  num.Price `json:"from_close"`
	ToClose    num.Price `json:"to_close"`
	// Difference is ToClose minus FromClose.
	Difference PriceDifference `json:"difference"`
	// AvailableAt is when the last expected hour of that trade date is
	// available, whether or not it was present: never act on the offset before.
	AvailableAt time.Time `json:"available_at"`
}

// Roll is one change of contract.
type Roll struct {
	// TradeDate is the first trade date of the new contract, YYYY-MM-DD.
	TradeDate string `json:"trade_date"`
	// SwitchAt is when that trade date's session opens.
	SwitchAt time.Time `json:"switch_at"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	// Offset is nil when the prices are not adjusted, when it was not yet
	// available at the read's as_of, and when no bar of the read needs it and it
	// cannot be taken.
	Offset *RollOffset `json:"offset,omitempty"`
}

// ContinuousContract is one dated contract a continuous read used.
type ContinuousContract struct {
	Symbol string `json:"symbol"`
	// Version and SnapshotFingerprint identify the published series of the read's
	// interval; empty for a contract used only for an offset.
	Version             string `json:"version,omitempty"`
	SnapshotFingerprint string `json:"snapshot_fingerprint,omitempty"`
	// HourlyVersion identifies the published hourly series an offset was taken
	// from; empty when none was.
	HourlyVersion string `json:"hourly_version,omitempty"`
	// Cumulative is what forward adjustment subtracts from this contract's
	// prices; zero for the first contract and with AdjustNone.
	Cumulative PriceDifference `json:"cumulative_offset"`
}

// Continuity is the provenance of a continuous read: the choices used, also when
// the caller left them to the default, the contracts and the rolls.
type Continuity struct {
	Root       string          `json:"root"`
	Switch     SwitchRule      `json:"switch"`
	Adjustment PriceAdjustment `json:"adjustment"`
	// FirstContract has a cumulative offset of zero; empty with AdjustNone. It is
	// fixed by the rules, not by what is held: the March 2024 contract, the first
	// whose rolls were checked against data (ADR-104).
	FirstContract string               `json:"first_contract,omitempty"`
	Contracts     []ContinuousContract `json:"contracts"`
	Rolls         []Roll               `json:"rolls"`
	// Fingerprint identifies the choices, inputs and rolls above.
	Fingerprint string `json:"fingerprint"`
}

// Adjust returns the trade prices of b as the adjustment gives them to
// indicators. b keeps its actual prices, which are what fills and profit use.
func (c Continuity) Adjust(b Bar) (OHLC, error) {
	for _, k := range c.Contracts {
		if k.Symbol != b.Instrument {
			continue
		}
		var out OHLC
		for _, p := range []struct {
			dst *num.Price
			src num.Price
		}{{&out.Open, b.Trade.Open}, {&out.High, b.Trade.High}, {&out.Low, b.Trade.Low}, {&out.Close, b.Trade.Close}} {
			v, err := k.Cumulative.SubtractFrom(p.src)
			if err != nil {
				return OHLC{}, err
			}
			*p.dst = v
		}
		return out, nil
	}
	return OHLC{}, fmt.Errorf("%w: %q is not a contract of this read", ErrAdjustment, b.Instrument)
}
