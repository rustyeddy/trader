package strategy

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shortWriter accepts only n bytes of each write and reports no error.
type shortWriter struct{ n int }

func (s shortWriter) Write(p []byte) (int, error) { return min(s.n, len(p)), nil }

func TestMessage_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, writeMessage(&buf, barsMessage{Bars: []marketdata.Bar{{Instrument: "EURUSD", Volume: 7}}}))
	assert.Equal(t, uint32(buf.Len()-4), binary.BigEndian.Uint32(buf.Bytes()), "the prefix is the body length")

	var got barsMessage
	require.NoError(t, readMessage(&buf, &got))
	require.Len(t, got.Bars, 1)
	assert.Equal(t, "EURUSD", got.Bars[0].Instrument)
	assert.Equal(t, int64(7), got.Bars[0].Volume)
}

func TestWriteMessage_ShortWrite(t *testing.T) {
	err := writeMessage(shortWriter{n: 3}, ordersMessage{})
	assert.ErrorIs(t, err, io.ErrShortWrite, "a write that sends part of a frame is an error, not success")
}

func TestWriteMessage_TooLarge(t *testing.T) {
	big := struct{ Data string }{Data: strings.Repeat("a", maxMessage)}
	assert.ErrorContains(t, writeMessage(io.Discard, big), "exceeds")
}

func TestReadMessage_Errors(t *testing.T) {
	var v ordersMessage
	frameOf := func(body string) []byte {
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
	}
	t.Run("closed before a message is a clean EOF", func(t *testing.T) {
		assert.ErrorIs(t, readMessage(bytes.NewReader(nil), &v), io.EOF)
	})
	t.Run("closed inside the prefix", func(t *testing.T) {
		assert.ErrorIs(t, readMessage(bytes.NewReader([]byte{0, 0}), &v), io.ErrUnexpectedEOF)
	})
	t.Run("closed inside the body", func(t *testing.T) {
		assert.ErrorIs(t, readMessage(bytes.NewReader(frameOf(`{"orders":[]}`)[:8]), &v), io.ErrUnexpectedEOF)
	})
	t.Run("a body that is not JSON", func(t *testing.T) {
		assert.Error(t, readMessage(bytes.NewReader(frameOf(`nope`)), &v))
	})
	t.Run("a length over the cap is refused before it is read", func(t *testing.T) {
		huge := binary.BigEndian.AppendUint32(nil, maxMessage+1)
		assert.ErrorContains(t, readMessage(bytes.NewReader(huge), &v), "exceeds")
	})
}

func TestOrder_WireForm(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, writeMessage(&buf, ordersMessage{Orders: []Order{
		{Instrument: "EURUSD", Action: "close"},
		{Instrument: "EURUSD", Action: "open", Direction: "short", Price: num.MustParsePrice("1.1"), StopLoss: num.MustParsePrice("1.11")},
	}}))
	body := buf.String()[4:]
	assert.JSONEq(t, `{"orders":[
		{"instrument":"EURUSD","action":"close"},
		{"instrument":"EURUSD","action":"open","direction":"short","price":"1.1","stop_loss":"1.11"}]}`, body,
		"zero prices and empty words are left out, prices are decimal strings")
}

func TestEvent_WireForm(t *testing.T) {
	at := time.Date(2010, 1, 6, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	require.NoError(t, writeMessage(&buf, barsMessage{Events: []Event{
		{Time: at, Kind: Rejected, Instrument: "EURUSD", Action: "open", Direction: "long", Ref: "entry", Cause: "strategy", Reason: "not enough margin"},
		{Time: at, Kind: Filled, ID: "sim-2", Instrument: "EURUSD", Action: "close", Direction: "long",
			Units: num.MustParseQuantity("1000"), Price: num.MustParsePrice("1.09"), Cause: "stop loss"},
	}}))
	assert.JSONEq(t, `{"bars":null,"events":[
		{"time":"2010-01-06T00:00:00Z","kind":"rejected","ref":"entry","instrument":"EURUSD","action":"open","direction":"long","cause":"strategy","reason":"not enough margin"},
		{"time":"2010-01-06T00:00:00Z","kind":"filled","id":"sim-2","instrument":"EURUSD","action":"close","direction":"long","units":"1000","price":"1.09","cause":"stop loss"}]}`,
		buf.String()[4:], "empty fields are left out; prices and sizes are decimal strings")
}

// "trail":"0" on the wire is the zero Trail, the same request as no trail: on an
// amend it leaves the stop's trail as it is.
func TestOrder_ZeroTrailIsNoTrail(t *testing.T) {
	read := func(body string) ordersMessage {
		var v ordersMessage
		frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
		require.NoError(t, readMessage(bytes.NewReader(frame), &v))
		return v
	}
	withZero := read(`{"orders":[{"instrument":"EURUSD","action":"amend","stop_loss":"1.09900","trail":"0"}]}`)
	without := read(`{"orders":[{"instrument":"EURUSD","action":"amend","stop_loss":"1.09900"}]}`)
	require.Len(t, withZero.Orders, 1)
	assert.True(t, withZero.Orders[0].Trail.IsZero())
	assert.Equal(t, without, withZero)
}

// A server that does not define "source" (one before #790) refuses a request that
// names one, as it refuses any field it does not define: the run is never made on
// another source's bars.
func TestReadMessage_AServerWithoutSourceRefusesARequestThatNamesOne(t *testing.T) {
	type oldRunRequest struct {
		Instruments []string  `json:"instruments"`
		Interval    string    `json:"interval"`
		From        time.Time `json:"from"`
		To          time.Time `json:"to"`
	}
	type oldRunMessage struct {
		Run oldRunRequest `json:"run"`
	}
	req := goodRequest
	req.Source = "stooq"
	var buf bytes.Buffer
	require.NoError(t, writeMessage(&buf, runMessage{Run: req}))

	var in oldRunMessage
	err := readMessage(&buf, &in)

	assert.ErrorContains(t, err, `"source"`)
}

// A server that defines "source" but not "research_only" (one between #798 and
// the field) refuses a request that accepts a research-only run, as it refuses
// any field it does not define.
func TestReadMessage_AServerWithoutResearchOnlyRefusesARequestThatAcceptsOne(t *testing.T) {
	type oldRunRequest struct {
		Source      string    `json:"source,omitempty"`
		Instruments []string  `json:"instruments"`
		Interval    string    `json:"interval"`
		From        time.Time `json:"from"`
		To          time.Time `json:"to"`
	}
	type oldRunMessage struct {
		Run oldRunRequest `json:"run"`
	}
	req := goodRequest
	req.Source, req.ResearchOnly = "stooq", true
	var buf bytes.Buffer
	require.NoError(t, writeMessage(&buf, runMessage{Run: req}))

	var in oldRunMessage
	err := readMessage(&buf, &in)

	assert.ErrorContains(t, err, `"research_only"`)
}

// A research_only that is not a JSON boolean is refused: a request either accepts
// a research-only run or does not.
func TestReadMessage_ResearchOnlyMustBeABoolean(t *testing.T) {
	for _, v := range []string{`"true"`, `1`, `"yes"`} {
		body := `{"run":{"source":"stooq","research_only":` + v + `,"instruments":["SPY"],"interval":"d1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`
		frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)

		var in runMessage
		err := readMessage(bytes.NewReader(frame), &in)

		assert.Error(t, err, v)
		assert.False(t, in.Run.ResearchOnly, v)
	}
}

// A research_only of JSON null is no acknowledgment, the same as leaving it out:
// it decodes and leaves the field false, so the service's check refuses a
// research-only run (ADR-099 section 8a).
func TestReadMessage_ANullResearchOnlyIsNoAcknowledgment(t *testing.T) {
	body := `{"run":{"source":"stooq","research_only":null,"instruments":["SPY"],"interval":"d1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)

	var in runMessage
	require.NoError(t, readMessage(bytes.NewReader(frame), &in))

	assert.False(t, in.Run.ResearchOnly)
}

// A server that does not define "gaps" (one before #850) refuses a request that asks
// for them, so a strategy never runs believing it will be told.
func TestReadMessage_AServerWithoutGapsRefusesARequestThatAsksForThem(t *testing.T) {
	type oldRunRequest struct {
		Source       string    `json:"source,omitempty"`
		ResearchOnly bool      `json:"research_only,omitempty"`
		Instruments  []string  `json:"instruments"`
		Interval     string    `json:"interval"`
		From         time.Time `json:"from"`
		To           time.Time `json:"to"`
	}
	type oldRunMessage struct {
		Run oldRunRequest `json:"run"`
	}
	asks := goodRequest
	asks.Gaps = true
	for _, req := range []RunRequest{asks, goodRequest} {
		var buf bytes.Buffer
		require.NoError(t, writeMessage(&buf, runMessage{Run: req}))

		var in oldRunMessage
		err := readMessage(&buf, &in)

		if req.Gaps {
			assert.ErrorContains(t, err, `"gaps"`)
		} else {
			assert.NoError(t, err, "a request that does not ask is one it always understood")
		}
	}
}
