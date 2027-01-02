package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/marketdata/internal/canonical"
	"github.com/rustyeddy/trader/num"
)

// MissingDay is a CME trade date with no daily bar because hourly bars of its
// session are missing.
type MissingDay struct {
	// TradeDate is the date, YYYY-MM-DD.
	TradeDate string
	// Missing counts the expected hours that have no good bar, of Expected.
	Missing, Expected int
}

// DailyBuild is what one BuildDaily came to.
type DailyBuild struct {
	// HourlyVersion is the version of the h1 series the bars were computed from.
	HourlyVersion string
	// Version is the d1 series' version after the build and PreviousVersion the
	// one before (canonical.PublishVersion). They are equal when the build was
	// already the current version, and Version is empty when nothing was
	// published.
	Version, PreviousVersion string
	// Months are the partitions of the version current after the build, in order;
	// empty when nothing was published.
	Months []Result
	// Missing are the trade dates with no bar, in order.
	Missing []MissingDay
}

// dailyRefusal is ErrNotPublished for a BuildDaily that wrote nothing: it says
// why, which ErrNotPublished's own text (about a snapshot) would not.
type dailyRefusal string

func (e dailyRefusal) Error() string { return "service: nothing published: " + string(e) }

// Is makes errors.Is(err, ErrNotPublished) true.
func (e dailyRefusal) Is(target error) bool { return target == ErrNotPublished }

// mergeBars is one bar of a non-empty run of trade bars of one instrument in
// ascending order: the time, instrument and open of the first, the highest high,
// the lowest low, the close and availability of the last, and the summed volume.
// It knows nothing of trade dates or calendars: the caller chooses the run. An
// empty run, or a volume that overflows, is an error.
func mergeBars(bars []marketdata.Bar) (marketdata.Bar, error) {
	if len(bars) == 0 {
		return marketdata.Bar{}, fmt.Errorf("%w: no bars to merge", ErrInvalidRequest)
	}
	first := bars[0]
	out := marketdata.Bar{Instrument: first.Instrument, Time: first.Time, AvailableAt: first.AvailableAt,
		Volume: first.Volume, Trade: first.Trade}
	for _, b := range bars[1:] {
		if b.Volume > math.MaxInt64-out.Volume {
			return marketdata.Bar{}, fmt.Errorf("%w: the volume of the bars from %s overflows", marketdata.ErrInvalidBar,
				first.Time.UTC().Format(time.RFC3339))
		}
		out.Volume += b.Volume
		out.Trade.High = num.Max(out.Trade.High, b.Trade.High)
		out.Trade.Low = num.Min(out.Trade.Low, b.Trade.Low)
		out.Trade.Close = b.Trade.Close
		out.AvailableAt = b.AvailableAt
	}
	return out, nil
}

// BuildDaily computes the daily bars of a futures contract (source databento)
// from its published h1 series and publishes them as a new version of the d1
// series (ADR-103 section 8).
//
// Each CME trade date has one bar (mergeBars of its hourly bars), which opens
// when the session opens and is available when the session's last expected hour
// is (canonical.PolicyCMESessionCloseV1). A trade date from that of the first
// hourly bar to that of the last that lacks an expected hour gets no bar and is
// listed in DailyBuild.Missing; the others are published. A bad hourly record is
// a missing hour. A bar is in the file of the UTC month its opening time is in,
// and there is one file per month of the hourly version, also with no bar.
//
// The files carry the hourly series' description, the version they were computed
// from (a load marks them stale once another is published), and each month the
// raw fingerprint of the hourly month. Every month of the hourly version must be
// readable, from the build in force and of one series; otherwise, and with no
// published h1 series, the error is ErrNotPublished and nothing is written. A
// build that would change nothing publishes no version. builtAt is provenance
// and names the version.
func BuildDaily(ctx context.Context, instrument string, builtAt time.Time) (DailyBuild, error) {
	if err := ctx.Err(); err != nil {
		return DailyBuild{}, err
	}
	id := seriesID{sourceDatabento, instrument, string(canonical.D1)}
	profile, ok := profileOf(id)
	if !ok {
		return DailyBuild{}, fmt.Errorf("%w: %s %s %s", ErrUnsupportedSeries, id.source, id.instrument, id.interval)
	}
	parsed, err := marketdata.ParseFuturesContract(instrument)
	if err != nil {
		return DailyBuild{}, err
	}
	contract := canonical.CMEContract{Year: parsed.Year, Month: parsed.Month}

	from, err := canonical.Current(id.source, id.instrument, canonical.D1)
	if err != nil {
		return DailyBuild{}, err
	}
	hourly, err := canonical.Current(id.source, id.instrument, canonical.H1)
	if err != nil {
		return DailyBuild{}, err
	}
	out := DailyBuild{HourlyVersion: hourly.Version}
	months, err := hourlyMonths(ctx, hourly)
	if err != nil {
		return out, err
	}

	days := map[time.Time][]marketdata.Bar{} // the hourly bars of each trade date
	var firstDate, lastDate time.Time
	for _, f := range months {
		for _, b := range f.Bars {
			date, err := canonical.CMEEquityIndexTradeDate(contract, b.Time)
			if err != nil {
				return out, err
			}
			if firstDate.IsZero() {
				firstDate = date
			}
			lastDate = date
			days[date] = append(days[date], b)
		}
	}

	meta := *months[0].Meta.Trade
	meta.DerivedFrom = canonical.Derivation{Interval: string(canonical.H1), Version: hourly.Version}
	files := make([]canonical.File, len(months))
	index := map[[2]int]int{} // the file of a year and month
	for i, f := range months {
		trade := meta
		files[i] = canonical.File{
			Key: canonical.Key{Source: id.source, Symbol: id.instrument, Interval: canonical.D1, Year: f.Key.Year, Month: f.Key.Month},
			Meta: canonical.Meta{RawFingerprint: f.Meta.RawFingerprint, BuilderVersion: TradeBuilderVersion,
				ValidatorVersion: TradeValidatorVersion, AvailabilityPolicy: profile.policy, BuiltAt: builtAt.UTC(), Trade: &trade},
		}
		index[[2]int{f.Key.Year, int(f.Key.Month)}] = i
	}

	for date := firstDate; !firstDate.IsZero() && !date.After(lastDate); date = date.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		session, err := canonical.CMEEquityIndexSession(contract, date.Year(), date.Month(), date.Day())
		if errors.Is(err, canonical.ErrNonSession) {
			continue
		}
		if err != nil {
			return out, err
		}
		expected := 0
		for h := session.Open; !h.After(session.LastHour); h = h.Add(time.Hour) {
			ok, err := canonical.CMEEquityIndexExpected(contract, h)
			if err != nil {
				return out, err
			}
			if ok {
				expected++
			}
		}
		// The bars of a published file are distinct expected hours, so as many of
		// them as are expected are all of them.
		run := days[date]
		if len(run) < expected {
			out.Missing = append(out.Missing, MissingDay{TradeDate: date.Format(time.DateOnly),
				Missing: expected - len(run), Expected: expected})
			continue
		}
		bar, err := mergeBars(run)
		if err != nil {
			return out, err
		}
		bar.Time, bar.AvailableAt = session.Open, session.LastHour.Add(time.Hour)
		open := bar.Time.UTC()
		i, ok := index[[2]int{open.Year(), int(open.Month())}]
		if !ok {
			return out, fmt.Errorf("%w: the h1 series has no month for the session opening %s", canonical.ErrMalformedData,
				open.Format(time.RFC3339))
		}
		files[i].Bars = append(files[i].Bars, bar)
	}

	pub, err := canonical.PublishVersion(ctx, from, files, meta.SnapshotFingerprint, builtAt)
	if err != nil {
		return out, err
	}
	out.Version, out.PreviousVersion = pub.Version, pub.Previous
	for i, f := range files {
		out.Months = append(out.Months, Result{
			Source: id.source, Instrument: id.instrument, Interval: id.interval, Year: f.Key.Year, Month: f.Key.Month,
			Path: pub.Paths[i], Action: Action(pub.Outcomes[i]), Good: len(f.Bars),
		})
	}
	return out, nil
}

// hourlyMonths reads every month of a resolved h1 series for BuildDaily. A
// series that is not published, or with a month that cannot be read, is not in
// force or is of another series than the first, is ErrNotPublished. Bad records
// are no reason: those hours are simply missing.
func hourlyMonths(ctx context.Context, hourly canonical.Series) ([]canonical.File, error) {
	if hourly.Version == "" {
		return nil, dailyRefusal("there is no published h1 series: build the h1 series first")
	}
	keys, err := hourly.Months()
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, dailyRefusal("the published h1 series has no month: build the h1 series first")
	}
	files := make([]canonical.File, 0, len(keys))
	for _, k := range keys {
		name := fmt.Sprintf("%04d-%02d", k.Year, int(k.Month))
		f, err := hourly.Read(ctx, k)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err != nil {
			return nil, dailyRefusal(fmt.Sprintf("h1 %s cannot be read: %s", name, firstLine(err)))
		}
		if f.Meta.Trade == nil {
			return nil, dailyRefusal(fmt.Sprintf("h1 %s is not a trade-price file", name))
		}
		if reason := staleReason(k, f.Meta); reason != "" {
			return nil, dailyRefusal(fmt.Sprintf("h1 %s is stale: %s", name, reason))
		}
		if len(files) > 0 {
			if diff := seriesDifference(files[0].Meta, f.Meta); diff != "" {
				return nil, dailyRefusal(fmt.Sprintf("h1 %s differs from the first month in %s", name, diff))
			}
		}
		files = append(files, f)
	}
	return files, nil
}
