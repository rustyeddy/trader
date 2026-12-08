package alpaca

import (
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
)

// TestMain points the store at a temporary directory for the whole package, so
// a test that forgets storetest.Root still never touches the real data root.
func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }

// TestProviderAlpaca_ImportsOnlyFoundationalPackages keeps the provider a leaf:
// within the module only the public bar model, num, layout and store.
func TestProviderAlpaca_ImportsOnlyFoundationalPackages(t *testing.T) {
	const mod = "github.com/rustyeddy/trader"
	allowed := map[string]bool{
		mod + "/marketdata":                 true,
		mod + "/num":                        true,
		mod + "/internal/marketdata/layout": true,
		mod + "/internal/store":             true,
	}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			if path == mod || strings.HasPrefix(path, mod+"/") {
				assert.True(t, allowed[path], "%s imports %s", file, path)
			}
		}
	}
	assert.Positive(t, checked)
}
