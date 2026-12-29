package strategy

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The transport must not import the engine (package trader, the module root), or
// the engine could not use it.
func TestPackage_DoesNotImportTheEngine(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			assert.NotEqual(t, "github.com/rustyeddy/trader", path, name)
		}
	}
}

func TestRunRequest_Validate(t *testing.T) {
	good := RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1), To: utc(2024, 2)}
	require.NoError(t, good.Validate())

	for name, mutate := range map[string]func(*RunRequest){
		"no instruments":      func(r *RunRequest) { r.Instruments = nil },
		"an empty instrument": func(r *RunRequest) { r.Instruments = []string{"EURUSD", ""} },
		"no interval":         func(r *RunRequest) { r.Interval = "" },
		"no from":             func(r *RunRequest) { r.From = time.Time{} },
		"no to":               func(r *RunRequest) { r.To = time.Time{} },
		"from after to":       func(r *RunRequest) { r.From, r.To = r.To, r.From },
		"from equals to":      func(r *RunRequest) { r.To = r.From },
	} {
		t.Run(name, func(t *testing.T) {
			r := good
			mutate(&r)
			assert.Error(t, r.Validate())
		})
	}
}

// The messages are what the package doc says they are, byte for byte.
func TestMessages_WireShape(t *testing.T) {
	req := RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1), To: utc(2024, 4)}
	for want, v := range map[string]any{
		// A request without a source is written as before #790: no "source" key.
		`{"run":{"instruments":["EURUSD"],"interval":"h1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`: runMessage{Run: req},
		`{"run":{"source":"stooq","instruments":["SPY"],"interval":"d1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`: runMessage{Run: RunRequest{
			Source: "stooq", Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 1), To: utc(2024, 4)}},
		// A request that does not accept a research-only run is written as before: no
		// "research_only" key.
		`{"run":{"source":"stooq","research_only":true,"instruments":["SPY"],"interval":"d1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`: runMessage{Run: RunRequest{
			Source: "stooq", ResearchOnly: true, Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 1), To: utc(2024, 4)}},
		`{"accepted":{"run_id":"run_X"}}`: startMessage{Accepted: &acceptedRun{RunID: "run_X"}},
		`{"error":"no"}`:                  startMessage{Error: "no"},
		`{"result":{"run_id":"run_X","status":"completed","summary":{"bars":3}}}`: resultMessage{Result: Result{RunID: "run_X", Status: StatusCompleted, Summary: []byte(`{"bars":3}`)}},
		`{"result":{"run_id":"run_X","status":"failed","error":"boom"}}`:          resultMessage{Result: Result{RunID: "run_X", Status: StatusFailed, Error: "boom"}},
		`{"bars":[],"events":[]}`: barsMessage{Bars: []marketdata.Bar{}, Events: []Event{}},
		// An order without a trail is written as before #776: no "trail" key.
		`{"orders":[{"instrument":"EURUSD","action":"open","direction":"long","price":"1.1","stop_loss":"1.09"}]}`: ordersMessage{Orders: []Order{
			{Instrument: "EURUSD", Action: "open", Direction: "long", Price: num.MustParsePrice("1.10000"), StopLoss: num.MustParsePrice("1.09000")}}},
		`{"orders":[{"instrument":"EURUSD","action":"open","direction":"long","price":"1.1","stop_loss":"1.09","trail":"0.008"}]}`: ordersMessage{Orders: []Order{
			{Instrument: "EURUSD", Action: "open", Direction: "long", Price: num.MustParsePrice("1.10000"), StopLoss: num.MustParsePrice("1.09000"), Trail: num.MustParsePrice("0.00800")}}},
		`{"orders":[{"instrument":"EURUSD","action":"amend","stop_loss":"1.095"}]}`: ordersMessage{Orders: []Order{
			{Instrument: "EURUSD", Action: "amend", StopLoss: num.MustParsePrice("1.09500")}}},
		`{"orders":[{"instrument":"EURUSD","action":"open","direction":"long","type":"limit","price":"1.095","stop_loss":"1.09","expires":"2024-02-01T00:00:00Z","ref":"entry"}]}`: ordersMessage{Orders: []Order{
			{Instrument: "EURUSD", Action: "open", Direction: "long", Type: "limit", Price: num.MustParsePrice("1.09500"), StopLoss: num.MustParsePrice("1.09000"), Expires: utc(2024, 2), Ref: "entry"}}},
		`{"orders":[{"instrument":"EURUSD","action":"cancel","target":"sim-1","ref":"pull"}]}`: ordersMessage{Orders: []Order{
			{Instrument: "EURUSD", Action: "cancel", Target: "sim-1", Ref: "pull"}}},
		`{"bars":[],"events":[{"time":"2024-01-01T00:00:00Z","kind":"filled","id":"sim-2","ref":"pull","instrument":"EURUSD","action":"cancel","cause":"strategy","target":"sim-1"}]}`: barsMessage{
			Bars:   []marketdata.Bar{},
			Events: []Event{{Time: utc(2024, 1), Kind: Filled, ID: "sim-2", Ref: "pull", Instrument: "EURUSD", Action: "cancel", Cause: "strategy", Target: "sim-1"}}},
	} {
		got, err := json.Marshal(v)
		require.NoError(t, err)
		assert.JSONEq(t, want, string(got))
	}
}

func utc(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

// Without the gaps opt-in the bytes are exactly what they were before #850, key order
// included; with it, one field is added.
func TestMessages_GapsAreAnAddedFieldOnly(t *testing.T) {
	req := RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1), To: utc(2024, 4)}
	asks := req
	asks.Gaps = true
	for _, tt := range []struct {
		want string
		v    any
	}{
		{`{"run":{"instruments":["EURUSD"],"interval":"h1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z"}}`, runMessage{Run: req}},
		{`{"run":{"instruments":["EURUSD"],"interval":"h1","from":"2024-01-01T00:00:00Z","to":"2024-04-01T00:00:00Z","gaps":true}}`, runMessage{Run: asks}},
		{`{"bars":[],"events":[]}`, barsMessage{Bars: []marketdata.Bar{}, Events: []Event{}}},
		{`{"bars":[],"events":[],"warmup":true}`, barsMessage{Bars: []marketdata.Bar{}, Events: []Event{}, Warmup: true}},
		{`{"bars":[],"events":[],"gaps":[{"instrument":"EURUSD","kind":"known_hole","start":"2024-01-01T00:00:00Z","end":"2024-02-01T00:00:00Z","bars":3}]}`,
			barsMessage{Bars: []marketdata.Bar{}, Events: []Event{}, Gaps: []Gap{{Instrument: "EURUSD", Kind: "known_hole", Start: utc(2024, 1), End: utc(2024, 2), Bars: 3}}}},
	} {
		got, err := json.Marshal(tt.v)
		require.NoError(t, err)
		assert.Equal(t, tt.want, string(got))
	}
}
