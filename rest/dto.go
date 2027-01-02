package rest

import (
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/service"
)

// The JSON the API speaks. Times are RFC 3339 UTC with a Z; prices are exact decimal
// strings with five decimals (never floating point); a price basis the bar does not
// have is left out.

type ohlcJSON struct {
	Open  string `json:"open"`
	High  string `json:"high"`
	Low   string `json:"low"`
	Close string `json:"close"`
}

type barJSON struct {
	// Time is when the bar opens. AvailableAt is the earliest instant a consumer may
	// use the completed bar: never act on a bar before it.
	Time        time.Time `json:"time"`
	AvailableAt time.Time `json:"available_at"`
	Volume      int64     `json:"volume"`
	Bid         *ohlcJSON `json:"bid,omitempty"`
	Ask         *ohlcJSON `json:"ask,omitempty"`
	Mid         *ohlcJSON `json:"mid,omitempty"`
	Trade       *ohlcJSON `json:"trade,omitempty"`
	// Contract and Adjusted are of a continuous futures series only (ADR-104):
	// the dated contract the bar is of, and its prices for indicators. Trade is
	// that contract's actual prices, which fills and profit use.
	Contract string    `json:"contract,omitempty"`
	Adjusted *ohlcJSON `json:"adjusted,omitempty"`
}

type monthJSON struct {
	// Instrument is the contract, in a continuous read only.
	Instrument string `json:"instrument,omitempty"`
	Year       int    `json:"year"`
	Month      int    `json:"month"`
	State      string `json:"state"`
	Good       int    `json:"good"`
	Bad        int    `json:"bad"`
	Reason     string `json:"reason,omitempty"`
}

type gapJSON struct {
	// Instrument is the contract, in a continuous read only.
	Instrument string `json:"instrument,omitempty"`
	// Kind is "closure" (a year-end holiday), "known_hole" (bars the provider does not
	// have, on a reviewed list) or "unexplained". Weekends are not reported.
	Kind string `json:"kind"`
	// Start is when the first missing bar would open; End is exclusive.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Bars  int       `json:"bars"`
}

type summaryJSON struct {
	Months           int `json:"months"`
	Loaded           int `json:"loaded"`
	Bad              int `json:"bad"`
	Missing          int `json:"missing"`
	Stale            int `json:"stale"`
	GapsUnexplained  int `json:"gaps_unexplained"`
	GapsKnownHole    int `json:"gaps_known_hole"`
	GapsKnownClosure int `json:"gaps_known_closure"`
	TailMissingBars  int `json:"tail_missing_bars,omitempty"`
	// ExcludedBars counts the bars the regular session left out.
	ExcludedBars int `json:"excluded_bars"`
}

type missingTailJSON struct {
	// LastBar is when the last observed bar opens; null when the range has none.
	LastBar *time.Time `json:"last_bar"`
	Bars    int        `json:"bars"`
}

type coverageJSON struct {
	// From is where the window this coverage describes starts: the response's from
	// on the first page, later on a continuation page, whose coverage describes
	// only what remains. A saved page is a whole export only if it has no
	// next_cursor and its coverage from equals the response from. Absent from a
	// response written before this field existed.
	From *time.Time `json:"from,omitempty"`
	// Complete is false when a month is bad, missing or stale or bars are missing
	// that nothing explains, inside the series or after its last bar, over the range from this page on.
	Complete bool        `json:"complete"`
	Summary  summaryJSON `json:"summary"`
	// Qualification is the coverage state of the same window; complete is kept as
	// it was (docs/rest-api.md, Coverage state).
	Qualification marketdata.Qualification `json:"qualification,omitzero"`
	// Months are the months overlapping this page that are not fully loaded, and Gaps
	// are the runs of missing bars that start in this page: the rows that are missing.
	Months []monthJSON `json:"months"`
	Gaps   []gapJSON   `json:"gaps"`
	// Inputs identify the canonical months of quote data read from this page's
	// start to the end of the range; absent for trade data (data).
	Inputs []service.PartitionInput `json:"inputs,omitempty"`
	// MissingTail is on the last page only, when expected bars are missing after
	// the last observed one.
	MissingTail *missingTailJSON `json:"missing_tail,omitempty"`
}

type barsJSON struct {
	Source     string     `json:"source"`
	Instrument string     `json:"instrument"`
	Interval   string     `json:"interval"`
	From       time.Time  `json:"from"`
	To         time.Time  `json:"to"`
	AsOf       *time.Time `json:"as_of,omitempty"`
	// Session is the selection the bars are of: "regular" or "as_recorded".
	Session string    `json:"session"`
	Bars    []barJSON `json:"bars"`
	// NextCursor is present when more bars follow: pass it back as cursor, with the
	// same other parameters, for the next page.
	NextCursor string       `json:"next_cursor,omitempty"`
	Coverage   coverageJSON `json:"coverage"`
	Data       *dataJSON    `json:"data,omitempty"`
	// Continuity is the choices, contracts and rolls of a continuous futures
	// series (ADR-104); absent for any other.
	Continuity *marketdata.Continuity `json:"continuity,omitempty"`
}

// dataJSON describes a trade-price series. It is absent for quote data.
type dataJSON struct {
	// PriceBasis is "trade": the bars have no bid, ask or mid.
	PriceBasis         string `json:"price_basis"`
	Currency           string `json:"currency"`
	VolumeUnit         string `json:"volume_unit"`
	Adjustment         string `json:"adjustment"`
	AdjustmentEvidence string `json:"adjustment_evidence"`
	AvailabilityPolicy string `json:"availability_policy"`
	Calendar           string `json:"calendar"`
	// SnapshotFingerprint and SnapshotAsOf identify the one input of the series:
	// pages with different fingerprints must not be joined.
	SnapshotFingerprint string `json:"snapshot_fingerprint"`
	SnapshotAsOf        string `json:"snapshot_as_of"`
	// Feed is the provider's data feed ("sip" for alpaca); absent for a source
	// with one feed.
	Feed string `json:"feed,omitempty"`
	// Version is the published version of the series that was read (ADR-098);
	// absent for a series read where it was before versions.
	Version string `json:"version,omitempty"`
	// Composition is the composed series' identity (ADR-100); absent for a
	// series from one provider.
	Composition service.Composition `json:"composition,omitzero"`
	// DerivedFrom is the published series a derived series was computed from
	// (ADR-103); absent for any other.
	DerivedFrom service.Derivation `json:"derived_from,omitzero"`
}

func dataOf(d *service.DataInfo) *dataJSON {
	if d == nil {
		return nil
	}
	return &dataJSON{PriceBasis: d.PriceBasis, Currency: d.Currency, VolumeUnit: d.VolumeUnit, Adjustment: d.Adjustment,
		AdjustmentEvidence: d.AdjustmentEvidence, AvailabilityPolicy: d.AvailabilityPolicy, Calendar: d.Calendar,
		SnapshotFingerprint: d.SnapshotFingerprint, SnapshotAsOf: d.SnapshotAsOf, Feed: d.Feed, Version: d.Version,
		Composition: d.Composition, DerivedFrom: d.DerivedFrom}
}

type errorJSON struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorBody struct {
	Error errorJSON `json:"error"`
	// Coverage describes what was and was not found, for an incomplete or an empty
	// range. For a mixed series only its qualification says anything: invalid.
	Coverage *coverageJSON `json:"coverage,omitempty"`
}

// price is what num.Price offers the encoding: exact fixed-decimal text.
type price interface {
	FormatFixed(decimals int) (string, error)
	String() string
}

func priceText(p price) string {
	if s, err := p.FormatFixed(priceDecimals); err == nil {
		return s
	}
	return p.String() // a price that does not fit five decimals keeps its own exact text
}

func ohlcOf(o marketdata.OHLC) *ohlcJSON {
	if o.IsZero() {
		return nil
	}
	return &ohlcJSON{Open: priceText(o.Open), High: priceText(o.High), Low: priceText(o.Low), Close: priceText(o.Close)}
}

// priceDecimals is the fixed decimals of every price the archive stores.
const priceDecimals = 5

func barOf(b marketdata.Bar) barJSON {
	return barJSON{Time: b.Time.UTC(), AvailableAt: b.AvailableAt.UTC(), Volume: b.Volume,
		Bid: ohlcOf(b.Bid), Ask: ohlcOf(b.Ask), Mid: ohlcOf(b.Mid), Trade: ohlcOf(b.Trade)}
}

func coverageOf(c service.BarsCoverage) coverageJSON {
	out := coverageJSON{Complete: c.Complete, Qualification: c.Qualification, Months: []monthJSON{}, Gaps: []gapJSON{}, Inputs: c.Inputs,
		Summary: summaryJSON{Months: c.Summary.Months, Loaded: c.Summary.Loaded, Bad: c.Summary.Bad, Missing: c.Summary.Missing,
			Stale: c.Summary.Stale, GapsUnexplained: c.Summary.GapsUnexplained, GapsKnownHole: c.Summary.GapsKnownHole,
			GapsKnownClosure: c.Summary.GapsKnownClosure, TailMissingBars: c.Summary.TailMissingBars,
			ExcludedBars: c.Summary.ExcludedBars}}
	if !c.From.IsZero() {
		from := c.From.UTC()
		out.From = &from
	}
	if t := c.MissingTail; t != nil {
		out.MissingTail = &missingTailJSON{LastBar: t.LastBar, Bars: t.Bars}
	}
	for _, m := range c.Months {
		out.Months = append(out.Months, monthJSON{Instrument: m.Instrument, Year: m.Year, Month: int(m.Month), State: string(m.State), Good: m.Good, Bad: m.Bad, Reason: m.Reason})
	}
	for _, g := range c.Gaps {
		out.Gaps = append(out.Gaps, gapJSON{Instrument: g.Instrument, Kind: string(g.Kind), Start: g.Start.UTC(), End: g.End.UTC(), Bars: g.Bars})
	}
	return out
}
