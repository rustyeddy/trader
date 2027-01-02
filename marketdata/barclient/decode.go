// Package barclient is a public transport client for Trader's market-data REST
// API (docs/rest-api.md, GET /v1/marketdata/bars).
//
// It imports only the public models (marketdata, num) and the standard library: it
// does not read Trader's files, call a provider or depend on the server, the store
// or the service. Prices are decoded from exact decimal strings into num.Price and
// every result passes marketdata.Series.Validate, so a caller never sees a partial
// price series, a duplicate, a bar out of range, or a bar not yet available at the
// requested as_of.
//
// Provenance is kept, not invented: the raw coverage and data blocks of every page
// are returned as the server sent them (Result.Pages), along with the server's
// data.version and data.snapshot_fingerprint when it reports them. Nothing is
// hashed here, and a source that reports no version is not claimed to be pinned.
//
// Client.Bars reads a live range and follows every page. Decode reads one saved
// response and accepts it only if it is shown to be the whole requested range: no
// next_cursor, and a coverage.from equal to the response's from, because a page's
// coverage starts where the page does and the final page of a longer read looks
// otherwise identical (ErrNotWholeRange). DecodeUnverified is the explicit opt-in
// for an older export the caller independently knows is whole. Covering the whole
// range is not the same as complete data: check Result.Complete, or make the
// request strict.
package barclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// The API's names of the session selections.
const (
	sessionRegular    = "regular"
	sessionAsRecorded = "as_recorded"
)

// sourceDatabento is the source continuous futures series are read from.
const sourceDatabento = "databento"

// Errors, classifiable with errors.Is.
var (
	// ErrNextCursor reports a saved page that is not the last: Decode cannot follow
	// the cursor offline.
	ErrNextCursor = errors.New("barclient: page has a next_cursor")
	// ErrNotWholeRange reports a saved envelope that Decode cannot show covers the
	// whole requested range: a continuation page (its coverage starts after the
	// range does), or an export whose coverage does not say where it starts. Use
	// Client.Bars, which follows every page, or DecodeUnverified for an export you
	// know is whole.
	ErrNotWholeRange = errors.New("barclient: saved response is not shown to cover the whole range")
	// ErrVersionChanged reports pages whose data.version or data.snapshot_fingerprint
	// differ, or one of which reports it and another does not: the series was
	// rebuilt between requests and the pages must not be joined.
	ErrVersionChanged = errors.New("barclient: series version or snapshot changed between pages")
	// ErrMismatch reports a response that does not describe what was asked for, or
	// whose pages disagree: another series, range or as_of, or a bar outside the
	// range or not yet available at as_of.
	ErrMismatch = errors.New("barclient: response does not match the request")
	// ErrIncomplete reports, for a strict request, a page whose coverage is missing
	// or not complete.
	ErrIncomplete = errors.New("barclient: coverage is incomplete")
	// ErrNoData reports a 404 with code no_data: the server holds no data for any
	// month of the range. It is neither ErrIncomplete (a strict refusal, 422) nor a
	// generic 404 such as an unknown endpoint.
	ErrNoData = errors.New("barclient: no data for the range")
)

// CoverageError is a range refused because of its data: a strict request that is
// incomplete (ErrIncomplete), no data held (ErrNoData), or months that are not one
// series. Use errors.As to read why the data does not qualify, and errors.Is for
// the sentinels, which it wraps.
type CoverageError struct {
	// Qualification is the coverage state the server reported with the refusal; its
	// State is unknown when it reported none.
	Qualification marketdata.Qualification
	err           error
}

func (e *CoverageError) Error() string { return e.err.Error() }

// Unwrap returns the refusal, which wraps ErrIncomplete or ErrNoData when it is one.
func (e *CoverageError) Unwrap() error { return e.err }

// Page is the provenance of one response page, in the order served.
type Page struct {
	// Coverage and Data are the page's raw JSON blocks (nil when absent).
	Coverage json.RawMessage
	Data     json.RawMessage
	// Complete is the page's coverage.complete; false when coverage is absent.
	Complete bool
	// Qualification is the page's coverage.qualification; its State is unknown when
	// the server does not report one.
	Qualification marketdata.Qualification
	// CoverageFrom is the coverage's from: where the window the page's coverage
	// describes starts. Zero when the coverage does not say (a response from before
	// the field existed).
	CoverageFrom time.Time
	// Version and Fingerprint are data.version and data.snapshot_fingerprint,
	// empty when not reported. ArchiveFingerprint is the envelope's top-level
	// "fingerprint", a different thing, empty when absent.
	Version, Fingerprint string
	ArchiveFingerprint   string
}

// Result is a validated series with the provenance the server reported.
type Result struct {
	marketdata.Series
	// From (inclusive) and To (exclusive) are the range the server answered.
	From, To time.Time
	// AsOf is the as_of the server reported; zero if none.
	AsOf time.Time
	// Session is the selection the server reported, "regular" or "as_recorded";
	// empty from a server that predates it, whose bars are as recorded.
	Session string
	// ExcludedBars is the first page's coverage.summary.excluded_bars: the bars the
	// regular session left out of the whole range.
	ExcludedBars int
	// RetrievedAt is the envelope's retrieved_at (an archived envelope); zero if none.
	RetrievedAt time.Time
	// Version and Fingerprint are data.version and data.snapshot_fingerprint, equal
	// on every page. Empty means the server did not report one.
	Version, Fingerprint string
	// ArchiveFingerprint is the envelope's top-level "fingerprint" (an archived
	// envelope's own). It is not assumed to equal the snapshot fingerprint: it is
	// kept separate and never substituted for it.
	ArchiveFingerprint string
	// Complete is true only when every page reported complete coverage.
	Complete bool
	// Qualification is the coverage state of the range, combined from the pages.
	// State is the one that takes precedence among theirs: the first page's, which
	// describes the whole range, unless a later page's supersedes it. Each count is
	// the largest any page reports, not their sum, so the counts may come from
	// other pages than the state does. A page that reports no qualification counts
	// as unknown with zero counts, whatever Complete says. ValidatedAt is the oldest
	// any page reports, and zero when any page reports none, as from a server that
	// predates it.
	Qualification marketdata.Qualification
	// Pages holds each page's raw coverage and data, in order. Coverage describes
	// the range once per page, so use Pages, not Coverage, for a multi-page read.
	Pages []Page
	// Coverage and Data are the raw blocks of the only page; they are nil for a
	// result of several pages, which are in Pages.
	Coverage, Data json.RawMessage

	// Continuity, Contracts and Adjusted are set for a continuous futures series
	// only (ADR-104). Continuity names the choices used, the contracts and the
	// rolls. Bars hold each contract's actual prices and, being one series, the
	// root as their instrument; Contracts[i] is the dated contract of Bars[i],
	// and Adjusted[i] its prices for indicators. Use Adjusted for indicators and
	// the actual prices of one contract for fills and profit: across a switch the
	// actual prices step by the difference of two contracts.
	Continuity *marketdata.Continuity
	Contracts  []string
	Adjusted   []marketdata.OHLC
	continuity json.RawMessage
}

// wireBar exists only to map available_at, to take the instrument from the
// envelope, and to keep whether each basis was present on the wire (a nil pointer
// is absent). Prices decode through num.Price's own JSON.
type wireBar struct {
	Time        time.Time        `json:"time"`
	AvailableAt time.Time        `json:"available_at"`
	Volume      int64            `json:"volume"`
	Bid         *marketdata.OHLC `json:"bid"`
	Ask         *marketdata.OHLC `json:"ask"`
	Mid         *marketdata.OHLC `json:"mid"`
	Trade       *marketdata.OHLC `json:"trade"`
	Contract    string           `json:"contract"`
	Adjusted    *marketdata.OHLC `json:"adjusted"`
}

type wireEnvelope struct {
	Source      string          `json:"source"`
	Instrument  string          `json:"instrument"`
	Interval    string          `json:"interval"`
	From        time.Time       `json:"from"`
	To          time.Time       `json:"to"`
	AsOf        time.Time       `json:"as_of"`
	Session     string          `json:"session"`
	RetrievedAt time.Time       `json:"retrieved_at"`
	Fingerprint string          `json:"fingerprint"`
	Bars        []wireBar       `json:"bars"`
	NextCursor  string          `json:"next_cursor"`
	Coverage    json.RawMessage `json:"coverage"`
	Data        json.RawMessage `json:"data"`
	Continuity  json.RawMessage `json:"continuity"`
}

// Decode reads one saved response envelope and accepts it only if it is shown to
// be the whole range: it has no next_cursor, and its coverage.from, where the
// window its coverage describes starts, equals the envelope's from. The server
// reports a page's coverage from where that page starts, so the final page of a
// longer read, saved on its own, has a later coverage.from and is refused, as is
// an export written before the field existed (it cannot be told apart). Both are
// ErrNotWholeRange; a page with a next_cursor is ErrNextCursor. Nothing is
// inferred from bar counts or calendars. Unknown top-level fields, such as an
// archived envelope's own metadata, are ignored; retrieved_at and a fingerprint
// are exposed when supplied.
//
// Use Client.Bars for a live read: it follows every page and checks each one. For
// an older export the caller independently knows covers the full range, use
// DecodeUnverified.
//
// Two fingerprints are kept apart. Result.Fingerprint is the server's
// data.snapshot_fingerprint, which identifies the series snapshot served.
// Result.ArchiveFingerprint is the archived envelope's own top-level "fingerprint",
// written by whatever stored it. Neither is derived from or checked against the
// other, and neither is computed here.
func Decode(src []byte) (Result, error) {
	res, err := DecodeUnverified(src)
	if err != nil {
		return Result{}, err
	}
	page := res.Pages[0]
	switch {
	case page.CoverageFrom.IsZero():
		return Result{}, fmt.Errorf("%w: its coverage does not say where it starts (an export from before coverage.from); DecodeUnverified accepts it if you know it is whole", ErrNotWholeRange)
	case page.CoverageFrom.After(res.From):
		return Result{}, fmt.Errorf("%w: its coverage starts at %s, after the range start %s, so it continues an earlier page",
			ErrNotWholeRange, page.CoverageFrom.UTC().Format(time.RFC3339Nano), res.From.UTC().Format(time.RFC3339Nano))
	case !page.CoverageFrom.Equal(res.From):
		return Result{}, fmt.Errorf("%w: its coverage starts at %s, before the range start %s, which is not a window this response was served for",
			ErrNotWholeRange, page.CoverageFrom.UTC().Format(time.RFC3339Nano), res.From.UTC().Format(time.RFC3339Nano))
	}
	return res, nil
}

// DecodeUnverified is Decode without the whole-range check: it accepts an
// envelope that the caller independently knows covers the full range, because it
// cannot tell. An envelope without a next_cursor is accepted even if it is only
// the final page of a longer read, so earlier pages are not detected as missing.
// A page with a next_cursor is still ErrNextCursor.
func DecodeUnverified(src []byte) (Result, error) {
	res, cursor, err := decodePage(src)
	if err != nil {
		return Result{}, err
	}
	if cursor != "" {
		return Result{}, ErrNextCursor
	}
	return res, nil
}

// decodePage validates one page and returns it with its next cursor.
func decodePage(src []byte) (Result, string, error) {
	var env wireEnvelope
	if err := json.Unmarshal(src, &env); err != nil {
		return Result{}, "", fmt.Errorf("barclient: decode: %w", err)
	}
	// bars must be present (an empty array is a range with no bars; a missing or
	// null one is not a response), and the range must be given and valid even then.
	if env.Bars == nil {
		return Result{}, "", fmt.Errorf("%w: bars is missing or null", ErrMismatch)
	}
	if env.From.IsZero() || env.To.IsZero() || !env.To.After(env.From) {
		return Result{}, "", fmt.Errorf("%w: from and to are missing or not a range", ErrMismatch)
	}
	s := marketdata.Series{Source: env.Source, Instrument: env.Instrument, Interval: env.Interval}
	for i, wb := range env.Bars {
		b, err := wb.bar(env.Instrument)
		if err != nil {
			return Result{}, "", fmt.Errorf("%w: bar %d: %w", marketdata.ErrInvalidBar, i, err)
		}
		// The one place a bar is checked against the envelope's range and as_of.
		if b.Time.Before(env.From) || !b.Time.Before(env.To) {
			return Result{}, "", fmt.Errorf("%w: bar %s is outside the range", ErrMismatch, b.Time.UTC().Format(time.RFC3339))
		}
		if !env.AsOf.IsZero() && b.AvailableAt.After(env.AsOf) {
			return Result{}, "", fmt.Errorf("%w: bar %s is not available at as_of", ErrMismatch, b.Time.UTC().Format(time.RFC3339))
		}
		s.Bars = append(s.Bars, b)
	}
	continuity, contracts, adjusted, err := decodeContinuity(env, s.Bars)
	if err != nil {
		return Result{}, "", err
	}
	// Series.Validate, which validates each bar with Bar.Validate, is the only
	// validator of the rows; there is no second one here.
	if err := s.Validate(); err != nil {
		return Result{}, "", err
	}

	var data struct {
		Version     string `json:"version"`
		Fingerprint string `json:"snapshot_fingerprint"`
	}
	if len(env.Data) > 0 && !bytes.Equal(env.Data, []byte("null")) {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return Result{}, "", fmt.Errorf("barclient: decode data: %w", err)
		}
	}
	// The two fingerprints describe different things (the series snapshot, and the
	// archived envelope) and are kept apart: neither stands in for the other.
	p := Page{Coverage: clone(env.Coverage), Data: clone(env.Data), Version: data.Version,
		Fingerprint: data.Fingerprint, ArchiveFingerprint: env.Fingerprint}
	var cov struct {
		Qualification *marketdata.Qualification `json:"qualification"`

		Complete bool       `json:"complete"`
		From     *time.Time `json:"from"`
		Summary  struct {
			ExcludedBars int `json:"excluded_bars"`
		} `json:"summary"`
	}
	if len(p.Coverage) > 0 {
		if err := json.Unmarshal(p.Coverage, &cov); err != nil {
			return Result{}, "", fmt.Errorf("barclient: decode coverage: %w", err)
		}
	}
	// The selection and its count must agree. A server from before the selection
	// says neither, and then nothing was excluded.
	switch excluded := cov.Summary.ExcludedBars; {
	case env.Session != "" && env.Session != sessionRegular && env.Session != sessionAsRecorded:
		return Result{}, "", fmt.Errorf("%w: unknown session", ErrMismatch)
	case excluded < 0:
		return Result{}, "", fmt.Errorf("%w: excluded_bars %d is negative", ErrMismatch, excluded)
	case excluded > 0 && env.Session != sessionRegular:
		return Result{}, "", fmt.Errorf("%w: excluded_bars %d without the regular session", ErrMismatch, excluded)
	}
	p.Complete = cov.Complete
	// A server from before the state reports none; complete cannot stand in for it.
	p.Qualification = marketdata.Qualification{State: marketdata.CoverageUnknown}
	if cov.Qualification != nil {
		if !cov.Qualification.State.Valid() {
			return Result{}, "", fmt.Errorf("%w: unknown coverage state", ErrMismatch)
		}
		p.Qualification = *cov.Qualification
	}
	if cov.From != nil {
		p.CoverageFrom = *cov.From
	}

	return Result{
		Series: s, From: env.From, To: env.To, AsOf: env.AsOf, Session: env.Session, ExcludedBars: cov.Summary.ExcludedBars, RetrievedAt: env.RetrievedAt,
		Version: p.Version, Fingerprint: p.Fingerprint, ArchiveFingerprint: p.ArchiveFingerprint, Complete: p.Complete, Qualification: p.Qualification,
		Pages: []Page{p}, Coverage: p.Coverage, Data: p.Data,
		Continuity: continuity, Contracts: contracts, Adjusted: adjusted, continuity: clone(env.Continuity),
	}, env.NextCursor, nil
}

// decodeContinuity reads the continuity of a continuous series and each bar's
// contract and adjusted prices, which must be what the continuity makes of the
// bar's actual ones. Without a continuity no bar may carry either.
func decodeContinuity(env wireEnvelope, bars []marketdata.Bar) (*marketdata.Continuity, []string, []marketdata.OHLC, error) {
	if len(env.Continuity) == 0 || bytes.Equal(env.Continuity, []byte("null")) {
		// A root's bars are of several contracts: without this they cannot be told
		// apart, also when there is no bar to show it.
		if _, root := marketdata.FuturesRootOf(env.Instrument); root && env.Source == sourceDatabento {
			return nil, nil, nil, fmt.Errorf("%w: a continuous series without a continuity", ErrMismatch)
		}
		for _, wb := range env.Bars {
			if wb.Contract != "" || wb.Adjusted != nil {
				return nil, nil, nil, fmt.Errorf("%w: a contract or adjusted prices without a continuity", ErrMismatch)
			}
		}
		return nil, nil, nil, nil
	}
	var c marketdata.Continuity
	if err := json.Unmarshal(env.Continuity, &c); err != nil {
		return nil, nil, nil, fmt.Errorf("barclient: decode continuity: %w", err)
	}
	if c.Root != env.Instrument || c.Switch == "" || c.Adjustment == "" || c.Fingerprint == "" {
		return nil, nil, nil, fmt.Errorf("%w: the continuity does not say what was read", ErrMismatch)
	}
	if err := checkRolls(c, env.AsOf, env.Bars, bars); err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	contracts, adjusted := make([]string, len(bars)), make([]marketdata.OHLC, len(bars))
	for i, wb := range env.Bars {
		b := bars[i]
		b.Instrument = wb.Contract
		want, err := c.Adjust(b)
		if err != nil || wb.Adjusted == nil || *wb.Adjusted != want {
			return nil, nil, nil, fmt.Errorf("%w: bar %s: the contract or adjusted prices do not fit the continuity",
				ErrMismatch, b.Time.UTC().Format(time.RFC3339))
		}
		contracts[i], adjusted[i] = wb.Contract, want
	}
	return &c, contracts, adjusted, nil
}

// checkRolls reports whether a continuity agrees with itself and with the bars:
// the rolls form one chain, an offset is the difference of its closes and was
// available before its switch and by asOf (when there is one), every bar is of
// the contract its time has on the chain, and that contract's cumulative offset
// is the sum of the offsets up to it.
func checkRolls(c marketdata.Continuity, asOf time.Time, wire []wireBar, bars []marketdata.Bar) error {
	forward := c.Adjustment == marketdata.AdjustForwardAdditiveV1
	if !forward && c.Adjustment != marketdata.AdjustNone {
		return fmt.Errorf("unknown price adjustment %q", c.Adjustment)
	}
	listed := map[string]marketdata.PriceDifference{}
	for _, k := range c.Contracts {
		if _, twice := listed[k.Symbol]; twice {
			return fmt.Errorf("%s is listed twice", k.Symbol)
		}
		if !forward && k.Cumulative != (marketdata.PriceDifference{}) {
			return fmt.Errorf("%s has an offset and the prices are not adjusted", k.Symbol)
		}
		listed[k.Symbol] = k.Cumulative
	}

	// The chain's first contract: fixed when adjusting, else the first roll's, else
	// the one contract the bars are of.
	first := c.FirstContract
	switch {
	case forward && first == "":
		return errors.New("no first contract")
	case forward && len(c.Rolls) > 0 && c.Rolls[0].From != first:
		return fmt.Errorf("the rolls start at %s, not at %s", c.Rolls[0].From, first)
	case !forward && len(c.Rolls) > 0:
		first = c.Rolls[0].From
	case !forward && len(wire) > 0:
		first = wire[0].Contract
	}
	// since and until bound when each contract is active; zero is unbounded.
	since, until := map[string]time.Time{first: {}}, map[string]time.Time{}
	sum := map[string]marketdata.PriceDifference{first: {}} // of the contracts whose offsets are all given
	var previous marketdata.Roll
	for i, r := range c.Rolls {
		_, again := since[r.To]
		if r.To == "" || again || r.SwitchAt.IsZero() || i > 0 && (r.From != previous.To || !r.SwitchAt.After(previous.SwitchAt)) {
			return fmt.Errorf("the roll to %q does not continue the chain", r.To)
		}
		previous = r
		since[r.To], until[r.From] = r.SwitchAt, r.SwitchAt
		o := r.Offset
		if o == nil {
			continue
		}
		if !forward {
			return fmt.Errorf("the roll to %s has an offset and the prices are not adjusted", r.To)
		}
		difference, err := marketdata.DifferenceOf(o.FromClose, o.ToClose)
		switch {
		case err != nil:
			return err
		case o.FromClose.IsZero() || o.ToClose.IsZero() || difference != o.Difference:
			return fmt.Errorf("the offset to %s is not the difference of its closes", r.To)
		case o.MeasuredAt.IsZero() || o.AvailableAt.Before(o.MeasuredAt.Add(time.Hour)) || o.AvailableAt.After(r.SwitchAt):
			return fmt.Errorf("the offset to %s is not available between its measurement and the switch", r.To)
		case !asOf.IsZero() && o.AvailableAt.After(asOf):
			return fmt.Errorf("the offset to %s was not available at as_of", r.To)
		}
		if before, known := sum[r.From]; known {
			if sum[r.To], err = before.Add(difference); err != nil {
				return err
			}
		}
	}

	for i, wb := range wire {
		at := bars[i].Time
		from, onChain := since[wb.Contract]
		end, ends := until[wb.Contract]
		if !onChain || at.Before(from) || ends && !at.Before(end) {
			return fmt.Errorf("bar %s is not of the contract the rolls make active, %q", at.UTC().Format(time.RFC3339), wb.Contract)
		}
		if !forward {
			continue
		}
		want, known := sum[wb.Contract]
		if got, ok := listed[wb.Contract]; !known || !ok || got != want {
			return fmt.Errorf("the cumulative offset of %s is not what the rolls give", wb.Contract)
		}
	}
	return nil
}

func clone(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), b...)
}

// UnmarshalJSON decodes the row once. A row that cannot be decoded (a price that
// is not an exact decimal string, a bad time) is an invalid bar.
func (w *wireBar) UnmarshalJSON(src []byte) error {
	type plain wireBar // no methods: avoids recursing into this one
	if err := json.Unmarshal(src, (*plain)(w)); err != nil {
		return fmt.Errorf("%w: %w", marketdata.ErrInvalidBar, err)
	}
	return nil
}

// bar builds the model bar. The only check made here is on presence: Bar.Validate
// reads an all-zero OHLC as an absent basis, so one the server did provide, beside
// another valid basis, would pass unnoticed; it is refused. Everything else is
// checked once, by Series.Validate.
func (w wireBar) bar(instrument string) (marketdata.Bar, error) {
	b := marketdata.Bar{Instrument: instrument, Time: w.Time, AvailableAt: w.AvailableAt, Volume: w.Volume}
	for _, f := range []struct {
		name string
		in   *marketdata.OHLC
		out  *marketdata.OHLC
	}{{"bid", w.Bid, &b.Bid}, {"ask", w.Ask, &b.Ask}, {"mid", w.Mid, &b.Mid}, {"trade", w.Trade, &b.Trade}} {
		if f.in == nil {
			continue
		}
		if f.in.IsZero() {
			return marketdata.Bar{}, fmt.Errorf("%s is provided with no prices", f.name)
		}
		*f.out = *f.in
	}
	return b, nil
}
