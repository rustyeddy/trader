package trader_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lint-offline runs golangci-lint only when it is the pinned version, and fails
// when the linter does. A script stands in for the linter.
func TestMakeLintOffline(t *testing.T) {
	// Reading the Makefile also makes a change to it rerun a cached test.
	makefile, err := os.ReadFile("Makefile")
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^LINT_VERSION := v(\S+)$`).FindSubmatch(makefile)
	require.NotNil(t, m, "the Makefile pins LINT_VERSION")
	pinned := string(m[1])

	for name, tc := range map[string]struct {
		version string // "" for a linter that is not there
		exit    int    // of `run`
		ok, ran bool
		want    string
	}{
		"pinned":        {version: pinned, ok: true, ran: true},
		"findings":      {version: pinned, exit: 1, ran: true},
		"other version": {version: "2.12.0", want: "is version 2.12.0, want v" + pinned},
		"longer":        {version: pinned + "-rc1", want: "want v" + pinned},
		"missing":       {want: "cannot run"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			linter, ran := filepath.Join(dir, "golangci-lint"), filepath.Join(dir, "ran")
			if tc.version != "" {
				script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = version ]; then echo %s; exit 0; fi\necho \"$* $GOPROXY $GOTOOLCHAIN\" > '%s'\nexit %d\n", tc.version, ran, tc.exit)
				require.NoError(t, os.WriteFile(linter, []byte(script), 0o700))
			}

			cmd := exec.Command("make", "-s", "lint-offline", "GOLANGCI_LINT="+linter)
			cmd.Env = append(os.Environ(), "MAKEFLAGS=", "MFLAGS=")
			out, err := cmd.CombinedOutput()

			assert.Equal(t, tc.ok, err == nil, "%s", out)
			assert.Contains(t, string(out), tc.want)
			got, rerr := os.ReadFile(ran)
			if !tc.ran {
				assert.ErrorIs(t, rerr, os.ErrNotExist, "the linter must not run")
				return
			}
			require.NoError(t, rerr)
			assert.Equal(t, "run ./... off local", strings.TrimSpace(string(got)))
		})
	}
}

// An agency run's evidence is these checks (AGENTS.md).
func TestAgencyChecks(t *testing.T) {
	data, err := os.ReadFile(".agency.json")
	require.NoError(t, err)
	var cfg struct{ Checks []string }
	require.NoError(t, json.Unmarshal(data, &cfg))

	assert.ElementsMatch(t, []string{"make tidy-check", "make fmt-check", "make vet", "make lint-offline",
		"make test", "make race", "make emax-check", "make backup-test"}, cfg.Checks)
}
