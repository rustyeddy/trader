package strategy

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTrader is a hand-written Trader at the address: it reads the run request
// into got, then does what script says on the connection.
func fakeTrader(t *testing.T, script func(c net.Conn)) (addr string, got <-chan runMessage) {
	t.Helper()
	in := make(chan runMessage, 1)
	addr = rawWorker(t, func(c net.Conn) {
		var req runMessage
		if readMessage(c, &req) != nil {
			return
		}
		in <- req
		script(c)
	})
	return addr, in
}

func TestRun_ChecksTheRequestBeforeDialing(t *testing.T) {
	for _, addr := range []string{"8.8.8.8:9100", "example.com:9100", "0.0.0.0:9100", "no-port"} {
		_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)
		assert.Error(t, err, addr)
	}
	_, err := Run(context.Background(), "127.0.0.1:1", RunRequest{}, askForOneOrder)
	assert.ErrorContains(t, err, "run request")
}

func TestRun_NothingListening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	_, err = Run(context.Background(), addr, goodRequest, askForOneOrder)

	assert.Error(t, err)
}

func TestRun_SendsTheRequestAndFollowsTradersMessagesToTheResult(t *testing.T) {
	warm := []marketdata.Bar{{Instrument: "EURUSD", Volume: 1}}
	live := []marketdata.Bar{{Instrument: "EURUSD", Volume: 2}}
	events := []Event{{Kind: Filled, ID: "sim-1", Instrument: "EURUSD", Action: "open", Cause: "strategy"}}
	var replies []ordersMessage
	addr, got := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_7"}})
		_ = writeMessage(c, barsMessage{Bars: warm, Events: []Event{}, Warmup: true})
		replies = append(replies, readReply(t, c))
		_ = writeMessage(c, barsMessage{Bars: live, Events: events})
		replies = append(replies, readReply(t, c))
		_ = writeMessage(c, resultMessage{Result: Result{RunID: "run_7", Status: StatusCompleted, Summary: []byte(`{"trades":1}`)}})
	})
	var warmed, decided [][]marketdata.Bar
	var seen []Event

	res, err := Run(context.Background(), addr, goodRequest,
		func(bars []marketdata.Bar, ev []Event) ([]Order, error) {
			decided, seen = append(decided, bars), ev
			return []Order{{Instrument: "EURUSD", Action: "close"}}, nil
		},
		WithWarmup(func(bars []marketdata.Bar) { warmed = append(warmed, bars) }))

	require.NoError(t, err)
	assert.Equal(t, goodRequest, (<-got).Run)
	assert.Equal(t, "run_7", res.RunID)
	assert.Equal(t, StatusCompleted, res.Status)
	assert.JSONEq(t, `{"trades":1}`, string(res.Summary))
	assert.Equal(t, [][]marketdata.Bar{warm}, warmed)
	assert.Equal(t, [][]marketdata.Bar{live}, decided, "a warm-up group never reaches onBars")
	assert.Equal(t, events, seen)
	require.Len(t, replies, 2)
	assert.Empty(t, replies[0].Orders, "a warm-up is answered with no orders")
	assert.NotNil(t, replies[0].Orders, "an empty list on the wire, not null")
	assert.Len(t, replies[1].Orders, 1)
}

func readReply(t *testing.T, c net.Conn) ordersMessage {
	t.Helper()
	var r ordersMessage
	require.NoError(t, readMessage(c, &r))
	return r
}

func TestRun_WithoutAWarmupFunctionWarmupBarsAreAnsweredAndIgnored(t *testing.T) {
	var reply ordersMessage
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		_ = writeMessage(c, barsMessage{Bars: oneBar, Events: []Event{}, Warmup: true})
		reply = readReply(t, c)
		_ = writeMessage(c, resultMessage{Result: Result{RunID: "run_1", Status: StatusCompleted}})
	})
	calls := 0

	_, err := Run(context.Background(), addr, goodRequest, func([]marketdata.Bar, []Event) ([]Order, error) { calls++; return nil, nil })

	require.NoError(t, err)
	assert.Zero(t, calls)
	assert.NotNil(t, reply.Orders)
}

func TestRun_ARefusalIsAnErrorWithTradersReason(t *testing.T) {
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Error: "no bars for EURUSD"})
	})

	res, err := Run(context.Background(), addr, goodRequest, askForOneOrder)

	assert.ErrorContains(t, err, "the trader refused the run: no bars for EURUSD")
	assert.Nil(t, res)
}

func TestRun_AnAnswerThatIsNeitherAcceptedNorAnErrorIsAnError(t *testing.T) {
	for _, body := range []string{`{}`, `{"accepted":{"run_id":""}}`, `{"accepted":{"run_id":"r"},"x":1}`, `{"orders":[]}`} {
		addr, _ := fakeTrader(t, func(c net.Conn) { writeRaw(c, body) })
		_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)
		assert.Error(t, err, body)
	}
}

func TestRun_ProtocolViolationsFromTraderAreErrors(t *testing.T) {
	accepted := startMessage{Accepted: &acceptedRun{RunID: "run_1"}}
	for name, body := range map[string]string{
		"bars with no events list":   `{"bars":[]}`,
		"a result that carries bars": `{"bars":[],"events":[],"result":{"run_id":"r","status":"completed"}}`,
		"a result that carries gaps": `{"gaps":[],"result":{"run_id":"run_1","status":"completed"}}`,
		"a field the protocol lacks": `{"bars":[],"events":[],"extra":1}`,
		"not json":                   `nope`,
	} {
		t.Run(name, func(t *testing.T) {
			addr, _ := fakeTrader(t, func(c net.Conn) {
				_ = writeMessage(c, accepted)
				writeRaw(c, body)
			})
			_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)
			assert.Error(t, err)
		})
	}
}

func TestRun_AResultThatIsNotForTheAcceptedRunOrHasNoFinalStatusIsAnError(t *testing.T) {
	accepted := startMessage{Accepted: &acceptedRun{RunID: "run_1"}}
	for name, res := range map[string]Result{
		"another run":        {RunID: "run_2", Status: StatusCompleted},
		"no run id":          {Status: StatusCompleted},
		"no status":          {RunID: "run_1"},
		"a status not final": {RunID: "run_1", Status: "running"},
	} {
		t.Run(name, func(t *testing.T) {
			addr, _ := fakeTrader(t, func(c net.Conn) {
				_ = writeMessage(c, accepted)
				_ = writeMessage(c, resultMessage{Result: res})
			})
			_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)
			assert.Error(t, err)
		})
	}
}

func TestRun_TraderHangingUpBeforeTheResultIsAnError(t *testing.T) {
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
	})

	_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)

	assert.ErrorContains(t, err, "closed the connection before the result")
}

func TestRun_AFailingOnBarsEndsTheRunWithItsError(t *testing.T) {
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		_ = writeMessage(c, barsMessage{Bars: oneBar, Events: []Event{}})
		var r ordersMessage
		_ = readMessage(c, &r) // EOF: the client hung up
	})

	_, err := Run(context.Background(), addr, goodRequest, func([]marketdata.Bar, []Event) ([]Order, error) {
		return nil, assert.AnError
	})

	assert.ErrorIs(t, err, assert.AnError)
}

func TestRun_CancellingTheContextAbandonsAWaitingRun(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	addr, _ := fakeTrader(t, func(c net.Conn) { <-release }) // never answers

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := Run(ctx, addr, goodRequest, askForOneOrder, WithQueueTimeout(time.Minute))

	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestRun_CancellingTheContextAbandonsAFollowedRun(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		<-release // accepted, then silent
	})

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := Run(ctx, addr, goodRequest, askForOneOrder)

	assert.ErrorIs(t, err, context.Canceled)
}

func TestRun_ATraderThatNeverAcceptsIsGivenUpOn(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	addr, _ := fakeTrader(t, func(c net.Conn) { <-release })

	start := time.Now()
	_, err := Run(context.Background(), addr, goodRequest, askForOneOrder, WithQueueTimeout(100*time.Millisecond))

	assert.ErrorContains(t, err, "did not accept the run within 100ms")
	assert.Less(t, time.Since(start), 2*time.Second)
}

var oneGap = []Gap{{Instrument: "EURUSD", Kind: "known_hole", Start: utc(2024, 1), End: utc(2024, 1).Add(2 * time.Hour), Bars: 2}}

// WithGaps sets the request's field, and its function gets each message's gaps before
// the bars of that message reach the warm-up function or onBars.
func TestRun_WithGapsAsksForThemAndGivesThemBeforeTheBars(t *testing.T) {
	later := []Gap{{Instrument: "GBPUSD", Kind: "unexplained", Start: utc(2024, 2), End: utc(2024, 3), Bars: 5}}
	addr, got := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		for _, m := range []barsMessage{
			{Bars: oneBar, Events: []Event{}, Warmup: true},
			{Bars: oneBar, Events: []Event{}, Warmup: true, Gaps: oneGap},
			{Bars: oneBar, Events: []Event{}, Gaps: later},
			{Bars: oneBar, Events: []Event{}},
		} {
			_ = writeMessage(c, m)
			readReply(t, c)
		}
		_ = writeMessage(c, resultMessage{Result: Result{RunID: "run_1", Status: StatusCompleted}})
	})
	var log []string
	var told []Gap

	_, err := Run(context.Background(), addr, goodRequest,
		func([]marketdata.Bar, []Event) ([]Order, error) { log = append(log, "bars"); return nil, nil },
		WithWarmup(func([]marketdata.Bar) { log = append(log, "warm") }),
		WithGaps(func(gaps []Gap) { log = append(log, "gaps"); told = append(told, gaps...) }))

	require.NoError(t, err)
	assert.True(t, (<-got).Run.Gaps, "the option sets the request's field")
	assert.Equal(t, []string{"warm", "gaps", "warm", "gaps", "bars", "bars"}, log)
	assert.Equal(t, append(append([]Gap{}, oneGap...), later...), told)
}

// Without WithWarmup the warm-up bars are ignored, but the gaps that came with them are
// still given, as WithGaps says.
func TestRun_WithGapsAndNoWarmupFunctionIsStillToldOfWarmupGaps(t *testing.T) {
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		_ = writeMessage(c, barsMessage{Bars: oneBar, Events: []Event{}, Warmup: true, Gaps: oneGap})
		readReply(t, c)
		_ = writeMessage(c, resultMessage{Result: Result{RunID: "run_1", Status: StatusCompleted}})
	})
	var told []Gap

	_, err := Run(context.Background(), addr, goodRequest, askForOneOrder, WithGaps(func(gaps []Gap) { told = gaps }))

	require.NoError(t, err)
	assert.Equal(t, oneGap, told)
}

// The request's field and the function that receives the gaps cannot disagree.
func TestRun_GapsWithNothingToReceiveThemIsRefusedBeforeDialing(t *testing.T) {
	req := goodRequest
	req.Gaps = true
	for name, opts := range map[string][]Option{"no option": nil, "a nil function": {WithGaps(nil)}} {
		_, err := Run(context.Background(), "127.0.0.1:1", req, askForOneOrder, opts...)
		assert.ErrorContains(t, err, "WithGaps", name)
	}
}

func TestRun_ANilGapsFunctionAsksForNothing(t *testing.T) {
	addr, got := fakeTrader(t, func(c net.Conn) { _ = writeMessage(c, startMessage{Error: "no"}) })

	_, err := Run(context.Background(), addr, goodRequest, askForOneOrder, WithGaps(nil))

	require.Error(t, err)
	assert.Equal(t, goodRequest, (<-got).Run)
}

func TestRun_GapsThatWereNotAskedForAreAnError(t *testing.T) {
	addr, _ := fakeTrader(t, func(c net.Conn) {
		_ = writeMessage(c, startMessage{Accepted: &acceptedRun{RunID: "run_1"}})
		_ = writeMessage(c, barsMessage{Bars: oneBar, Events: []Event{}, Gaps: oneGap})
	})

	_, err := Run(context.Background(), addr, goodRequest, askForOneOrder)

	assert.ErrorContains(t, err, "not asked for")
}
