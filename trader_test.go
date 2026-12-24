package trader

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	emaxworker "github.com/rustyeddy/trader/examples/emax/emax"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	remotestrat "github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestTraderWithBalance(balance money) *trader {
	br := newBroker("t", testMarkets())
	act := br.addAccount("a", balance)
	return &trader{broker: br, account: act}
}

func newTestTrader() *trader { return newTestTraderWithBalance(usd(1000)) }

func TestTrader_HandleOrder(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	openO := func() *order {
		return &order{Time: testStart, instrument: "EURUSD", direction: long, action: open, orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900)}
	}

	t.Run("open is sized then submitted", func(t *testing.T) {
		o := openO()
		require.NoError(t, newTestTrader().handleOrder(ctx, o))
		assert.Equal(t, qty(909), o.units, "balance 1000: floor(1000 / 1.1)")
		assert.Equal(t, px(108900), o.stopLoss)
		assert.Equal(t, stateSubmitted, o.state)
		assert.NotEmpty(t, o.id)
		assert.Equal(t, "a", o.accountID, "the trader names the account")
		require.Len(t, o.history, 3)
		assert.Equal(t, stateRequested, o.history[0].state)
		assert.Equal(t, stateSized, o.history[1].state)
		assert.Equal(t, stateSubmitted, o.history[2].state)
	})
	t.Run("limit open is sized at its limit price", func(t *testing.T) {
		o := openO()
		o.orderType, o.price, o.stopLoss = limitOrder, px(100000), px(99000)
		require.NoError(t, newTestTrader().handleOrder(ctx, o))
		assert.Equal(t, qty(1000), o.units, "balance 1000: floor(1000 / 1.0)")
		assert.Equal(t, stateSubmitted, o.state)
	})
	t.Run("close is submitted without units", func(t *testing.T) {
		o := &order{Time: testStart, instrument: "EURUSD", action: close, orderType: marketOrder}
		require.NoError(t, newTestTrader().handleOrder(ctx, o))
		assert.Zero(t, o.units, "units 0 means the whole position")
		assert.Equal(t, stateSubmitted, o.state)
		assert.Equal(t, "a", o.accountID)
	})
	t.Run("open is rejected with zero margin and never submitted", func(t *testing.T) {
		o := openO()
		require.NoError(t, newTestTraderWithBalance(usd(0)).handleOrder(ctx, o), "a rejection is recorded, not returned")
		assert.Equal(t, stateRejected, o.state)
		require.Len(t, o.history, 2)
		assert.Equal(t, stateRequested, o.history[0].state)
		assert.Equal(t, stateRejected, o.history[1].state)
		assert.Empty(t, o.id, "a rejected order never reaches the broker")
		assert.Equal(t, "a", o.accountID, "but it is still recorded against its account")
	})
	t.Run("open is rejected with negative margin", func(t *testing.T) {
		o := openO()
		require.NoError(t, newTestTraderWithBalance(mneg(usd(1))).handleOrder(ctx, o))
		assert.Equal(t, stateRejected, o.state)
		assert.Contains(t, o.history[len(o.history)-1].reason, "insufficient margin")
	})
	t.Run("add and reduce are not supported yet", func(t *testing.T) {
		tr := newTestTrader()
		require.ErrorIs(t, tr.handleOrder(ctx, &order{Time: testStart, instrument: "EURUSD", action: add, orderType: marketOrder}), errUnsupportedAction)
		require.ErrorIs(t, tr.handleOrder(ctx, &order{Time: testStart, instrument: "EURUSD", action: reduce, orderType: marketOrder}), errUnsupportedAction)
	})
	t.Run("unknown account at the broker is an error", func(t *testing.T) {
		tr := &trader{broker: newBroker("t", testMarkets()), account: newAccount("ghost", usd(1000), testMarkets())}
		require.ErrorIs(t, tr.handleOrder(ctx, openO()), errUnknownAccount)
	})
}

func TestTrader_HandleOrder_InvalidOrderType(t *testing.T) {
	captureLogs(t)
	for _, tt := range []struct {
		name string
		typ  orderType
	}{
		{"missing", noOrder},
		{"unknown", orderType(99)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTestTrader()
			o := openOrder()
			o.orderType = tt.typ

			err := tr.handleOrder(context.Background(), o)

			require.ErrorIs(t, err, errInvalidOrder)
			assert.False(t, isRejection(err), "an invalid request stops the run")
			assert.Empty(t, o.history, "never recorded or sized")
			assert.Empty(t, o.id)
			assert.Zero(t, o.units)
			assert.Empty(t, tr.broker.orders)
			reserved := reservedOf(t, tr.broker, tr.account.id)
			assert.True(t, reserved.IsZero())
			assert.Empty(t, tr.account.positions)
			assert.Equal(t, usd(1000), tr.account.balance)
		})
	}
}

func TestTrader_HandleOrder_ConflictingAccountIsAnError(t *testing.T) {
	captureLogs(t)
	o := &order{Time: testStart, accountID: "someone-else", instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900)}

	err := newTestTrader().handleOrder(context.Background(), o)

	require.ErrorIs(t, err, errAccountConflict)
	assert.Equal(t, "someone-else", o.accountID, "an existing account is never overwritten")
	assert.Empty(t, o.history, "the order was neither requested, sized nor submitted")
}

func TestTrader_HandleOrder_MatchingAccountIsKept(t *testing.T) {
	captureLogs(t)
	o := &order{Time: testStart, accountID: "a", instrument: "EURUSD", direction: long, action: open,
		orderType: marketOrder, price: eurusd1_10, stopLoss: px(108900)}

	require.NoError(t, newTestTrader().handleOrder(context.Background(), o))

	assert.Equal(t, "a", o.accountID)
	assert.Equal(t, stateSubmitted, o.state)
}

func TestTrader_HandleOrder_KeepsOrdersRefusedBeforeTheBroker(t *testing.T) {
	captureLogs(t)
	tr := newTestTraderWithBalance(usd(0))
	o := openOrder()

	require.NoError(t, tr.handleOrder(context.Background(), o), "a refusal does not stop the run")

	assert.Equal(t, []*order{o}, tr.rejected)
	assert.Equal(t, stateRejected, o.state)
	assert.Empty(t, tr.broker.completed, "kept once, by the trader")
	assert.Empty(t, tr.broker.orders["EURUSD"])
}

func TestTrader_HandleOrder_KeepsASecondOpenRefusedWhileOneIsPending(t *testing.T) {
	captureLogs(t)
	tr := newTestTraderWithBalance(usd(10000))
	first, second := openOrder(), openOrder()

	require.NoError(t, tr.handleOrder(context.Background(), first))
	require.NoError(t, tr.handleOrder(context.Background(), second))

	assert.Equal(t, []*order{second}, tr.rejected, "the accepted open is not kept here")
	assert.Equal(t, []*order{first}, tr.broker.orders["EURUSD"])
}

func TestTrader_HandleOrder_FailureIsReturnedNotKeptAsRejected(t *testing.T) {
	captureLogs(t)
	tr := newTestTraderWithBalance(usd(10000))
	o := openOrder()
	o.instrument = "NOSUCH"

	require.ErrorIs(t, tr.handleOrder(context.Background(), o), errUnknownInstrument)
	assert.Empty(t, tr.rejected)
}

func TestTrader_HandleOrder_Amend(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	held := func(t *testing.T) (*trader, *order) {
		tr := newTestTraderWithBalance(usd(10000))
		stop := fixedEntry(t, tr.broker, tr.account, long)
		return tr, stop
	}

	t.Run("a tightening amend is applied and is not a rejection", func(t *testing.T) {
		tr, stop := held(t)
		o := amendOrder(109500, 0, 0)

		require.NoError(t, tr.handleOrder(ctx, o))

		assert.Equal(t, px(109500), stop.price)
		assert.Equal(t, stateFilled, o.state)
		assert.Equal(t, "t-3", o.id, "the broker assigns the id")
		assert.Empty(t, tr.rejected)
	})

	t.Run("a loosening amend is kept as rejected and the run goes on", func(t *testing.T) {
		tr, stop := held(t)
		o := amendOrder(108000, 0, 0)

		require.NoError(t, tr.handleOrder(ctx, o), "an expected rejection does not stop the run")

		assert.Equal(t, []*order{o}, tr.rejected)
		assert.Equal(t, px(108900), stop.price)
	})

	t.Run("an amend with nothing to change is a strategy bug and stops the run", func(t *testing.T) {
		tr, _ := held(t)

		err := tr.handleOrder(ctx, amendOrder(0, 0, 0))

		require.ErrorIs(t, err, errInvalidOrder)
		assert.Empty(t, tr.rejected)
	})

	t.Run("the trader binds the account", func(t *testing.T) {
		tr, _ := held(t)
		o := amendOrder(109500, 0, 0)
		o.accountID = ""

		require.NoError(t, tr.handleOrder(ctx, o))

		assert.Equal(t, "a", o.accountID)
	})
}

// workerOpts shapes testWorker. The zero value answers every group with no orders
// until the trader hangs up.
type workerOpts struct {
	dropOn int // hang up on receiving this group without answering it; 0 never
	// decide, if set, says which orders to request on the n-th group (from 1).
	decide func(n int, bars []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error)
}

// testWorker is a strategy client in this process, connected to a real strategy
// listener the way `trader serve` makes the connection: strategy.ServeRuns on
// loopback accepts the client's strategy.Run and hands the test the session's
// Client, which the engine then drives. It keeps every group of bars it was sent.
type testWorker struct {
	groups [][]marketdata.Bar
	events [][]remotestrat.Event // what came with each group
	// warmups is what came marked as warm-up, in order; log is every message, warm-up
	// or group, as "warm" or "group", to show which came first.
	warmups [][]marketdata.Bar
	log     []string
	// wantsGaps is whether the run request the listener got asked for gaps; read it once
	// client has returned.
	wantsGaps bool

	sessions chan *remotestrat.Client
	release  chan struct{}
	done     sync.WaitGroup // the client's Run
	result   *remotestrat.Result
	runErr   error // what the client's Run returned
	stop     func()
}

var testRun = remotestrat.RunRequest{
	Instruments: []string{"EURUSD"}, Interval: "h1",
	From: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
}

// startSession connects a client with the given strategy functions to a strategy
// listener; warm may be nil. more are further options of the client's Run.
func startSession(t *testing.T, onBars func(bars []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error), warm func([]marketdata.Bar), more ...remotestrat.Option) *testWorker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	w := &testWorker{sessions: make(chan *remotestrat.Client, 1), release: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- remotestrat.ServeRuns(ctx, ln, func(_ context.Context, req remotestrat.RunRequest, s *remotestrat.Session) (remotestrat.Result, error) {
			if err := s.Accept("run_test"); err != nil {
				return remotestrat.Result{}, err
			}
			w.wantsGaps = req.Gaps
			w.sessions <- s.Client
			<-w.release // the test is running the engine on the session
			return remotestrat.Result{RunID: "run_test", Status: remotestrat.StatusCompleted}, nil
		})
	}()
	var once sync.Once
	w.stop = func() {
		once.Do(func() {
			w.release <- struct{}{} // lets the handler return the result
			w.done.Wait()
			cancel()
			require.NoError(t, <-served)
		})
	}
	t.Cleanup(w.stop)

	w.done.Add(1)
	go func() {
		defer w.done.Done()
		w.result, w.runErr = remotestrat.Run(context.Background(), ln.Addr().String(), testRun, onBars, append(more, remotestrat.WithWarmup(warm))...)
	}()
	return w
}

// startWorker is startSession with a recording client shaped by o.
func startWorker(t *testing.T, o workerOpts) *testWorker {
	t.Helper()
	var w *testWorker
	w = startSession(t, func(bars []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error) {
		w.log = append(w.log, "group")
		w.groups = append(w.groups, bars)
		w.events = append(w.events, events)
		n := len(w.groups)
		if o.dropOn > 0 && n == o.dropOn {
			return nil, errors.New("hang up")
		}
		if o.decide != nil {
			return o.decide(n, bars, events)
		}
		return nil, nil
	}, func(bars []marketdata.Bar) {
		w.log = append(w.log, "warm")
		w.warmups = append(w.warmups, bars)
	})
	return w
}

// client is the session's Client, once the strategy listener has accepted the run.
func (w *testWorker) client() *remotestrat.Client {
	return <-w.sessions
}

// remote is the session as the engine's strategy.
func (w *testWorker) remote(id string) *remoteStrategy {
	return newRemote(id, w.client(), w.wantsGaps)
}

// finish ends the session as Trader does when its run is over (the result is sent
// and the connection closed), waits for the client to stop and returns what it was
// sent.
func (w *testWorker) finish() [][]marketdata.Bar {
	w.stop()
	return w.groups
}

// jsonOf is a value as the wire carries it, to compare bars without caring how
// time.Time or num values are held in memory.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// recorder is an in-process strategy that records the groups it is shown and
// trades nothing: the reference the remote path is compared with.
type recorder struct{ groups [][]marketdata.Bar }

func (r *recorder) name() string { return "recorder" }
func (r *recorder) init() error  { return nil }
func (r *recorder) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	r.groups = append(r.groups, slices.Clone(bars))
	return nil, nil
}

func newRemoteTrader(t *testing.T, s strategy) *trader {
	t.Helper()
	return newRemoteTraderWith(t, s, usd(1000))
}

func newRemoteTraderWith(t *testing.T, s strategy, balance money) *trader {
	t.Helper()
	tr := newTestTraderWithBalance(balance)
	tr.strategy = s
	// The test catalog has no entry buffer, so a leverage-capped open would be
	// rejected at any worse fill; these tests are about the protocol, not the
	// caps (#747).
	tr.account.leverageUncapped = true
	return tr
}

// failingStrategy returns an order together with an error: the order must not be
// used.
type failingStrategy struct{}

func (failingStrategy) name() string { return "failing" }
func (failingStrategy) init() error  { return nil }
func (failingStrategy) onBars(context.Context, []marketdata.Bar) ([]*order, error) {
	return []*order{{instrument: "EURUSD", action: open, direction: long, orderType: marketOrder}}, errors.New("worker is gone")
}

func TestTrader_OnFrame_StopsWhenTheStrategyHasFailed(t *testing.T) {
	captureLogs(t)
	tr := newRemoteTrader(t, failingStrategy{})
	f := frame{availableAt: testStart, bars: []marketdata.Bar{{Instrument: "EURUSD", Time: testStart, AvailableAt: testStart}}}

	assert.ErrorContains(t, tr.onFrame(context.Background(), f), "worker is gone")
	assert.Empty(t, tr.broker.orders, "the order it returned was not submitted")
	assert.Empty(t, tr.rejected)
}

const remoteScenario = "a-reversal-exit"

func TestRemoteStrategy_BacktestMatchesInProcess(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	prices := scenarioPrices(t, remoteScenario)

	ref := &recorder{}
	require.NoError(t, (&backtest{}).runSeries(ctx, newRemoteTrader(t, ref), prices))
	require.Greater(t, len(ref.groups), 3, "the fixture gives several deliveries")

	w := startWorker(t, workerOpts{})
	remote := w.remote("remote")
	tr := newRemoteTrader(t, remote)
	require.NoError(t, (&backtest{}).runSeries(ctx, tr, prices))

	assert.Equal(t, jsonOf(t, ref.groups), jsonOf(t, w.finish()), "the worker saw the same groups, in the same order")
	assert.Empty(t, tr.broker.completed, "no orders, so nothing happened")
	assert.Empty(t, tr.account.trades, "no trades")
	assert.True(t, tr.account.balance.Equal(usd(1000)), "balance untouched")
}

func TestRemoteStrategy_BacktestFailsWhenTheWorkerDisconnects(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	prices := scenarioPrices(t, remoteScenario)

	w := startWorker(t, workerOpts{dropOn: 3})
	remote := w.remote("remote")

	err := (&backtest{}).runSeries(ctx, newRemoteTrader(t, remote), prices)
	require.Error(t, err, "a dead worker ends the run instead of hanging it")
	assert.ErrorContains(t, err, "strategy remote")
	assert.Len(t, w.finish(), 3, "the worker hung up on its third group, which the run never got an answer to")
}

// The example worker's rule, once as the worker answers it and once as an
// in-process strategy: open long on the third group with a stop below the close,
// close on the sixth if the entry filled and the stop has not taken it out.
const (
	ruleOpenAt  = 3
	ruleCloseAt = 6
)

var ruleStopDistance = num.MustParsePrice("0.015")

// feedbackRule is that rule, driven by the events the trader reports.
type feedbackRule struct {
	stopDistance num.Price
	groups       int
	inPosition   bool
}

func (r *feedbackRule) step(bars []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error) {
	for _, e := range events {
		switch {
		case e.Ref == "entry" && e.Kind == remotestrat.Filled:
			r.inPosition = true
		case e.Kind == remotestrat.Filled && e.Cause == "stop loss":
			r.inPosition = false
		}
	}
	r.groups++
	b := bars[0]
	c := b.OHLC().Close
	switch {
	case r.groups == ruleOpenAt:
		stop, err := c.Sub(r.stopDistance)
		if err != nil {
			return nil, err
		}
		return []remotestrat.Order{{Instrument: b.Instrument, Action: "open", Direction: "long", Price: c, StopLoss: stop, Ref: "entry"}}, nil
	case r.groups == ruleCloseAt && r.inPosition:
		return []remotestrat.Order{{Instrument: b.Instrument, Action: "close", Price: c}}, nil
	}
	return nil, nil
}

// ruleWorker is the rule as the worker's callback.
func ruleWorker(distance num.Price) func(int, []marketdata.Bar, []remotestrat.Event) ([]remotestrat.Order, error) {
	r := &feedbackRule{stopDistance: distance}
	return func(_ int, bars []marketdata.Bar, events []remotestrat.Event) ([]remotestrat.Order, error) {
		return r.step(bars, events)
	}
}

// inProcessRule is the same rule as an in-process strategy that asks for feedback:
// the reference the remote run is compared with.
type inProcessRule struct {
	rule    feedbackRule
	entry   *order
	pending []remotestrat.Event
	seen    [][]remotestrat.Event // the events given with each group
}

func newInProcessRule(distance num.Price) *inProcessRule {
	return &inProcessRule{rule: feedbackRule{stopDistance: distance}}
}

func (*inProcessRule) name() string { return "in-process-rule" }
func (*inProcessRule) init() error  { return nil }

func (s *inProcessRule) feedback(events []feedbackEvent) {
	for _, e := range events {
		ref := ""
		if e.order == s.entry {
			ref = "entry"
		}
		s.pending = append(s.pending, toWireEvent(e, ref))
	}
}

func (s *inProcessRule) onBars(_ context.Context, bars []marketdata.Bar) ([]*order, error) {
	events := s.pending
	if events == nil {
		events = []remotestrat.Event{} // as on the wire: an empty list, not null
	}
	s.pending = nil
	s.seen = append(s.seen, events)
	requests, err := s.rule.step(bars, events)
	if err != nil {
		return nil, err
	}
	var orders []*order
	for _, q := range requests {
		o := &order{instrument: q.Instrument, price: q.Price, stopLoss: q.StopLoss, orderType: marketOrder, Time: bars[0].Time}
		if q.Action == "open" {
			o.action, o.direction = open, long
			s.entry = o
		} else {
			o.action = close
		}
		orders = append(orders, o)
	}
	return orders, nil
}

// outcome is what a run came to: every order that ended or waits, with its sizing
// and fill, and the account.
type outcome struct {
	orders   []orderResult
	rejected []orderResult // refused before they reached the broker
	balance  num.Money
	trades   int
}

func outcomeOf(tr *trader) outcome {
	return outcome{
		orders:   orderResults(slices.Concat(tr.broker.completed, tr.broker.orders["EURUSD"])),
		rejected: orderResults(tr.rejected),
		balance:  tr.account.balance,
		trades:   len(tr.account.trades),
	}
}

func TestRemoteStrategy_OrdersMatchInProcess(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	prices := scenarioPrices(t, remoteScenario)

	inProc := newRemoteTrader(t, newInProcessRule(ruleStopDistance))
	require.NoError(t, (&backtest{}).runSeries(ctx, inProc, prices))
	want := outcomeOf(inProc)
	require.Len(t, want.orders, 3, "the open, the close, and the broker's stop cancelled by it")
	assert.Equal(t, stateFilled, want.orders[0].state, "open")
	assert.Equal(t, stateFilled, want.orders[1].state, "close")
	assert.Equal(t, stateCancelled, want.orders[2].state, "the stop")
	assert.Equal(t, 1, want.trades)
	assert.NotZero(t, want.orders[0].units, "the trader sized it, the strategy did not")

	w := startWorker(t, workerOpts{decide: ruleWorker(ruleStopDistance)})
	remote := w.remote("remote")
	tr := newRemoteTrader(t, remote)
	require.NoError(t, (&backtest{}).runSeries(ctx, tr, prices))
	w.finish()

	got := outcomeOf(tr)
	assert.Equal(t, want.orders, got.orders, "same orders, sizes, fills and times")
	assert.True(t, want.balance.Equal(got.balance), "same final balance: %s vs %s", want.balance, got.balance)
	assert.Equal(t, want.trades, got.trades)
	assert.Equal(t, orderHistoryOf(inProc), orderHistoryOf(tr), "same lifecycle")
}

func TestRemoteStrategy_FeedbackMatchesInProcess(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	tests := []struct {
		name     string
		distance num.Price
		balance  money
		want     []string // "group: kind action cause" of every event the worker is told
	}{
		{"fill then a close it asked for", ruleStopDistance, usd(1000), []string{
			"4: accepted open strategy", "4: filled open strategy",
			"7: accepted close strategy", "7: filled close strategy"}},
		{"a protective stop takes it out and the worker skips its close", num.MustParsePrice("0.002"), usd(1000), []string{
			"4: accepted open strategy", "4: filled open strategy",
			"6: filled close stop loss"}},
		{"a refusal at sizing reaches the worker with its reason", ruleStopDistance, usd(0), []string{
			"4: rejected open strategy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prices := scenarioPrices(t, remoteScenario)

			ref := newInProcessRule(tt.distance)
			inProc := newRemoteTraderWith(t, ref, tt.balance)
			require.NoError(t, (&backtest{}).runSeries(ctx, inProc, prices))

			w := startWorker(t, workerOpts{decide: ruleWorker(tt.distance)})
			remote := w.remote("remote")
			tr := newRemoteTraderWith(t, remote, tt.balance)
			require.NoError(t, (&backtest{}).runSeries(ctx, tr, prices))
			w.finish()

			var told []string
			for i, events := range w.events {
				for _, e := range events {
					told = append(told, fmt.Sprintf("%d: %s %s %s", i+1, e.Kind, e.Action, e.Cause))
				}
			}
			assert.Equal(t, tt.want, told)
			assert.Equal(t, jsonOf(t, ref.seen), jsonOf(t, w.events), "the worker is told what the in-process strategy is told")
			assert.Equal(t, outcomeOf(inProc), outcomeOf(tr), "and the runs end the same")
			assert.Len(t, w.events, len(w.groups), "every group carries an events list, possibly empty")
		})
	}
}

// orderHistoryOf is every order's lifecycle, by id.
func orderHistoryOf(tr *trader) map[string][]orderEvent {
	histories := make(map[string][]orderEvent)
	for _, o := range slices.Concat(tr.broker.completed, tr.broker.orders["EURUSD"]) {
		histories[o.id] = o.history
	}
	return histories
}

func TestRemoteStrategy_BadOrdersFailTheRunAndProcessNone(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	prices := scenarioPrices(t, remoteScenario)
	valid := remotestrat.Order{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000), StopLoss: px(109000)}

	tests := []struct {
		name   string
		orders []remotestrat.Order
		want   string
	}{
		{"open without a stop", []remotestrat.Order{{Instrument: "EURUSD", Action: "open", Direction: "long", Price: px(110000)}}, "stop loss"},
		{"unsupported action", []remotestrat.Order{{Instrument: "EURUSD", Action: "hedge", StopLoss: px(109000)}}, `unsupported action "hedge"`},
		{"a bad order after a good one", []remotestrat.Order{valid, {Instrument: "EURUSD", Action: "frobnicate"}}, "requested order 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := startWorker(t, workerOpts{decide: func(n int, _ []marketdata.Bar, _ []remotestrat.Event) ([]remotestrat.Order, error) {
				if n == ruleOpenAt {
					return tt.orders, nil
				}
				return nil, nil
			}})
			remote := w.remote("remote")
			tr := newRemoteTrader(t, remote)

			err := (&backtest{}).runSeries(ctx, tr, prices)
			require.ErrorContains(t, err, tt.want)
			assert.Empty(t, tr.broker.completed, "no order of the failed group was processed")
			assert.Empty(t, tr.broker.orders["EURUSD"])
			assert.Empty(t, tr.rejected)
			assert.Empty(t, tr.account.trades)
			assert.Len(t, w.finish(), ruleOpenAt, "the run stopped at the group that failed")
		})
	}
}

// emaxConfig is the built-in EMAX's settings (historical.go: windows 2 and 4, a 1%
// stop) and the tick of the instruments the scenarios trade, for the worker.
func emaxConfig() emaxworker.Config {
	return emaxworker.Config{Short: runShort, Long: runLong, StopPct: rateOnePercent, Tick: px(1)}
}

// serveEMAX is examples/emax as a strategy client, connected to a strategy listener
// as for a real run, through the public SDK only. It returns the session for
// RunOptions.Remote. When the test ends the run's result is sent, and the client
// must end cleanly on it.
func serveEMAX(t *testing.T, cfg emaxworker.Config) *remotestrat.Client {
	t.Helper()
	s, err := emaxworker.New(cfg)
	require.NoError(t, err)
	w := startSession(t, s.OnBars, s.Warm)
	t.Cleanup(func() {
		w.stop()
		require.NoError(t, w.runErr, "the client ends cleanly on the run's result")
	})
	return w.client()
}

// parityRun is one run, journaled.
type parityRun struct {
	journal string
	summary Summary
	text    string // Result.Write
}

func runParity(t *testing.T, opts RunOptions, series ...marketdata.Series) parityRun {
	t.Helper()
	return runParityFrom(t, opts, time.Time{}, series...)
}

// runParityFrom is runParity with the bars before tradeFrom as warm-up.
func runParityFrom(t *testing.T, opts RunOptions, tradeFrom time.Time, series ...marketdata.Series) parityRun {
	t.Helper()
	var buf bytes.Buffer
	opts.Journal = &buf
	res, err := RunSeriesWith(context.Background(), opts, "parity", tradeFrom, series...)
	require.NoError(t, err)
	var text bytes.Buffer
	require.NoError(t, res.Write(&text))
	return parityRun{journal: buf.String(), summary: res.Summary(), text: text.String()}
}

// assertParity says the remote run is the built-in run: the same orders in the same
// order, the same sizes and fills and exits, the same final positions and account.
// Only what names the strategy may differ.
func assertParity(t *testing.T, builtin, remote parityRun) {
	t.Helper()
	require.NotEmpty(t, builtin.journal)
	assert.Equal(t, builtin.journal, remote.journal,
		"every order transition, fill and protective exit, in the same order and to the same price")
	b, r := builtin.summary, remote.summary
	assert.Equal(t, StrategyEMAX, b.Strategy)
	assert.Equal(t, StrategyRemote, r.Strategy)
	b.Strategy, r.Strategy = "", ""
	assert.Equal(t, b, r, "orders, trades, balance, equity and open positions")
	assert.Equal(t, builtin.text, remote.text, "the summary a person reads")
}

func TestEMAXParity_RemoteMatchesBuiltInOnTheScenarios(t *testing.T) {
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			captureLogs(t)
			prices := scenarioPrices(t, scenario)

			builtin := runParity(t, RunOptions{}, prices)
			remote := runParity(t, RunOptions{Remote: serveEMAX(t, emaxConfig())}, prices)

			assertParity(t, builtin, remote)
		})
	}
}

// randomWalk is hourly mid bars for an instrument: a seeded walk in ticks, so a
// test gets many crossovers, stops and flips from data that is the same every time.
func randomWalk(instrument string, start int64, bars int, seed uint64) marketdata.Series {
	rng := rand.New(rand.NewPCG(seed, seed*7+1))
	t0 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	s := marketdata.Series{Source: "oanda", Instrument: instrument, Interval: "h1"}
	prev := start
	for i := range bars {
		closeP := prev + rng.Int64N(401) - 200 // up to 20 pips a bar
		hi := max(prev, closeP) + rng.Int64N(60)
		lo := min(prev, closeP) - rng.Int64N(60)
		at := t0.Add(time.Duration(i) * time.Hour)
		s.Bars = append(s.Bars, marketdata.Bar{
			Instrument: instrument, Time: at, AvailableAt: at.Add(time.Hour), Volume: 100,
			Mid: marketdata.OHLC{Open: px(prev), High: px(hi), Low: px(lo), Close: px(closeP)},
		})
		prev = closeP
	}
	return s
}

func TestEMAXParity_RemoteMatchesBuiltInOnALongTwoInstrumentWalk(t *testing.T) {
	captureLogs(t)
	eur, gbp := randomWalk("EURUSD", 110000, 1500, 1), randomWalk("GBPUSD", 125000, 1500, 2)

	builtin := runParity(t, RunOptions{}, eur, gbp)
	remote := runParity(t, RunOptions{Remote: serveEMAX(t, emaxConfig())}, eur, gbp)

	assertParity(t, builtin, remote)
	// The walk is not a vacuous comparison: it opens, flips and stops out.
	assert.Greater(t, builtin.summary.Orders.Filled, 100)
	assert.Greater(t, builtin.summary.Trades, 20)
	assert.Contains(t, builtin.journal, `"cause":"stop loss"`)
	assert.Contains(t, builtin.journal, `"direction":"short"`)
	assert.Positive(t, builtin.summary.Orders.Cancelled, "a close cancels the position's stop")
}

// The comparison can fail: a worker that differs in one setting is not the built-in
// strategy, and the journals say so.
func TestEMAXParity_ADifferentWorkerIsCaught(t *testing.T) {
	captureLogs(t)
	walk := randomWalk("EURUSD", 110000, 400, 6)
	wider := emaxConfig()
	wider.StopPct = num.MustParseRate("0.02")

	builtin := runParity(t, RunOptions{}, walk)
	other := runParity(t, RunOptions{Remote: serveEMAX(t, wider)}, walk)

	assert.NotEqual(t, builtin.journal, other.journal)
}

// The bars before tradeFrom reach a worker as warm-up, first and in order, and are
// not groups to decide: the worker is asked about nothing before tradeFrom.
func TestRunSeriesWith_AWorkerIsWarmedWithTheBarsBeforeTradeFrom(t *testing.T) {
	captureLogs(t)
	walk := randomWalk("EURUSD", 110000, 300, 3)
	from := walk.Bars[100].Time
	w := startWorker(t, workerOpts{})

	res, err := RunSeriesWith(context.Background(), RunOptions{Remote: w.client()}, "x", from, walk)

	require.NoError(t, err)
	groups := w.finish()
	require.Len(t, groups, 200, "one group for each bar from tradeFrom on")
	assert.Equal(t, from, groups[0][0].Time, "the first decision is at tradeFrom")
	require.Len(t, w.warmups, 100, "one warm-up message for each bar before it")
	assert.Equal(t, walk.Bars[0].Time, w.warmups[0][0].Time)
	assert.Equal(t, walk.Bars[99].Time, w.warmups[99][0].Time)
	assert.Equal(t, append(slices.Repeat([]string{"warm"}, 100), slices.Repeat([]string{"group"}, 200)...), w.log,
		"all the warm-up first, then the groups")
	assert.Equal(t, 200, res.Summary().Bars, "warm-up bars are not counted")
	assert.Zero(t, res.Summary().Orders.Submitted)
}

// A worker that is warmed trades like the built-in strategy that is warmed. The
// comparison is not vacuous: warming changes what the strategy does, so a cold run
// of the same bars differs.
func TestEMAXParity_RemoteMatchesBuiltInWhenBothAreWarmed(t *testing.T) {
	captureLogs(t)
	walk := randomWalk("EURUSD", 110000, 600, 8)
	from := walk.Bars[200].Time

	builtin := runParityFrom(t, RunOptions{}, from, walk)
	remote := runParityFrom(t, RunOptions{Remote: serveEMAX(t, emaxConfig())}, from, walk)

	assertParity(t, builtin, remote)
	cold := walk
	cold.Bars = walk.Bars[200:]
	assert.NotEqual(t, builtin.journal, runParity(t, RunOptions{}, cold).journal, "warm-up changes the trading")
	assert.Greater(t, builtin.summary.Orders.Filled, 30)
}

// Two instruments, warmed through the merged feed.
func TestEMAXParity_RemoteMatchesBuiltInWhenBothAreWarmedOnTwoInstruments(t *testing.T) {
	captureLogs(t)
	eur := randomWalk("EURUSD", 110000, 600, 9)
	gbp := randomWalk("GBPUSD", 125000, 600, 10)
	from := eur.Bars[250].Time

	builtin := runParityFrom(t, RunOptions{}, from, eur, gbp)
	remote := runParityFrom(t, RunOptions{Remote: serveEMAX(t, emaxConfig())}, from, eur, gbp)

	assertParity(t, builtin, remote)
	assert.Greater(t, builtin.summary.Orders.Filled, 30)
}

// A client that hangs up as the warm-up begins ends the run before anything is
// traded.
func TestRunSeriesWith_AClientThatDropsDuringWarmupFailsTheRun(t *testing.T) {
	captureLogs(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	handed := make(chan *remotestrat.Client, 1)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- remotestrat.ServeRuns(ctx, ln, func(_ context.Context, _ remotestrat.RunRequest, s *remotestrat.Session) (remotestrat.Result, error) {
			if err := s.Accept("run_test"); err != nil {
				return remotestrat.Result{}, err
			}
			handed <- s.Client
			time.Sleep(200 * time.Millisecond) // the engine runs on the session meanwhile
			return remotestrat.Result{RunID: "run_test", Status: remotestrat.StatusFailed}, nil
		})
	}()
	t.Cleanup(func() { cancel(); <-served })

	// A client by hand: it asks for the run, is accepted and hangs up.
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	body := `{"run":{"instruments":["EURUSD"],"interval":"h1","from":"2024-01-01T00:00:00Z","to":"2024-02-01T00:00:00Z"}}`
	_, err = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	require.NoError(t, err)
	var prefix [4]byte
	_, err = io.ReadFull(conn, prefix[:])
	require.NoError(t, err)
	_, err = io.ReadFull(conn, make([]byte, binary.BigEndian.Uint32(prefix[:])))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	walk := randomWalk("EURUSD", 110000, 100, 3)
	var journal bytes.Buffer
	_, err = RunSeriesWith(context.Background(), RunOptions{Remote: <-handed, Journal: &journal}, "x", walk.Bars[50].Time, walk)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "warm-up")
	assert.Empty(t, journal.String())
}

// decided is a trader on 10,000 that has been handed one frame at 1.10000 and
// the orders a strategy answered it with.
func decided(t *testing.T, opts func(*trader), orders ...*order) *trader {
	t.Helper()
	captureLogs(t)
	tr := newTestTraderWithBalance(usd(10000))
	tr.strategy = &scriptStrategy{orders: orders}
	if opts != nil {
		opts(tr)
	}
	require.NoError(t, tr.onFrame(context.Background(), frameOf(riskBar(0, 110000, 110000, 110000, 110000))))
	return tr
}

func frameOf(b marketdata.Bar) frame {
	return frame{availableAt: b.AvailableAt, bars: []marketdata.Bar{b}}
}

func marketOpen(d direction, claim, stop int64) *order {
	return &order{instrument: "EURUSD", direction: d, action: open, orderType: marketOrder, price: px(claim), stopLoss: px(stop)}
}

// Issue #745: a market open is sized from the close of the decision bar, so the
// price the strategy claims changes nothing.
func TestTrader_OnFrame_AMarketOpenIsSizedFromTheDecisionClose(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dir   direction
		claim int64
		stop  int64
	}{
		{"long, true claim", long, 110000, 109450},
		{"long, claim next to the stop", long, 109451, 109450},
		{"long, claim far above", long, 150000, 109450},
		{"short, claim next to the stop", short, 110549, 110550},
		{"short, claim far below", short, 50000, 110550},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := marketOpen(tc.dir, tc.claim, tc.stop)

			tr := decided(t, nil, o)

			require.Equal(t, stateSubmitted, o.state)
			assert.Equal(t, qty(18181), o.units, "100 over a 0.00550 stop")
			assert.Equal(t, px(110000), o.price)
			reserved := reservedOf(t, tr.broker, tr.account.id)
			assert.Equal(t, num.MustParseMoney("399.982", usdCurrency), reserved, "margin is reserved at the close too")
		})
	}
}

// The decision close is an observation and can sit between ticks; the reference
// price is an order price, rounded to a whole tick against the order (#750): a
// long's up, a short's down, away from its stop. A close that rounds to nothing
// is no decision price.
func TestTrader_OnFrame_ADecisionCloseBetweenTicksIsRoundedAgainstTheOrder(t *testing.T) {
	for _, tc := range []struct {
		dir   direction
		stop  int64
		close string
		want  string
	}{
		{long, 109450, "1.100005", "1.10001"},
		{short, 110550, "1.100005", "1.10000"},
	} {
		t.Run(tc.dir.String(), func(t *testing.T) {
			captureLogs(t)
			tr := newTestTraderWithBalance(usd(10000))
			c := num.MustParsePrice(tc.close)
			o := marketOpen(tc.dir, 110000, tc.stop)
			o.price = c // the strategy asks for the close it saw, as EMAX does
			tr.strategy = &scriptStrategy{orders: []*order{o}}
			b := riskBar(0, 110000, 110010, 109990, 110000)
			b.Mid.Close = c

			require.NoError(t, tr.onFrame(context.Background(), frameOf(b)))

			require.Equal(t, stateSubmitted, o.state)
			assert.Equal(t, c, o.decisionClose, "the close as it was")
			assert.Equal(t, num.MustParsePrice(tc.want), o.price)
			assert.Equal(t, c, o.claimedPrice, "kept as what the strategy asked")
		})
	}
	t.Run("below a tick", func(t *testing.T) {
		captureLogs(t)
		tr := newTestTraderWithBalance(usd(10000))
		o := marketOpen(short, 1, 2)
		tr.strategy = &scriptStrategy{orders: []*order{o}}
		tiny := num.MustParsePrice("0.000004")
		b := riskBar(0, 1, 1, 0, 1)
		b.Mid = marketdata.OHLC{Open: tiny, High: tiny, Low: tiny, Close: tiny}

		require.NoError(t, tr.onFrame(context.Background(), frameOf(b)))

		assert.Equal(t, stateRejected, o.state)
		assert.Contains(t, o.history[len(o.history)-1].reason, errNoDecisionPrice.Error())
		assert.Equal(t, []*order{o}, tr.rejected)
	})
}

// The crafted order of the #743 audit: a claimed 1.00050 over a stop at 1.00000
// while the market is at 1.10000 used to stand to lose twice the account.
func TestTrader_OnFrame_AClaimedPriceCannotEnlargeAMarketOpen(t *testing.T) {
	o := marketOpen(long, 100050, 100000)

	tr := decided(t, nil, o)
	require.NoError(t, tr.broker.onFrame(context.Background(), frameOf(riskBar(1, 110000, 110000, 110000, 110000))))

	require.Equal(t, stateFilled, o.state)
	loss, err := tr.account.positions["EURUSD"].pnlAt(o.stopLoss, usdCurrency)
	require.NoError(t, err)
	assert.Equal(t, mneg(usd(100)), loss, "1% at the stop from this fill, not 200%")
}

func TestTrader_OnFrame_AStopNotBeyondTheCloseRejectsAMarketOpen(t *testing.T) {
	for name, o := range map[string]*order{
		"long, stop above the close":  marketOpen(long, 120000, 111000),
		"long, stop at the close":     marketOpen(long, 120000, 110000),
		"short, stop below the close": marketOpen(short, 100000, 109000),
		"short, stop at the close":    marketOpen(short, 100000, 110000),
	} {
		t.Run(name, func(t *testing.T) {
			tr := decided(t, nil, o)

			assert.Equal(t, stateRejected, o.state)
			assert.Contains(t, o.history[len(o.history)-1].reason, errStopBeyondClose.Error())
			assert.Equal(t, []*order{o}, tr.rejected)
			assert.Empty(t, tr.broker.orders["EURUSD"])
		})
	}
}

func TestTrader_OnFrame_AMarketOpenWithNoBarOfItsInstrumentIsRejected(t *testing.T) {
	o := marketOpen(long, 110000, 109450)
	o.instrument = "GBPUSD"
	// A strategy outside the frame stamps its own time.
	o.Time = testStart.AddDate(0, 0, 1)

	tr := decided(t, func(tr *trader) { tr.strategy = &fixedAnswer{o} }, nil...)

	assert.Equal(t, stateRejected, o.state)
	assert.Contains(t, o.history[len(o.history)-1].reason, errNoDecisionPrice.Error())
	assert.Equal(t, []*order{o}, tr.rejected)
}

// The stop and target of a market open are judged against the decision close,
// 1.10000, and never against the claim: a claim cannot make a good order illegal.
func TestTrader_OnFrame_AClaimCannotInvalidateAGoodMarketOpen(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		direction                 string
		claim, stop, target, size int64
	}{
		{"long, stop above the claim", "long", 108000, 109000, 112000, 10000},
		{"long, target below the claim", "long", 115000, 109000, 112000, 10000},
		{"short, stop below the claim", "short", 112000, 111000, 108000, 10000},
		{"short, target above the claim", "short", 105000, 111000, 108000, 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			// Mapped as a worker's request is, which validates it first.
			o, err := toOrder(remotestrat.Order{
				Instrument: "EURUSD", Action: "open", Direction: tc.direction,
				Price: px(tc.claim), StopLoss: px(tc.stop), TakeProfit: px(tc.target),
			}, testStart)
			require.NoError(t, err)

			decided(t, func(tr *trader) { tr.broker.journal = newJournal(&buf) }, o)

			require.Equal(t, stateSubmitted, o.state)
			assert.Equal(t, qty(tc.size), o.units, "100 over a 0.01000 stop")
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			require.Len(t, lines, 3)
			assert.Contains(t, lines[0], `"price":"`+px(tc.claim).String()+`"`, "requested keeps the claim")
			assert.Contains(t, lines[1], `"price":"1.1"`, "sized says the decision close")
		})
	}
}

// A stop or target the claim makes look right, but the close does not, is a
// recorded rejection: the run goes on and no exit is ever placed.
func TestTrader_OnFrame_AClaimCannotHideAWrongSideStopOrTarget(t *testing.T) {
	for _, tc := range []struct {
		name                string
		direction           string
		claim, stop, target int64
		want                error
	}{
		{"long, target below the close", "long", 108000, 107000, 109000, errTargetBeyondClose},
		{"long, target at the close", "long", 108000, 107000, 110000, errTargetBeyondClose},
		{"short, target above the close", "short", 112000, 113000, 111000, errTargetBeyondClose},
		{"short, target at the close", "short", 112000, 113000, 110000, errTargetBeyondClose},
		{"long, stop above the close", "long", 112000, 111000, 113000, errStopBeyondClose},
		{"short, stop below the close", "short", 108000, 109000, 107000, errStopBeyondClose},
		{"long, claim true and target wrong", "long", 110000, 109000, 109500, errTargetBeyondClose},
		{"long, claim true and stop wrong", "long", 110000, 111000, 0, errStopBeyondClose},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The claim is not judged, so even the last two are accepted here.
			o, err := toOrder(remotestrat.Order{
				Instrument: "EURUSD", Action: "open", Direction: tc.direction,
				Price: px(tc.claim), StopLoss: px(tc.stop), TakeProfit: px(tc.target),
			}, testStart)
			require.NoError(t, err)

			tr := decided(t, nil, o)

			require.Equal(t, stateRejected, o.state)
			assert.Contains(t, o.history[len(o.history)-1].reason, tc.want.Error())
			assert.Equal(t, []*order{o}, tr.rejected)
			assert.Empty(t, tr.broker.orders["EURUSD"])
		})
	}
}

// A resting entry is judged against its trigger, wherever the market is.
func TestTrader_OnFrame_ARestingEntryIsJudgedAgainstItsTrigger(t *testing.T) {
	for _, typ := range []string{"limit", "stop"} {
		t.Run(typ, func(t *testing.T) {
			q := remotestrat.Order{
				Instrument: "EURUSD", Action: "open", Direction: "long", Type: typ,
				Price: px(108000), StopLoss: px(107000), TakeProfit: px(109000),
			}
			o, err := toOrder(q, testStart)
			require.NoError(t, err)

			decided(t, nil, o)

			assert.Equal(t, stateSubmitted, o.state, "target below the close but above the trigger")

			q.StopLoss = px(108500) // below the close, above the trigger
			_, err = toOrder(q, testStart)
			assert.ErrorIs(t, err, errInvalidOrder)
		})
	}
}

// A market open made outside a frame has no decision close: its own price is
// all there is to judge it by.
func TestTrader_HandleOrder_AnUndecidedMarketOpenIsJudgedAgainstItsPrice(t *testing.T) {
	captureLogs(t)
	o := marketOpen(long, 110000, 111000)
	o.Time = testStart
	tr := newTestTraderWithBalance(usd(10000))

	require.NoError(t, tr.handleOrder(context.Background(), o))

	assert.Equal(t, stateRejected, o.state)
	assert.Contains(t, o.history[len(o.history)-1].reason, errStopBeyondClose.Error())
}

// Planned risk is measured from the price the order was sized from, the decision
// close, while the requested line keeps the price the strategy asked.
func TestTrader_OnFrame_PlannedRiskUsesTheDecisionClose(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dir         direction
		claim, stop int64
	}{
		{"long", long, 109451, 109450},
		{"short", short, 110549, 110550},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			o := marketOpen(tc.dir, tc.claim, tc.stop)

			decided(t, func(tr *trader) { tr.broker.journal = newJournal(&buf) }, o)

			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			require.Len(t, lines, 3)
			assert.Contains(t, lines[0], `"price":"`+px(tc.claim).String()+`"`)
			assert.NotContains(t, lines[0], `"planned_risk"`)
			assert.Contains(t, lines[1], `"price":"1.1"`)
			// 18181 units x 0.00550, not x the claim's 0.00001.
			assert.Contains(t, lines[1], `"binding_limit":"risk","planned_risk":{"amount":"99.9955","currency":"USD"}`)
		})
	}
}

// fixedAnswer answers every frame with one order, as it is.
type fixedAnswer struct{ o *order }

func (*fixedAnswer) name() string { return "fixed" }
func (*fixedAnswer) init() error  { return nil }
func (s *fixedAnswer) onBars(context.Context, []marketdata.Bar) ([]*order, error) {
	return []*order{s.o}, nil
}

// An unknown instrument stays a fatal error, not a missing price.
func TestTrader_OnFrame_AnUnknownInstrumentIsStillAnError(t *testing.T) {
	captureLogs(t)
	o := marketOpen(long, 110000, 109450)
	o.instrument, o.Time = "EURJPY", testStart
	tr := newTestTraderWithBalance(usd(10000))
	tr.strategy = &fixedAnswer{o}

	err := tr.onFrame(context.Background(), frameOf(riskBar(0, 110000, 110000, 110000, 110000)))

	require.ErrorIs(t, err, errUnknownInstrument)
}

// A limit or stop entry's price is its trigger and is kept.
func TestTrader_OnFrame_ARestingEntryKeepsItsTrigger(t *testing.T) {
	for _, typ := range []orderType{limitOrder, stopOrder} {
		t.Run(typ.String(), func(t *testing.T) {
			o := marketOpen(long, 109000, 108450)
			o.orderType = typ

			decided(t, nil, o)

			require.Equal(t, stateSubmitted, o.state)
			assert.Equal(t, px(109000), o.price)
			assert.Equal(t, qty(18181), o.units)
		})
	}
}

// The journal keeps what was asked on the requested line and says on the sized
// line which price replaced it; a true claim adds nothing.
func TestTrader_OnFrame_TheJournalShowsTheAskedAndTheSizingPrice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim int64
		sized string
	}{{"replaced", 109451, `"price":"1.1"`}, {"unchanged", 110000, ""}} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			o := marketOpen(long, tc.claim, 109450)

			decided(t, func(tr *trader) { tr.broker.journal = newJournal(&buf) }, o)

			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			require.Len(t, lines, 3)
			assert.Contains(t, lines[0], `"price":"`+px(tc.claim).String()+`"`)
			if tc.sized == "" {
				assert.NotContains(t, lines[1], `"price"`)
			} else {
				assert.Contains(t, lines[1], tc.sized)
			}
			assert.NotContains(t, lines[2], `"price"`)
		})
	}
}

func TestCloseOf(t *testing.T) {
	gbp := riskBar(0, 130000, 130000, 130000, 130000)
	gbp.Instrument = "GBPUSD"
	bars := []marketdata.Bar{riskBar(0, 110000, 110000, 110000, 110000), gbp}

	for _, buys := range []bool{true, false} { // no quotes: the bar's own close either way
		assert.Equal(t, px(130000), closeOf(bars, "GBPUSD", buys))
		assert.Equal(t, px(110000), closeOf(bars, "EURUSD", buys))
		assert.True(t, closeOf(bars, "USDJPY", buys).IsZero())
		assert.True(t, closeOf(nil, "EURUSD", buys).IsZero())
	}
}

// On a quoted bar a buy's close is the ask's and a sell's the bid's (#761).
func TestCloseOf_AQuotedBarGivesTheSideClose(t *testing.T) {
	b := spreadBar(0, 110000, 110100, 109900, 110050)
	bars := []marketdata.Bar{b}

	assert.Equal(t, b.Ask.Close, closeOf(bars, "EURUSD", true))
	assert.Equal(t, b.Bid.Close, closeOf(bars, "EURUSD", false))
}

// A fill past the bound reaches the strategy as a rejection, is journaled with
// the bound and is counted.
func TestTrader_OnFrame_AFillPastTheBoundIsReportedAndRecorded(t *testing.T) {
	captureLogs(t)
	var buf bytes.Buffer
	o := marketOpen(long, 110000, 109450)
	o.Time = testStart
	br := newBroker("sim", boundedMarkets())
	br.journal = newJournal(&buf)
	rec := &eventRecorder{orders: []*order{o}}
	tr := &trader{broker: br, account: br.addAccount("sim123", usd(10000)), strategy: rec}
	ctx := context.Background()

	require.NoError(t, tr.onFrame(ctx, frameOf(riskBar(0, 110000, 110000, 110000, 110000))))
	require.NoError(t, tr.onFrame(ctx, frameOf(riskBar(1, 110021, 110021, 110021, 110021))))

	require.NotEmpty(t, rec.events)
	last := rec.events[len(rec.events)-1]
	assert.Equal(t, stateRejected, last.state)
	assert.Contains(t, last.reason, errPriceBound.Error())
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 4)
	assert.Contains(t, lines[1], `"entry_buffer":"0.0002","price_bound":"1.1002","risk_at_bound":{"amount":"99.9951","currency":"USD"}`)
	assert.Contains(t, lines[3], `"state":"rejected"`)
	assert.Contains(t, lines[3], `"price_bound":"1.1002"`)
	result, err := newResult("x", 2, tr)
	require.NoError(t, err)
	assert.Equal(t, 1, result.rejected)
	assert.Equal(t, 1, result.outsideBound)
}

// eventRecorder returns its orders once and keeps the events it is told.
type eventRecorder struct {
	orders []*order
	events []feedbackEvent
}

func (*eventRecorder) name() string { return "events" }
func (*eventRecorder) init() error  { return nil }
func (r *eventRecorder) feedback(events []feedbackEvent) {
	r.events = append(r.events, events...)
}
func (r *eventRecorder) onBars(context.Context, []marketdata.Bar) ([]*order, error) {
	orders := r.orders
	r.orders = nil
	return orders, nil
}

// halfTicks gives each bar of s a bid at its mid and an ask seven points above it:
// an odd spread, so the bar's mid (MidOf) is half a tick above a whole one, as a
// real mid often is. The series stays valid.
func halfTicks(t *testing.T, s marketdata.Series) marketdata.Series {
	t.Helper()
	s.Bars = slices.Clone(s.Bars)
	for i := range s.Bars {
		b := &s.Bars[i]
		m := b.Mid
		b.Bid = m
		b.Ask = marketdata.OHLC{Open: px(points(m.Open) + 7), High: px(points(m.High) + 7),
			Low: px(points(m.Low) + 7), Close: px(points(m.Close) + 7)}
		mid, err := marketdata.MidOf(b.Bid, b.Ask)
		require.NoError(t, err)
		b.Mid = mid
	}
	require.NoError(t, s.Validate())
	return s
}

// onTick reports whether p is a whole number of EURUSD's ticks.
func onTick(t *testing.T, p num.Price) bool {
	t.Helper()
	r, err := p.RoundDown(px(1))
	require.NoError(t, err)
	return r.Equal(p)
}

// A strategy is shown every bar exactly as the data gave it (#750): its bid, its
// ask and a mid half a tick off a whole one, in warm-up and in every decided
// group, through the strategy protocol. A bar is an observation; only the prices
// orders trade at are rounded.
func TestRunSeriesWith_ARemoteStrategyIsShownTheWholeBar(t *testing.T) {
	captureLogs(t)
	walk := halfTicks(t, randomWalk("EURUSD", 110000, 120, 5))
	require.False(t, onTick(t, walk.Bars[0].Mid.Open), "the mid is between two ticks")
	from := walk.Bars[40].Time
	w := startWorker(t, workerOpts{})

	res, err := RunSeriesWith(context.Background(), RunOptions{Remote: w.client()}, "x", from, walk)

	require.NoError(t, err)
	groups := w.finish()
	require.Len(t, groups, 80)
	require.Len(t, w.warmups, 40)
	var shown []marketdata.Bar
	for _, bars := range append(w.warmups, groups...) {
		shown = append(shown, bars...)
	}
	assert.Equal(t, walk.Bars, shown, "every bar, every series, unrounded")
	assert.Equal(t, []PriceSeries{{Instrument: "EURUSD", Bars: 80, QuotedBars: 80}}, res.Summary().PriceSeries)
}

// Issue #761: on a quoted bar a market open is sized from the close of the side
// it trades, a long's ask and a short's bid, so its planned risk includes the
// spread it pays to enter: filled at that side's next open, the stop loses 1%.
func TestTrader_OnFrame_AMarketOpenOnAQuotedBarIsSizedFromItsSide(t *testing.T) {
	for _, tc := range []struct {
		dir        direction
		stop, side int64
	}{{long, 109450, 110010}, {short, 110550, 109990}} {
		t.Run(tc.dir.String(), func(t *testing.T) {
			captureLogs(t)
			o := marketOpen(tc.dir, 110000, tc.stop) // the strategy claims the mid
			tr := newTestTraderWithBalance(usd(10000))
			tr.strategy = &scriptStrategy{orders: []*order{o}}
			require.NoError(t, tr.onFrame(context.Background(), frameOf(spreadBar(0, 110000, 110000, 110000, 110000))))
			assert.Equal(t, px(tc.side), o.price, "sized from the side's close")

			require.NoError(t, tr.broker.onFrame(context.Background(), frameOf(spreadBar(1, 110000, 110000, 110000, 110000))))

			require.Equal(t, stateFilled, o.state)
			assert.Equal(t, px(tc.side), o.fillPrice)
			loss, err := tr.account.positions["EURUSD"].pnlAt(o.stopLoss, usdCurrency)
			require.NoError(t, err)
			// Units round down, so the loss is just under 1%; sized from the mid
			// (0.00550 to the stop) it would have been about $101.82.
			atMost, err := loss.Cmp(mneg(usd(100)))
			require.NoError(t, err)
			assert.GreaterOrEqual(t, atMost, 0, "no more than 1%% at the stop: %s", loss)
			justUnder, err := loss.Cmp(mneg(num.MustParseMoney("99.99", usdCurrency)))
			require.NoError(t, err)
			assert.Negative(t, justUnder, "just under 1%%: %s", loss)
		})
	}
}
