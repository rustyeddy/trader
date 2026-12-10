package main

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata/service"
	appservice "github.com/rustyeddy/trader/service"
)

func writeRequest(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "datasets.json")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	return p
}

const eurusdRequest = `{"client":"strategies","datasets":[{"source":"oanda","instrument":"EURUSD","interval":"h1","from":"2024-01-02"},` +
	`{"source":"oanda","instrument":"EURUSD","interval":"m1","from":"2024-01-02"}]}`

func TestDataRequest_AnswersAcquiresAndIsIdempotent(t *testing.T) {
	srv := newFakeOANDA(t, utc(2024, 1, 2, 0), 36) // through 2024-01-03 11:00
	root := storetest.Root(t)
	cfg := writeConfig(t, "marketdata:\n  base_url: "+srv.URL+"\n")
	file := writeRequest(t, eurusdRequest)
	env := map[string]string{envOANDAToken: testToken}

	out, _, err := runAt(t, env, "data", "request", "--config", cfg, "--data-root", root, "--file", file, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "dry run: request for strategies: 2 datasets\n")
	assert.Regexp(t, `oanda EURUSD h1 +2024-01-02 +will_acquire +pending`, out)
	assert.Regexp(t, `oanda EURUSD m1 +2024-01-02 +unsupported +-`, out)
	_, err = os.Stat(filepath.Join(root, "enrolled.yml"))
	assert.True(t, os.IsNotExist(err), "a dry run writes nothing")

	out, logs, err := runAt(t, env, "data", "request", "--config", cfg, "--data-root", root, "--file", file)
	require.NoError(t, err)
	assert.Contains(t, out, "oanda EURUSD h1: ok, last bar 2024-01-03 11:00, current\n")
	assert.Contains(t, out, "oanda EURUSD h1: active, bars 2024-01-02 00:00 to 2024-01-03 11:00, validation ok true\n")
	for _, text := range []string{out, logs} {
		assert.NotContains(t, text, testToken)
	}

	out, _, err = runAt(t, env, "data", "request", "--config", cfg, "--data-root", root, "--file", file, "--format", "json")
	require.NoError(t, err)
	var rep appservice.RequestReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep))
	assert.Equal(t, appservice.AnswerAvailable, rep.Answers.Datasets[0].Answer)
	assert.False(t, rep.Answers.Changed, "a repeated request changes nothing")
	assert.Empty(t, rep.Results, "and acquires nothing")
}

func TestDataRequest_ExitsWhenTheRefreshLockIsHeld(t *testing.T) {
	root := storetest.Root(t)
	release, err := service.LockRefresh("pid 42 on elsewhere", refreshCmdNow)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	_, _, err = runAt(t, nil, "data", "request", "--config", writeConfig(t, ""), "--data-root", root,
		"--file", writeRequest(t, eurusdRequest))
	require.ErrorIs(t, err, appservice.ErrRefreshRunning)
	assert.Contains(t, err.Error(), "the refresh lock is held, so nothing was changed")
	assert.Contains(t, err.Error(), "pid 42 on elsewhere")
}

func TestDataRequest_SettlesTheClient(t *testing.T) {
	root := storetest.Root(t)
	cfg := writeConfig(t, "")
	noClient := writeRequest(t, `{"datasets":[]}`)
	_, _, err := runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root, "--file", noClient, "--dry-run")
	require.ErrorContains(t, err, "names no client: give --client")
	out, _, err := runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root, "--file", noClient, "--client", "strategies", "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "request for strategies: 0 datasets")
	_, _, err = runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root, "--file", writeRequest(t, eurusdRequest), "--client", "other")
	require.ErrorContains(t, err, "names client strategies")
	_, _, err = runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root, "--file", writeRequest(t, `{"client":"s","datasets":[],"x":1}`))
	require.ErrorContains(t, err, "unknown field")
	_, _, err = runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root)
	require.ErrorContains(t, err, "--file is required")
	for _, body := range []string{`{"client":"strategies"}`, `{"client":"strategies","datasets":null}`} {
		_, _, err = runAt(t, nil, "data", "request", "--config", cfg, "--data-root", root, "--file", writeRequest(t, body))
		require.ErrorIs(t, err, appservice.ErrInvalidDatasetRequest, body)
	}
}

// TestRequestCommand_IsTransportOnly keeps request thin, as refresh is.
func TestRequestCommand_IsTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "request.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "request.go imports %s", path)
		}
	}
}
