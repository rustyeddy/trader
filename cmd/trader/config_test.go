package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadConfig_ReadsTheNestedMarketdataBlock(t *testing.T) {
	path := writeConfig(t, "marketdata:\n  root: /somewhere\n  provider: oanda\n  base_url: https://example.test\n  instruments: [EURUSD, GBPUSD]\n  interval: h1\n")

	cfg, err := loadConfig(path, true)

	require.NoError(t, err)
	assert.Equal(t, marketdataConfig{Root: "/somewhere", Provider: "oanda", BaseURL: "https://example.test", Instruments: []string{"EURUSD", "GBPUSD"}, Interval: "h1"}, cfg.Marketdata)
}

func TestLoadConfig_ReadsTheResultsRoot(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, "results:\n  root: /srv/elsewhere/results\n"), true)

	require.NoError(t, err)
	assert.Equal(t, resultsConfig{Root: "/srv/elsewhere/results"}, cfg.Results)

	_, err = loadConfig(writeConfig(t, "results:\n  root: /x\n  token: nope\n"), true)
	assert.Error(t, err, "a results key that is not known, or looks like a secret, is refused like any other")
}

// The preset of docs/research-policy.md, read as the owner would write it.
func TestLoadConfig_ReadsTheResearchPolicies(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, `research:
  account:
    risk_per_trade: "0.01"
  policies:
    cash_equity:
      version: "1"
      sizing: equity_fraction
      equity_fraction: "1"
      disable: [per_trade_risk, aggregate_risk]
  authorized:
    sizing: [equity_fraction]
    max_equity_fraction: "1"
    may_disable: [aggregate_risk]
`), true)

	require.NoError(t, err)
	require.NoError(t, service.CheckPolicies(cfg.Research))
	preset := cfg.Research.Policies["cash_equity"]
	assert.Equal(t, "1", preset.Version)
	assert.Equal(t, "equity_fraction", preset.Sizing)
	require.NotNil(t, preset.EquityFraction)
	assert.Equal(t, "1", preset.EquityFraction.String())
	assert.Equal(t, []string{"per_trade_risk", "aggregate_risk"}, preset.Disable)
	require.NotNil(t, cfg.Research.Account.RiskPerTrade)
	assert.Equal(t, []string{"aggregate_risk"}, cfg.Research.Authorized.MayDisable)

	_, err = loadConfig(writeConfig(t, "research:\n  policies:\n    p:\n      version: \"1\"\n      stop: none\n"), true)
	assert.Error(t, err, "an unknown policy field invalidates the file")
}

func TestLoadConfig_RefusesANullOrEmptyResearchValue(t *testing.T) {
	for _, body := range []string{
		"research:\n  account:\n    sizing: \"\"\n",
		"research:\n  account:\n    sizing:\n",
		"research:\n  account:\n    risk_per_trade: null\n",
		"research:\n  account:\n",
		"research:\n  policies:\n    p:\n      version: \"1\"\n      max_order_leverage: ~\n",
		"research:\n  authorized:\n    max_equity_fraction:\n",
	} {
		_, err := loadConfig(writeConfig(t, body), true)
		assert.ErrorContains(t, err, "null or empty", body)
	}
	for _, body := range []string{"research:\n", "research:\n  account: {}\n  authorized:\n    sizing: []\n"} {
		_, err := loadConfig(writeConfig(t, body), true)
		assert.NoError(t, err, body)
	}
}

func TestLoadConfig_AMissingFileIsFineUnlessNamed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yml")

	cfg, err := loadConfig(missing, false)
	require.NoError(t, err)
	assert.Equal(t, fileConfig{}, cfg)

	_, err = loadConfig(missing, true)
	require.Error(t, err, "a file the operator named must exist")
}

func TestLoadConfig_AnEmptyFileIsEmptyConfig(t *testing.T) {
	cfg, err := loadConfig(writeConfig(t, ""), true)

	require.NoError(t, err)
	assert.Equal(t, fileConfig{}, cfg)
}

func TestLoadConfig_RefusesASecretKeyAndNeverEchoesItsValue(t *testing.T) {
	for name, body := range map[string]string{
		"token":         "marketdata:\n  token: hunter2-VALUE\n",
		"nested secret": "marketdata:\n  root: /x\n  oanda:\n    api_key: hunter2-VALUE\n",
		"top level":     "oanda_token: hunter2-VALUE\n",
		"in a list":     "marketdata:\n  instruments:\n    - password: hunter2-VALUE\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(writeConfig(t, body), true)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "looks like a secret")
			assert.NotContains(t, err.Error(), "hunter2-VALUE", "the value is never repeated")
		})
	}
}

func TestLoadConfig_RejectsUnknownKeysAndBadYAML(t *testing.T) {
	for name, body := range map[string]string{
		"unknown key": "marketdata:\n  rooot: /x\n",
		"bad yaml":    "marketdata: [unterminated\n",
		"wrong type":  "marketdata:\n  instruments: EURUSD\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(writeConfig(t, body), true)

			require.Error(t, err)
		})
	}
}

func TestResolveRoot_FlagThenEnvironmentThenFile(t *testing.T) {
	for _, tc := range []struct {
		name            string
		flag, env, file string
		want            string
	}{
		{"flag wins", "/flag", "/env", "/file", "/flag"},
		{"env beats file", "", "/env", "/file", "/env"},
		{"file last", "", "", "/file", "/file"},
		{"blank values are not set", "  ", "", "/file", "/file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveRoot(tc.flag, tc.env, tc.file))
		})
	}
}

func TestResolveRoot_NoSourceIsEmptySoTheStoreDefaultStands(t *testing.T) {
	assert.Equal(t, "", resolveRoot("", "", ""))
	assert.Equal(t, "", resolveRoot(" ", "\t", ""), "blank values are not set")
}

func TestUseRoot_SetsAConfiguredRootAndLeavesTheDefaultOtherwise(t *testing.T) {
	root := storetest.Root(t)
	other := t.TempDir()

	require.NoError(t, useRoot(""))
	assert.Equal(t, root, store.Root(), "no configured root changes nothing")
	require.NoError(t, useRoot(other))
	assert.Equal(t, other, store.Root())
}

func TestStoreDefaultRoot_IsTheDocumentedDefault(t *testing.T) {
	assert.Equal(t, "/srv/data", store.DefaultRoot)
}

func TestLoadConfig_ErrorsNeverQuoteAValue(t *testing.T) {
	for name, body := range map[string]string{
		"tagged secret":     "marketdata: {token: !!int hunter2-VALUE}\n",
		"wrong typed value": "marketdata:\n  instruments: hunter2-VALUE\n",
		"wrong typed root":  "marketdata:\n  root: [hunter2-VALUE]\n",
		"bad tag":           "marketdata:\n  root: !!int hunter2-VALUE\n",
		"syntax":            "marketdata: [hunter2-VALUE\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(writeConfig(t, body), true)

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "hunter2-VALUE")
		})
	}
}

func TestLoadConfig_NamesTheLineAndTheUnknownKeyButNotTheValue(t *testing.T) {
	_, err := loadConfig(writeConfig(t, "marketdata:\n  rooot: hunter2-VALUE\n"), true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown key "rooot"`)
	assert.Contains(t, err.Error(), "line 2")
	assert.NotContains(t, err.Error(), "hunter2-VALUE")
}

func TestLoadConfig_RejectsASecondDocument(t *testing.T) {
	for name, body := range map[string]string{
		"trailing secret":  "marketdata:\n  root: /x\n---\nmarketdata:\n  token: hunter2-VALUE\n",
		"trailing unknown": "marketdata:\n  root: /x\n---\nsurprise: 1\n",
		"trailing empty":   "marketdata:\n  root: /x\n---\n",
		"broken second":    "marketdata:\n  root: /x\n---\n[unterminated hunter2-VALUE\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(writeConfig(t, body), true)

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "hunter2-VALUE")
		})
	}
}

// writeConfigAt writes body to path, creating its directory.
func writeConfigAt(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

// Without --config: the user's config file when it exists, else the machine's,
// else none; --config names one file, which must exist.
func TestDefaultConfigLookup(t *testing.T) {
	xdg, etc := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	prev := systemConfigPath
	systemConfigPath = filepath.Join(etc, "trader", "trader.yml")
	t.Cleanup(func() { systemConfigPath = prev })

	cfg, err := loadConfig("", false)
	require.NoError(t, err)
	assert.Equal(t, fileConfig{}, cfg, "no file anywhere is not an error")

	writeConfigAt(t, systemConfigPath, "marketdata:\n  interval: d1\n")
	cfg, err = loadConfig("", false)
	require.NoError(t, err)
	assert.Equal(t, "d1", cfg.Marketdata.Interval, "the machine's config file")

	writeConfigAt(t, filepath.Join(xdg, "trader", "trader.yml"), "marketdata:\n  interval: h1\n")
	cfg, err = loadConfig("", false)
	require.NoError(t, err)
	assert.Equal(t, "h1", cfg.Marketdata.Interval, "the user's wins over the machine's")

	named := writeConfig(t, "marketdata:\n  interval: m5\n")
	cfg, err = loadConfig(named, true)
	require.NoError(t, err)
	assert.Equal(t, "m5", cfg.Marketdata.Interval, "--config wins over both")

	_, err = loadConfig(filepath.Join(etc, "absent.yml"), true)
	require.Error(t, err, "a named file must exist")
}

// The user's config file obeys the same rules as any config file.
func TestUserConfigRefusesSecrets(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeConfigAt(t, filepath.Join(xdg, "trader", "trader.yml"), "marketdata:\n  token: hunter2-VALUE\n")
	_, err := loadConfig("", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "looks like a secret")
	assert.NotContains(t, err.Error(), "hunter2-VALUE")
}

func TestUserConfigPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/x/config")
	assert.Equal(t, "/x/config/trader/trader.yml", userConfigPath())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/someone")
	assert.Equal(t, "/home/someone/.config/trader/trader.yml", userConfigPath())
}
