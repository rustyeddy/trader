package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/service"
	"gopkg.in/yaml.v3"
)

// systemConfigPath is the machine-wide config file, read when the user has
// none (ADR-089). A variable so tests can move it.
var systemConfigPath = "/etc/trader/trader.yml"

// configFlagUsage describes --config and where trader looks without it.
const configFlagUsage = "config file (default: $XDG_CONFIG_HOME/trader/trader.yml, ~/.config/trader/trader.yml when XDG_CONFIG_HOME " +
	"is unset, then /etc/trader/trader.yml; a missing default file is fine when flags or the environment supply the values)"

// userConfigPath is the user's config file: $XDG_CONFIG_HOME/trader/trader.yml,
// or ~/.config/trader/trader.yml when XDG_CONFIG_HOME is unset. Empty when
// neither the variable nor the home directory is known.
func userConfigPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "trader", "trader.yml")
}

// defaultConfigFile is the config file read without --config: the user's
// config file when it exists, else the machine's, else none.
func defaultConfigFile() string {
	for _, p := range []string{userConfigPath(), systemConfigPath} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// fileConfig is the config file's contents. It never holds a secret: the OANDA token is
// read from the environment only (ADR-078 S-1), and a key that looks like a
// secret is an error rather than ignored.
type fileConfig struct {
	Marketdata marketdataConfig `yaml:"marketdata"`
	Results    resultsConfig    `yaml:"results"`
	// Research is the owner's research policies for backtests (ADR-093). The
	// engine validates it (trader.ResolvePolicy).
	Research service.PolicyConfig `yaml:"research"`
}

// resultsConfig is where the results of runs are kept.
type resultsConfig struct {
	Root string `yaml:"root"`
}

type marketdataConfig struct {
	Root        string   `yaml:"root"`
	Provider    string   `yaml:"provider"`
	BaseURL     string   `yaml:"base_url"`
	Instruments []string `yaml:"instruments"`
	Interval    string   `yaml:"interval"`
}

// loadConfig reads path, the --config value. When the operator did not name a
// file (required is false), it reads the default config file instead
// (defaultConfigFile), and having none is not an error: a flag or the
// environment can supply every value. An unknown key or a key that looks like
// a secret is an error; neither the error nor anything else repeats a value
// from the file.
func loadConfig(path string, required bool) (fileConfig, error) {
	if !required {
		if path = defaultConfigFile(); path == "" {
			return fileConfig{}, nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			return fileConfig{}, nil
		}
		return fileConfig{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := refuseSecretKeys(data); err != nil {
		return fileConfig{}, fmt.Errorf("config %s: %w", path, err)
	}
	var cfg fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return fileConfig{}, fmt.Errorf("config %s: %w", path, valueFree(err))
	}
	if err := refuseEmptyResearch(data); err != nil {
		return fileConfig{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// refuseEmptyResearch reports a null or empty value inside "research". Decoded,
// it could not be told from a key left out, and the run would silently take what
// is below it. The error names the key, never a value.
func refuseEmptyResearch(data []byte) error {
	var doc struct {
		Research yaml.Node `yaml:"research"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return valueFree(err)
	}
	if doc.Research.Kind == yaml.ScalarNode && doc.Research.ShortTag() == "!!null" {
		return nil // "research:" with nothing under it configures nothing
	}
	return walkEmpty(&doc.Research, "research")
}

func walkEmpty(n *yaml.Node, key string) error {
	switch n.Kind {
	case yaml.AliasNode:
		return walkEmpty(n.Alias, key)
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := walkEmpty(n.Content[i+1], key+"."+n.Content[i].Value); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			if err := walkEmpty(c, key); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if n.ShortTag() == "!!null" || n.Value == "" {
			return fmt.Errorf("%s is null or empty at line %d: leave the key out to inherit", key, n.Line)
		}
	}
	return nil
}

// yamlLine matches the "line N: " prefix the YAML library puts on a problem.
var yamlLine = regexp.MustCompile(`line (\d+)`)

// valueFree turns a YAML library error into one that cannot quote the file's
// values: the library's type errors repeat the offending value ("cannot
// unmarshal !!str `...` into int"), and a config file near a secret must never
// have a value reach a log. An unknown field keeps its name (a key, never a
// value); anything else keeps only its line number.
func valueFree(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return withLine(err.Error(), "invalid YAML")
	}
	var parts []string
	for _, e := range te.Errors {
		if i := strings.Index(e, "field "); i >= 0 && strings.Contains(e, "not found in type") {
			name, _, _ := strings.Cut(e[i+len("field "):], " ")
			parts = append(parts, withLine(e, "unknown key "+fmt.Sprintf("%q", name)).Error())
			continue
		}
		parts = append(parts, withLine(e, "a value has the wrong type").Error())
	}
	return errors.New(strings.Join(parts, "; "))
}

func withLine(raw, what string) error {
	if m := yamlLine.FindStringSubmatch(raw); m != nil {
		return fmt.Errorf("%s at line %s (details withheld: they could quote a value)", what, m[1])
	}
	return fmt.Errorf("%s (details withheld: they could quote a value)", what)
}

// secretWords are fragments of a key name that mark it as a secret.
var secretWords = []string{"token", "secret", "password", "passwd", "apikey", "api_key", "credential", "bearer", "authorization"}

// refuseSecretKeys reports the name (never the value) of any mapping key that
// looks like a secret, and rejects a file with more than one YAML document, so
// nothing after a "---" escapes the check. It reads the syntax tree only, which
// resolves no value, so a tagged or mistyped secret cannot surface in an error.
func refuseSecretKeys(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // an empty file
		}
		return valueFree(err)
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		if err != nil {
			return valueFree(err)
		}
		return errors.New("more than one YAML document: only the first would be read, so the file is refused")
	}
	return walkKeys(&doc)
}

func walkKeys(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			lower := strings.ToLower(k.Value)
			for _, w := range secretWords {
				if strings.Contains(lower, w) {
					return fmt.Errorf("key %q looks like a secret: secrets are read from the environment only (TRADER_OANDA_TOKEN), never from this file", k.Value)
				}
			}
			if err := walkKeys(n.Content[i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range n.Content {
		if err := walkKeys(c); err != nil {
			return err
		}
	}
	return nil
}

// resolveRoot picks the data root: the flag, then TRADER_DATA_ROOT, then the
// file. With none it returns "" and the command leaves the store's own root, the
// default (store.DefaultRoot), in place; the default is the store's alone and is
// not repeated here.
func resolveRoot(flag, env, file string) string {
	for _, v := range []string{flag, env, file} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// useRoot makes root the store's data root when one was configured; an empty root
// leaves the store's default. cmd/trader is the composition root: every data file
// operation then goes through the store, which resolves paths under that root.
func useRoot(root string) error {
	if root == "" {
		return nil
	}
	return store.SetRoot(root)
}
