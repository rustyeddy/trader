package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/trader"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/rustyeddy/trader/provider/oanda"
	"github.com/rustyeddy/trader/service"
	"github.com/rustyeddy/trader/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// strategyAddr is the address the server says it accepts strategy clients on.
func strategyAddr(t *testing.T, out *syncBuffer) string {
	t.Helper()
	m := regexp.MustCompile(`strategy clients on (\S+) `).FindStringSubmatch(out.String())
	require.NotNil(t, m, "the server announces where strategies connect: %s", out.String())
	return m[1]
}

// buildEMAX builds examples/emax, the client an operator would run.
func buildEMAX(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "emax")
	out, err := exec.Command("go", "build", "-o", bin, "../../examples/emax").CombinedOutput()
	require.NoError(t, err, string(out))
	return bin
}

// runEMAX runs the built example against the server: it asks for January for both
// instruments, trades it and prints the result.
func runEMAX(t *testing.T, bin, addr string) (string, error) {
	t.Helper()
	out, err := exec.Command(bin, "-trader", addr, "-instrument", "EURUSD,GBPUSD", "-interval", "h1",
		"-from", "2024-01-01", "-to", "2024-02-01").CombinedOutput()
	return string(out), err
}

// runRecord is a run directory's run.json and events.jsonl.
func runRecord(t *testing.T, results, name string) (rec map[string]any, events string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(results, name, "run.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &rec))
	ev, err := os.ReadFile(filepath.Join(results, name, "events.jsonl"))
	require.NoError(t, err)
	return rec, string(ev)
}

// normalized is what two runs of the same trading must share: the record without
// what names the run or its strategy or reads the clock.
func normalized(rec map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range rec {
		switch k {
		case "run_id", "strategy", "started_at", "ended_at":
		default:
			out[k] = v
		}
	}
	if res, ok := out["result"].(map[string]any); ok {
		cp := map[string]any{}
		for k, v := range res {
			if k != "strategy" {
				cp[k] = v
			}
		}
		out["result"] = cp
	}
	return out
}

// The server is up for good: a real example process, built and run separately,
// asks for a backtest, trades it and gets the result; then another does, against
// the same server. Both trade as the built-in strategy does.
func TestServe_AStrategyClientTradesLikeTheBuiltInStrategyAndTheServerStaysUpForASecond(t *testing.T) {
	root := storetest.Root(t)
	putWave(t, root, "EURUSD", 110000)
	putWave(t, root, "GBPUSD", 125000)
	builtinResults := t.TempDir()
	args := backtestArgs(t, root, "2024-02-01")
	args[len(args)-1] = builtinResults // --results-root's value
	_, _, err := runData(t, nil, args...)
	require.NoError(t, err)
	names := runDirs(t, builtinResults)
	require.Len(t, names, 1)
	builtinRec, builtinEvents := runRecord(t, builtinResults, names[0])

	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	bin := buildEMAX(t)

	for i := 1; i <= 2; i++ {
		printed, err := runEMAX(t, bin, addr)
		require.NoError(t, err, "client %d: %s", i, printed)
		assert.Regexp(t, `run run_\w+: completed`, printed)
		assert.Contains(t, printed, `"balance"`, "the result carries the summary")
	}

	dirs := runDirs(t, results)
	require.Len(t, dirs, 2, "each client got its own run")
	for _, name := range dirs {
		rec, events := runRecord(t, results, name)
		assert.Equal(t, "completed", rec["status"])
		assert.Equal(t, version(), rec["trader_version"])
		assert.Equal(t, map[string]any{"name": "remote", "transport": "tcp"}, withoutAddr(rec["strategy"]))
		assert.Equal(t, normalized(builtinRec), normalized(rec), "the same orders, trades and money as the built-in strategy")
		assert.Equal(t, builtinEvents, events, "the same journal, to the price")
	}
	assert.NotEqual(t, dirs[0], dirs[1])
	require.NoError(t, stop(), "an interrupt is a clean stop")
}

func withoutAddr(v any) map[string]any {
	m, _ := v.(map[string]any)
	out := map[string]any{}
	for k, x := range m {
		if k != "addr" {
			out[k] = x
		}
	}
	return out
}

// A client that crashes, a request that is garbage and a client that is refused
// each end only themselves: the server runs the next client's backtest.
func TestServe_ABadClientEndsOnlyItsRunAndTheNextRunSucceeds(t *testing.T) {
	root := storetest.Root(t)
	putWave(t, root, "EURUSD", 110000)
	putWave(t, root, "GBPUSD", 125000)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	req := strategy.RunRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}
	idle := func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil }

	t.Run("a client that crashes mid-run", func(t *testing.T) {
		groups := 0
		_, err := strategy.Run(context.Background(), addr, req, func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) {
			if groups++; groups == 3 {
				return nil, errors.New("strategy crashed")
			}
			return nil, nil
		})
		require.ErrorContains(t, err, "strategy crashed")
	})
	t.Run("a request that is garbage", func(t *testing.T) {
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		body := `{"run": nope`
		_, err = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
		require.NoError(t, err)
		reply := make([]byte, 4)
		_, err = conn.Read(reply)
		require.NoError(t, err, "the server answers with a refusal")
	})
	t.Run("a run Trader refuses", func(t *testing.T) {
		bad := req
		bad.Interval = "m1" // not a supported interval: the run is made, loading fails
		res, err := strategy.Run(context.Background(), addr, bad, idle)
		if err == nil {
			assert.Equal(t, strategy.StatusFailed, res.Status)
			assert.NotEmpty(t, res.Error)
			assert.NotEmpty(t, res.RunID, "a run that failed after it was made keeps its RunID")
		}
	})
	t.Run("then a good client", func(t *testing.T) {
		res, err := strategy.Run(context.Background(), addr, req, idle)
		require.NoError(t, err)
		assert.Equal(t, strategy.StatusCompleted, res.Status)
		assert.NotEmpty(t, res.RunID)
		assert.NotEmpty(t, res.Summary)
	})

	// The crashed run is on disk as failed with its RunID; the good one as completed.
	statuses := map[string]int{}
	for _, name := range runDirs(t, results) {
		rec, _ := runRecord(t, results, name)
		statuses[rec["status"].(string)]++
	}
	assert.Equal(t, 1, statuses["completed"])
	assert.GreaterOrEqual(t, statuses["failed"], 1, "the crashed run is inspectable")
	require.NoError(t, stop())
}

// A client names the source its run trades. Naming oanda is naming none; a source
// Trader cannot backtest is refused before a run exists, with an error that says
// which sources it can, and the server goes on to the next client. A Stooq run is
// research-only (ADR-099), and one whose request does not accept that is refused
// before a run exists too.
func TestServe_AClientNamesTheSourceAndAnUnsupportedOneIsRefusedBeforeARunExists(t *testing.T) {
	root := storetest.Root(t)
	putWave(t, root, "EURUSD", 110000)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	req := strategy.RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}
	idle := func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil }

	bad := req
	bad.Source = "nosuch"
	res, err := strategy.Run(context.Background(), addr, bad, idle)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorContains(t, err, `the trader refused the run: backtest: source "nosuch" is not supported (supported: oanda, stooq, composite)`)

	spy := strategy.RunRequest{Source: "stooq", Instruments: []string{"SPY"}, Interval: "d1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}
	res, err = strategy.Run(context.Background(), addr, spy, idle)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorContains(t, err, "the trader refused the run: backtest: a research-only run was not accepted")
	assert.Empty(t, runDirs(t, results), "a refused source makes no run")

	for _, source := range []string{"", "oanda"} {
		named := req
		named.Source = source
		res, err := strategy.Run(context.Background(), addr, named, idle)
		require.NoError(t, err, source)
		assert.Equal(t, strategy.StatusCompleted, res.Status)
		var summary struct {
			Settings struct{ Source string }
		}
		require.NoError(t, json.Unmarshal(res.Summary, &summary))
		assert.Equal(t, "oanda", summary.Settings.Source, "the summary's settings name the resolved source: %q", source)
	}
	dirs := runDirs(t, results)
	require.Len(t, dirs, 2)
	recs := make([]map[string]any, 0, len(dirs))
	for _, name := range dirs {
		rec, _ := runRecord(t, results, name)
		assert.Equal(t, "oanda", rec["source"])
		assert.Equal(t, "oanda", rec["settings"].(map[string]any)["source"])
		recs = append(recs, normalized(rec))
	}
	assert.Equal(t, recs[0], recs[1], "naming oanda is naming no source")
	require.NoError(t, stop())
}

// refusal sends a raw run request to the server and returns its answer's error,
// for a request strategy.Run cannot write.
func refusal(t *testing.T, addr, body string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	require.NoError(t, err)
	var size [4]byte
	_, err = io.ReadFull(conn, size[:])
	require.NoError(t, err)
	reply := make([]byte, binary.BigEndian.Uint32(size[:]))
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	var answer struct {
		Accepted any    `json:"accepted"`
		Error    string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(reply, &answer))
	assert.Nil(t, answer.Accepted, "no run")
	return answer.Error
}

// A client runs Stooq's SPY only by accepting the run as research-only, as
// `trader backtest --research-only` does (ADR-099, #790). Without that, or with a
// request that cannot be run, nothing is made; with it, the run completes and its
// run.json and summary say it is research-only. Accepting it on an OANDA run
// changes nothing: the run records no evidence class and is the run it was.
func TestServe_AClientAcceptsAResearchOnlyRunAndOnlyThenIsAStooqRunMade(t *testing.T) {
	root := storetest.Root(t)
	buildSPY(t, root, spyAroundEaster)
	putWave(t, root, "EURUSD", 110000)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	idle := func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil }
	spy := strategy.RunRequest{Source: "stooq", Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2024, 3, 28, 0), To: utc(2024, 4, 2, 0)}

	t.Run("not accepted", func(t *testing.T) {
		res, err := strategy.Run(context.Background(), addr, spy, idle)
		require.Error(t, err)
		assert.Nil(t, res)
		assert.ErrorContains(t, err, "the trader refused the run: backtest: a research-only run was not accepted: a stooq run is research-only (adjusted-prices, no-bid-or-ask, costs-none)")
	})
	for name, mutate := range map[string]func(*strategy.RunRequest){
		"an unknown source":                  func(r *strategy.RunRequest) { r.Source = "nosuch" },
		"a series Stooq does not serve":      func(r *strategy.RunRequest) { r.Interval = "h1" },
		"an instrument Stooq does not serve": func(r *strategy.RunRequest) { r.Instruments = []string{"EURUSD"} },
	} {
		t.Run("accepted, with "+name, func(t *testing.T) {
			bad := spy
			bad.ResearchOnly = true
			mutate(&bad)
			res, err := strategy.Run(context.Background(), addr, bad, idle)
			require.Error(t, err)
			assert.Nil(t, res)
			assert.ErrorContains(t, err, "the trader refused the run: backtest: ")
		})
	}
	for _, v := range []string{`"true"`, `1`, `null`} {
		t.Run("research_only "+v, func(t *testing.T) {
			msg := refusal(t, addr, `{"run":{"source":"stooq","research_only":`+v+`,"instruments":["SPY"],"interval":"d1","from":"2024-03-28T00:00:00Z","to":"2024-04-02T00:00:00Z"}}`)
			assert.NotEmpty(t, msg, "a research_only that is not true does not accept the run")
			if v == `null` {
				assert.Contains(t, msg, "a research-only run was not accepted", "null decodes as no acknowledgment and the opt-in check refuses it")
			}
		})
	}
	assert.Empty(t, runDirs(t, results), "a refused request makes no run")

	accepted := spy
	accepted.ResearchOnly = true
	res, err := strategy.Run(context.Background(), addr, accepted, idle)
	require.NoError(t, err)
	assert.Equal(t, strategy.StatusCompleted, res.Status)
	researchOnly := map[string]any{"class": "research-only", "reasons": []any{"adjusted-prices", "no-bid-or-ask", "costs-none"}}
	var summary map[string]any
	require.NoError(t, json.Unmarshal(res.Summary, &summary))
	assert.Equal(t, researchOnly, summary["evidence"])
	assert.Equal(t, "stooq", summary["settings"].(map[string]any)["source"])
	dirs := runDirs(t, results)
	require.Len(t, dirs, 1)
	rec, _ := runRecord(t, results, dirs[0])
	assert.Equal(t, res.RunID, rec["run_id"])
	assert.Equal(t, "completed", rec["status"])
	assert.Equal(t, "stooq", rec["source"])
	assert.Equal(t, researchOnly, rec["evidence"], "run.json records the evidence class")
	assert.Equal(t, researchOnly, rec["result"].(map[string]any)["evidence"])
	assert.Equal(t, "tcp", rec["strategy"].(map[string]any)["transport"], "a strategy client accepted it")
	require.Len(t, rec["data"], 1, "and what the bars were")
	assert.Equal(t, "SPY", rec["data"].([]any)[0].(map[string]any)["instrument"])

	fx := strategy.RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}
	fxRecs := map[bool]map[string]any{}
	for _, accept := range []bool{false, true} {
		req := fx
		req.ResearchOnly = accept
		res, err := strategy.Run(context.Background(), addr, req, idle)
		require.NoError(t, err)
		assert.Equal(t, strategy.StatusCompleted, res.Status)
		var summary map[string]any
		require.NoError(t, json.Unmarshal(res.Summary, &summary))
		assert.NotContains(t, summary, "evidence", "accepted: %v", accept)
		rec, _ := runRecord(t, results, res.RunID)
		assert.NotContains(t, rec, "evidence", "accepted: %v", accept)
		assert.NotContains(t, rec, "data", "accepted: %v", accept)
		fxRecs[accept] = normalized(rec)
	}
	assert.Equal(t, fxRecs[false], fxRecs[true], "accepting a research-only result changes nothing on an OANDA run")
	require.NoError(t, stop())
}

// A client selects the composed SPY series (ADR-100) by its source and accepts it
// as research-only, as for Stooq. The dataset it traded, down to the composition
// (cutover, each input's source, feed, snapshot and version, the rebase rule and
// factor) and the composed series' own snapshot and version, is in run.json's data
// and in the summary the client receives, so the client can replay the run from
// the summary alone. Stooq alone stays selectable and has no composition.
func TestServe_AClientSelectsTheComposedSeriesAndItsSummaryNamesTheDataset(t *testing.T) {
	root := storetest.Root(t)
	buildStooq2022(t, root)
	_, _, err := runApp(t, alpacaApp(time.Date(2022, 9, 1, 10, 0, 0, 0, time.UTC)), "data", "download", "--data-root", root,
		"--source", "composite", "--instrument", "SPY", "--base-url", alpaca2022Server(t).URL)
	require.NoError(t, err)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	idle := func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil }
	composite := strategy.RunRequest{Source: "composite", Instruments: []string{"SPY"}, Interval: "d1",
		From: utc(2022, 7, 1, 0), To: utc(2022, 9, 1, 0)}

	res, err := strategy.Run(context.Background(), addr, composite, idle)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorContains(t, err, "the trader refused the run: backtest: a research-only run was not accepted: a composite run is research-only (adjusted-prices, no-bid-or-ask, costs-none, composed-sources)")
	assert.Empty(t, runDirs(t, results), "a refused request makes no run")

	composite.ResearchOnly = true
	res, err = strategy.Run(context.Background(), addr, composite, idle)
	require.NoError(t, err)
	require.Equal(t, strategy.StatusCompleted, res.Status)
	rec, _ := runRecord(t, results, res.RunID)
	assert.Equal(t, "composite", rec["source"])
	require.Len(t, rec["data"], 1)
	spy := rec["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "SPY", spy["instrument"])
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, spy["snapshot_fingerprint"], "the composed series' snapshot")
	assert.Regexp(t, `^\d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}$`, spy["version"], "and its published version")
	assert.Positive(t, spy["warmup_bars"], "the warm-up is of the same dataset")
	composition := spy["composition"].(map[string]any)
	assert.Equal(t, "2022-07-05", composition["cutover"])
	assert.Equal(t, "before-ohlc-times-close-ratio-at-cutover-v1", composition["rebase"])
	assert.Equal(t, "2", composition["factor"])
	for side, want := range map[string]map[string]any{"before": {"source": "stooq"}, "from": {"source": "alpaca", "feed": "sip"}} {
		in := composition[side].(map[string]any)
		for k, v := range want {
			assert.Equal(t, v, in[k], "%s %s", side, k)
		}
		assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, in["snapshot"], side)
		assert.Regexp(t, `^\d{8}T\d{6}\.\d{9}Z-[0-9a-f]{12}$`, in["version"], side)
	}

	var summary map[string]any
	require.NoError(t, json.Unmarshal(res.Summary, &summary))
	assert.Equal(t, "composite", summary["settings"].(map[string]any)["source"])
	assert.Equal(t, rec["data"], summary["data"], "the client's summary names the dataset run.json does")
	assert.Equal(t, rec["result"], summary, "and is run.json's result")

	stooq := composite
	stooq.Source = "stooq"
	res, err = strategy.Run(context.Background(), addr, stooq, idle)
	require.NoError(t, err, "a single provider stays selectable")
	require.Equal(t, strategy.StatusCompleted, res.Status)
	require.NoError(t, json.Unmarshal(res.Summary, &summary))
	assert.Equal(t, "stooq", summary["settings"].(map[string]any)["source"])
	stooqData := summary["data"].([]any)[0].(map[string]any)
	assert.NotContains(t, stooqData, "composition")
	assert.NotEqual(t, spy["snapshot_fingerprint"], stooqData["snapshot_fingerprint"])
	require.NoError(t, stop())
}

// A client trades QQQ and PSQ long in one Stooq run (#886): each protected, then
// QQQ stopless with its own size. Each fills at its own prices, and a short of
// QQQ is refused.
func TestServe_AClientTradesQQQAndPSQLongInOneRun(t *testing.T) {
	root := storetest.Root(t)
	sessions := []string{"20240301", "20240304", "20240305", "20240306", "20240307",
		"20240308", "20240311", "20240312", "20240313", "20240314"}
	for symbol, prices := range map[string]string{"QQQ": "400,401,399,400", "PSQ": "10,10.1,9.9,10"} {
		var rows strings.Builder
		for _, date := range sessions {
			fmt.Fprintf(&rows, "%s.US,D,%s,000000,%s,1000,0\n", symbol, date, prices)
		}
		putStooqInput(t, rows.String())
		_, _, err := runData(t, nil, stooqArgs(t, root, "--instrument", symbol, "--input", stooqInput, "--snapshot-as-of", "2026-09-10")...)
		require.NoError(t, err, symbol)
	}
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)

	price := num.MustParsePrice
	long := func(symbol, at, stopLoss string) strategy.Order {
		return strategy.Order{Instrument: symbol, Action: "open", Direction: "long", Price: price(at), StopLoss: price(stopLoss)}
	}
	closing := func(symbol string) strategy.Order { return strategy.Order{Instrument: symbol, Action: "close"} }
	script := map[int][]strategy.Order{
		1: {long("QQQ", "400", "380"), long("PSQ", "10", "9")},
		3: {closing("QQQ"), closing("PSQ")},
		5: {{Instrument: "QQQ", Action: "open", Direction: "long", Price: price("400"), Units: num.MustParseQuantity("10")}},
		7: {closing("QQQ")},
		8: {{Instrument: "QQQ", Action: "open", Direction: "short", Price: price("400"), StopLoss: price("420")}},
	}
	var groups int
	var events []strategy.Event
	res, err := strategy.Run(context.Background(), addr, strategy.RunRequest{Source: "stooq", ResearchOnly: true,
		Instruments: []string{"QQQ", "PSQ"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 3, 15, 0)},
		func(_ []marketdata.Bar, got []strategy.Event) ([]strategy.Order, error) {
			groups++
			events = append(events, got...)
			return script[groups], nil
		})

	require.NoError(t, err)
	require.Equal(t, strategy.StatusCompleted, res.Status, res.Error)
	assert.Equal(t, len(sessions), groups)

	fills := map[string][]strategy.Event{}
	var refused []strategy.Event
	for _, e := range events {
		switch e.Kind {
		case strategy.Filled:
			assert.NotEqual(t, "short", e.Direction, "no share is sold short")
			fills[e.Instrument+" "+e.Action] = append(fills[e.Instrument+" "+e.Action], e)
		case strategy.Rejected:
			refused = append(refused, e)
		}
	}
	require.Len(t, fills["QQQ open"], 2)
	require.Len(t, fills["QQQ close"], 2)
	require.Len(t, fills["PSQ open"], 1)
	require.Len(t, fills["PSQ close"], 1)
	for key, filled := range fills {
		at := price("400")
		if strings.HasPrefix(key, "PSQ") {
			at = price("10")
		}
		for _, e := range filled {
			assert.Equal(t, at, e.Price, key)
		}
	}
	assert.Equal(t, num.MustParseQuantity("10"), fills["QQQ open"][1].Units, "the stopless open is not resized")
	require.Len(t, refused, 1)
	assert.Equal(t, "short sale of a share: QQQ", refused[0].Reason)

	rec, _ := runRecord(t, results, res.RunID)
	assert.Equal(t, "stooq", rec["source"])
	assert.Equal(t, map[string]any{"class": "research-only", "reasons": []any{"adjusted-prices", "no-bid-or-ask", "costs-none"}}, rec["evidence"])
	var traded []any
	for _, d := range rec["data"].([]any) {
		traded = append(traded, d.(map[string]any)["instrument"])
	}
	assert.ElementsMatch(t, []any{"QQQ", "PSQ"}, traded)
	require.NoError(t, stop())
}

// A stop-protected long of NVDA and its stopless benchmark (#892) are two runs on
// the same source and dated bars: both fill at the same price on the same bar,
// record the same data and research-only evidence, and the benchmark keeps its
// own size.
func TestServe_AClientComparesAProtectedNVDALongWithAStoplessBenchmark(t *testing.T) {
	root := storetest.Root(t)
	sessions := []string{"20240301", "20240304", "20240305", "20240306", "20240307",
		"20240308", "20240311", "20240312", "20240313", "20240314"}
	var rows strings.Builder
	for _, date := range sessions {
		fmt.Fprintf(&rows, "NVDA.US,D,%s,000000,100,101,99,100,1000,0\n", date)
	}
	putStooqInput(t, rows.String())
	_, _, err := runData(t, nil, stooqArgs(t, root, "--instrument", "NVDA", "--input", stooqInput, "--snapshot-as-of", "2026-09-10")...)
	require.NoError(t, err)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)

	price := num.MustParsePrice
	units := num.MustParseQuantity("10")
	run := func(open strategy.Order) (strategy.Event, map[string]any) {
		var groups int
		var events []strategy.Event
		res, err := strategy.Run(context.Background(), addr, strategy.RunRequest{Source: "stooq", ResearchOnly: true,
			Instruments: []string{"NVDA"}, Interval: "d1", From: utc(2024, 3, 1, 0), To: utc(2024, 3, 15, 0)},
			func(_ []marketdata.Bar, got []strategy.Event) ([]strategy.Order, error) {
				groups++
				events = append(events, got...)
				if groups == 1 {
					return []strategy.Order{open}, nil
				}
				return nil, nil
			})
		require.NoError(t, err)
		require.Equal(t, strategy.StatusCompleted, res.Status, res.Error)
		assert.Equal(t, len(sessions), groups)

		var fills []strategy.Event
		for _, e := range events {
			assert.NotEqual(t, strategy.Rejected, e.Kind, e.Reason)
			if e.Kind == strategy.Filled && e.Action == "open" {
				fills = append(fills, e)
			}
		}
		require.Len(t, fills, 1)
		rec, _ := runRecord(t, results, res.RunID)
		return fills[0], rec
	}

	protected, protectedRec := run(strategy.Order{Instrument: "NVDA", Action: "open", Direction: "long",
		Price: price("100"), StopLoss: price("90")})
	stopless, stoplessRec := run(strategy.Order{Instrument: "NVDA", Action: "open", Direction: "long",
		Price: price("100"), Units: units})

	assert.Equal(t, price("100"), protected.Price)
	assert.Equal(t, protected.Price, stopless.Price)
	assert.True(t, protected.Time.Equal(stopless.Time), "the same bar: %s and %s", protected.Time, stopless.Time)
	assert.Equal(t, units, stopless.Units, "the stopless open is not resized")

	researchOnly := map[string]any{"class": "research-only", "reasons": []any{"adjusted-prices", "no-bid-or-ask", "costs-none"}}
	fingerprints := make([]any, 0, 2)
	for _, rec := range []map[string]any{protectedRec, stoplessRec} {
		assert.Equal(t, "completed", rec["status"])
		assert.Equal(t, "stooq", rec["source"])
		assert.Equal(t, researchOnly, rec["evidence"])
		require.Len(t, rec["data"], 1)
		data := rec["data"].([]any)[0].(map[string]any)
		assert.Equal(t, "NVDA", data["instrument"])
		assert.Equal(t, "unverified", data["adjustment_evidence"])
		assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, data["snapshot_fingerprint"])
		fingerprints = append(fingerprints, data["snapshot_fingerprint"])
	}
	assert.Equal(t, fingerprints[0], fingerprints[1], "the same data")
	require.NoError(t, stop())
}

// Stopping the server mid-run cancels that run, which is journaled as cancelled.
func TestServe_StoppingTheServerCancelsTheRunInProgressAndJournalsItAsCancelled(t *testing.T) {
	root := storetest.Root(t)
	putWave(t, root, "EURUSD", 110000)
	putWave(t, root, "GBPUSD", 125000)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	req := strategy.RunRequest{Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)}

	inRun, release := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		first := true
		_, _ = strategy.Run(context.Background(), addr, req, func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) {
			if first {
				first = false
				close(inRun)
			}
			<-release // the client never answers: the run is in progress when the server stops
			return nil, nil
		})
	}()
	<-inRun

	require.NoError(t, stop(), "the server stops cleanly with a run in progress")

	dirs := runDirs(t, results)
	require.Len(t, dirs, 1)
	rec, _ := runRecord(t, results, dirs[0])
	assert.Equal(t, "cancelled", rec["status"], "the run was finalized before the server exited")
	close(release)
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not end")
	}
}

func TestServe_TheStrategyListenerIsOnByDefaultAndAnEmptyAddressTurnsItOff(t *testing.T) {
	f := newServeCmd(newApp()).Flags().Lookup("strategy-listen")
	require.NotNil(t, f)
	assert.Equal(t, "127.0.0.1:9100", f.DefValue, "on unless it is turned off")
	assert.Equal(t, defaultStrategyListen, f.DefValue)

	root := storetest.Root(t)
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--strategy-listen", "")
	assert.NotContains(t, out.String(), "strategy clients on")
	require.NoError(t, stop())
}

func TestServe_AStrategyPortInUseSaysHowToTurnTheListenerOff(t *testing.T) {
	root := storetest.Root(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = taken.Close() }()

	_, _, err = runData(t, nil, "serve", "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0",
		"--strategy-listen", taken.Addr().String())

	require.Error(t, err)
	assert.Contains(t, err.Error(), `--strategy-listen ""`)
}

func TestListenStrategy(t *testing.T) {
	ln, err := listenStrategy("")
	require.NoError(t, err)
	assert.Nil(t, ln, "empty is off")

	ln, err = listenStrategy("127.0.0.1:0")
	require.NoError(t, err)
	require.NotNil(t, ln)
	assert.True(t, ln.Addr().(*net.TCPAddr).IP.IsLoopback())
	require.NoError(t, ln.Close())

	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.5:0", "example.com:1"} {
		_, err := listenStrategy(addr)
		assert.ErrorContains(t, err, "loopback", addr)
	}
	_, err = listenStrategy("nonsense")
	assert.ErrorContains(t, err, "--strategy-listen")
}

// A request for an instrument with no data fails after the run was made, so the client has its RunID.
func TestStrategyRuns_AnUnknownInstrumentIsAFailedRunWithItsRunID(t *testing.T) {
	root := storetest.Root(t)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)

	res, err := strategy.Run(context.Background(), addr, strategy.RunRequest{Instruments: []string{"NOPE"}, Interval: "h1",
		From: utc(2024, 1, 1, 0), To: utc(2024, 2, 1, 0)},
		func([]marketdata.Bar, []strategy.Event) ([]strategy.Order, error) { return nil, nil })

	require.NoError(t, err, "a failed run is a result")
	assert.Equal(t, strategy.StatusFailed, res.Status)
	assert.NotEmpty(t, res.RunID)
	assert.NotEmpty(t, res.Error)
	require.NoError(t, stop())
}

// missingWith is a summary whose report has n affected trades and n open positions.
func missingWith(n int) service.BacktestSummary {
	usd := num.MustParseCurrency("USD")
	zero := num.MustParseMoney("0", usd)
	m := &trader.MissingObservations{Gaps: 3, TradesAffected: n, OpenAffected: n, SignalKnown: true,
		RealizedAffected: zero, RealizedUnaffected: zero}
	for i := range n {
		at := time.Date(2010, 1, 4, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
		m.Trades = append(m.Trades, trader.TradeExposure{Instrument: "EURUSD", Direction: "long", EntryTime: at, ExitTime: at,
			Holding: true, MissingBars: 2, PnL: num.MustParseMoney("-48.78", usd)})
		m.Open = append(m.Open, trader.PositionExposure{Instrument: "EURUSD", Direction: "short", EntryTime: at, Holding: true})
	}
	return service.BacktestSummary{Summary: trader.Summary{Strategy: "remote", Missing: m,
		InitialBalance: zero, Realized: zero, Unrealized: zero, Balance: zero, Equity: zero}}
}

// The result message to a strategy client carries at most maxWireRows rows of each list, with
// the full counts; at the limit nothing is cut, and the summary passed in is not changed.
func TestWireSummary_CutsTheListsAtTheLimitAndKeepsTheCounts(t *testing.T) {
	for _, tc := range []struct{ rows, want int }{{0, 0}, {maxWireRows, maxWireRows}, {maxWireRows + 1, maxWireRows}} {
		in := missingWith(tc.rows)

		got := wireSummary(in)

		require.Len(t, got.Missing.Trades, tc.want)
		require.Len(t, got.Missing.Open, tc.want)
		assert.Equal(t, tc.rows, got.Missing.TradesAffected, "the count is the full one")
		assert.Equal(t, tc.rows, got.Missing.OpenAffected)
		assert.Len(t, in.Missing.Trades, tc.rows, "the caller's summary keeps every row")
		assert.Len(t, in.Missing.Open, tc.rows)
	}
	assert.Nil(t, wireSummary(service.BacktestSummary{}).Missing, "a run without gaps has nothing to cut")
}

// 90,000 affected trades made a result of more than 18 MB, which the strategy protocol's
// 16 MiB frame refuses; the cut message is far below it, and the first rows are the first.
func TestWireSummary_AHugeReportFitsTheFrame(t *testing.T) {
	const frame = 16 << 20 // strategy.maxMessage
	in := missingWith(90000)
	full, err := json.Marshal(in.Missing) // the rest of a summary is a few kilobytes
	require.NoError(t, err)
	require.Greater(t, len(full), frame, "the uncut result would not be delivered")

	got, err := json.Marshal(wireSummary(in).Missing)
	require.NoError(t, err)

	assert.Less(t, len(got), frame/10)
	var back trader.MissingObservations
	require.NoError(t, json.Unmarshal(got, &back))
	assert.Equal(t, in.Missing.Trades[:maxWireRows], back.Trades)
	assert.Equal(t, 90000, back.TradesAffected)
}

// The server carries a client's request for gaps to the run: EURUSD's known hole of
// January 2007 reaches a client that asked, and not one that did not. The two runs are
// the same run otherwise.
func TestServe_AClientThatAsksIsToldOfKnownGaps(t *testing.T) {
	root := storetest.Root(t)
	putRawMonth(t, "EURUSD", oanda.RawH1, 2007, time.January,
		evenRec(utc(2007, 1, 8, 21), 130000), evenRec(utc(2007, 1, 8, 22), 130000),
		evenRec(utc(2007, 1, 9, 21), 130000), evenRec(utc(2007, 1, 9, 22), 130000))
	_, _, err := runData(t, nil, "data", "build", "--config", writeConfig(t, ""), "--data-root", root, "--instrument", "EURUSD", "--interval", "h1", "--from", "2007-01-01", "--to", "2007-02-01")
	require.NoError(t, err)
	results := t.TempDir()
	_, out, stop := startServerOutput(t, nil, "--config", writeConfig(t, ""), "--data-root", root, "--listen", "127.0.0.1:0", "--results-root", results)
	addr := strategyAddr(t, out)
	req := strategy.RunRequest{Instruments: []string{"EURUSD"}, Interval: "h1", From: utc(2007, 1, 8, 0), To: utc(2007, 1, 10, 0)}

	recs := map[bool]map[string]any{}
	for _, ask := range []bool{false, true} {
		var log []string
		var opts []strategy.Option
		if ask {
			opts = append(opts, strategy.WithGaps(func(gaps []strategy.Gap) {
				for _, g := range gaps {
					log = append(log, "gap "+g.Instrument+" "+g.Kind+" "+g.Start.Format("2T15")+" "+g.End.Format("2T15"))
				}
			}))
		}
		res, err := strategy.Run(context.Background(), addr, req, func(bars []marketdata.Bar, _ []strategy.Event) ([]strategy.Order, error) {
			log = append(log, bars[0].Time.UTC().Format("2T15"))
			return nil, nil
		}, opts...)
		require.NoError(t, err)
		require.Equal(t, strategy.StatusCompleted, res.Status, res.Error)
		want := []string{"8T21", "8T22", "9T21", "9T22"}
		if ask {
			want = []string{"8T21", "8T22", "gap EURUSD known_hole 8T23 9T21", "9T21", "9T22"}
		}
		assert.Equal(t, want, log)
		rec, _ := runRecord(t, results, res.RunID)
		rec["strategy"] = nil
		recs[ask] = normalized(rec)
	}
	assert.Equal(t, recs[false], recs[true], "being told changes nothing in the record")
	require.NoError(t, stop())
}
