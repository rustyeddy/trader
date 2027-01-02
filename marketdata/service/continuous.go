package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

// ErrNoRollOffset reports a forward-adjusted read that needs the offset of a roll
// whose two contracts share no hour in the trade date before the switch. No other
// price is substituted (ADR-104).
var ErrNoRollOffset = errors.New("service: no common hour to take the roll offset from")

// ContinuousRequest asks for the bars of a futures root, joined from its dated
// contracts (ADR-104), whose opening time is in [From, To).
type ContinuousRequest struct {
	// Root is ES or MES; Interval is h1 or d1.
	Root, Interval string
	From, To       time.Time
	// AsOf is the instant the read is made at: the current time, or an earlier
	// one a replay reads at. It is required. Only bars and offsets available by
	// it are given, and only what was due by it is judged missing.
	AsOf time.Time
	// CoverFrom, when after From, is where the coverage reported starts; the
	// bars and the provenance are still those of [From, To). For a later page.
	CoverFrom time.Time
	// Switch and Adjustment are independent choices; each empty one takes its
	// default. A value that is not built is ErrInvalidRequest.
	Switch     marketdata.SwitchRule
	Adjustment marketdata.PriceAdjustment
}

// ContinuousResult is a continuous read.
type ContinuousResult struct {
	// Bars are whole bars of dated contracts with actual prices, in time order.
	// Bar.Instrument is the contract; Continuity.Adjust gives the prices for
	// indicators.
	Bars       []marketdata.Bar
	Continuity marketdata.Continuity
	// Data describes the bars; nil when no file of any active contract was read.
	// Its SnapshotFingerprint is Continuity.Fingerprint.
	Data *DataInfo
	// Months are the months of active contracts that are bad or stale, or have no
	// file while bars were due. Gaps are the runs of due bars that are missing,
	// at the ends too, each of one contract. Both cover [CoverFrom, To).
	Months []MonthStatus
	Gaps   []Gap
	// Judged counts the contract months the coverage looked at, and Loaded those
	// that loaded clean.
	Judged, Loaded int
	// NotYetDue is true when a contract of the range was left unread because no
	// bar of it was due by AsOf.
	NotYetDue     bool
	Qualification marketdata.Qualification
	// Complete is true when no month is bad or stale, no due bar is unexplained
	// and the calendar covers all that was due.
	Complete bool
}

// The first contract of every continuous series under expiry-week-monday-v1:
// that of March 2024, the first whose rolls were checked against data. Rolls
// before 2024 must be checked before the rule is used for them (ADR-104), so no
// earlier contract is read and no earlier roll applied, whatever is held. It is
// also where forward adjustment counts from, so levels do not move when older
// history is acquired.
const (
	continuousFirstYear  = 2024
	continuousFirstMonth = time.March
)

// continuousSegment is the time one contract is active: [from, to).
type continuousSegment struct {
	contract marketdata.FuturesContract
	from, to time.Time
	// tradeDate is the first trade date of the contract; zero for the first
	// segment of the calendar.
	tradeDate time.Time
}

func cmeContract(c marketdata.FuturesContract) canonical.CMEContract {
	return canonical.CMEContract{Year: c.Year, Month: c.Month}
}

// switchAfter is the first trade date, and its session, at or after the Monday of
// the expiry week of c. ok is false when the calendar does not reach it: before
// is then true when it lies before the calendar.
func switchAfter(c marketdata.FuturesContract, calendarFrom time.Time) (date time.Time, s canonical.CMESession, before, ok bool, err error) {
	monday := c.LastTradeDate().AddDate(0, 0, -4)
	if monday.Before(calendarFrom) {
		return date, s, true, false, nil
	}
	for date = monday; date.Before(c.LastTradeDate()); date = date.AddDate(0, 0, 1) {
		s, err = canonical.CMEEquityIndexSession(cmeContract(c), date.Year(), date.Month(), date.Day())
		switch {
		case err == nil:
			return date, s, false, true, nil
		case errors.Is(err, canonical.ErrOutsideCalendar):
			return date, s, false, false, nil
		case !errors.Is(err, canonical.ErrNonSession):
			return date, s, false, false, err
		}
	}
	return date, s, false, false, fmt.Errorf("%w: %s has no trade date in its expiry week", canonical.ErrNonSession, c.Symbol())
}

// continuousSegments are the contracts of the root that are active inside the
// calendar, in order.
func continuousSegments(root marketdata.FuturesRoot, calendarFrom, calendarTo time.Time) ([]continuousSegment, error) {
	var out []continuousSegment
	from, date := calendarFrom, time.Time{}
	for year := calendarFrom.Year(); year <= calendarTo.Year()+1; year++ {
		for _, month := range root.ExpiryMonths {
			c := marketdata.FuturesContract{Root: root, Year: year, Month: month}
			next, s, before, ok, err := switchAfter(c, calendarFrom)
			switch {
			case err != nil:
				return nil, err
			case before:
				continue
			case !ok:
				return append(out, continuousSegment{contract: c, from: from, to: calendarTo, tradeDate: date}), nil
			}
			out = append(out, continuousSegment{contract: c, from: from, to: s.Open, tradeDate: date})
			from, date = s.Open, next
		}
	}
	return out, nil
}

// dueBar is one bar the calendar expects: when it opens and is available.
type dueBar struct{ open, available time.Time }

// dueBars are the bars of c the calendar expects to open in [from, to) and to be
// available at asOf.
func dueBars(c canonical.CMEContract, interval canonical.Interval, from, to, asOf time.Time) ([]dueBar, error) {
	var out []dueBar
	if interval == canonical.H1 {
		h := from.UTC().Truncate(time.Hour)
		if h.Before(from) {
			h = h.Add(time.Hour)
		}
		for ; h.Before(to) && !h.Add(time.Hour).After(asOf); h = h.Add(time.Hour) {
			ok, err := canonical.CMEEquityIndexExpected(c, h)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, dueBar{h, h.Add(time.Hour)})
			}
		}
		return out, nil
	}
	first := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	// A session opens at most a few days before its trade date.
	for d := first; d.Before(to.AddDate(0, 0, 7)); d = d.AddDate(0, 0, 1) {
		s, err := canonical.CMEEquityIndexSession(c, d.Year(), d.Month(), d.Day())
		if errors.Is(err, canonical.ErrNonSession) || errors.Is(err, canonical.ErrOutsideCalendar) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if available := s.LastHour.Add(time.Hour); !s.Open.Before(from) && s.Open.Before(to) && !available.After(asOf) {
			out = append(out, dueBar{s.Open, available})
		}
	}
	return out, nil
}

// continuousLoad reads one contract's published series, leaving nothing out for
// being incomplete. hourly, when not nil, is the hourly series a daily one must
// have been derived from.
func continuousLoad(ctx context.Context, symbol string, series canonical.Series, from, to time.Time, hourly *canonical.Series) (LoadResult, error) {
	derived := derivedCheck{source: sourceDatabento, instrument: symbol}
	if hourly != nil {
		derived.current = map[string]string{string(canonical.H1): hourly.Version}
	}
	return loadDerived(ctx, LoadRequest{Source: sourceDatabento, Instrument: symbol, Interval: string(series.Interval),
		From: from, To: to, AllowBad: true, AllowMissing: true, SkipStale: true}, series, derived)
}

// LoadContinuous reads the continuous series of a futures root (ADR-104): the
// published series of each contract over the time it is active, never a bar of
// one filled from another, and with AdjustForwardAdditiveV1 the offsets of the
// rolls up to the last contract that gave a bar. It publishes and writes nothing.
func LoadContinuous(ctx context.Context, req ContinuousRequest) (ContinuousResult, error) {
	if err := ctx.Err(); err != nil {
		return ContinuousResult{}, err
	}
	if req.Switch == "" {
		req.Switch = marketdata.SwitchExpiryWeekMondayV1
	}
	if req.Adjustment == "" {
		req.Adjustment = marketdata.AdjustForwardAdditiveV1
	}
	interval := canonical.Interval(req.Interval)
	root, known := marketdata.FuturesRootOf(req.Root)
	switch {
	case !known:
		return ContinuousResult{}, fmt.Errorf("%w: %q is not a futures root", ErrInvalidRequest, req.Root)
	case !interval.Valid():
		return ContinuousResult{}, fmt.Errorf("%w: %q (h1 and d1 only)", ErrUnsupportedInterval, req.Interval)
	case !req.To.After(req.From):
		return ContinuousResult{}, fmt.Errorf("%w: the end must be after the start", ErrInvalidRequest)
	case req.AsOf.IsZero():
		return ContinuousResult{}, fmt.Errorf("%w: a continuous read needs an as-of instant", ErrInvalidRequest)
	case req.Switch != marketdata.SwitchExpiryWeekMondayV1:
		return ContinuousResult{}, fmt.Errorf("%w: switch rule %q (only %s)", ErrInvalidRequest, req.Switch, marketdata.SwitchExpiryWeekMondayV1)
	case req.Adjustment != marketdata.AdjustForwardAdditiveV1 && req.Adjustment != marketdata.AdjustNone:
		return ContinuousResult{}, fmt.Errorf("%w: price adjustment %q (%s or %s)", ErrInvalidRequest, req.Adjustment,
			marketdata.AdjustForwardAdditiveV1, marketdata.AdjustNone)
	}
	from, to, asOf := req.From.UTC(), req.To.UTC(), req.AsOf.UTC()
	cover := maxTime(from, req.CoverFrom.UTC())
	calendarFrom, calendarTo, err := canonical.TradeCalendarSpan(canonical.CalendarCMEEquityIndexV1)
	if err != nil {
		return ContinuousResult{}, err
	}
	segments, err := continuousSegments(root, calendarFrom, calendarTo)
	if err != nil {
		return ContinuousResult{}, err
	}
	first := slices.IndexFunc(segments, func(s continuousSegment) bool {
		return s.contract.Year == continuousFirstYear && s.contract.Month == continuousFirstMonth
	})
	if first < 0 {
		return ContinuousResult{}, fmt.Errorf("%w: the calendar does not reach the first contract of a continuous series", ErrOutsideCalendar)
	}
	segments = segments[first:]
	// Before it nothing is judged, as outside the calendar.
	calendarFrom = segments[0].from

	// Each series is resolved once, so a contract is read from one version.
	resolved := map[seriesID]canonical.Series{}
	current := func(symbol string, iv canonical.Interval) (canonical.Series, error) {
		id := seriesID{sourceDatabento, symbol, string(iv)}
		if s, ok := resolved[id]; ok {
			return s, nil
		}
		s, err := canonical.Current(id.source, symbol, iv)
		if err == nil {
			resolved[id] = s
		}
		return s, err
	}

	out := ContinuousResult{Continuity: marketdata.Continuity{Root: root.Root, Switch: req.Switch, Adjustment: req.Adjustment,
		Contracts: []marketdata.ContinuousContract{}, Rolls: []marketdata.Roll{}}}
	used := map[string]*marketdata.ContinuousContract{}
	contractOf := func(symbol string) *marketdata.ContinuousContract {
		if used[symbol] == nil {
			used[symbol] = &marketdata.ContinuousContract{Symbol: symbol}
		}
		return used[symbol]
	}
	lastWithBars, firstOverlap, lastOverlap := -1, -1, -1
	var q marketdata.Qualification
	for i, seg := range segments {
		lo, hi := maxTime(seg.from, from), minTime(seg.to, to)
		if !hi.After(lo) {
			continue
		}
		if firstOverlap < 0 {
			firstOverlap = i
		}
		lastOverlap = i
		// Nothing is read, described or judged of a contract before a bar of it is
		// due: what is published of it must not change an earlier replay. A range
		// that schedules no bar and is not yet past is the same.
		due, err := dueBars(cmeContract(seg.contract), interval, lo, hi, asOf)
		if err != nil {
			return ContinuousResult{}, err
		}
		if len(due) == 0 {
			notYet := hi.After(asOf)
			if !notYet {
				all, err := dueBars(cmeContract(seg.contract), interval, lo, hi, allDue)
				if err != nil {
					return ContinuousResult{}, err
				}
				notYet = len(all) > 0
			}
			if notYet {
				out.NotYetDue = true
				continue
			}
		}
		symbol := seg.contract.Symbol()
		series, err := current(symbol, interval)
		if err != nil {
			return ContinuousResult{}, err
		}
		// A daily series is checked against the same hourly version its offsets
		// are taken from.
		var hourly *canonical.Series
		if interval == canonical.D1 {
			h, err := current(symbol, canonical.H1)
			if err != nil {
				return ContinuousResult{}, err
			}
			hourly = &h
		}
		got, err := continuousLoad(ctx, symbol, series, lo, hi, hourly)
		if err != nil {
			return ContinuousResult{}, err
		}
		for _, b := range got.Series.Bars {
			if b.AvailableAt.After(asOf) {
				continue
			}
			b.Instrument = symbol
			out.Bars = append(out.Bars, b)
			lastWithBars = i
		}
		if got.Data != nil {
			if err := out.describe(got.Data); err != nil {
				return ContinuousResult{}, err
			}
			c := contractOf(symbol)
			c.Version, c.SnapshotFingerprint = series.Version, got.Data.SnapshotFingerprint
		}
		if err := out.judge(&q, seg.contract, interval, got, maxTime(lo, cover), hi, asOf); err != nil {
			return ContinuousResult{}, err
		}
	}

	// What was asked for and was due outside the calendar cannot be judged.
	uncovered := map[time.Time]bool{}
	for _, part := range [][2]time.Time{{cover, minTime(minTime(to, calendarFrom), asOf)}, {maxTime(cover, calendarTo), minTime(to, asOf)}} {
		for t := part[0]; t.Before(part[1]); t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC) {
			uncovered[time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)] = true
		}
	}
	q.UnknownMonths += len(uncovered)

	// The rolls. Forward adjustment counts from the first contract of the series,
	// so a window later in the history has the same levels as a longer read.
	anchor := firstOverlap
	forward := req.Adjustment == marketdata.AdjustForwardAdditiveV1
	if forward {
		anchor, out.Continuity.FirstContract = 0, segments[0].contract.Symbol()
	}
	var cumulative marketdata.PriceDifference
	broken := false
	for i := anchor + 1; anchor >= 0 && i <= lastOverlap; i++ {
		old, seg := segments[i-1], segments[i]
		roll := marketdata.Roll{TradeDate: seg.tradeDate.Format(time.DateOnly), SwitchAt: seg.from,
			From: old.contract.Symbol(), To: seg.contract.Symbol()}
		if forward && !broken {
			session, err := sessionBefore(old.contract, seg)
			if err != nil {
				return ContinuousResult{}, err
			}
			// An offset not yet available is not looked for: nothing of its
			// inputs may change the read.
			if session.LastHour.Add(time.Hour).After(asOf) {
				out.Continuity.Rolls = append(out.Continuity.Rolls, roll)
				continue
			}
			offset, flawed, err := rollOffset(ctx, current, old.contract, seg.contract, session)
			switch {
			case err != nil:
				return ContinuousResult{}, err
			case offset == nil:
				// A contract with bars cannot be adjusted without every offset before it.
				if i <= lastWithBars {
					return ContinuousResult{}, fmt.Errorf("%w: %s to %s on %s", ErrNoRollOffset, roll.From, roll.To, roll.TradeDate)
				}
				broken = true
			default:
				roll.Offset = offset
				out.judgeOffset(&q, flawed)
				if cumulative, err = cumulative.Add(offset.Difference); err != nil {
					return ContinuousResult{}, err
				}
				for _, symbol := range []string{roll.From, roll.To} {
					s, err := current(symbol, canonical.H1)
					if err != nil {
						return ContinuousResult{}, err
					}
					contractOf(symbol).HourlyVersion = s.Version
				}
				if used[roll.To] != nil {
					used[roll.To].Cumulative = cumulative
				}
			}
		}
		out.Continuity.Rolls = append(out.Continuity.Rolls, roll)
	}
	out.Qualification = q.Classify()
	out.Complete = q.InvalidMonths == 0 && q.UnknownMonths == 0 && q.UnexplainedBars == 0
	for _, seg := range segments {
		if c := used[seg.contract.Symbol()]; c != nil {
			out.Continuity.Contracts = append(out.Continuity.Contracts, *c)
		}
	}
	described, err := json.Marshal(struct {
		Interval   string
		Continuity marketdata.Continuity
	}{req.Interval, out.Continuity})
	if err != nil {
		return ContinuousResult{}, err
	}
	sum := sha256.Sum256(described)
	out.Continuity.Fingerprint = "sha256:" + hex.EncodeToString(sum[:])
	if out.Data != nil {
		out.Data.SnapshotFingerprint = out.Continuity.Fingerprint
	}
	return out, nil
}

// describe folds one contract's data description into the read's. The contracts
// must agree on everything but which input they were built from.
func (r *ContinuousResult) describe(d *DataInfo) error {
	own := *d
	own.Version, own.DerivedFrom, own.SnapshotFingerprint = "", Derivation{}, ""
	if r.Data == nil {
		r.Data = &own
		return nil
	}
	asOf := max(r.Data.SnapshotAsOf, own.SnapshotAsOf)
	own.SnapshotAsOf = r.Data.SnapshotAsOf
	if own != *r.Data {
		return fmt.Errorf("%w: the contracts differ in data description", ErrMixedSeries)
	}
	r.Data.SnapshotAsOf = asOf
	return nil
}

// judgeOffset adds to the read the flawed months an offset in use was taken
// from: a bad month is not complete data (ADR-090), also when the contract is
// not active in it. A month already counted is not counted again.
func (r *ContinuousResult) judgeOffset(q *marketdata.Qualification, flawed []MonthStatus) {
	for _, m := range flawed {
		if slices.ContainsFunc(r.Months, func(o MonthStatus) bool {
			return o.Instrument == m.Instrument && o.Year == m.Year && o.Month == m.Month && o.State == m.State
		}) {
			continue
		}
		r.Judged++
		r.Months = append(r.Months, m)
		if m.State == Bad || m.Unreadable || m.Bad > 0 {
			q.InvalidMonths++
		} else {
			q.UnknownMonths++
		}
	}
}

// judge adds to the read what one contract's load says of [from, to).
func (r *ContinuousResult) judge(q *marketdata.Qualification, contract marketdata.FuturesContract, interval canonical.Interval,
	got LoadResult, from, to, asOf time.Time) error {
	if !to.After(from) {
		return nil
	}
	symbol := contract.Symbol()
	due, err := dueBars(cmeContract(contract), interval, from, to, asOf)
	if err != nil {
		return err
	}
	month := func(t time.Time) [2]int { return [2]int{t.UTC().Year(), int(t.UTC().Month())} }
	dueIn := map[[2]int]bool{}
	for _, d := range due {
		dueIn[month(d.open)] = true
	}
	stale := map[[2]int]bool{}
	for _, m := range got.Months {
		start := time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC)
		if start.After(asOf) || !start.Before(to) || !start.AddDate(0, 1, 0).After(from) {
			continue
		}
		r.Judged++
		m.Instrument = symbol
		switch m.State {
		case Loaded:
			r.Loaded++
			continue
		case Bad:
			q.InvalidMonths++
		case Stale:
			stale[[2]int{m.Year, int(m.Month)}] = true
			if m.Unreadable || m.Bad > 0 {
				q.InvalidMonths++
			} else {
				q.UnknownMonths++
			}
		case Missing:
			if !dueIn[[2]int{m.Year, int(m.Month)}] {
				continue // nothing was due: its missing bars are counted below
			}
		}
		r.Months = append(r.Months, m)
	}

	held := map[int64]bool{}
	for _, b := range got.Series.Bars {
		held[b.Time.Unix()] = true
	}
	run := -1 // the index in r.Gaps of the run the last due bar extended
	for _, d := range due {
		t := d.open
		if held[t.Unix()] || stale[month(t)] {
			if run >= 0 {
				r.Gaps[run].End = t
			}
			run = -1
			continue
		}
		hole, err := canonical.InKnownHole(sourceDatabento, symbol, interval, t)
		if err != nil {
			return err
		}
		kind := Unexplained
		if hole {
			kind = KnownHole
			q.KnownHoleBars++
		} else {
			q.UnexplainedBars++
		}
		if run >= 0 && r.Gaps[run].Kind == kind {
			r.Gaps[run].Bars++
			continue
		}
		if run >= 0 {
			r.Gaps[run].End = t
		}
		r.Gaps = append(r.Gaps, Gap{Instrument: symbol, Kind: kind, Start: t, Bars: 1})
		run = len(r.Gaps) - 1
	}
	if run >= 0 {
		// A run still open ends where the selection does, unless later bars are
		// expected in it and not yet due: then only its last missing bar is known.
		all, err := dueBars(cmeContract(contract), interval, from, to, allDue)
		if err != nil {
			return err
		}
		r.Gaps[run].End = to
		if len(all) > len(due) {
			r.Gaps[run].End = minTime(to, due[len(due)-1].available)
		}
	}
	return nil
}

// sessionBefore is the session of the trade date before the switch from old to
// next's contract.
func sessionBefore(old marketdata.FuturesContract, next continuousSegment) (canonical.CMESession, error) {
	for d := next.tradeDate.AddDate(0, 0, -1); ; d = d.AddDate(0, 0, -1) {
		session, err := canonical.CMEEquityIndexSession(cmeContract(old), d.Year(), d.Month(), d.Day())
		if !errors.Is(err, canonical.ErrNonSession) {
			return session, err
		}
	}
}

// rollOffset is the offset of the roll into next's contract from old: the closes
// of the latest hour both have in the trade date before the switch, or nil when
// they have none; session is that trade date's (sessionBefore). flawed are the months of its two inputs that are bad or stale.
func rollOffset(ctx context.Context, current func(string, canonical.Interval) (canonical.Series, error),
	old, next marketdata.FuturesContract, session canonical.CMESession) (offset *marketdata.RollOffset, flawed []MonthStatus, err error) {
	available := session.LastHour.Add(time.Hour)
	var closes [2]map[int64]num.Price
	for i, c := range []marketdata.FuturesContract{old, next} {
		series, err := current(c.Symbol(), canonical.H1)
		if err != nil {
			return nil, nil, err
		}
		got, err := continuousLoad(ctx, c.Symbol(), series, session.Open, available, nil)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range got.Months {
			if m.State == Bad || m.State == Stale {
				m.Instrument = c.Symbol()
				flawed = append(flawed, m)
			}
		}
		closes[i] = map[int64]num.Price{}
		for _, b := range got.Series.Bars {
			closes[i][b.Time.Unix()] = b.Trade.Close
		}
	}
	for h := session.LastHour; !h.Before(session.Open); h = h.Add(-time.Hour) {
		from, okFrom := closes[0][h.Unix()]
		to, okTo := closes[1][h.Unix()]
		if !okFrom || !okTo {
			continue
		}
		diff, err := marketdata.DifferenceOf(from, to)
		if err != nil {
			return nil, nil, err
		}
		return &marketdata.RollOffset{MeasuredAt: h.UTC(), FromClose: from, ToClose: to, Difference: diff, AvailableAt: available.UTC()}, flawed, nil
	}
	return nil, flawed, nil
}
