package strategy

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawWorker listens on loopback and hands the one connection it accepts to
// handle, which speaks the protocol by hand.
func rawWorker(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		handle(conn)
	}()
	return ln.Addr().String()
}

var oneBar = []marketdata.Bar{{Instrument: "EURUSD", Volume: 1}}

// dialClient is Trader's end of a connection to a hand-written peer at addr.
func dialClient(t *testing.T, addr string) (*Client, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = conn.Close() })
	return NewClient(conn), nil
}

// writeRaw sends body as one message, bypassing the types, so a test can send what
// a worker must not.
func writeRaw(c net.Conn, body string) {
	_, _ = c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
}

// answerWith is a worker that answers every group with the given raw body.
func answerWith(t *testing.T, body string) *Client {
	t.Helper()
	addr := rawWorker(t, func(c net.Conn) {
		for {
			var in barsMessage
			if readMessage(c, &in) != nil {
				return
			}
			writeRaw(c, body)
		}
	})
	r, err := dialClient(t, addr)
	require.NoError(t, err)
	return r
}

func TestClient_OnBars(t *testing.T) {
	ctx := context.Background()

	t.Run("an empty answer is no orders", func(t *testing.T) {
		r := answerWith(t, `{"orders":[]}`)
		for range 2 {
			orders, err := r.OnBars(ctx, oneBar, nil)
			require.NoError(t, err)
			assert.Empty(t, orders)
		}
	})
	t.Run("requested orders come back in order, prices exact", func(t *testing.T) {
		r := answerWith(t, `{"orders":[
			{"instrument":"EURUSD","action":"open","direction":"long","type":"limit","price":"1.10000","stop_loss":"1.09000","take_profit":"1.12000","ref":"entry"},
			{"instrument":"GBPUSD","action":"close"}]}`)
		orders, err := r.OnBars(ctx, oneBar, nil)
		require.NoError(t, err)
		require.Len(t, orders, 2)
		assert.Equal(t, Order{
			Instrument: "EURUSD", Action: "open", Direction: "long", Type: "limit",
			Price: num.MustParsePrice("1.1"), StopLoss: num.MustParsePrice("1.09"), TakeProfit: num.MustParsePrice("1.12"), Ref: "entry",
		}, orders[0])
		assert.Equal(t, Order{Instrument: "GBPUSD", Action: "close"}, orders[1])
	})
	t.Run("a field the worker may not send is an error", func(t *testing.T) {
		for _, field := range []string{`"id":"x"`, `"state":"filled"`, `"account":"a"`, `"fill_price":"1.1"`, `"nonsense":1`} {
			r := answerWith(t, `{"orders":[{"instrument":"EURUSD","action":"close",`+field+`}]}`)
			_, err := r.OnBars(ctx, oneBar, nil)
			assert.ErrorContains(t, err, "unknown field", field)
		}
	})
	t.Run("sends the events, and an empty list rather than null when there are none", func(t *testing.T) {
		requests := make(chan barsMessage, 2)
		addr := rawWorker(t, func(c net.Conn) {
			for {
				var in barsMessage
				if readMessage(c, &in) != nil {
					return
				}
				requests <- in
				writeRaw(c, `{"orders":[]}`)
			}
		})
		r, err := dialClient(t, addr)
		require.NoError(t, err)

		_, err = r.OnBars(ctx, oneBar, nil)
		require.NoError(t, err)
		first := <-requests
		assert.NotNil(t, first.Events)
		assert.Empty(t, first.Events)

		want := []Event{{Kind: Rejected, Instrument: "EURUSD", Action: "open", Ref: "entry", Cause: "strategy", Reason: "no margin"}}
		_, err = r.OnBars(ctx, oneBar, want)
		require.NoError(t, err)
		assert.Equal(t, want, (<-requests).Events)
	})
	t.Run("an answer without an orders list is an error", func(t *testing.T) {
		for _, body := range []string{`{}`, `{"orders":null}`} {
			r := answerWith(t, body)
			orders, err := r.OnBars(ctx, oneBar, nil)
			assert.ErrorContains(t, err, "no orders list", body)
			assert.Empty(t, orders)
		}
	})
	t.Run("a malformed answer is an error", func(t *testing.T) {
		for _, body := range []string{`nope`, `{"orders":[`, `{"orders":{}}`, `{"orders":[{"price":1.1}]}`, `{"orders":[]} x`, `{"orders":[{"price":"abc"}]}`} {
			r := answerWith(t, body)
			orders, err := r.OnBars(ctx, oneBar, nil)
			assert.Error(t, err, body)
			assert.Empty(t, orders)
		}
	})
	t.Run("a worker that hangs up is an error", func(t *testing.T) {
		addr := rawWorker(t, func(c net.Conn) {
			var in barsMessage
			_ = readMessage(c, &in)
		})
		r, err := dialClient(t, addr)
		require.NoError(t, err)
		_, err = r.OnBars(ctx, oneBar, nil)
		assert.ErrorContains(t, err, "reading orders")
	})
	t.Run("a silent worker times out", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := rawWorker(t, func(c net.Conn) {
			var in barsMessage
			_ = readMessage(c, &in)
			<-release // connected, took the bars, never answers
		})
		r, err := dialClient(t, addr)
		require.NoError(t, err)
		r.Timeout = 50 * time.Millisecond

		start := time.Now()
		_, err = r.OnBars(ctx, oneBar, nil)
		assert.ErrorContains(t, err, "did not answer within")
		assert.Less(t, time.Since(start), 2*time.Second)
	})
	t.Run("cancelling the context stops a silent worker's wait", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := rawWorker(t, func(c net.Conn) {
			var in barsMessage
			_ = readMessage(c, &in)
			<-release
		})
		r, err := dialClient(t, addr) // default 30 s timeout: only the cancel can end this in time
		require.NoError(t, err)

		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(50*time.Millisecond, cancel)
		start := time.Now()
		_, err = r.OnBars(cctx, oneBar, nil)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), 2*time.Second)
	})
	t.Run("a context deadline shorter than the timeout wins", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := rawWorker(t, func(c net.Conn) {
			var in barsMessage
			_ = readMessage(c, &in)
			<-release
		})
		r, err := dialClient(t, addr)
		require.NoError(t, err)

		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err = r.OnBars(cctx, oneBar, nil)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestClient_Warm(t *testing.T) {
	ctx := context.Background()

	t.Run("sends the bars marked as warm-up, with an empty events list", func(t *testing.T) {
		var got barsMessage
		var raw string
		addr := rawWorker(t, func(c net.Conn) {
			var in map[string]any
			_ = readMessage(c, &in)
			b, _ := json.Marshal(in)
			raw = string(b)
			got.Warmup, _ = in["warmup"].(bool)
			writeRaw(c, `{"orders":[]}`)
		})
		r, err := dialClient(t, addr)
		require.NoError(t, err)

		require.NoError(t, r.Warm(ctx, oneBar))

		assert.True(t, got.Warmup)
		assert.Contains(t, raw, `"events":[]`)
	})
	t.Run("an answer with an order is an error: nothing is traded on warm-up bars", func(t *testing.T) {
		r := answerWith(t, `{"orders":[{"instrument":"EURUSD","action":"close"}]}`)

		err := r.Warm(ctx, oneBar)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "warm-up")
	})
	t.Run("an answer without the orders list is an error", func(t *testing.T) {
		r := answerWith(t, `{}`)
		assert.Error(t, r.Warm(ctx, oneBar))
	})
}

// A request that is not a warm-up does not say so on the wire, so the bytes of
// every trading group are what they were before warm-up existed.
func TestBarsMessage_WarmupIsOmittedWhenFalse(t *testing.T) {
	b, err := json.Marshal(barsMessage{Bars: oneBar, Events: []Event{}})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "warmup")

	b, err = json.Marshal(barsMessage{Bars: oneBar, Events: []Event{}, Warmup: true})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"warmup":true`)
}

// Gaps noted go with the next message, a warm-up or a group, once, and a message
// without any has no "gaps" field.
func TestClient_NoteGaps(t *testing.T) {
	ctx := context.Background()
	sent := make(chan string, 4)
	addr := rawWorker(t, func(c net.Conn) {
		for {
			var in json.RawMessage
			if readMessage(c, &in) != nil {
				return
			}
			sent <- string(in)
			writeRaw(c, `{"orders":[]}`)
		}
	})
	r, err := dialClient(t, addr)
	require.NoError(t, err)
	gap := func(instrument string) Gap {
		return Gap{Instrument: instrument, Kind: "known_hole", Start: utc(2024, 1), End: utc(2024, 1).Add(2 * time.Hour), Bars: 2}
	}
	wire := func(instrument string) string {
		return `{"instrument":"` + instrument + `","kind":"known_hole","start":"2024-01-01T00:00:00Z","end":"2024-01-01T02:00:00Z","bars":2}`
	}

	borrowed := []Gap{gap("EURUSD")}
	r.NoteGaps(borrowed)
	borrowed[0].Instrument = "CHANGED" // the caller's slice is its own again
	require.NoError(t, r.Warm(ctx, oneBar))
	assert.Contains(t, <-sent, `"events":[],"gaps":[`+wire("EURUSD")+`],"warmup":true}`)

	_, err = r.OnBars(ctx, oneBar, nil)
	require.NoError(t, err)
	assert.NotContains(t, <-sent, "gaps", "sent once")

	r.NoteGaps([]Gap{gap("EURUSD")})
	r.NoteGaps([]Gap{gap("GBPUSD")})
	_, err = r.OnBars(ctx, oneBar, nil)
	require.NoError(t, err)
	assert.Contains(t, <-sent, `"events":[],"gaps":[`+wire("EURUSD")+`,`+wire("GBPUSD")+`]}`)

	r.NoteGaps(nil)
	require.NoError(t, r.Warm(ctx, oneBar))
	assert.NotContains(t, <-sent, "gaps")
}
