package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

// SourceComposite is the source of the series composed from two published series
// of one instrument (ADR-100): the earlier sessions from one source, rebased,
// and the later ones from another.
const SourceComposite = "composite"

// RebaseCloseRatioV1 is the rebase rule of a composition (ADR-100): the factor is
// From's close divided by Before's close on the cutover session, rounded half to
// even to 8 decimals, and each open, high, low and close Before supplies is
// multiplied by it, rounded half to even to 8 decimals. Volume is not changed.
const RebaseCloseRatioV1 = "before-ohlc-times-close-ratio-at-cutover-v1"

// ErrComposition reports two published series that cannot be composed: an input
// that is not a complete published series, too little overlap to verify the
// cutover, a level step at the handoff, or, for a rule that refuses later
// differences, a daily return after the cutover that the inputs disagree on and
// that is not on the reviewed list. Nothing is archived or published.
var ErrComposition = errors.New("service: the series cannot be composed")

// The identity of a composed series, as its files record it (canonical.Composition).
type (
	Composition      = canonical.Composition
	CompositionInput = canonical.CompositionInput
)

// compositionRule is how one composed series is made from its two inputs: the
// owner's reviewed decision for the series, recorded per instrument and interval.
type compositionRule struct {
	// before supplies the sessions before cutover and from those from it on.
	before, from string
	// cutover is the first session from supplies: the first session the rule
	// verified when it was reviewed, midnight UTC of its date.
	cutover time.Time
	// tolerance bounds the deviation of the price ratio from the factor, and
	// window is how many overlapping sessions each side of the cutover it is
	// checked over. returnTolerance is how far two daily returns may differ
	// before the session is a discrepancy.
	tolerance, returnTolerance num.Rate
	window                     int
	// recordLater says a discrepancy after the cutover that is not on the
	// reviewed list is recorded, and does not refuse the composition.
	recordLater bool
	// reviewed lists sessions, by date, on which the two inputs' daily returns
	// differ by more than returnTolerance because before is wrong there (after the
	// cutover from supplies them, so nothing is corrected): each waives only the
	// discrepancy that was reviewed.
	reviewed map[string]reviewedDiscrepancy
}

// reviewedDiscrepancy is one reviewed discrepancy: From's daily return minus
// Before's, as measured when it was reviewed, and how far a later measurement may
// differ from it (rounding of a re-adjusted history) and still be that one.
type reviewedDiscrepancy struct {
	difference, tolerance num.Rate
	reason                string
}

// stooqDividend is a reviewed Stooq dividend that Stooq does not apply: From
// (Alpaca) returns more than Before (Stooq) by the dividend's share of the price.
func stooqDividend(difference string) reviewedDiscrepancy {
	return reviewedDiscrepancy{difference: num.MustParseRate(difference), tolerance: num.MustParseRate("0.0001"), reason: stooqUnadjusted}
}

// stooqUnadjusted is why Stooq's return on a dividend's ex-date after March 2025
// disagrees with Alpaca's: Stooq's history as of 2026-09-10 is not adjusted for
// the dividends after March 2025 (#796), so its price falls by the dividend.
const stooqUnadjusted = "stooq is not adjusted for this ex-dividend date (none after March 2025); alpaca supplies it"

var (
	// fundLevelTolerance is the level check of the composed series of usFunds:
	// 15 bp, approved by the owner on 2026-12-25 (#878). ADR-100's 1 bp for SPY
	// is below the cent rounding of the cheaper funds.
	fundLevelTolerance = num.MustParseRate("0.0015")
	// fundReturnTolerance is how far the two daily returns of a fund may differ
	// before the session is counted or recorded: 5 bp, above the rounding of a
	// cheap fund's prices and below the smallest dividend seen missed (9 bp).
	fundReturnTolerance = num.MustParseRate("0.0005")
)

// spyCutover is SPY's verified cutover (ADR-100), which the funds share (#878).
var spyCutover = time.Date(2022, time.July, 5, 0, 0, 0, 0, time.UTC)

// compositions are the composed series Trader builds (ADR-100).
var compositions = compositionRules()

func compositionRules() map[seriesID]compositionRule {
	m := map[seriesID]compositionRule{
		{SourceComposite, "SPY", "d1"}: {
			before: "stooq", from: "alpaca", cutover: spyCutover,
			tolerance: num.MustParseRate("0.0001"), returnTolerance: num.MustParseRate("0.0001"), window: 20,
			// The differences measured on Stooq sha256:54b64bba… and Alpaca
			// sha256:d6472a92… (ADR-100), each about a quarterly dividend over the price.
			reviewed: map[string]reviewedDiscrepancy{
				"2025-06-20": stooqDividend("0.00294093"), "2025-09-19": stooqDividend("0.00278469"),
				"2025-12-19": stooqDividend("0.00296488"), "2026-03-20": stooqDividend("0.00272281"),
				"2026-06-18": stooqDividend("0.00258955"),
			},
		},
	}
	// The stocks (#892) compose by the funds' rule. Its tolerances were approved
	// for funds (#878) and are reused for NVDA without measurement. A failed level
	// check refuses the composition.
	for _, symbol := range slices.Concat(usFunds, usStocks) {
		m[seriesID{SourceComposite, symbol, "d1"}] = compositionRule{
			before: "stooq", from: "alpaca", cutover: spyCutover,
			tolerance: fundLevelTolerance, returnTolerance: fundReturnTolerance, window: 20,
			recordLater: true,
		}
	}
	return m
}

// Discrepancy is one overlapping session on which the two inputs' daily returns,
// from the overlapping session before it, differ by more than the rule's return
// tolerance.
type Discrepancy struct {
	Session string `json:"session"` // YYYY-MM-DD
	// Before and From are each input's return, as a decimal (0.01 is 1%).
	Before string `json:"before_return"`
	From   string `json:"from_return"`
	// Expected is the reviewed difference, From's return minus Before's, and
	// Reason its reason, for a reviewed discrepancy after the cutover.
	Expected string `json:"expected_difference,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// difference is From's return minus Before's.
	difference num.Rate
}

// CarriedGap is a run of sessions missing from a composed series: an input's own
// gap in the sessions it supplies, which the composition keeps visible.
type CarriedGap struct {
	Source   string `json:"source"`
	First    string `json:"first"` // the first missing session, YYYY-MM-DD
	Sessions int    `json:"sessions"`
}

// CompositionCheck is what the composition checked (ADR-100), as recorded in the
// composed snapshot.
type CompositionCheck struct {
	// OverlapFirst and OverlapLast are the first and last session both inputs
	// have, and Sessions how many they share.
	OverlapFirst string `json:"overlap_first"`
	OverlapLast  string `json:"overlap_last"`
	Sessions     int    `json:"sessions"`
	// Tolerance is the level check's, over Window sessions each side of the
	// cutover. ReturnTolerance is the one a daily return difference is counted,
	// reviewed or recorded by; empty when it is Tolerance.
	Tolerance       string `json:"tolerance"`
	ReturnTolerance string `json:"return_tolerance,omitempty"`
	Window          int    `json:"window"`
	// FirstVerified is the first session the rule verifies as a cutover with
	// these inputs; the recorded cutover is it or later.
	FirstVerified string `json:"first_verified"`
	// BeforeCutover counts the discrepancies on sessions before the cutover,
	// which Before supplies; Reviewed lists those after it, each on the reviewed
	// list.
	BeforeCutover int           `json:"discrepancies_before_cutover"`
	Reviewed      []Discrepancy `json:"reviewed"`
	// Recorded lists the discrepancies on and after the cutover that are not on
	// the reviewed list, largest first, for a rule that records them instead of
	// refusing: nil for a rule that refuses them, empty when there are none.
	Recorded []Discrepancy `json:"recorded,omitzero"`
	// Gaps are the sessions missing from the composed series, by the input whose
	// sessions they are.
	Gaps []CarriedGap `json:"gaps"`
}

// Composed is one composition of a series, ready for BuildSeries.
type Composed struct {
	Snapshot    Snapshot
	Composition Composition
	Check       CompositionCheck
	// Discrepancies lists every discrepancy before the cutover, largest first:
	// for a report, not recorded.
	Discrepancies []Discrepancy
	// BeforeBars and FromBars count the bars each input supplies.
	BeforeBars, FromBars int
}

// Composes reports whether a series is composed from two others (ADR-100).
func Composes(source, instrument, interval string) bool {
	_, ok := compositions[seriesID{source, instrument, interval}]
	return ok
}

// Compose composes the series of instrument at interval from the current
// published versions of its two inputs (ADR-100), and returns it as a snapshot
// for BuildSeries, Strict when the composed series is already published. It
// writes nothing.
//
// Each input must load whole from the published version it resolves to: every
// month its manifest lists, none missing, bad, stale or mixed; the sessions
// missing inside them are gaps. Both must have the cutover session, and window
// overlapping sessions before it and window after it. The factor is From's close
// over Before's on the cutover session (RebaseCloseRatioV1); on each of those
// overlapping sessions the ratio of the closes must be within the rule's
// tolerance of it (no level step at the handoff). SPY's rule also requires that
// on every overlapping session from the cutover on the two daily returns agree
// within its return tolerance, unless the session is on the reviewed list with
// the same difference, within that entry's tolerance; the rule of the other
// funds records such a session (CompositionCheck.Recorded) instead. Otherwise it
// is ErrComposition.
//
// The composed series is Before's bars before the cutover, rebased, and From's
// from it on, unchanged: the cutover session comes from From, once, and a session
// an input lacks stays missing.
func Compose(ctx context.Context, instrument, interval string) (Composed, error) {
	id := seriesID{SourceComposite, instrument, interval}
	rule, ok := compositions[id]
	if !ok {
		return Composed{}, fmt.Errorf("%w: %s %s %s", ErrUnsupportedSeries, id.source, id.instrument, id.interval)
	}
	calendar, err := tradeCalendar(id.source, id.instrument, id.interval)
	if err != nil {
		return Composed{}, err
	}
	before, err := loadPublished(ctx, rule.before, instrument, interval)
	if err != nil {
		return Composed{}, err
	}
	from, err := loadPublished(ctx, rule.from, instrument, interval)
	if err != nil {
		return Composed{}, err
	}
	session, err := canonical.TradeSession(calendar, rule.cutover.Year(), rule.cutover.Month(), rule.cutover.Day())
	if err != nil {
		return Composed{}, fmt.Errorf("%w: the cutover %s: %w", ErrComposition, rule.cutover.Format(time.DateOnly), err)
	}
	ov, err := newOverlap(before.Series.Bars, from.Series.Bars)
	if err != nil {
		return Composed{}, err
	}
	out := Composed{Check: CompositionCheck{Tolerance: rule.tolerance.String(), Window: rule.window, Reviewed: []Discrepancy{}, Gaps: []CarriedGap{}}}
	if rule.returnTolerance.Cmp(rule.tolerance) != 0 {
		out.Check.ReturnTolerance = rule.returnTolerance.String()
	}
	if rule.recordLater {
		out.Check.Recorded = []Discrepancy{}
	}
	factor, err := ov.verify(rule, session.Open, &out)
	if err != nil {
		return Composed{}, err
	}
	out.Composition = Composition{
		Cutover: rule.cutover.Format(time.DateOnly),
		Before:  input(rule.before, before.Data), From: input(rule.from, from.Data),
		Rebase: RebaseCloseRatioV1, Factor: factor.String(),
	}
	bars, err := composeBars(before.Series.Bars, from.Series.Bars, session.Open, factor)
	if err != nil {
		return Composed{}, err
	}
	for _, b := range bars {
		if b.Time.Before(session.Open) {
			out.BeforeBars++
		} else {
			out.FromBars++
		}
	}
	gaps, err := canonical.TradeGapsWith(calendar, instrument, canonical.Interval(interval), bars, nil)
	if err != nil {
		return Composed{}, err
	}
	for _, g := range gaps {
		owner := rule.from
		if g.Start.Before(session.Open) {
			owner = rule.before
		}
		out.Check.Gaps = append(out.Check.Gaps, CarriedGap{Source: owner, First: sessionDate(g.Start), Sessions: g.Bars})
	}
	data, err := encodeComposite(instrument, interval, out.Composition, out.Check, rule, session.Open, bars)
	if err != nil {
		return Composed{}, err
	}
	_, parts, err := ParseComposite(instrument, data)
	if err != nil {
		return Composed{}, err
	}
	asOf := max(before.Data.SnapshotAsOf, from.Data.SnapshotAsOf) // YYYY-MM-DD orders as text
	published, err := canonical.Current(SourceComposite, instrument, canonical.Interval(interval))
	if err != nil {
		return Composed{}, err
	}
	months, err := published.Months()
	if err != nil {
		return Composed{}, err
	}
	out.Snapshot = Snapshot{Data: data, AsOf: asOf, File: fmt.Sprintf("%s-%s-%s.csv", SourceComposite, instrument, interval),
		Composition: out.Composition, Partitions: parts, Strict: len(months) > 0}
	return out, nil
}

// loadPublished loads the whole of one input from its current published version,
// resolved once: every month its manifest lists must load (none missing, bad or
// stale), and the sessions missing inside them are kept as gaps.
func loadPublished(ctx context.Context, source, instrument, interval string) (LoadResult, error) {
	s, err := canonical.Current(source, instrument, canonical.Interval(interval))
	if err != nil {
		return LoadResult{}, err
	}
	keys, err := s.Months()
	if err != nil {
		return LoadResult{}, err
	}
	if s.Version == "" || len(keys) == 0 {
		return LoadResult{}, fmt.Errorf("%w: %s %s %s has no published version: build it", ErrComposition, source, instrument, interval)
	}
	first, last := keys[0], keys[len(keys)-1]
	// AllowMissing keeps the gaps between bars; a listed month that does not
	// load is refused below, so it cannot pass as one.
	got, err := loadFrom(ctx, LoadRequest{Source: source, Instrument: instrument, Interval: interval,
		From: time.Date(first.Year, first.Month, 1, 0, 0, 0, 0, time.UTC), To: time.Date(last.Year, last.Month+1, 1, 0, 0, 0, 0, time.UTC),
		AllowMissing: true}, s)
	if err != nil {
		return LoadResult{}, fmt.Errorf("%w: %s %s %s: %w", ErrComposition, source, instrument, interval, err)
	}
	listed := make(map[[2]int]bool, len(keys))
	for _, k := range keys {
		listed[[2]int{k.Year, int(k.Month)}] = true
	}
	for _, m := range got.Months {
		if listed[[2]int{m.Year, int(m.Month)}] && m.State != Loaded {
			return LoadResult{}, fmt.Errorf("%w: %s %s %s version %s lists %04d-%02d, which is %s", ErrComposition,
				source, instrument, interval, s.Version, m.Year, int(m.Month), m.State)
		}
	}
	if got.Data == nil || got.Data.Version != s.Version || len(got.Series.Bars) == 0 {
		return LoadResult{}, fmt.Errorf("%w: %s %s %s is not a published trade-price series", ErrComposition, source, instrument, interval)
	}
	return got, nil
}

// input is one input of a Composition, from what its files say.
func input(source string, d *DataInfo) CompositionInput {
	return CompositionInput{Source: source, Feed: d.Feed, Snapshot: d.SnapshotFingerprint, Version: d.Version}
}

// overlap is the sessions two inputs share, in time order, with each one's bar.
type overlap struct {
	times        []time.Time
	before, from map[int64]marketdata.Bar
}

func newOverlap(before, from []marketdata.Bar) (overlap, error) {
	ov := overlap{before: map[int64]marketdata.Bar{}, from: map[int64]marketdata.Bar{}}
	for _, b := range before {
		ov.before[b.Time.Unix()] = b
	}
	for _, b := range from {
		ov.from[b.Time.Unix()] = b
		if _, ok := ov.before[b.Time.Unix()]; ok {
			ov.times = append(ov.times, b.Time)
		}
	}
	if len(ov.times) == 0 {
		return overlap{}, fmt.Errorf("%w: the inputs share no session", ErrComposition)
	}
	return ov, nil
}

// ratio is From's close over Before's on the overlapping session t.
func (ov overlap) ratio(t time.Time) (num.Rate, error) {
	return ov.from[t.Unix()].Trade.Close.Div(ov.before[t.Unix()].Trade.Close)
}

// verify checks the cutover against the overlap, fills out's verification, and
// returns the factor.
func (ov overlap) verify(rule compositionRule, cutover time.Time, out *Composed) (num.Rate, error) {
	v := &out.Check
	v.OverlapFirst, v.OverlapLast, v.Sessions = sessionDate(ov.times[0]), sessionDate(ov.times[len(ov.times)-1]), len(ov.times)
	at := slices.IndexFunc(ov.times, cutover.Equal)
	if at < 0 {
		_, haveFrom := ov.from[cutover.Unix()]
		return num.Rate{}, fmt.Errorf("%w: the cutover %s is not a session both inputs have (the later input has it: %t)",
			ErrComposition, sessionDate(cutover), haveFrom)
	}
	discrepancies, err := ov.discrepancies(rule.returnTolerance)
	if err != nil {
		return num.Rate{}, err
	}
	var unexplained []string
	lastUnexplained := 0 // the index in times of the latest discrepancy not on the list; 0 for none
	for _, i := range discrepancies {
		d := ov.discrepancy(i)
		r, onList := rule.reviewed[d.Session]
		listed := onList && !beyond(d.difference, r.difference, r.tolerance)
		if !listed && !rule.recordLater {
			lastUnexplained = i
		}
		switch {
		case i < at:
			v.BeforeCutover++
			out.Discrepancies = append(out.Discrepancies, d)
		case listed:
			d.Expected, d.Reason = r.difference.String(), r.reason
			v.Reviewed = append(v.Reviewed, d)
		case rule.recordLater:
			v.Recorded = append(v.Recorded, d)
		case onList:
			unexplained = append(unexplained, fmt.Sprintf("%s (%s %s, %s %s: a difference of %s, not the reviewed %s)", d.Session,
				rule.before, d.Before, rule.from, d.From, d.difference, r.difference))
		default:
			unexplained = append(unexplained, fmt.Sprintf("%s (%s %s, %s %s)", d.Session, rule.before, d.Before, rule.from, d.From))
		}
	}
	slices.SortStableFunc(out.Discrepancies, largest)
	slices.SortStableFunc(v.Recorded, largest)
	if len(unexplained) > 0 {
		return num.Rate{}, fmt.Errorf("%w: the daily returns disagree by more than %s after the cutover %s, and the reviewed list does not explain it: %s",
			ErrComposition, rule.returnTolerance, sessionDate(cutover), strings.Join(unexplained, ", "))
	}
	factor, err := ov.levelCheck(rule, at)
	if err != nil {
		return num.Rate{}, err
	}
	// A cutover at index i is verified when the level check passes there and, for
	// a rule that refuses later differences, no discrepancy off the list is at i
	// or later (a discrepancy at i is the return into session i).
	for i := max(lastUnexplained+1, rule.window); i <= at; i++ {
		if _, err := ov.levelCheck(rule, i); err == nil {
			v.FirstVerified = sessionDate(ov.times[i])
			break
		}
	}
	return factor, nil
}

// discrepancies returns the indexes in times of the sessions whose daily returns,
// from the overlapping session before, differ by more than tolerance.
func (ov overlap) discrepancies(tolerance num.Rate) ([]int, error) {
	var out []int
	for i := 1; i < len(ov.times); i++ {
		p, t := ov.times[i-1].Unix(), ov.times[i].Unix()
		rb, err := ov.before[t].Trade.Close.Div(ov.before[p].Trade.Close)
		if err != nil {
			return nil, err
		}
		rf, err := ov.from[t].Trade.Close.Div(ov.from[p].Trade.Close)
		if err != nil {
			return nil, err
		}
		if beyond(rf, rb, tolerance) {
			out = append(out, i)
		}
	}
	return out, nil
}

// discrepancy describes the returns of the overlapping session at index i.
func (ov overlap) discrepancy(i int) Discrepancy {
	p, t := ov.times[i-1].Unix(), ov.times[i].Unix()
	ret := func(bars map[int64]marketdata.Bar) num.Rate {
		r, _ := bars[t].Trade.Close.Div(bars[p].Trade.Close) // discrepancies divided these already
		r, _ = r.Sub(rateOne)
		return r
	}
	b, f := ret(ov.before), ret(ov.from)
	diff, _ := f.Sub(b)
	return Discrepancy{Session: sessionDate(ov.times[i]), Before: b.String(), From: f.String(), difference: diff}
}

// levelCheck is the factor at the overlapping session at index at, if there are
// window overlapping sessions before it and window after it, and the ratio of
// the closes is within tolerance of it on each of them; ErrComposition otherwise.
func (ov overlap) levelCheck(rule compositionRule, at int) (num.Rate, error) {
	if at < rule.window {
		return num.Rate{}, fmt.Errorf("%w: %d overlapping sessions before the cutover %s, fewer than the %d the level check needs",
			ErrComposition, at, sessionDate(ov.times[at]), rule.window)
	}
	if after := len(ov.times) - 1 - at; after < rule.window {
		return num.Rate{}, fmt.Errorf("%w: %d overlapping sessions after the cutover %s, fewer than the %d the level check needs",
			ErrComposition, after, sessionDate(ov.times[at]), rule.window)
	}
	factor, err := ov.ratio(ov.times[at])
	if err != nil {
		return num.Rate{}, err
	}
	bound, err := rule.tolerance.MulRate(factor) // |ratio/factor - 1| <= tolerance
	if err != nil {
		return num.Rate{}, err
	}
	for i := at - rule.window; i <= at+rule.window; i++ {
		r, err := ov.ratio(ov.times[i])
		if err != nil {
			return num.Rate{}, err
		}
		if beyond(r, factor, bound) {
			return num.Rate{}, fmt.Errorf("%w: a level step at the handoff: on %s the ratio of the closes is %s, more than %s from the factor %s of the cutover %s",
				ErrComposition, sessionDate(ov.times[i]), r, rule.tolerance, factor, sessionDate(ov.times[at]))
		}
	}
	return factor, nil
}

// rateOne is the ratio 1.
var rateOne = num.MustParseRate("1")

// beyond reports whether a and b differ by more than tolerance.
func beyond(a, b, tolerance num.Rate) bool {
	d, err := a.Sub(b)
	if err != nil {
		return true
	}
	d, err = d.Abs()
	return err != nil || d.Cmp(tolerance) > 0
}

// largest orders discrepancies by the size of the difference, largest first.
func largest(a, b Discrepancy) int {
	size := func(d Discrepancy) num.Rate {
		z, _ := d.difference.Abs()
		return z
	}
	return size(b).Cmp(size(a))
}

// composeBars is before's bars that open before cutover, each price times factor,
// and from's that open at or after it, in time order.
func composeBars(before, from []marketdata.Bar, cutover time.Time, factor num.Rate) ([]marketdata.Bar, error) {
	var out []marketdata.Bar
	for _, b := range before {
		if !b.Time.Before(cutover) {
			break
		}
		for _, p := range []*num.Price{&b.Trade.Open, &b.Trade.High, &b.Trade.Low, &b.Trade.Close} {
			v, err := p.MulRate(factor)
			if err != nil {
				return nil, fmt.Errorf("%w: rebasing %s: %w", ErrComposition, sessionDate(b.Time), err)
			}
			*p = v
		}
		out = append(out, b)
	}
	for _, b := range from {
		if !b.Time.Before(cutover) {
			out = append(out, b)
		}
	}
	return out, nil
}

// sessionDate is the New York date of a session's bar, which opens at 09:30 New
// York: the same date in UTC.
func sessionDate(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// The composed snapshot's format, composite-v1: a schema line, the composition
// and the verification as JSON, the column header, and one row per bar.
const (
	compositeSchema  = "composite-v1"
	compositeColumns = "date,source,open,high,low,close,volume"
)

// encodeComposite writes the composed snapshot. The same inputs and rule give the
// same bytes.
func encodeComposite(instrument, interval string, c Composition, v CompositionCheck, rule compositionRule, cutover time.Time, bars []marketdata.Bar) ([]byte, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# schema=%s symbol=%s interval=%s\n", compositeSchema, instrument, interval)
	for _, line := range []struct {
		name string
		v    any
	}{{"composition", c}, {"verification", v}} {
		text, err := json.Marshal(line.v)
		if err != nil {
			return nil, fmt.Errorf("service: %w", err)
		}
		fmt.Fprintf(&buf, "# %s %s\n", line.name, text)
	}
	buf.WriteString(compositeColumns + "\n")
	for _, b := range bars {
		source := rule.from
		if b.Time.Before(cutover) {
			source = rule.before
		}
		fmt.Fprintf(&buf, "%s,%s", sessionDate(b.Time), source)
		for _, p := range []num.Price{b.Trade.Open, b.Trade.High, b.Trade.Low, b.Trade.Close} {
			text, err := p.FormatFixed(8)
			if err != nil {
				return nil, fmt.Errorf("service: %w", err)
			}
			buf.WriteString("," + text)
		}
		fmt.Fprintf(&buf, ",%d\n", b.Volume)
	}
	return buf.Bytes(), nil
}

// ParseComposite reads a composed snapshot (composite-v1) of instrument: its
// Composition, and one partition of the composite source per month of its rows,
// in month order, each with its rows in file order. A row's date is midnight UTC,
// and it must come from the input the cutover gives it: Before before the
// cutover, From from it on. A partition's fingerprint is of its rows' bytes.
// Anything else fails the whole snapshot with ErrMalformedData.
func ParseComposite(instrument string, data []byte) (Composition, []marketdata.SourcePartition, error) {
	bad := func(line int, format string, args ...any) error {
		return fmt.Errorf("%w: composite snapshot line %d: %s", canonical.ErrMalformedData, line, fmt.Sprintf(format, args...))
	}
	lines := strings.SplitAfter(string(data), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if len(lines) < 5 {
		return Composition{}, nil, bad(len(lines), "a header of four lines and at least one row are required")
	}
	head := strings.TrimSuffix(lines[0], "\n")
	interval, ok := strings.CutPrefix(head, fmt.Sprintf("# schema=%s symbol=%s interval=", compositeSchema, instrument))
	if !ok || !canonical.Interval(interval).Valid() {
		return Composition{}, nil, bad(1, "%q is not a %s header of %s", head, compositeSchema, instrument)
	}
	var c Composition
	var v CompositionCheck
	for i, line := range []struct {
		name string
		v    any
	}{{"composition", &c}, {"verification", &v}} {
		text, ok := strings.CutPrefix(strings.TrimSuffix(lines[i+1], "\n"), "# "+line.name+" ")
		if !ok {
			return Composition{}, nil, bad(i+2, "no %s line", line.name)
		}
		dec := json.NewDecoder(strings.NewReader(text))
		dec.DisallowUnknownFields()
		if err := dec.Decode(line.v); err != nil {
			return Composition{}, nil, bad(i+2, "%s: %v", line.name, err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return Composition{}, nil, bad(i+2, "%s: content after the object", line.name)
		}
	}
	if err := c.Check(); err != nil {
		return Composition{}, nil, err
	}
	if got := strings.TrimSuffix(lines[3], "\n"); got != compositeColumns {
		return Composition{}, nil, bad(4, "columns %q, want %s", got, compositeColumns)
	}
	var parts []marketdata.SourcePartition
	var raw [][]byte
	for i, line := range lines[4:] {
		n := i + 1
		row, source, err := parseCompositeRow(strings.TrimSuffix(line, "\n"))
		if err != nil {
			return Composition{}, nil, bad(i+5, "%v", err)
		}
		owner := c.From.Source
		if sessionDate(row.Bar.Time) < c.Cutover { // YYYY-MM-DD orders as text
			owner = c.Before.Source
		}
		if source != owner {
			return Composition{}, nil, bad(i+5, "%s comes from %s, but the cutover %s gives it to %s", sessionDate(row.Bar.Time), source, c.Cutover, owner)
		}
		row.Row, row.Bar.Instrument = n, instrument
		y, m, _ := row.Bar.Time.Date()
		if k := len(parts); k == 0 || parts[k-1].Year != y || parts[k-1].Month != m {
			parts = append(parts, marketdata.SourcePartition{Source: SourceComposite, Instrument: instrument, Interval: interval, Year: y, Month: m})
			raw = append(raw, nil)
		}
		parts[len(parts)-1].Rows = append(parts[len(parts)-1].Rows, row)
		raw[len(raw)-1] = append(raw[len(raw)-1], line...)
	}
	for i := range parts {
		sum := sha256.Sum256(raw[i])
		parts[i].Fingerprint = "sha256:" + hex.EncodeToString(sum[:])
	}
	return c, parts, nil
}

// parseCompositeRow reads one row: the bar, dated midnight UTC, and its source.
func parseCompositeRow(line string) (marketdata.SourceRow, string, error) {
	f := strings.Split(line, ",")
	if len(f) != 7 {
		return marketdata.SourceRow{}, "", fmt.Errorf("%d fields, want 7", len(f))
	}
	date, err := time.Parse(time.DateOnly, f[0])
	if err != nil {
		return marketdata.SourceRow{}, "", fmt.Errorf("date %q is not YYYY-MM-DD", f[0])
	}
	var prices [4]num.Price
	for k := range prices {
		if prices[k], err = num.ParsePrice(f[2+k]); err != nil {
			return marketdata.SourceRow{}, "", fmt.Errorf("price %q: %w", f[2+k], err)
		}
	}
	volume, err := strconv.ParseInt(f[6], 10, 64)
	if err != nil || volume < 0 {
		return marketdata.SourceRow{}, "", fmt.Errorf("volume %q is not a count of shares", f[6])
	}
	return marketdata.SourceRow{Complete: true, Bar: marketdata.Bar{Time: date, Volume: volume,
		Trade: marketdata.OHLC{Open: prices[0], High: prices[1], Low: prices[2], Close: prices[3]}}}, f[1], nil
}
