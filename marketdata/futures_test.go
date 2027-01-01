package marketdata

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/num"
)

func TestFuturesRootOf(t *testing.T) {
	quarters := []time.Month{time.March, time.June, time.September, time.December}
	for name, tc := range map[string]struct {
		multiplier, year int
		month            time.Month
	}{
		"ES":  {50, 2010, time.June},
		"MES": {5, 2019, time.June},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := FuturesRootOf(name)

			require.True(t, ok)
			assert.Equal(t, FuturesRoot{Root: name, Exchange: "CME", Currency: num.MustParseCurrency("USD"),
				Tick: num.MustParsePrice("0.25"), Multiplier: tc.multiplier, ExpiryMonths: quarters,
				FirstYear: tc.year, FirstMonth: tc.month}, got)
		})
	}
	for _, unknown := range []string{"", "es", "NQ"} {
		_, ok := FuturesRootOf(unknown)
		assert.False(t, ok, unknown)
	}
}

func TestParseFuturesContract_RoundTrips(t *testing.T) {
	for _, symbol := range []string{"ESM2010", "ESH2024", "ESM2024", "ESU2024", "ESZ2024", "MESM2019", "MESH2024"} {
		c, err := ParseFuturesContract(symbol)

		require.NoError(t, err, symbol)
		assert.Equal(t, symbol, c.Symbol())
	}
	c, err := ParseFuturesContract("MESZ2025")
	require.NoError(t, err)
	assert.Equal(t, "MES", c.Root.Root)
	assert.Equal(t, 2025, c.Year)
	assert.Equal(t, time.December, c.Month)
	assert.Empty(t, FuturesContract{Root: c.Root, Year: 2025, Month: time.January}.Symbol())
}

func TestParseFuturesContract_Rejects(t *testing.T) {
	for _, tc := range []struct{ name, symbol string }{
		{"one-digit year", "ESH4"},
		{"two-digit year", "ESH24"},
		{"bad month", "ESF2024"},
		{"unknown root", "NQH2024"},
		{"no root", "H2024"},
		{"lower case", "esh2024"},
		{"signed year", "ESH+024"},
		{"empty", ""},
		{"before the first ES", "ESH2010"},
		{"before the first MES", "MESH2019"},
		{"an earlier year", "ESZ2009"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseFuturesContract(tc.symbol)

			assert.ErrorIs(t, err, ErrFuturesSymbol)
		})
	}
}

func TestFuturesContract_LastTradeDate_IsTheThirdFriday(t *testing.T) {
	for symbol, want := range map[string]string{
		"ESH2024": "2024-03-15", // the month starts on a Friday
		"ESM2024": "2024-06-21", // starts on a Saturday
		"ESU2024": "2024-09-20",
		"ESZ2024": "2024-12-20",
		"ESM2026": "2026-06-19",
	} {
		c, err := ParseFuturesContract(symbol)
		require.NoError(t, err)

		got := c.LastTradeDate()

		assert.Equal(t, want, got.Format(time.DateOnly), symbol)
		assert.Equal(t, time.Friday, got.Weekday(), symbol)
		assert.Equal(t, time.UTC, got.Location())
	}
}
