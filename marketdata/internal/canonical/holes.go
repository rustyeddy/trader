package canonical

import (
	"bufio"
	"bytes"
	_ "embed" // knownHolesCSV
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// knownHolesCSV is the reviewed list of runs of bars a provider does not have
// (known-provider-holes-v3). See the file's own header for what belongs in it.
//
//go:embed known_holes.csv
var knownHolesCSV []byte

// hole is one run [start, end) of missing bars of a series.
type hole struct{ start, end time.Time }

type holeKey struct {
	source, instrument string
	interval           Interval
}

// holes maps a series to its runs, sorted by start and not overlapping.
var holes = sync.OnceValues(func() (map[holeKey][]hole, error) { return parseHoles(knownHolesCSV) })

// parseHoles reads the list: comment lines starting with '#', one header line, then
// source,instrument,interval,start,end. It is strict, since a wrong entry would
// silently excuse a real gap: every field must be present, the interval supported,
// the times UTC and on the interval's boundary, start before end, lines sorted, and
// no run overlapping another of the same series.
func parseHoles(data []byte) (map[holeKey][]hole, error) {
	out := map[holeKey][]hole{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	var prev string
	sawHeader := false
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !sawHeader {
			if line != "source,instrument,interval,start,end" {
				return nil, fmt.Errorf("known holes line %d: want the header source,instrument,interval,start,end", n)
			}
			sawHeader = true
			continue
		}
		f := strings.Split(line, ",")
		if len(f) != 5 {
			return nil, fmt.Errorf("known holes line %d: want 5 fields, got %d", n, len(f))
		}
		for _, v := range f {
			if v == "" || v != strings.TrimSpace(v) {
				return nil, fmt.Errorf("known holes line %d: an empty or padded field", n)
			}
		}
		interval := Interval(f[2])
		if !interval.Valid() {
			return nil, fmt.Errorf("known holes line %d: interval %q is not h1 or d1", n, f[2])
		}
		start, err := parseTime(f[3])
		if err != nil {
			return nil, fmt.Errorf("known holes line %d: start: %w", n, err)
		}
		end, err := parseTime(f[4])
		if err != nil {
			return nil, fmt.Errorf("known holes line %d: end: %w", n, err)
		}
		if !end.After(start) {
			return nil, fmt.Errorf("known holes line %d: the end is not after the start", n)
		}
		if err := holeBounds(interval, start, end); err != nil {
			return nil, fmt.Errorf("known holes line %d: %w", n, err)
		}
		if prev != "" && line <= prev {
			return nil, fmt.Errorf("known holes line %d: not sorted after the line before it", n)
		}
		prev = line
		k := holeKey{source: f[0], instrument: f[1], interval: interval}
		if rs := out[k]; len(rs) > 0 && start.Before(rs[len(rs)-1].end) {
			return nil, fmt.Errorf("known holes line %d: overlaps the run before it", n)
		}
		out[k] = append(out[k], hole{start, end})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !sawHeader {
		return nil, fmt.Errorf("known holes: no header")
	}
	return out, nil
}

// holeBounds checks that a run's start and end are both bar opens of one calendar:
// interval boundaries of the FX calendar (Aligned), or, for D1, both US equity
// session opens (USEquitySessionAt), where a trade-price series' daily bars open.
func holeBounds(i Interval, start, end time.Time) error {
	fx := true
	for _, t := range []time.Time{start, end} {
		ok, err := Aligned(i, t)
		if err != nil {
			return err
		}
		fx = fx && ok
	}
	if fx {
		return nil
	}
	if i == D1 {
		_, serr := USEquitySessionAt(start)
		_, eerr := USEquitySessionAt(end)
		if serr == nil && eerr == nil {
			return nil
		}
	}
	return fmt.Errorf("%s and %s are not both %s bar opens of one calendar", start.Format(time.RFC3339), end.Format(time.RFC3339), string(i))
}

// KnownHolesIn returns the runs on the list for the series that overlap [from, to),
// each cut to it, in time order, as KnownHole gaps. Bars counts the bars each
// holds under the series' calendar: the sessions of the named trade calendar for
// a trade-price series, or the FX calendar's bars for quote data, whose calendar
// is "". Another name is ErrUnknownCalendar. An unknown series has none.
func KnownHolesIn(source, instrument string, i Interval, calendar string, from, to time.Time) ([]Gap, error) {
	if calendar != "" {
		// Refuse an unknown name even when no run overlaps the range.
		if _, _, err := TradeCalendarSpan(calendar); err != nil {
			return nil, err
		}
	}
	m, err := holes()
	if err != nil {
		return nil, fmt.Errorf("canonical: known holes: %w", err)
	}
	// Every bar of a past run is available; the count must only not stop early.
	always := time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)
	var gaps []Gap
	for _, r := range m[holeKey{source: source, instrument: instrument, interval: i}] {
		start, end := maxTime(r.start, from.UTC()), minTime(r.end, to.UTC())
		if !start.Before(end) {
			continue
		}
		var n int
		if calendar != "" {
			n, err = CountTradeExpected(calendar, PolicyUSEquityCloseV2, start, end, always, nil)
		} else {
			n, err = CountExpected(i, start, end, always, nil)
		}
		if err != nil {
			return nil, err
		}
		if n > 0 {
			gaps = append(gaps, Gap{Start: start, End: end, Bars: n, Closure: KnownHole})
		}
	}
	return gaps, nil
}

// OverlapsKnownHole reports whether a run on the list for the series overlaps
// [from, to). It counts no bars, so it needs no calendar.
func OverlapsKnownHole(source, instrument string, i Interval, from, to time.Time) (bool, error) {
	m, err := holes()
	if err != nil {
		return false, fmt.Errorf("canonical: known holes: %w", err)
	}
	for _, r := range m[holeKey{source: source, instrument: instrument, interval: i}] {
		if maxTime(r.start, from.UTC()).Before(minTime(r.end, to.UTC())) {
			return true, nil
		}
	}
	return false, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// InKnownHole reports whether the bar of the series that would open at open lies in a
// run the provider is known not to have. The series is named by its source (for
// example "oanda"), instrument and interval; an unknown series has no holes. The
// list is embedded and checked when first used: a list that does not parse is a
// build defect, reported as an error here.
func InKnownHole(source, instrument string, i Interval, open time.Time) (bool, error) {
	m, err := holes()
	if err != nil {
		return false, fmt.Errorf("canonical: known holes: %w", err)
	}
	rs := m[holeKey{source: source, instrument: instrument, interval: i}]
	t := open.UTC()
	// The first run that ends after t is the only one that can contain it.
	k := sort.Search(len(rs), func(j int) bool { return rs[j].end.After(t) })
	return k < len(rs) && !t.Before(rs[k].start), nil
}
