package trader

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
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
