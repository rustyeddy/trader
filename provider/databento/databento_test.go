package databento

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
	"github.com/rustyeddy/trader/marketdata"
)

// TestMain points the store at a temporary directory for the whole package, so
// a test that forgets storetest.Root still never touches the real data root.
func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }

func contract(t *testing.T, symbol string) marketdata.FuturesContract {
	t.Helper()
	c, err := marketdata.ParseFuturesContract(symbol)
	require.NoError(t, err)
	return c
}

// Synthetic responses of ESH2024 in Databento's CSV form, as its documentation
// gives the columns. Keep them together: a real response may correct them.
const (
	barsHeader = "ts_event,rtype,publisher_id,instrument_id,open,high,low,close,volume,symbol\n"
	barNov     = "2023-11-30T23:00:00.000000000Z,34,1,17077,4580.250000000,4585.500000000,4579.000000000,4584.000000000,1200,ESH4\n"
	barDec     = "2023-12-01T00:00:00.000000000Z,34,1,17077,4584.000000000,4586.000000000,4583.250000000,4585.000000000,900,ESH4\n"
	barMar     = "2024-03-15T13:00:00.000000000Z,34,1,17077,5175.000000000,5180.000000000,5170.000000000,5171.500000000,5000,ESH4\n"
	barsBody   = barsHeader + barNov + barDec + barMar

	definitionHeader = "ts_recv,raw_symbol,min_price_increment,unit_of_measure_qty,contract_multiplier,currency,expiration,symbol\n"
	definitionRow    = "2023-11-30T00:00:00.000000000Z,ESH4,0.250000000,50.000000000,2147483647,USD,2024-03-15T13:30:00.000000000Z,ESH4\n"
	definitionBody   = definitionHeader + definitionRow

	statusHeader = "ts_event,action,reason,trading_event,symbol\n"
	statusBody   = statusHeader + "2024-01-02T23:00:00.000000000Z,7,1,0,ESH4\n"
)

// TestProviderDatabento_ImportsOnlyFoundationalPackages keeps the provider a
// leaf: within the module only the public market-data model, num, layout and
// store.
func TestProviderDatabento_ImportsOnlyFoundationalPackages(t *testing.T) {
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
