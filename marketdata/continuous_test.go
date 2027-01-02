package marketdata_test

import (
	"encoding/json"
	"testing"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func difference(t *testing.T, from, to string) marketdata.PriceDifference {
	t.Helper()
	d, err := marketdata.DifferenceOf(num.MustParsePrice(from), num.MustParsePrice(to))
	require.NoError(t, err)
	return d
}

func TestPriceDifference_IsSignedAndExact(t *testing.T) {
	up, down := difference(t, "5132.00", "5196.25"), difference(t, "5196.25", "5132.00")
	small := difference(t, "10", "10.25")
	assert.Equal(t, "64.25", up.String())
	assert.Equal(t, "-64.25", down.String())
	assert.Equal(t, "0", difference(t, "5", "5").String())
	for _, c := range []struct {
		a, b marketdata.PriceDifference
		want string
	}{
		{up, up, "128.5"}, {down, down, "-128.5"}, {up, down, "0"}, {down, up, "0"},
		{small, down, "-64"}, {up, difference(t, "10.25", "10"), "64"},
	} {
		got, err := c.a.Add(c.b)
		require.NoError(t, err)
		assert.Equal(t, c.want, got.String())
	}

	p := num.MustParsePrice("100")
	got, err := up.SubtractFrom(p)
	require.NoError(t, err)
	assert.Equal(t, "35.75", got.String())
	got, err = down.SubtractFrom(p)
	require.NoError(t, err)
	assert.Equal(t, "164.25", got.String())
	for _, price := range []string{"64.25", "1"} {
		_, err = up.SubtractFrom(num.MustParsePrice(price))
		assert.ErrorIs(t, err, marketdata.ErrAdjustment, "an adjusted price of %s would not be positive", price)
	}
}

func TestPriceDifference_RoundTripsAsText(t *testing.T) {
	for _, want := range []marketdata.PriceDifference{difference(t, "1", "3.25"), difference(t, "3.25", "1"), {}} {
		data, err := json.Marshal(want)
		require.NoError(t, err)
		var got marketdata.PriceDifference
		require.NoError(t, json.Unmarshal(data, &got))
		assert.Equal(t, want, got)
	}
	var d marketdata.PriceDifference
	assert.Error(t, d.UnmarshalText([]byte("--1")))
	assert.Error(t, d.UnmarshalText([]byte("x")))
	require.NoError(t, d.UnmarshalText([]byte("-0")))
	assert.Equal(t, marketdata.PriceDifference{}, d)
}

func TestContinuity_AdjustSubtractsTheContractsCumulativeOffsetAndKeepsTheBar(t *testing.T) {
	px := num.MustParsePrice
	c := marketdata.Continuity{Contracts: []marketdata.ContinuousContract{{Symbol: "ESM2024", Cumulative: difference(t, "0", "64.25")}}}
	b := marketdata.Bar{Instrument: "ESM2024", Trade: marketdata.OHLC{Open: px("5200"), High: px("5210"), Low: px("5190"), Close: px("5205")}}
	actual := b

	got, err := c.Adjust(b)

	require.NoError(t, err)
	assert.Equal(t, marketdata.OHLC{Open: px("5135.75"), High: px("5145.75"), Low: px("5125.75"), Close: px("5140.75")}, got)
	assert.Equal(t, actual, b)
	b.Instrument = "ESU2024"
	_, err = c.Adjust(b)
	assert.ErrorIs(t, err, marketdata.ErrAdjustment)
	b.Instrument, b.Trade = "ESM2024", marketdata.OHLC{}
	_, err = c.Adjust(b)
	assert.ErrorIs(t, err, marketdata.ErrAdjustment)
}
