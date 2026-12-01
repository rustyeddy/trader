package emax

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The example is written against the public SDK alone: it must import nothing from
// Trader's private packages, or an outside worker could not be written the way it
// is. (The root package's parity test imports this one, not the other way round.)
func TestPackage_UsesOnlyThePublicSDK(t *testing.T) {
	const mod = "github.com/rustyeddy/trader/"
	public := map[string]bool{mod + "strategy": true, mod + "marketdata": true, mod + "num": true, mod + "indicators": true}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			if strings.HasPrefix(path, mod) {
				assert.True(t, public[path], "%s imports %s", name, path)
			}
		}
	}
}

func price(s string) num.Price { return num.MustParsePrice(s) }

func cfg() Config {
	return Config{Short: 2, Long: 4, StopPct: num.MustParseRate("0.01"), Tick: price("0.00001")}
}

func bar(instrument, close string) marketdata.Bar {
	c := price(close)
	return marketdata.Bar{Instrument: instrument, Mid: marketdata.OHLC{Open: c, High: c, Low: c, Close: c}}
}

func TestConfig_Validate(t *testing.T) {
	require.NoError(t, cfg().Validate())
	tests := []struct {
		name string
		edit func(*Config)
		want string
	}{
		{"short window", func(c *Config) { c.Short = 0 }, "windows must be > 0"},
		{"long window", func(c *Config) { c.Long = -1 }, "windows must be > 0"},
		{"short not below long", func(c *Config) { c.Short = 4 }, "must be less than"},
		{"no stop", func(c *Config) { c.StopPct = num.Rate{} }, "stop must be between"},
		{"stop of the whole price", func(c *Config) { c.StopPct = num.MustParseRate("1") }, "stop must be between"},
		{"no tick", func(c *Config) { c.Tick = num.Price{} }, "no price tick"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cfg()
			tt.edit(&c)
			assert.ErrorContains(t, c.Validate(), tt.want)
			_, err := New(c)
			assert.Error(t, err)
		})
	}
}

func TestOnBar_FeedsTheEMAWithTheClose(t *testing.T) {
	e := newEMA(3)
	_, ok := onBar(e, bar("X", "3"))
	assert.False(t, ok, "not seeded until a full window")
	_, ok = onBar(e, bar("X", "6"))
	assert.False(t, ok)
	v, ok := onBar(e, bar("X", "9"))
	require.True(t, ok)
	assert.Equal(t, 6.0, v, "seeded with the simple average of the first window")
	v, _ = onBar(e, bar("X", "10"))
	assert.Equal(t, 8.0, v, "then 2/(window+1) of the way to each close: 6 + 0.5*(10-6)")
}

func TestOnBars_FlipsByAClosingThenAnOpeningBar(t *testing.T) {
	s, err := New(cfg())
	require.NoError(t, err)
	step := func(close string) (actions []string) {
		orders, err := s.OnBars([]marketdata.Bar{bar("EURUSD", close)}, nil)
		require.NoError(t, err)
		for _, o := range orders {
			actions = append(actions, o.Action+" "+o.Direction)
		}
		return actions
	}

	for _, c := range []string{"1.1", "1.1", "1.1"} {
		assert.Empty(t, step(c), "the long EMA is not seeded yet")
	}
	assert.Equal(t, []string{"open long"}, step("1.2"), "short EMA above long: open long")
	assert.Empty(t, step("1.3"), "still long: nothing to say")
	assert.Equal(t, []string{"close "}, step("1.0"), "the trend turned: a close, with no direction")
	assert.Equal(t, []string{"open short"}, step("0.9"), "and the opposite open on the next bar")
}

func TestOnBars_AnOpenCarriesTheEntryAndAStopAWholeNumberOfTicksAway(t *testing.T) {
	s, err := New(cfg())
	require.NoError(t, err)
	var open []string
	var stops []num.Price
	for _, c := range []string{"1.1", "1.1", "1.1", "1.2"} {
		orders, err := s.OnBars([]marketdata.Bar{bar("EURUSD", c)}, nil)
		require.NoError(t, err)
		for _, o := range orders {
			open = append(open, o.Price.String())
			stops = append(stops, o.StopLoss)
		}
	}
	require.Equal(t, []string{"1.2"}, open, "reference price is the close")
	assert.Equal(t, price("1.188"), stops[0], "1% of 1.2 is 0.012, below a long")
}

// A close between two ticks (the mid of an odd spread) still gives a stop on a
// whole tick, rounded away from the entry: the engine refuses an off-tick stop.
func TestOnBars_AnEntryBetweenTicksGetsAStopOnAWholeTick(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closes []string
		stop   string
	}{
		{"long", []string{"1.1", "1.1", "1.1", "1.100035"}, "1.08903"},  // 1.089035, down
		{"short", []string{"1.2", "1.2", "1.2", "1.100035"}, "1.11104"}, // 1.111035, up
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(cfg())
			require.NoError(t, err)
			var stops []num.Price
			for _, c := range tc.closes {
				orders, err := s.OnBars([]marketdata.Bar{bar("EURUSD", c)}, nil)
				require.NoError(t, err)
				for _, o := range orders {
					stops = append(stops, o.StopLoss)
				}
			}
			require.Len(t, stops, 1)
			assert.Equal(t, price(tc.stop), stops[0])
		})
	}
}

func TestOnBars_EachInstrumentHasItsOwnState(t *testing.T) {
	s, err := New(cfg())
	require.NoError(t, err)
	// EURUSD trends up and GBPUSD stays flat, in the same groups.
	var got []string
	for _, c := range []string{"1.1", "1.1", "1.1", "1.2"} {
		orders, err := s.OnBars([]marketdata.Bar{bar("EURUSD", c), bar("GBPUSD", "1.3")}, nil)
		require.NoError(t, err)
		for _, o := range orders {
			got = append(got, o.Instrument+" "+o.Action)
		}
	}
	assert.Equal(t, []string{"EURUSD open"}, got)
}

func TestOnBars_AShortWhoseStopWouldExceedTheLargestPriceIsSkippedAndNotRetried(t *testing.T) {
	s, err := New(cfg())
	require.NoError(t, err)
	var asked []string
	// Falling closes near the ceiling: the short entry at 9950 has a stop 1% above, over 10000.
	for _, c := range []string{"9990", "9990", "9990", "9950", "9940"} {
		orders, err := s.OnBars([]marketdata.Bar{bar("X", c)}, nil)
		require.NoError(t, err)
		for _, o := range orders {
			asked = append(asked, o.Action+" "+o.Direction)
		}
	}
	assert.Empty(t, asked, "the open is skipped, and the signal is consumed, so it is not asked again on the next bar")
}

// Warm only feeds the EMAs: it takes no position and asks for nothing, and the
// first bar traded finds the EMAs seeded, as after the built-in EMAX's warm-up.
func TestWarm_SeedsTheEMAsAndTakesNoPosition(t *testing.T) {
	warm, err := New(cfg())
	require.NoError(t, err)
	cold, err := New(cfg())
	require.NoError(t, err)
	warm.Warm([]marketdata.Bar{bar("EURUSD", "1.0"), bar("EURUSD", "1.1"), bar("EURUSD", "1.2"), bar("EURUSD", "1.3")})

	first := []marketdata.Bar{bar("EURUSD", "1.4")}
	coldOrders, err := cold.OnBars(first, nil)
	require.NoError(t, err)
	warmOrders, err := warm.OnBars(first, nil)
	require.NoError(t, err)

	assert.Empty(t, coldOrders, "a cold worker has no signal on its first bar")
	require.Len(t, warmOrders, 1, "a warmed one trades the trend it was shown")
	assert.Equal(t, "open", warmOrders[0].Action)
	assert.Equal(t, "long", warmOrders[0].Direction)
}

// flip runs the closes of TestOnBars_FlipsByAClosingThenAnOpeningBar, handing the
// events of each bar with it, and returns what was asked on each traded bar: open
// long on 1.2, nothing on 1.3, the close on 1.0 and the short open on 0.9.
func flip(t *testing.T, events map[string][]strategy.Event) []string {
	t.Helper()
	s, err := New(cfg())
	require.NoError(t, err)
	var asked []string
	for _, c := range []string{"1.1", "1.1", "1.1", "1.2", "1.3", "1.0", "0.9"} {
		orders, err := s.OnBars([]marketdata.Bar{bar("EURUSD", c)}, events[c])
		require.NoError(t, err)
		var a string
		for _, o := range orders {
			a = o.Action + " " + o.Direction
		}
		asked = append(asked, a)
	}
	return asked[3:]
}

func ev(kind, action, cause string) strategy.Event {
	return strategy.Event{Kind: kind, Instrument: "EURUSD", Action: action, Cause: cause}
}

// Once Trader reports the position gone, the crossover asks for no close; the
// opposite open still waits for the next bar.
func TestOnBars_AReportedExitSkipsTheCloseAndKeepsTheOneBarWait(t *testing.T) {
	require.Equal(t, []string{"open long", "", "close ", "open short"}, flip(t, nil))
	for _, e := range []strategy.Event{
		ev(strategy.Filled, "close", "stop loss"),
		ev(strategy.Filled, "close", "take profit"),
		ev(strategy.Filled, "close", "margin closeout"),
		ev(strategy.Rejected, "open", "strategy"),
		ev(strategy.Cancelled, "open", "strategy"),
	} {
		t.Run(e.Kind+" "+e.Action+" "+e.Cause, func(t *testing.T) {
			for _, at := range []string{"1.3", "1.0"} {
				got := flip(t, map[string][]strategy.Event{at: {e}})

				assert.Equal(t, []string{"open long", "", "", "open short"}, got, "reported with the %s bar", at)
			}
		})
	}
}

// Events that do not mean the position is gone change nothing, nor does an event
// for an instrument EMAX has not seen.
func TestOnBars_EventsThatDoNotMeanFlatChangeNothing(t *testing.T) {
	other := ev(strategy.Filled, "close", "stop loss")
	other.Instrument = "GBPUSD"
	for _, e := range []strategy.Event{
		ev(strategy.Filled, "close", "strategy"),
		ev(strategy.Rejected, "close", "strategy"),
		ev(strategy.Accepted, "open", "strategy"),
		ev(strategy.Filled, "open", "strategy"),
		ev(strategy.Cancelled, "close", "stop loss"),
		other,
	} {
		got := flip(t, map[string][]strategy.Event{"1.3": {e}})

		assert.Equal(t, []string{"open long", "", "close ", "open short"}, got, "%+v", e)
	}
}

// The exit is about the position EMAX last opened: a stop reported before the open
// does not skip the later close.
func TestOnBars_TheNextOpenEndsTheExitedState(t *testing.T) {
	got := flip(t, map[string][]strategy.Event{"1.2": {ev(strategy.Filled, "close", "stop loss")}})

	assert.Equal(t, []string{"open long", "", "close ", "open short"}, got)
}

// asked runs a fresh strategy over the closes and returns what it asked on each
// bar: "-" for nothing, else the action and direction.
func asked(t *testing.T, closes ...string) []string {
	t.Helper()
	s, err := New(cfg())
	require.NoError(t, err)
	var got []string
	for _, c := range closes {
		orders, err := s.OnBars([]marketdata.Bar{bar("X", c)}, nil)
		require.NoError(t, err)
		a := "-"
		for _, o := range orders {
			a = o.Action + " " + o.Direction
		}
		got = append(got, a)
	}
	return got
}

// A skipped open leaves nothing to close, with no event to say so: the next
// crossover asks for no close, and the opposite open still follows one bar later.
// The skipped open is not retried. The same series as the built-in EMAX's test.
func TestOnBars_ASkippedOpenIsNotClosedAtTheNextCrossover(t *testing.T) {
	t.Run("the first signal", func(t *testing.T) {
		got := asked(t, "9990", "9990", "9990", "9950", "9940", "9990", "9999", "9999", "9999")

		assert.Equal(t, []string{"-", "-", "-", "-", "-", "-", "open long", "-", "-"}, got)
	})
	t.Run("the open after a reversal", func(t *testing.T) {
		got := asked(t, "9900", "9910", "9920", "9930", "9960", "9920", "9910", "9990", "9999", "9999")

		assert.Equal(t, []string{"-", "-", "-", "open long", "-", "-", "close ", "-", "-", "open long"}, got)
	})
}

// An open and its protective stop can fill on one bar: Trader reports both, in
// that order, and EMAX ends up knowing it is flat.
func TestOnBars_AnOpenAndItsStopFilledOnTheSameBar(t *testing.T) {
	got := flip(t, map[string][]strategy.Event{"1.3": {
		ev(strategy.Filled, "open", "strategy"),
		ev(strategy.Filled, "close", "stop loss"),
	}})

	assert.Equal(t, []string{"open long", "", "", "open short"}, got)
}
