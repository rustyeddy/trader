package trader

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	remotestrat "github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteStrategy_OnBars(t *testing.T) {
	ctx := context.Background()
	bars := []marketdata.Bar{{Instrument: "EURUSD", Volume: 1}}

	t.Run("an empty answer is no orders and no error", func(t *testing.T) {
		w := startWorker(t, workerOpts{})
		r := w.remote("remote")

		assert.Equal(t, "remote", r.name())
		require.NoError(t, r.init())
		for range 2 {
			orders, err := r.onBars(ctx, bars)
			require.NoError(t, err)
			assert.Empty(t, orders)
		}
		assert.Len(t, w.finish(), 2, "the worker saw both groups")
	})
	t.Run("a dead worker is an error", func(t *testing.T) {
		w := startWorker(t, workerOpts{dropOn: 2})
		r := w.remote("remote")

		_, err := r.onBars(ctx, bars)
		require.NoError(t, err, "the first group was answered")
		orders, err := r.onBars(ctx, bars)
		assert.Error(t, err)
		assert.Empty(t, orders)
	})
}

func TestToOrder(t *testing.T) {
	at := testStart
	req := remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000), StopLoss: px(109000)}

	t.Run("an open maps every field it may carry and nothing else", func(t *testing.T) {
		q := req
		q.Type, q.TakeProfit = "limit", px(112000)
		o, err := toOrder(q, at)
		require.NoError(t, err)
		assert.Equal(t, &order{
			instrument: "EURUSD", action: open, direction: long, orderType: limitOrder,
			price: px(110000), stopLoss: px(109000), takeProfit: px(112000), Time: at,
		}, o)
		assert.Empty(t, o.id)
		assert.Empty(t, o.accountID)
		assert.True(t, o.decidedAt.IsZero(), "the trader stamps these, the worker never does")
		assert.Zero(t, o.units)
		assert.Equal(t, stateRequested, o.state)
	})
	t.Run("an empty type is a market order", func(t *testing.T) {
		o, err := toOrder(req, at)
		require.NoError(t, err)
		assert.Equal(t, marketOrder, o.orderType)
	})
	t.Run("an open maps its trail", func(t *testing.T) {
		q := req
		q.Trail = px(500)
		o, err := toOrder(q, at)
		require.NoError(t, err)
		assert.Equal(t, px(500), o.trail)
	})
	t.Run("an amend maps its stop and trail and nothing else", func(t *testing.T) {
		o, err := toOrder(remotestrat.Order{Instrument: "EURUSD", Action: "amend", StopLoss: px(109500), Trail: px(300)}, at)
		require.NoError(t, err)
		assert.Equal(t, &order{
			instrument: "EURUSD", action: amend, orderType: marketOrder,
			stopLoss: px(109500), trail: px(300), Time: at,
		}, o)
	})
	t.Run("an amend with a take profit is refused", func(t *testing.T) {
		_, err := toOrder(remotestrat.Order{Instrument: "EURUSD", Action: "amend", StopLoss: px(109500), TakeProfit: px(112000)}, at)
		require.ErrorIs(t, err, errInvalidOrder)
		assert.ErrorContains(t, err, "carries no take profit")
	})
	t.Run("a close needs no direction, price or stop", func(t *testing.T) {
		o, err := toOrder(remotestrat.Order{Instrument: "EURUSD", Action: "close"}, at)
		require.NoError(t, err)
		assert.Equal(t, close, o.action)
		assert.Equal(t, noDirection, o.direction)
	})
	t.Run("what the trader's own validation refuses is refused", func(t *testing.T) {
		tests := []struct {
			name string
			edit func(*remotestrat.Order)
			want string
		}{
			{"missing stop", func(q *remotestrat.Order) { q.StopLoss = num.Price{} }, "stop loss"},
			{"missing price", func(q *remotestrat.Order) { q.Price = num.Price{} }, "reference price"},
			{"limit stop on the wrong side", func(q *remotestrat.Order) { q.Type, q.StopLoss = "limit", px(111000) }, "not beyond"},
			{"open without a direction", func(q *remotestrat.Order) { q.Direction = "" }, "direction"},
			{"open without an instrument", func(q *remotestrat.Order) { q.Instrument = "" }, "instrument"},
			{"close with a direction", func(q *remotestrat.Order) { q.Action, q.StopLoss = "close", num.Price{} }, "direction"},
			{"unsupported action", func(q *remotestrat.Order) { q.Action = "frobnicate" }, `unsupported action "frobnicate"`},
			{"amend with a direction", func(q *remotestrat.Order) { q.Action, q.Price = "amend", num.Price{} }, "amend takes no direction"},
			{"trail on a reduce", func(q *remotestrat.Order) {
				q.Action, q.Direction, q.StopLoss, q.Trail = "reduce", "", num.Price{}, px(500)
			}, "only an open or an amend carries one"},
			{"no action", func(q *remotestrat.Order) { q.Action = "" }, "unsupported action"},
			{"unknown direction", func(q *remotestrat.Order) { q.Direction = "sideways" }, "unknown direction"},
			{"unknown type", func(q *remotestrat.Order) { q.Type = "iceberg" }, "unknown order type"},
			{"limit order without a price", func(q *remotestrat.Order) { q.Type, q.Price = "limit", num.Price{} }, "price"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				q := req
				tt.edit(&q)
				_, err := toOrder(q, at)
				assert.ErrorContains(t, err, tt.want)
			})
		}
	})
	t.Run("an order without the bar's time is refused", func(t *testing.T) {
		_, err := toOrder(req, time.Time{})
		assert.ErrorContains(t, err, "time")
	})
}

func TestToOrders(t *testing.T) {
	t1, t2 := testStart, testStart.Add(time.Hour)
	avail := t2.Add(time.Hour) // bars of different opening times, available together
	bars := []marketdata.Bar{
		{Instrument: "EURUSD", Time: t1, AvailableAt: avail},
		{Instrument: "GBPUSD", Time: t2, AvailableAt: avail},
	}
	good := remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000), StopLoss: px(109000)}

	t.Run("none is none", func(t *testing.T) {
		orders, err := toOrders(nil, bars)
		require.NoError(t, err)
		assert.Empty(t, orders)
	})
	t.Run("keeps the worker's order and takes each time from its instrument's bar", func(t *testing.T) {
		gbp := good
		gbp.Instrument = "GBPUSD"
		orders, err := toOrders([]remotestrat.Order{gbp, good, {Instrument: "EURUSD", Action: "close"}}, bars)
		require.NoError(t, err)
		require.Len(t, orders, 3)
		assert.Equal(t, []string{"GBPUSD", "EURUSD", "EURUSD"}, []string{orders[0].instrument, orders[1].instrument, orders[2].instrument})
		assert.Equal(t, t2, orders[0].Time)
		assert.Equal(t, t1, orders[1].Time)
	})
	t.Run("an instrument outside the group is not refused; it takes the time the group became available", func(t *testing.T) {
		other := good
		other.Instrument = "USDJPY"
		orders, err := toOrders([]remotestrat.Order{other}, bars)
		require.NoError(t, err)
		require.Len(t, orders, 1)
		assert.Equal(t, avail, orders[0].Time, "not the opening time of some other instrument's bar")
	})
	t.Run("one bad order fails them all and names it", func(t *testing.T) {
		bad := good
		bad.StopLoss = num.Price{}
		orders, err := toOrders([]remotestrat.Order{good, bad}, bars)
		assert.ErrorContains(t, err, "requested order 2 (open EURUSD)")
		assert.Nil(t, orders, "the valid first order is not returned either")
	})
}

func TestRemoteStrategy_Feedback(t *testing.T) {
	ctx := context.Background()
	bars := []marketdata.Bar{{Instrument: "EURUSD", Time: testStart, AvailableAt: testStart}}
	at := testStart
	broker := &order{id: "t-2", instrument: "EURUSD", action: close, direction: long, reason: reasonStopLoss, fillPrice: px(109000)}

	reqs := []remotestrat.Order{{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000), StopLoss: px(109000), Ref: "entry"}}
	w := startWorker(t, workerOpts{decide: func(n int, _ []marketdata.Bar, _ []remotestrat.Event) ([]remotestrat.Order, error) {
		if n == 1 {
			return reqs, nil
		}
		return nil, nil
	}})
	r := w.remote("remote")

	orders, err := r.onBars(ctx, bars) // the worker asks for an order labelled "entry"
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "entry", r.refs[orders[0]], "the adapter remembers the label of the order it made")

	// The trader hands over what happened; it goes with the next group.
	r.feedback([]feedbackEvent{
		{orders[0], orderEvent{state: stateSubmitted, time: at}},
		{orders[0], orderEvent{state: stateFilled, time: at}},
		{broker, orderEvent{state: stateFilled, time: at}},
	})
	assert.Len(t, r.pending, 3)
	assert.Empty(t, r.refs, "a filled order's label is forgotten")

	_, err = r.onBars(ctx, bars)
	require.NoError(t, err)
	assert.Empty(t, r.pending, "sent once")
	_, err = r.onBars(ctx, bars)
	require.NoError(t, err)
	w.finish()

	require.Len(t, w.events, 3)
	assert.Empty(t, w.events[0], "nothing before the first order")
	require.Len(t, w.events[1], 3)
	assert.Empty(t, w.events[2], "not repeated")
	assert.Equal(t, []string{"accepted", "filled", "filled"}, []string{w.events[1][0].Kind, w.events[1][1].Kind, w.events[1][2].Kind})
	assert.Equal(t, "entry", w.events[1][0].Ref)
	assert.Equal(t, "entry", w.events[1][1].Ref)
	assert.Empty(t, w.events[1][2].Ref, "the broker's own stop was not the worker's order")
	assert.Equal(t, "stop loss", w.events[1][2].Cause)
}

// stopScript is a worker that asks for the orders given for each group (from 1)
// and ignores what it is told, so a test decides exactly what reaches the trader.
func stopScript(orders map[int][]remotestrat.Order) workerOpts {
	return workerOpts{decide: func(n int, _ []marketdata.Bar, _ []remotestrat.Event) ([]remotestrat.Order, error) {
		return orders[n], nil
	}}
}

// stopBars is hourly EURUSD mid bars, one a group, from open, high, low and close
// in points.
func stopBars(ohlc ...[4]int64) marketdata.Series {
	t0 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	s := marketdata.Series{Source: "oanda", Instrument: "EURUSD", Interval: "h1"}
	for i, p := range ohlc {
		at := t0.Add(time.Duration(i) * time.Hour)
		s.Bars = append(s.Bars, marketdata.Bar{
			Instrument: "EURUSD", Time: at, AvailableAt: at.Add(time.Hour), Volume: 100,
			Mid: marketdata.OHLC{Open: px(p[0]), High: px(p[1]), Low: px(p[2]), Close: px(p[3])},
		})
	}
	return s
}

// mirror reflects a long script into the short one about 1.10000: a price p
// becomes 2.20000 - p, so a bar's high becomes its low, a stop below an entry one
// above it, and a trail, a distance, stays as it is. long returns the script
// unchanged.
type mirror bool

func (short mirror) p(points int64) int64 {
	if short {
		return 220000 - points
	}
	return points
}

func (short mirror) px(points int64) num.Price { return px(short.p(points)) }

func (short mirror) bars(ohlc ...[4]int64) marketdata.Series {
	out := make([][4]int64, len(ohlc))
	for i, b := range ohlc {
		out[i] = [4]int64{short.p(b[0]), short.p(b[1]), short.p(b[2]), short.p(b[3])}
		if short {
			out[i][1], out[i][2] = out[i][2], out[i][1]
		}
	}
	return stopBars(out...)
}

func (short mirror) direction() string {
	if short {
		return "short"
	}
	return "long"
}

// runStops runs the bars with the scripted worker, journaled, and returns the
// journal, what the worker was told with each group, and the run's error.
func runStops(t *testing.T, bars marketdata.Series, orders map[int][]remotestrat.Order) ([]line, [][]remotestrat.Event, error) {
	t.Helper()
	captureLogs(t)
	w := startWorker(t, stopScript(orders))
	var buf bytes.Buffer
	_, err := RunSeriesWith(context.Background(), RunOptions{Remote: w.client(), Journal: &buf}, "stops", time.Time{}, bars)
	w.finish()
	return readJournal(t, &buf), w.events, err
}

// told is every event of every group as "group: kind action cause ref", with
// " @price" for a fill that has one and " (reason)" for a refusal.
func told(groups [][]remotestrat.Event) []string {
	var out []string
	for i, events := range groups {
		for _, e := range events {
			s := fmt.Sprintf("%d: %s %s %s %s", i+1, e.Kind, e.Action, e.Cause, e.Ref)
			if !e.Price.IsZero() {
				s += " @" + e.Price.String()
			}
			if e.Reason != "" {
				s += " (" + e.Reason + ")"
			}
			out = append(out, s)
		}
	}
	return out
}

// stopHistory is the protective stop's journal: each line's state and reason, and
// its fill price when it filled.
func stopHistory(lines []line) []string {
	var out []string
	stop := 0
	for _, l := range lines {
		if l.str("cause") == "stop loss" && l.str("state") == "requested" {
			stop = int(l["order"].(float64))
		}
		if stop == 0 || int(l["order"].(float64)) != stop {
			continue
		}
		s := l.str("state")
		if r := l.str("reason"); r != "" {
			s += " " + r
		}
		if f := l.str("fill_price"); f != "" {
			s += " @" + f
		}
		out = append(out, s)
	}
	return out
}

// The whole path a worker manages a stop by: an open with a trail, an amend that
// tightens the stop to a level inside the bar it was decided on, an amend that
// shortens the trail, and the exit at the level the trail took it to, for a long
// and its mirror image, a short.
func TestRemoteStrategy_TrailAndAmendEndToEnd(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			bars := m.bars(
				[4]int64{110000, 110050, 109950, 110000}, // 1: the worker opens, stop 1.09000, trail 0.00500
				[4]int64{110000, 110200, 109850, 110100}, // 2: fills at the open; the stop trails to 1.10200 - 0.00500
				[4]int64{110100, 110300, 110000, 110200}, // 3: 1.09900, from the amend on 2, holds although 2's low was under it
				[4]int64{110200, 110600, 110150, 110500}, // 4: the trail, shortened on 3 to 0.00200, takes the stop to 1.10400
				[4]int64{110450, 110500, 110300, 110350}, // 5: through 1.10400: out at the stop
				[4]int64{110350, 110400, 110300, 110350}, // 6
			)
			lines, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {{Instrument: "EURUSD", Action: "open", Direction: m.direction(), Price: m.px(110000), StopLoss: m.px(109000), Trail: px(500), Ref: "entry"}},
				2: {{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(109900), Ref: "tighten"}},
				3: {{Instrument: "EURUSD", Action: "amend", Trail: px(200), Ref: "trail"}},
			})
			require.NoError(t, err)

			// The worker is told every outcome, each with the group after its request.
			assert.Equal(t, []string{
				"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
				"3: accepted amend strategy tighten", "3: filled amend strategy tighten",
				"4: accepted amend strategy trail", "4: filled amend strategy trail",
				"5: filled close stop loss  @" + m.px(110400).String(),
			}, told(events))

			// The journal rebuilds the effective stop at every bar.
			by := func(points int64) string { return m.px(points).String() }
			assert.Equal(t, []string{
				"requested",
				"submitted",
				"submitted trailed to " + by(109700),
				"submitted stop amended from " + by(109700) + " to " + by(109900) + " by sim-3",
				"submitted trail amended from 0.005 to 0.002 by sim-4",
				"submitted trailed to " + by(110400),
				"filled @" + by(110400),
			}, stopHistory(lines))
			for _, l := range lines {
				if l.str("action") == "amend" && l.str("state") == "filled" {
					assert.Empty(t, l["fill_price"], "an amend is applied, not executed")
				}
				if l.str("action") == "open" && l.str("state") == "requested" {
					assert.Equal(t, "0.005", l.str("trail"), "the open's trail is journaled as asked")
				}
			}
		})
	}
}

// entryBars opens on group 1 and fills on bar 2 at 1.10000, with a fixed stop at
// 1.09000 for a long (1.11000 for a short); the bars after it are given.
func entryBars(m mirror, after ...[4]int64) marketdata.Series {
	return m.bars(append([][4]int64{
		{110000, 110050, 109950, 110000},
		{110000, 110200, 109850, 110100},
	}, after...)...)
}

func entry(m mirror) remotestrat.Order {
	return remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: m.direction(), Price: m.px(110000), StopLoss: m.px(109000), Trail: px(500), Ref: "entry"}
}

// A refused amend reaches the worker as rejected with the reason, and changes
// nothing: the stop stays where it was and the position runs on to it.
func TestRemoteStrategy_RefusedAmendsChangeNothing(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			by := func(points int64) string { return m.px(points).String() }
			bars := entryBars(m,
				[4]int64{110100, 110150, 110000, 110100}, // 3
				[4]int64{110100, 110150, 110000, 110100}, // 4
				[4]int64{110100, 110150, 109650, 109700}, // 5: through the stop trailed to 1.09700 on 2
			)
			_, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {entry(m)},
				2: {{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(109500), Ref: "widen"}},
				3: {{Instrument: "EURUSD", Action: "amend", Trail: px(800), Ref: "longer"}},
				4: {{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(110200), Trail: px(100), Ref: "wrong side"}},
			})
			require.NoError(t, err, "a refusal is a trading outcome, not a failure")

			assert.Equal(t, []string{
				"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
				"3: rejected amend strategy widen (amend does not tighten: stop " + by(109500) + " does not tighten the stop " + by(109700) + ")",
				"4: rejected amend strategy longer (amend does not tighten: trail 0.008 does not shorten the trail 0.005)",
				"5: rejected amend strategy wrong side (amend is on the wrong side of the price: stop " + by(110200) + " is not beyond the latest price " + by(110100) + ")",
				"5: filled close stop loss  @" + by(109700),
			}, told(events), "the trail in the refused amend of 4 was not applied either: the stop is still 0.005 behind")
		})
	}
}

// A stop that triggers on a bar closes the position before the worker sees the
// bar, and it is told so with that bar; an amend it sends anyway, or one in the
// same answer as its open, finds no position and is refused, not an error.
func TestRemoteStrategy_AmendRacingAStopOut(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			by := func(points int64) string { return m.px(points).String() }
			amendTo := remotestrat.Order{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(109500), Ref: "late"}
			bars := entryBars(m,
				[4]int64{110100, 110100, 109600, 109650}, // 3: through the stop trailed to 1.09700 on 2
				[4]int64{109650, 109700, 109600, 109650}, // 4
			)
			early := amendTo
			early.Ref = "early"
			_, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {entry(m), early},
				3: {amendTo},
			})
			require.NoError(t, err)

			assert.Equal(t, []string{
				"2: accepted open strategy entry",
				"2: rejected amend strategy early (no position to close: amend on EURUSD)",
				"2: filled open strategy entry @1.1",
				"3: filled close stop loss  @" + by(109700),
				"4: rejected amend strategy late (no position to close: amend on EURUSD)",
			}, told(events))
		})
	}
}

// An amend is in force from the bar after the one it was decided on. The range of
// that bar cannot trigger it, though it reaches the new level; the next bar can,
// at the level, or at its open when it opens past it.
func TestRemoteStrategy_AnAmendNeverTriggersOnTheBarItWasDecidedOn(t *testing.T) {
	tests := []struct {
		name string
		next [4]int64 // bar 3, after the amend to 1.09900 decided on bar 2, whose low was 1.09850
		want int64    // the stop's fill on bar 3
	}{
		{"the next bar reaches it", [4]int64{110000, 110050, 109800, 109850}, 109900},
		{"the next bar gaps past it", [4]int64{109800, 109850, 109700, 109750}, 109800},
	}
	for _, short := range []mirror{false, true} {
		for _, tt := range tests {
			t.Run(short.direction()+"/"+tt.name, func(t *testing.T) {
				m := short
				lines, events, err := runStops(t, entryBars(m, tt.next), map[int][]remotestrat.Order{
					1: {{Instrument: "EURUSD", Action: "open", Direction: m.direction(), Price: m.px(110000), StopLoss: m.px(109000), Ref: "entry"}},
					2: {{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(109900), Ref: "tighten"}},
				})
				require.NoError(t, err)

				assert.Equal(t, []string{
					"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
					"3: accepted amend strategy tighten", "3: filled amend strategy tighten",
					"3: filled close stop loss  @" + m.px(tt.want).String(),
				}, told(events), "applied on bar 2, filled on bar 3")
				h := stopHistory(lines)
				require.NotEmpty(t, h)
				assert.Equal(t, "filled @"+m.px(tt.want).String(), h[len(h)-1])
				for _, l := range lines {
					if l.str("cause") == "stop loss" && l.str("state") == "filled" {
						assert.Equal(t, "2024-01-02T02:00:00Z", l.str("time"), "on bar 3, not bar 2")
					}
				}
			})
		}
	}
}

// An off-tick or malformed amend is an invalid order, as an off-tick open is: the
// run fails with the reason, and the stop is left as it was.
func TestRemoteStrategy_InvalidAmendFailsTheRun(t *testing.T) {
	tests := []struct {
		name  string
		amend remotestrat.Order
		want  string
	}{
		{"an off-tick stop", remotestrat.Order{Instrument: "EURUSD", Action: "amend", StopLoss: num.MustParsePrice("1.099005")}, "stop loss 1.099005 is not a multiple of EURUSD's tick"},
		{"an off-tick trail", remotestrat.Order{Instrument: "EURUSD", Action: "amend", Trail: num.MustParsePrice("0.000025")}, "trail 0.000025 is not a multiple of EURUSD's tick"},
		{"a direction", remotestrat.Order{Instrument: "EURUSD", Action: "amend", Direction: "long", StopLoss: px(109900)}, "amend takes no direction"},
		{"a price", remotestrat.Order{Instrument: "EURUSD", Action: "amend", Price: px(110000), StopLoss: px(109900)}, "amend takes no price"},
		{"nothing to change", remotestrat.Order{Instrument: "EURUSD", Action: "amend"}, "amend requires a new stop loss, take profit or trail"},
		{"a limit type", remotestrat.Order{Instrument: "EURUSD", Action: "amend", Type: "limit", StopLoss: px(109900)}, "a limit order can only open"},
		{"a trail on a close", remotestrat.Order{Instrument: "EURUSD", Action: "close", Trail: px(200)}, "only an open or an amend carries one"},
		{"a take profit", remotestrat.Order{Instrument: "EURUSD", Action: "amend", TakeProfit: px(112000)}, "a worker's amend carries no take profit"},
		{"a take profit with a stop", remotestrat.Order{Instrument: "EURUSD", Action: "amend", StopLoss: px(109900), TakeProfit: px(112000)}, "a worker's amend carries no take profit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, _, err := runStops(t, entryBars(false, [4]int64{110100, 110150, 110000, 110100}), map[int][]remotestrat.Order{
				1: {entry(false)},
				2: {tt.amend},
			})
			require.ErrorIs(t, err, errInvalidOrder)
			assert.ErrorContains(t, err, tt.want)
			for _, s := range stopHistory(lines) {
				assert.NotContains(t, s, "amended", "the stop is left as it was")
			}
		})
	}
}

// On an amend a zero trail is no change, not a fixed stop: an amend that tightens
// the stop with a zero trail leaves the trail as it was, and the stop goes on
// trailing from the amended level. "trail":"0" on the wire decodes to this same
// zero trail (strategy's TestOrder_ZeroTrailIsNoTrail).
func TestRemoteStrategy_AnAmendWithAZeroTrailKeepsTrailing(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			by := func(points int64) string { return m.px(points).String() }
			bars := entryBars(m,
				[4]int64{110100, 110700, 110000, 110600}, // 3: the stop, amended to 1.09900 on 2, trails 0.005 to 1.10200
				[4]int64{110600, 110650, 110150, 110200}, // 4: through 1.10200: out there
			)
			lines, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {entry(m)},
				2: {{Instrument: "EURUSD", Action: "amend", StopLoss: m.px(109900), Trail: num.MustParsePrice("0"), Ref: "tighten"}},
			})
			require.NoError(t, err)

			assert.Equal(t, []string{
				"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
				"3: accepted amend strategy tighten", "3: filled amend strategy tighten",
				"4: filled close stop loss  @" + by(110200),
			}, told(events))
			assert.Equal(t, []string{
				"requested",
				"submitted",
				"submitted trailed to " + by(109700),
				"submitted stop amended from " + by(109700) + " to " + by(109900) + " by sim-3",
				"submitted trailed to " + by(110200),
				"filled @" + by(110200),
			}, stopHistory(lines), "no trail amendment: the trail stayed 0.005")
		})
	}
}

// Bars for a long limit at 1.09500 with a stop at 1.09000: quiet stays above the
// limit, dip trades through it (and not the stop), deep through the stop.
var (
	quiet = [4]int64{110000, 110050, 109950, 110000}
	dip   = [4]int64{110000, 110050, 109400, 109600}
	deep  = [4]int64{109600, 109650, 108900, 108950}
)

func limitEntry(ref string, expires time.Time) remotestrat.Order {
	return remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: "long", Type: "limit",
		Price: px(109500), StopLoss: px(109000), Expires: expires, Ref: ref}
}

func cancelRequest(target, ref string) remotestrat.Order {
	return remotestrat.Order{Instrument: "EURUSD", Action: "cancel", Target: target, Ref: ref}
}

// barTime is when bar n (from 1) of stopBars opens.
func barTime(n int) time.Time { return time.Date(2024, 1, 2, n-1, 0, 0, 0, time.UTC) }

// notWaiting is the reason a cancel of target is refused with.
func notWaiting(target string) string {
	return "no such pending order: " + target + " is not a waiting entry on EURUSD"
}

func TestRemoteStrategy_CancelARestingEntry(t *testing.T) {
	lines, events, err := runStops(t, stopBars(quiet, quiet, dip, dip), map[int][]remotestrat.Order{
		1: {limitEntry("entry", time.Time{})},
		2: {cancelRequest("sim-1", "pull")},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"2: accepted open strategy entry",
		"3: cancelled open strategy entry (cancelled by request)",
		"3: accepted cancel strategy pull",
		"3: filled cancel strategy pull",
	}, told(events), "the bars that reach the limit afterwards fill nothing")
	require.Len(t, events[2], 3)
	assert.Equal(t, "sim-1", events[2][0].ID)
	assert.Empty(t, events[2][0].Target)
	for _, e := range events[2][1:] {
		assert.Equal(t, "sim-2", e.ID)
		assert.Equal(t, "sim-1", e.Target)
		assert.True(t, e.Units.IsZero())
		assert.True(t, e.Price.IsZero())
		assert.True(t, e.Time.Equal(barTime(2)), "at the decision boundary")
	}

	var got []string
	for _, l := range lines {
		s := l.str("state")
		if target := l.str("target"); target != "" {
			s += " " + l.str("action") + " " + target
		}
		got = append(got, fmt.Sprintf("%v %s", l["order"], s))
	}
	assert.Equal(t, []string{
		"1 requested", "1 sized", "1 submitted",
		"2 requested cancel sim-1", "1 cancelled", "2 sized", "2 submitted", "2 filled cancel sim-1",
	}, got)
}

// A cancel is decided after the completed bar has executed, so an entry that bar
// filled or expired is no longer there to cancel, and a second cancel of one
// entry finds nothing. A refusal changes nothing.
func TestRemoteStrategy_CancelOfAStaleTargetIsRejected(t *testing.T) {
	entered := []string{"2: accepted open strategy entry", "2: filled open strategy entry @1.095"}
	late := "rejected cancel strategy late (" + notWaiting("sim-1") + ")"
	tests := []struct {
		name   string
		bars   marketdata.Series
		orders map[int][]remotestrat.Order
		want   []string
	}{
		{"filled on the decision bar", stopBars(quiet, dip, deep, deep),
			map[int][]remotestrat.Order{1: {limitEntry("entry", time.Time{})}, 2: {cancelRequest("sim-1", "late")}},
			append(slices.Clone(entered), "3: "+late, "3: filled close stop loss  @1.09")},
		{"the protective stop as target", stopBars(quiet, dip, quiet, deep),
			map[int][]remotestrat.Order{1: {limitEntry("entry", time.Time{})}, 2: {cancelRequest("sim-2", "stop")}},
			append(slices.Clone(entered), "3: rejected cancel strategy stop ("+notWaiting("sim-2")+")",
				"4: filled close stop loss  @1.09")},
		{"expired on the decision bar", stopBars(quiet, quiet, dip, dip),
			map[int][]remotestrat.Order{1: {limitEntry("entry", barTime(3))}, 3: {cancelRequest("sim-1", "late")}},
			[]string{"2: accepted open strategy entry", "3: cancelled open strategy entry (expired)", "4: " + late}},
		{"cancelled twice", stopBars(quiet, quiet, dip, dip),
			map[int][]remotestrat.Order{
				1: {limitEntry("entry", time.Time{})},
				2: {cancelRequest("sim-1", "pull"), cancelRequest("sim-1", "again")},
				3: {cancelRequest("sim-1", "late")},
			},
			[]string{"2: accepted open strategy entry",
				"3: cancelled open strategy entry (cancelled by request)",
				"3: accepted cancel strategy pull", "3: filled cancel strategy pull",
				"3: rejected cancel strategy again (" + notWaiting("sim-1") + ")",
				"4: " + late}},
		{"an unknown id", stopBars(quiet, quiet, dip, deep),
			map[int][]remotestrat.Order{1: {limitEntry("entry", time.Time{})}, 2: {cancelRequest("sim-9", "typo")}},
			[]string{"2: accepted open strategy entry",
				"3: rejected cancel strategy typo (" + notWaiting("sim-9") + ")",
				"3: filled open strategy entry @1.095", "4: filled close stop loss  @1.09"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, events, err := runStops(t, tt.bars, tt.orders)
			require.NoError(t, err, "a refusal is a trading outcome, not a failure")

			assert.Equal(t, tt.want, told(events))
			cancels := 0
			for _, l := range lines {
				if l.str("state") == "cancelled" && l["order"] == float64(1) {
					cancels++
				}
			}
			assert.LessOrEqual(t, cancels, 1, "the entry is cancelled, and its reservation released, once")
		})
	}
}

// The replacement listed after a cancel takes the cancelled entry's place, sized
// as the first one was: what that one reserved is free again. A good-until-
// cancelled entry waits through any number of bars and then fills.
func TestRemoteStrategy_AReplacementAndASurvivingEntry(t *testing.T) {
	_, events, err := runStops(t, stopBars(quiet, quiet, quiet, quiet, quiet, dip, quiet), map[int][]remotestrat.Order{
		1: {limitEntry("first", time.Time{})},
		2: {cancelRequest("sim-1", "pull"), limitEntry("second", time.Time{})},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"2: accepted open strategy first",
		"3: cancelled open strategy first (cancelled by request)",
		"3: accepted cancel strategy pull", "3: filled cancel strategy pull",
		"3: accepted open strategy second",
		"6: filled open strategy second @1.095",
	}, told(events))
	assert.Equal(t, events[1][0].Units, events[2][3].Units)
}

// An entry expires on the first bar that opens at or after its expiry, before the
// bar can fill it, whether the expiry is that bar's opening or fell while nothing
// traded.
func TestRemoteStrategy_Expiry(t *testing.T) {
	// closure moves bar 3 on two days: nothing trades between it and bar 2.
	closure := func(third [4]int64) marketdata.Series {
		s := stopBars(quiet, quiet, third)
		s.Bars[2].Time = s.Bars[2].Time.Add(48 * time.Hour)
		s.Bars[2].AvailableAt = s.Bars[2].AvailableAt.Add(48 * time.Hour)
		return s
	}
	expired := []string{"2: accepted open strategy entry", "3: cancelled open strategy entry (expired)"}
	filled := []string{"2: accepted open strategy entry", "3: filled open strategy entry @1.095"}
	gapped := [4]int64{109300, 109350, 109200, 109300}
	tests := []struct {
		name    string
		bars    marketdata.Series
		expires time.Time
		want    []string
		at      time.Time
	}{
		{"on the trigger bar", stopBars(quiet, quiet, dip), barTime(3), expired, barTime(3)},
		{"just after the trigger bar opens", stopBars(quiet, quiet, dip), barTime(3).Add(time.Second), filled, barTime(3)},
		{"during a closure", closure(gapped), barTime(10), expired, barTime(3).Add(48 * time.Hour)},
		{"after a closure", closure(gapped), barTime(3).Add(49 * time.Hour),
			[]string{"2: accepted open strategy entry", "3: filled open strategy entry @1.093"}, barTime(3).Add(48 * time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, events, err := runStops(t, tt.bars, map[int][]remotestrat.Order{1: {limitEntry("entry", tt.expires)}})
			require.NoError(t, err)

			assert.Equal(t, tt.want, told(events))
			require.Len(t, events[2], 1)
			assert.True(t, events[2][0].Time.Equal(tt.at), "at %s", events[2][0].Time)
			assert.Equal(t, tt.expires.Format(time.RFC3339), lines[0].str("expires"))
		})
	}
}

func TestRemoteStrategy_InvalidCancelOrExpiryFailsTheRun(t *testing.T) {
	market := entry(false)
	market.Expires = barTime(5)
	closing := remotestrat.Order{Instrument: "EURUSD", Action: "close", Target: "sim-1"}
	priced := cancelRequest("sim-1", "x")
	priced.Price = px(109500)
	tests := []struct {
		name  string
		order remotestrat.Order
		want  string
	}{
		{"a cancel without a target", cancelRequest("", "x"), "cancel requires the target order id"},
		{"a cancel with a price", priced, "cancel takes no price"},
		{"a target on a close", closing, "only a cancel names a target"},
		{"an expiry on a market open", market, "only a limit or stop open expires"},
		{"an expiry that is not UTC", limitEntry("x", barTime(5).In(time.FixedZone("x", 3600))), "is not UTC"},
		{"an expiry not after the decision bar", limitEntry("x", barTime(1)), "expiry must be after"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := runStops(t, stopBars(quiet, quiet), map[int][]remotestrat.Order{1: {tt.order}})
			require.ErrorIs(t, err, errInvalidOrder)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// startGapWorker is a client that asked for gaps and records what it is told, in order,
// as gapSpy does for an in-process strategy.
func startGapWorker(t *testing.T) (*testWorker, *gapSpy) {
	t.Helper()
	spy := &gapSpy{}
	w := startSession(t, func(bars []marketdata.Bar, _ []remotestrat.Event) ([]remotestrat.Order, error) {
		_, err := spy.onBars(context.Background(), bars)
		return nil, err
	}, func(bars []marketdata.Bar) {
		_ = spy.warm(context.Background(), bars)
	}, remotestrat.WithGaps(func(gaps []remotestrat.Gap) {
		for _, g := range gaps {
			spy.onGaps([]marketdata.Gap{{Instrument: g.Instrument, Kind: marketdata.GapKind(g.Kind), Start: g.Start, End: g.End, Bars: g.Bars}})
		}
	}))
	return w, spy
}

// A worker that asked is told of the same gaps, with the same bars and in the same
// order, as a built-in strategy: in the warm-up, across its boundary and in the range,
// several instruments and several gaps at once, and never of one before an instrument's
// first bar or after its last.
func TestRemoteStrategy_AWorkerThatAskedSeesTheGapsABuiltInStrategySees(t *testing.T) {
	unexplained := holeBetween("EURUSD", 3, 5)
	unexplained.Kind = marketdata.GapUnexplained
	mixed := marketdata.Series{Source: "test", Instrument: "GBPUSD", Interval: "h1", Bars: []marketdata.Bar{
		hbar("GBPUSD", hour(2), 100000, 100000), hbar("GBPUSD", hour(4).Add(30*time.Minute), 100000, 100000)}}
	mixed.Bars[1].AvailableAt = hour(6) // with EURUSD's hour-5 bar
	mixed.Gaps = []marketdata.Gap{{Instrument: "GBPUSD", Kind: marketdata.GapKnownHole, Start: hour(3), End: hour(4).Add(30 * time.Minute), Bars: 1}}

	for name, tt := range map[string]struct {
		tradeFrom time.Time
		series    []marketdata.Series
		gaps      int
	}{
		"in the range": {series: []marketdata.Series{gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4))}, gaps: 1},
		"before the first bar and after the last": {series: []marketdata.Series{gapped(hSeries("EURUSD", 3, 4, 5),
			holeBetween("EURUSD", 1, 3), holeBetween("EURUSD", 6, 9))}, gaps: 0},
		"two closing on one later bar": {series: []marketdata.Series{gapped(hSeries("EURUSD", 0, 1, 50),
			holeBetween("EURUSD", 2, 3), unexplained)}, gaps: 2},
		"two instruments": {series: []marketdata.Series{
			gapped(hSeries("EURUSD", 0, 1, 4, 5), holeBetween("EURUSD", 2, 4)),
			gapped(hSeries("GBPUSD", 0, 3, 4, 5), holeBetween("GBPUSD", 1, 3))}, gaps: 2},
		"in the warm-up and across its end": {tradeFrom: hour(6), series: []marketdata.Series{gapped(hSeries("EURUSD", 0, 1, 4, 5, 8, 9),
			holeBetween("EURUSD", 2, 4), holeBetween("EURUSD", 6, 8))}, gaps: 2},
		"a warm-up and a live bar available together": {tradeFrom: hour(5).Add(-10 * time.Minute), series: []marketdata.Series{
			gapped(hSeries("EURUSD", 0, 5), holeBetween("EURUSD", 1, 5)), mixed}, gaps: 2},
	} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			builtIn := &gapSpy{}
			runGapSpy(t, tt.tradeFrom, builtIn, tt.series...)

			w, worker := startGapWorker(t)
			runGapSpy(t, tt.tradeFrom, w.remote("remote"), tt.series...)
			w.finish()

			require.NoError(t, w.runErr)
			assert.Equal(t, builtIn.events, worker.events)
			worker.requireCausal(t)
			told := 0
			for _, e := range worker.events {
				if e.kind == "gap" {
					told++
				}
			}
			assert.Equal(t, tt.gaps, told)
		})
	}
}

// rawMessages runs the series on a hand-written worker that answers every message with
// no orders, and returns each message's body as it was sent.
func rawMessages(t *testing.T, gaps bool, tradeFrom time.Time, series marketdata.Series) []string {
	t.Helper()
	captureLogs(t)
	server, worker := net.Pipe()
	var sent []string
	done := make(chan struct{})
	go func() {
		defer func() { _ = worker.Close(); done <- struct{}{} }()
		for {
			var size [4]byte
			if _, err := io.ReadFull(worker, size[:]); err != nil {
				return
			}
			body := make([]byte, binary.BigEndian.Uint32(size[:]))
			if _, err := io.ReadFull(worker, body); err != nil {
				return
			}
			sent = append(sent, string(body))
			answer := `{"orders":[]}`
			if _, err := worker.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(answer))), answer...)); err != nil {
				return
			}
		}
	}()
	_, err := RunSeriesWith(context.Background(), RunOptions{Remote: remotestrat.NewClient(server), RemoteGaps: gaps}, "raw", tradeFrom, series)
	_ = server.Close()
	<-done
	require.NoError(t, err)
	return sent
}

// A worker that did not ask is sent the same bytes whether or not the run has gaps. One
// that did is sent those bytes too, but for the gaps added to the messages whose bars
// close them.
func TestRemoteStrategy_WithoutTheOptInTheBytesAreAsTheyWere(t *testing.T) {
	bars := hSeries("EURUSD", 0, 1, 4, 5, 8, 9)
	bars.Source = "oanda"
	holes := gapped(bars, holeBetween("EURUSD", 2, 4), holeBetween("EURUSD", 6, 8))

	plain := rawMessages(t, false, hour(5), bars)
	require.Len(t, plain, 6)
	assert.Equal(t, plain, rawMessages(t, false, hour(5), holes))
	assert.Equal(t, plain, rawMessages(t, true, hour(5), bars), "asked, but there is nothing to tell")

	asked := rawMessages(t, true, hour(5), holes)
	require.Len(t, asked, 6)
	for i := range asked {
		if i == 2 || i == 4 { // the bars at hours 4 (warm-up) and 8
			assert.Equal(t, 1, strings.Count(asked[i], `"gaps":[{"instrument":"EURUSD","kind":"known_hole",`), i)
			continue
		}
		assert.Equal(t, plain[i], asked[i], i)
	}
}

// The entry rule's cancellation and the gap it names come in one message to a worker
// that asked.
func TestRemoteStrategy_TheCancelledEntryAndItsGapComeTogether(t *testing.T) {
	captureLogs(t)
	bars := withHole(stopBars([4]int64{110000, 110100, 109900, 110000}, [4]int64{110000, 110100, 109900, 110050},
		[4]int64{110050, 110200, 110000, 110100}, [4]int64{110100, 110300, 110000, 110200}), 1, 3)
	group := 0
	var gapsAt, cancelledAt []int
	w := startSession(t, func(_ []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error) {
		group++
		for _, e := range events {
			if e.Kind == remotestrat.Cancelled {
				cancelledAt = append(cancelledAt, group)
				assert.Contains(t, e.Reason, "known_hole gap")
			}
		}
		if group > 1 {
			return nil, nil
		}
		return []remotestrat.Order{{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000), StopLoss: px(109000), Ref: "entry"}}, nil
	}, nil, remotestrat.WithGaps(func([]remotestrat.Gap) { gapsAt = append(gapsAt, group+1) }))
	client := w.client()

	_, err := RunSeriesWith(context.Background(), RunOptions{Remote: client, RemoteGaps: w.wantsGaps}, "cancel", time.Time{}, bars)
	w.finish()

	require.NoError(t, err)
	require.NoError(t, w.runErr)
	assert.Equal(t, []int{2}, gapsAt)
	assert.Equal(t, []int{2}, cancelledAt)
}

// plainEntry is an open at 1.10000 with a fixed stop at 1.09000 (1.11000 short).
func plainEntry(m mirror, ref string) remotestrat.Order {
	return remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: m.direction(),
		Price: m.px(110000), StopLoss: m.px(109000), Ref: ref}
}

func stopCloseRequest(m mirror, points int64, ref string) remotestrat.Order {
	return remotestrat.Order{Instrument: "EURUSD", Action: "close", Type: "stop", Price: m.px(points), Ref: ref}
}

// calm is a bar that reaches no level a stop close test uses.
var calm = [4]int64{110100, 110150, 110000, 110100}

// journaledStopClose is the stop close's journal: each line's state and reason,
// with the time of the bar it happened on and its fill price when it filled.
func journaledStopClose(lines []line) []string {
	var out []string
	n := 0.0
	for _, l := range lines {
		if n == 0 && l.str("state") == "requested" && l.str("type") == "stop" &&
			l.str("action") == "close" && l.str("cause") == "strategy" {
			n = l["order"].(float64)
		}
		if n == 0 || l["order"] != n {
			continue
		}
		s := l.str("time")[11:13] + " " + l.str("state")
		if r := l.str("reason"); r != "" {
			s += " " + r
		}
		if f := l.str("fill_price"); f != "" {
			s += " @" + f
		}
		out = append(out, s)
	}
	return out
}

// A stop close decided on bar 2, whose range already reached its level, waits for
// a later bar; there it triggers on an exact touch, or fills at the open of a bar
// that gaps past it. Which of it and the other exits fills follows the engine's
// precedence, and whatever fills, nothing else of that position stays resting.
func TestRemoteStrategy_StopClose(t *testing.T) {
	const level = 109900 // bar 2's low, 1.09850, is already past it
	tests := []struct {
		name  string
		level int64
		bars  [][4]int64 // from bar 3
		exit  string     // the exit's cause
		price int64
		stop  []string // the stop close's journal after "submitted"
	}{
		{"exact touch", level, [][4]int64{{110000, 110050, level, 110000}},
			"strategy", level, []string{"02 filled @"}},
		{"a point short, then the touch", level, [][4]int64{{110000, 110050, level + 1, 110000}, {110000, 110050, level, 110000}},
			"strategy", level, []string{"03 filled @"}},
		{"gap through", level, [][4]int64{{109700, 109750, 109600, 109650}},
			"strategy", 109700, []string{"02 filled @"}},
		{"protective stop in the same range", 109500, [][4]int64{{110100, 110150, 108900, 108950}},
			"stop loss", 109000, []string{"02 cancelled position closed"}},
		{"open past both", 109500, [][4]int64{{108800, 108850, 108700, 108750}},
			"stop loss", 108800, []string{"02 cancelled position closed"}},
		{"open past the stop close only", 109500, [][4]int64{{109400, 109450, 108900, 108950}},
			"strategy", 109400, []string{"02 filled @"}},
	}
	for _, short := range []mirror{false, true} {
		for _, tt := range tests {
			t.Run(short.direction()+"/"+tt.name, func(t *testing.T) {
				m := short
				lines, events, err := runStops(t, entryBars(m, append(tt.bars, calm)...), map[int][]remotestrat.Order{
					1: {plainEntry(m, "entry")},
					2: {stopCloseRequest(m, tt.level, "sig")},
				})
				require.NoError(t, err)

				ref := "sig"
				want := []string{"2: accepted open strategy entry", "2: filled open strategy entry @1.1"}
				if len(tt.bars) == 2 {
					want = append(want, "3: accepted close strategy sig", "4: filled close strategy sig @"+m.px(tt.price).String())
				} else {
					want = append(want, "3: accepted close strategy sig")
					if tt.exit == "stop loss" {
						ref = ""
						want = append(want, "3: cancelled close strategy sig (position closed)")
					}
					want = append(want, "3: filled close "+tt.exit+" "+ref+" @"+m.px(tt.price).String())
				}
				assert.Equal(t, want, told(events))

				wantStop := []string{"01 requested", "01 sized", "01 submitted"}
				for _, s := range tt.stop {
					if strings.HasSuffix(s, "@") {
						s += m.px(tt.price).String()
					}
					wantStop = append(wantStop, s)
				}
				assert.Equal(t, wantStop, journaledStopClose(lines))

				closes := 0
				for _, l := range lines {
					if l.str("state") == "filled" && l.str("action") == "close" {
						closes++
						assert.Equal(t, tt.exit, l.str("cause"))
						assert.Equal(t, "sim-1", l.str("open_order"))
						assert.Equal(t, m.direction(), l.str("direction"))
					}
				}
				assert.Equal(t, 1, closes, "the position is closed once")
				if tt.exit == "strategy" {
					h := stopHistory(lines)
					require.NotEmpty(t, h)
					assert.Equal(t, "cancelled position closed", h[len(h)-1], "the protective stop goes with it")
				}
			})
		}
	}
}

// A market already past the level when the stop close is decided is not
// remembered: a next bar that opens back on the safe side and never reaches the
// level leaves it resting.
func TestRemoteStrategy_AStopCloseAlreadyPassedWaitsForALaterTouch(t *testing.T) {
	const level = 110150 // bar 2 closes at 1.10100, past it
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			bars := entryBars(m,
				[4]int64{110200, 110250, level + 1, 110200}, // 3: opens back on the safe side
				[4]int64{110200, 110200, level, 110200},     // 4: touches
				calm,
			)
			_, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {plainEntry(m, "entry")},
				2: {stopCloseRequest(m, level, "sig")},
			})
			require.NoError(t, err)

			assert.Equal(t, []string{
				"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
				"3: accepted close strategy sig",
				"4: filled close strategy sig @" + m.px(level).String(),
			}, told(events))
		})
	}
}

// A market close retires the stop close with the position, so a later position,
// whose range passes the old level, is not touched by it.
func TestRemoteStrategy_AStopCloseDoesNotOutliveItsPosition(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			again := plainEntry(m, "again")
			again.Price = m.px(110100)
			bars := entryBars(m,
				calm,                                     // 3: the market close
				calm,                                     // 4: it fills; the worker opens again
				calm,                                     // 5: that fills
				[4]int64{110100, 110100, 109300, 109400}, // 6: through the old stop close's 1.09500
				calm,
			)
			lines, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {plainEntry(m, "entry")},
				2: {stopCloseRequest(m, 109500, "sig")},
				3: {{Instrument: "EURUSD", Action: "close", Ref: "flat"}},
				4: {again},
			})
			require.NoError(t, err)

			at := m.px(110100).String()
			assert.Equal(t, []string{
				"2: accepted open strategy entry", "2: filled open strategy entry @1.1",
				"3: accepted close strategy sig",
				"4: accepted close strategy flat",
				"4: cancelled close strategy sig (position closed)",
				"4: filled close strategy flat @" + at,
				"5: accepted open strategy again", "5: filled open strategy again @" + at,
			}, told(events))
			assert.Equal(t, []string{"01 requested", "01 sized", "01 submitted", "03 cancelled position closed"},
				journaledStopClose(lines))
		})
	}
}

// A position has one resting stop close: a second is refused and the first keeps
// its level. With no position, before the open fills or after a stop-out, a stop
// close is refused too. A refusal is not an error.
func TestRemoteStrategy_RefusedStopCloses(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			bars := entryBars(m,
				calm,                                     // 3
				[4]int64{110000, 110050, 109600, 109700}, // 4: past the refused 1.09900
				[4]int64{109700, 109750, 109500, 109600}, // 5: touches 1.09500
				calm,                                     // 6
			)
			_, events, err := runStops(t, bars, map[int][]remotestrat.Order{
				1: {plainEntry(m, "entry"), stopCloseRequest(m, 109500, "early")},
				2: {stopCloseRequest(m, 109500, "sig")},
				3: {stopCloseRequest(m, 109900, "second")},
				5: {stopCloseRequest(m, 109500, "late")},
			})
			require.NoError(t, err)

			got := told(events)
			require.Len(t, got, 7)
			assert.Equal(t, []string{
				"2: accepted open strategy entry",
				"2: rejected close strategy early (no position to close: stop close on EURUSD)",
				"2: filled open strategy entry @1.1",
				"3: accepted close strategy sig",
			}, got[:4])
			assert.Contains(t, got[4], "4: rejected close strategy second (a stop close is already resting:")
			assert.Equal(t, []string{
				"5: filled close strategy sig @" + m.px(109500).String(),
				"6: rejected close strategy late (no position to close: stop close on EURUSD)",
			}, got[5:])
		})
	}
}

// The stop close shares the stops' precedence over the take profit.
func TestRemoteStrategy_AStopCloseComesBeforeTheTakeProfit(t *testing.T) {
	for _, short := range []mirror{false, true} {
		t.Run(short.direction(), func(t *testing.T) {
			m := short
			open := plainEntry(m, "entry")
			open.TakeProfit = m.px(112000)
			_, events, err := runStops(t, entryBars(m, [4]int64{110100, 112100, 109400, 110000}), map[int][]remotestrat.Order{
				1: {open},
				2: {stopCloseRequest(m, 109500, "sig")},
			})
			require.NoError(t, err)
			got := told(events)
			require.NotEmpty(t, got)
			assert.Equal(t, "3: filled close strategy sig @"+m.px(109500).String(), got[len(got)-1])
		})
	}
}

// A stop close that never triggers changes nothing about the entry, its sizing or
// its protective stop.
func TestRemoteStrategy_AnIdleStopCloseChangesNothingElse(t *testing.T) {
	run := func(orders map[int][]remotestrat.Order) []line {
		lines, _, err := runStops(t, entryBars(false, calm, [4]int64{110000, 110050, 108900, 108950}), orders)
		require.NoError(t, err)
		return lines
	}
	without := run(map[int][]remotestrat.Order{1: {plainEntry(false, "entry")}})
	with := run(map[int][]remotestrat.Order{
		1: {plainEntry(false, "entry")},
		// Below the protective stop, so that stop is always reached first.
		2: {stopCloseRequest(false, 108000, "sig")},
	})

	others := func(lines []line) []line {
		var out []line
		for _, l := range lines {
			if l["order"] == float64(3) {
				continue
			}
			delete(l, "seq")
			out = append(out, l)
		}
		return out
	}
	assert.Equal(t, others(without), others(with))
}

// A stop close that is not a legal order, an off-tick trigger included, fails the
// run.
func TestRemoteStrategy_InvalidStopCloseFailsTheRun(t *testing.T) {
	ok := stopCloseRequest(false, 109500, "sig")
	tests := []struct {
		name string
		edit func(*remotestrat.Order)
		want string
	}{
		{"off-tick", func(q *remotestrat.Order) { q.Price = num.MustParsePrice("1.095005") }, "price 1.095005 is not a multiple of EURUSD's tick"},
		{"no price", func(q *remotestrat.Order) { q.Price = num.Price{} }, "requires a trigger price"},
		{"a direction", func(q *remotestrat.Order) { q.Direction = "long" }, "close takes no direction"},
		{"a stop loss", func(q *remotestrat.Order) { q.StopLoss = px(109000) }, "carries no stop loss"},
		{"units", func(q *remotestrat.Order) { q.Units = qty(1) }, "only an open carries a quantity"},
		{"a limit close", func(q *remotestrat.Order) { q.Type = "limit" }, "a limit order can only open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := ok
			tt.edit(&q)
			_, _, err := runStops(t, entryBars(false, calm), map[int][]remotestrat.Order{
				1: {plainEntry(false, "entry")},
				2: {q},
			})
			require.ErrorIs(t, err, errInvalidOrder)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
