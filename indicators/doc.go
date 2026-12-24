// Package indicators is Trader's streaming indicators: EMA, SMA, ATR,
// WilderATR, ADX, RSI, RollingStdDev, ZScore and Efficiency, concrete types with no
// common interface. Trader's own strategies, its scanners and studies, and external
// strategies (examples/emax) all use these, so they all compute the same numbers.
//
// Each is built with NewX(period) and advanced one sample at a time with Update;
// Ready says whether it has seen enough samples, and Value is meaningful only once
// it has. Update rejects a NaN or infinite sample with ErrNonFiniteSample and
// leaves the indicator unchanged. Replaying the same samples through a fresh
// indicator gives bit-identical values.
//
// The samples are float64, analytical values (num.Price.Float64 converts a price,
// ADR-045). ATR, WilderATR and ADX are the exceptions: they take a bar's high, low
// and close as num.Price, keep true ranges (and ADX its directional moves) exact,
// and convert to float64 after that (see each type).
//
// EMA is seeded with the simple average of its first Period samples and then
// follows value += alpha*(sample-value), alpha = 2/(Period+1). ATR is the simple
// average of the last Period true ranges, not Wilder-smoothed; WilderATR is the
// smoothed one, seeded with that same average and then following
// value = ((Period-1)*value + TR)/Period. RSI is Wilder's, and so is ADX, which
// smooths true range, directional movement and DX, each seeded with the mean of its
// first Period samples, and is first ready on bar 2*Period.
// SMA, RollingStdDev (population) and ZScore share one rolling window that
// includes the sample just supplied; ZScore has no value when the window has zero
// variance.
//
// Efficiency is how straight the path of the last Period changes in close was, on
// log prices (NewLogEfficiency) or raw ones (NewPriceEfficiency); it has no value
// when the closes in its window are all the same.
//
// # Known gaps
//
// Each type can be told that observations are missing between two samples:
// NoteGap() before the Update that follows them, and Gaps reports whether the current
// value is within the reach of a gap, and how many Updates ago the latest closed
// (GapSpan, which also has the rules for a note). It is a mark beside the value, never
// a change to it: Update, Ready and Value give the same results whether or not a gap
// is noted, the indicator is never reset and no sample is made up. The number of
// missing observations is not kept: the run's gap list has it.
//
// A finite window is marked while the gap's closing transition is inside the window the
// value is computed from, counted in Updates from the closing sample: Period-1 for SMA,
// RollingStdDev and ZScore, Period for ATR and Efficiency. That is window membership,
// not a promise about the arithmetic: a running sum can keep rounding error from a
// sample that has left the window. A recursive type can retain influence of the history
// before a gap indefinitely, so its reach is a reporting horizon and not an accuracy
// guarantee: 3*Period for EMA, 5*Period for WilderATR and RSI, 7*Period for ADX
// (approved cutoffs). Once a gap has closed, an unset mark means the horizon has elapsed,
// not that the value is accurate. The smoothed averages keep a weight that falls with the horizon (stated
// with each type), but RSI and ADX are ratios of them, and after a quiet market the old
// level can stay for as long as it lasts. Gaps.Since gives the exact distance for a
// threshold of a caller's own.
//
// In a backtest the replay tells a strategy of gaps if it implements the root
// package's optional gapAware, and EMAX notes them on its EMAs. A remote strategy is told
// if it asks (WithGaps in package strategy), and can then call NoteGap on its indicators. One
// in a scanner or a study is not told: it reports no gaps unless its caller calls NoteGap.
//
// The package knows nothing of strategies, brokers, accounts or services, and a
// test keeps it so. It is not a framework: there is no registry or factory, and a
// new indicator is a new type here when a strategy needs it.
package indicators
