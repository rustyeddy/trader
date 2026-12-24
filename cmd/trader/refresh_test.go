package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/service"
)

// refreshCmdNow is just after the 11:00 bar of Wednesday 2024-01-03 closed.
var refreshCmdNow = utc(2024, 1, 3, 12).Add(5 * time.Minute)

// runAt runs the real command at refreshCmdNow with env.
func runAt(t *testing.T, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	a := testApp(env)
	a.now = func() time.Time { return refreshCmdNow }
	return runApp(t, a, args...)
}

func enrollEURUSD(t *testing.T, root string) string {
	t.Helper()
	out, _, err := runAt(t, nil, "data", "enroll", "--config", writeConfig(t, ""), "--data-root", root,
		"--source", "oanda", "--instrument", "EURUSD", "--interval", "h1", "--from", "2024-01-02")
	require.NoError(t, err)
	return out
}

func TestDataEnroll_EnrollsWithdrawsAndReactivates(t *testing.T) {
	root := storetest.Root(t)
	cfg := writeConfig(t, "")
	assert.Equal(t, "oanda EURUSD h1: enrolled from 2024-01-02; the next refresh downloads it\n", enrollEURUSD(t, root))
	assert.Equal(t, "oanda EURUSD h1: already enrolled from 2024-01-02\n", enrollEURUSD(t, root))

	out, _, err := runAt(t, nil, "data", "withdraw", "--config", cfg, "--data-root", root,
		"--source", "oanda", "--instrument", "EURUSD", "--interval", "h1")
	require.NoError(t, err)
	assert.Equal(t, "oanda EURUSD h1: withdrawn; it is no longer refreshed and its data is kept\n", out)

	out, _, err = runAt(t, nil, "data", "enroll", "--config", cfg, "--data-root", root, "--format", "json",
		"--source", "oanda", "--instrument", "EURUSD", "--interval", "h1", "--from", "2024-01-02")
	require.NoError(t, err)
	var e service.Enrollment
	require.NoError(t, json.Unmarshal([]byte(out), &e))
	assert.Equal(t, service.EnrollmentActive, e.State, "enroll reactivates a withdrawn series")

	data, err := os.ReadFile(filepath.Join(root, "enrolled.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "instrument: EURUSD")
}

func TestDataEnroll_RefusesAnUnsupportedOrIncompleteSeries(t *testing.T) {
	root := storetest.Root(t)
	cfg := writeConfig(t, "")
	_, _, err := runAt(t, nil, "data", "enroll", "--config", cfg, "--data-root", root,
		"--source", "oanda", "--instrument", "EURUSD", "--interval", "m1", "--from", "2024-01-02")
	require.ErrorIs(t, err, service.ErrUnsupportedSeries)
	_, _, err = runAt(t, nil, "data", "enroll", "--config", cfg, "--data-root", root,
		"--source", "oanda", "--instrument", "EURUSD", "--interval", "h1")
	require.ErrorContains(t, err, "--from is required")
	_, _, err = runAt(t, nil, "data", "withdraw", "--config", cfg, "--data-root", root,
		"--source", "oanda", "--instrument", "GBPUSD", "--interval", "h1")
	require.ErrorIs(t, err, service.ErrNotEnrolled)
}

func TestDataRefresh_DryRunPrintsThePlanAndFetchesNothing(t *testing.T) {
	srv := newFakeOANDA(t, utc(2024, 1, 2, 0), 36)
	root := storetest.Root(t)
	enrollEURUSD(t, root)

	out, _, err := runAt(t, map[string]string{envOANDAToken: testToken}, "data", "refresh", "--dry-run",
		"--config", writeConfig(t, "marketdata:\n  base_url: "+srv.URL+"\n"), "--data-root", root)
	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		"download plan as of 2024-01-03T12:05:00Z: 1 active series",
		"Series           State    Last bar  Expected  Action    From              To",
		"oanda EURUSD h1  unknown  -         -         download  2024-01-02 00:00  2024-01-03 12:05",
		"",
	}, "\n"), out)
	assert.Zero(t, srv.hits.Load())
}

func TestDataRefresh_DownloadsBuildsAndReportsEachSeries(t *testing.T) {
	srv := newFakeOANDA(t, utc(2024, 1, 2, 0), 36) // through 2024-01-03 11:00
	root := storetest.Root(t)
	enrollEURUSD(t, root)
	cfg := writeConfig(t, "marketdata:\n  base_url: "+srv.URL+"\n")

	out, logs, err := runAt(t, map[string]string{envOANDAToken: testToken}, "data", "refresh", "--config", cfg, "--data-root", root)
	require.NoError(t, err)
	assert.Contains(t, out, "download plan as of 2024-01-03T12:05:00Z: 1 active series\n")
	assert.Contains(t, out, "oanda EURUSD h1: ok, last bar 2024-01-03 11:00, current\n")
	for _, text := range []string{out, logs} {
		assert.NotContains(t, text, testToken)
	}

	out, _, err = runAt(t, map[string]string{envOANDAToken: testToken}, "data", "refresh", "--config", cfg, "--data-root", root, "--format", "json")
	require.NoError(t, err)
	var report service.RefreshReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Results, 1)
	assert.Equal(t, service.ActionNone, report.Results[0].Action, "a current series is left alone")
}

func TestDataRefresh_WithoutATokenFailsTheSeriesAndExitsNonZero(t *testing.T) {
	root := storetest.Root(t)
	enrollEURUSD(t, root)
	out, _, err := runAt(t, nil, "data", "refresh", "--config", writeConfig(t, ""), "--data-root", root)
	require.ErrorIs(t, err, service.ErrSeriesRefreshFailed)
	assert.Contains(t, out, "oanda EURUSD h1: failed, last bar -, unknown: no OANDA credential\n")
}

// TestRefreshCommands_AreTransportOnly keeps enroll, withdraw and refresh thin,
// as TestBuildCommand_IsTransportOnly keeps build (ADR-091).
func TestRefreshCommands_AreTransportOnly(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{mod + "/service": true, mod + "/internal/store": true, mod + "/internal/logging": true}
	f, err := parser.ParseFile(token.NewFileSet(), "refresh.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	for _, imp := range f.Imports {
		path, uerr := strconv.Unquote(imp.Path.Value)
		require.NoError(t, uerr)
		if path == mod || strings.HasPrefix(path, mod+"/") {
			assert.True(t, allowed[path], "refresh.go imports %s", path)
		}
	}
}

func TestDataRefresh_RecordsTheSystemdInvocationAsTheRun(t *testing.T) {
	srv := newFakeOANDA(t, utc(2024, 1, 2, 0), 36)
	root := storetest.Root(t)
	enrollEURUSD(t, root)
	cfg := writeConfig(t, "marketdata:\n  base_url: "+srv.URL+"\n")

	out, _, err := runAt(t, map[string]string{envOANDAToken: testToken, envInvocationID: "312bc7896db94c8195f67ff902dac0d8"},
		"data", "refresh", "--config", cfg, "--data-root", root)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(out, "refresh run 312bc7896db94c8195f67ff902dac0d8\n"), out)
	data, err := os.ReadFile(filepath.Join(root, "enrolled.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "run: 312bc7896db94c8195f67ff902dac0d8")

	out, _, err = runAt(t, map[string]string{envOANDAToken: testToken}, "data", "refresh", "--config", cfg, "--data-root", root)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(out, "refresh run refresh-2024"), "without systemd a run id is generated: %s", out)
}

// The nightly unit runs the validation sweep after the refresh, also when the
// refresh reports a failed series, and still fails with the refresh's status
// (#846). The unit's command is run by a shell with a stand-in for trader.
func TestRefreshUnit_SweepsAfterTheRefreshWithoutHidingItsFailure(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "..", "etc", "systemd", "trader-refresh.service"))
	require.NoError(t, err)
	// ExecStart=/bin/sh -c '<script>' <name> "<the binary>"
	exe := regexp.MustCompile(`(?m)^ExecStart=/bin/sh -c '([^']*)' (\S+) "([^"]*)"$`).FindStringSubmatch(string(unit))
	require.NotNil(t, exe)
	env := regexp.MustCompile(`(?m)^Environment="(OANDA_TOKEN_FILE=[^"]*)"$`).FindStringSubmatch(string(unit))
	require.NotNil(t, env, "quoted, so a home directory with a space stays one value")

	for name, tt := range map[string]struct{ refresh, sweep, want int }{
		"both succeed":      {0, 0, 0},
		"the refresh fails": {3, 0, 3},
		"the sweep fails":   {0, 4, 4},
		"both fail":         {3, 4, 3},
	} {
		t.Run(name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "a home")
			require.NoError(t, os.MkdirAll(filepath.Join(home, "go", "bin"), 0o750))
			calls := filepath.Join(home, "calls")
			fake := fmt.Sprintf("#!/bin/sh\necho \"$2 $3 ${TRADER_OANDA_TOKEN:-no-token}\" >>%q\n[ \"$2\" = refresh ] && exit %d\nexit %d\n",
				calls, tt.refresh, tt.sweep)
			require.NoError(t, os.WriteFile(filepath.Join(home, "go", "bin", "trader"), []byte(fake), 0o700))
			token := filepath.Join(home, ".config", "oanda", "pat.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(token), 0o750))
			require.NoError(t, os.WriteFile(token, []byte("secret"), 0o600))
			// What systemd does to the line: %h is the home, $$ a literal $, and
			// each quoted argument stays one.
			expand := func(v string) string { return strings.ReplaceAll(strings.ReplaceAll(v, "%h", home), "$$", "$") }
			cmd := exec.Command("/bin/sh", "-c", expand(exe[1]), exe[2], expand(exe[3]))
			cmd.Env = []string{expand(env[1]), "PATH=" + os.Getenv("PATH")}

			err := cmd.Run()

			code := 0
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = exit.ExitCode()
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, code)
			got, err := os.ReadFile(calls)
			require.NoError(t, err)
			assert.Equal(t, "refresh --log-output secret\nverify --sweep no-token\n", string(got), "the sweep gets no credential")
		})
	}
}
