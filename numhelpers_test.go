package trader

import (
	"fmt"
	"hash/fnv"
	"math/big"
	"strconv"
	"strings"
	"testing"

	instr "github.com/rustyeddy/trader/instrument"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test-only names for the num types, so fixtures read as they did when the
// engine had its own types. Production code uses num.Price, num.Money and
// num.Rate directly.
type (
	price = num.Price
	money = num.Money
	rate  = num.Rate
)

// Test-only constructors that keep fixtures in the units they were written in
// (price points, cents, millionths) while the engine itself holds only num
// values. They go through exact decimal text, never a float.

// px is a price given in points, the five-decimal resolution: px(110323) is
// 1.10323.
func px(points int64) num.Price {
	return num.MustParsePrice(fmt.Sprintf("%d.%05d", points/100000, points%100000))
}

// usd is whole dollars as money.
func usd(dollars int64) num.Money {
	return num.MustParseMoney(strconv.FormatInt(dollars, 10), usdCurrency)
}

// cents is an amount of USD given in cents; it may be negative.
func cents(n int64) num.Money {
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	return num.MustParseMoney(fmt.Sprintf("%s%d.%02d", sign, n/100, n%100), usdCurrency)
}

// qty is a whole number of units.
func qty(n int64) num.Quantity { return num.MustParseQuantity(strconv.FormatInt(n, 10)) }

// rt is a rate given in millionths: rt(10_000) is 1%.
func rt(micro int64) num.Rate {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	return num.MustParseRate(fmt.Sprintf("%s%d.%06d", sign, micro/1_000_000, micro%1_000_000))
}

// reservedOf is the margin the broker holds for the account's pending opens.
func reservedOf(t *testing.T, br *broker, accountID string) num.Money {
	t.Helper()
	act := br.accounts[accountID]
	if act == nil {
		act = &account{id: accountID, currency: usdCurrency}
	}
	r, err := br.reserved(act, nil)
	m := r.margin
	require.NoError(t, err)
	return m
}

// whole is q as a whole number of units; q must be whole.
func whole(q num.Quantity) int64 {
	n, err := strconv.ParseInt(q.String(), 10, 64)
	if err != nil {
		panic(fmt.Sprintf("quantity %s is not whole: %v", q, err))
	}
	return n
}

// pts is points, for arithmetic on prices in the units fixtures were written in.
func pts(p num.Price) int64 { return points(p) }

// points is p in the five-decimal points px takes; p must be at that resolution.
func points(p num.Price) int64 {
	whole, frac, _ := strings.Cut(p.String(), ".")
	n, err := strconv.ParseInt(whole+(frac + "00000")[:5], 10, 64)
	if err != nil {
		panic(fmt.Sprintf("price %s: %v", p, err))
	}
	return n
}

func madd(a, b num.Money) num.Money {
	m, err := a.Add(b)
	if err != nil {
		panic(err)
	}
	return m
}

func msub(a, b num.Money) num.Money {
	m, err := a.Sub(b)
	if err != nil {
		panic(err)
	}
	return m
}

func mneg(a num.Money) num.Money {
	m, err := a.Neg()
	if err != nil {
		panic(err)
	}
	return m
}

// must1 returns v, panicking on err: for fixtures that cannot fail.
func must1[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// presentFloor is m floored to whole cents as money: how the engine prints it
// (ADR-086).
func presentFloor(m num.Money) num.Money {
	c, err := floorCents(m)
	if err != nil {
		panic(err)
	}
	return cents(c)
}

// presentCeil is m rounded up to whole cents. The approved EMAX margins were
// rounded up to the cent by the prototype; the engine now keeps margin exact, so
// the tests compare it at the old resolution.
func presentCeil(m num.Money) num.Money {
	c, err := floorCents(mneg(m))
	if err != nil {
		panic(err)
	}
	return cents(-c)
}

// presentTrades is trades with each P/L floored to cents and without the id of the open
// order, which only identifies the trade for the exposure report.
func presentTrades(trades []trade) []trade {
	out := make([]trade, len(trades))
	for i, tr := range trades {
		tr.pnl = presentFloor(tr.pnl)
		tr.openOrder = ""
		out[i] = tr
	}
	return out
}

// sumPnL is the exact sum of the trades' P/L.
func sumPnL(trades []trade) num.Money {
	total := zeroMoney(usdCurrency)
	for _, tr := range trades {
		total = madd(total, tr.pnl)
	}
	return total
}

// priceLess and priceGreater assert an ordering of Prices, which testify's
// Less and Greater cannot compare.
func priceLess(t *testing.T, a, b num.Price, msgAndArgs ...any) {
	t.Helper()
	assert.Negative(t, a.Cmp(b), msgAndArgs...)
}

func priceGreater(t *testing.T, a, b num.Price, msgAndArgs ...any) {
	t.Helper()
	assert.Positive(t, a.Cmp(b), msgAndArgs...)
}

// unsetIfZero is the zero Money for an amount of zero: expected states leave a
// zero field unset.
func unsetIfZero(m num.Money) num.Money {
	if m.IsZero() {
		return num.Money{}
	}
	return m
}

// testMarkets is a fresh default catalog, EURUSD and GBPUSD, that explicitly
// bypasses the entry price bound: tests of other behaviour size on the stop
// distance alone and fill at any price. boundedMarkets keeps the bound. Every
// call builds its own, so no test can affect another (ADR-088).
func testMarkets() *catalog {
	c := boundedMarkets()
	for _, m := range c.byKey {
		m.rules.entryBuffer, m.rules.unbounded = nil, true
	}
	return c
}

// boundedMarkets is the default catalog as a run trades it.
func boundedMarkets() *catalog {
	c, err := defaultCatalog()
	if err != nil {
		panic(err)
	}
	return c
}

// testMarket describes one extra market for a test, EURUSD-like until changed.
type testMarket struct {
	symbol     string
	quote      num.Currency
	marginRate num.Rate
	minUnits   num.Quantity
	maxUnits   num.Quantity
	unitStep   num.Quantity
	untradable bool
	tick       string // the price tick; empty means 0.00001
	bounded    bool   // keep the entry price bound, with buffer; otherwise bypass it
	buffer     *num.Price
}

func testInstrument(symbol string) *testMarket {
	return &testMarket{symbol: symbol, quote: usdCurrency, marginRate: rateTwoPercent, minUnits: oneUnit, unitStep: oneUnit}
}

// config builds the catalog entry. The economic instrument is a currency pair
// whose base code is derived from the symbol, so distinct test symbols are
// distinct instruments.
func (tm *testMarket) config() (marketConfig, error) {
	f := fnv.New32a()
	_, _ = f.Write([]byte(tm.symbol))
	n := f.Sum32()
	code := string([]byte{'A' + byte(n%26), 'A' + byte(n/26%26), 'A' + byte(n/676%26)})
	base := num.MustParseCurrency(code)
	if base.Equal(tm.quote) {
		base = num.MustParseCurrency("ZZZ")
	}
	ins, err := instr.NewCurrencyPair(base, tm.quote)
	if err != nil {
		return marketConfig{}, err
	}
	tick := tm.tick
	if tick == "" {
		tick = "0.00001"
	}
	spec, err := instr.NewSpec(num.MustParsePrice(tick), tm.unitStep, rateOne, tm.quote)
	if err != nil {
		return marketConfig{}, err
	}
	listing, err := instr.NewListing(instr.ListingParams{
		Instrument: ins, Provider: "TEST", Symbol: tm.symbol, Spec: spec, Tradable: !tm.untradable,
	})
	if err != nil {
		return marketConfig{}, err
	}
	return marketConfig{key: tm.symbol, instrument: ins, listing: listing,
		rules: tradingRules{marginRate: tm.marginRate, minUnits: tm.minUnits, maxUnits: tm.maxUnits,
			entryBuffer: tm.buffer, unbounded: !tm.bounded}}, nil
}

// withMarket is a new catalog holding cat's markets and tm. cat is not changed.
func withMarket(t *testing.T, cat *catalog, tm *testMarket) *catalog {
	t.Helper()
	cfg, err := tm.config()
	require.NoError(t, err)
	var entries []marketConfig
	for _, key := range cat.keys() {
		if key == tm.symbol {
			continue // the test's market replaces one of the same key
		}
		m := cat.byKey[key]
		entries = append(entries, marketConfig{key: m.key, instrument: m.instrument, listing: m.listing, rules: m.rules})
	}
	next, err := newCatalog(append(entries, cfg)...)
	require.NoError(t, err)
	return next
}

// reserving is what the broker holds for no pending open but margin: the
// reservation a test sizes against when it is about something else.
func reserving(margin money) reservation {
	return reservation{margin: margin, notional: cents(0), risk: cents(0), heldRisk: cents(0)}
}

// pendingNotional is the rest of the account's exposure, at a fill, when other
// pending opens hold notional and nothing else is held or at risk.
func pendingNotional(notional money) reservation {
	r := reserving(cents(0))
	r.notional = notional
	return r
}

// noOthers is the rest of the account's exposure, at a fill, when there is none.
func noOthers() reservation { return reserving(cents(0)) }

// aboutAnotherLimit bypasses the leverage caps (#747) and the aggregate risk
// limit (#748) for a test of another limit, which they would otherwise bind first
// or refuse (a fill with no stop, say).
func aboutAnotherLimit(a *account) {
	a.leverageUncapped = true
	a.aggregateRiskUnlimited = true
}

// The independent reference for currency conversion (ADR-096): exact rationals,
// with the single half-even rounding at 1e-8 the engine makes, so a test compares
// the production value with arithmetic it does not share.

// ratText is the exact value of a decimal text.
func ratText(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic("not a decimal: " + s)
	}
	return r
}

// ratP is a price as an exact rational.
func ratP(p num.Price) *big.Rat { return ratText(p.String()) }

// ratM is the amount of a Money as an exact rational.
func ratM(m num.Money) *big.Rat {
	text, _, _ := strings.Cut(m.String(), " ")
	return ratText(text)
}

// ratQ is a quantity as an exact rational.
func ratQ(q num.Quantity) *big.Rat { return ratText(q.String()) }

// round8 is r rounded half-even to 1e-8, as decimal text.
func round8(r *big.Rat) string {
	scaled := new(big.Rat).Mul(r, big.NewRat(100_000_000, 1))
	q, m := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int)) // truncated toward zero
	twice := new(big.Int).Mul(new(big.Int).Abs(m), big.NewInt(2))
	if c := twice.Cmp(scaled.Denom()); c > 0 || c == 0 && q.Bit(0) == 1 {
		if scaled.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	return new(big.Rat).SetFrac(q, big.NewInt(100_000_000)).FloatString(8)
}

// usdOf is r in USD, rounded as the engine rounds a conversion.
func usdOf(r *big.Rat) num.Money { return num.MustParseMoney(round8(r), usdCurrency) }

// cadToUSD is units x dist (CAD) divided by rate, rounded once: the reference
// for a converted loss or gain. Nothing in it is CAD's: it is the reference for
// CHF and JPY too.
func cadToUSD(units num.Quantity, dist, rate num.Price) num.Money {
	cad := new(big.Rat).Mul(ratQ(units), ratP(dist))
	return usdOf(cad.Quo(cad, ratP(rate)))
}

// cadBar is a USDCAD bar on day d: its bid is bid (open, high, low, close, in
// points), its ask the bid plus openSpread at the open and plus spread at the
// high, low and close, and its mid their midpoint.
func cadBar(d int, bid [4]int64, openSpread, spread int64) marketdata.Bar {
	return quotedBar("USDCAD", d, bid, openSpread, spread)
}

// quotedBar is cadBar for any instrument. Points are 1e-5 whatever the pair's
// tick: a USDJPY price of 150.123 is 15012300.
func quotedBar(instrument string, d int, bid [4]int64, openSpread, spread int64) marketdata.Bar {
	b := marketdata.OHLC{Open: px(bid[0]), High: px(bid[1]), Low: px(bid[2]), Close: px(bid[3])}
	a := marketdata.OHLC{Open: px(bid[0] + openSpread), High: px(bid[1] + spread), Low: px(bid[2] + spread), Close: px(bid[3] + spread)}
	mid := func(x, y num.Price) num.Price { return must1(must1(x.Add(y)).MulRate(num.Half)) }
	m := marketdata.OHLC{Open: mid(b.Open, a.Open), High: mid(b.High, a.High), Low: mid(b.Low, a.Low), Close: mid(b.Close, a.Close)}
	return daily(marketdata.Bar{Instrument: instrument, Time: testStart.AddDate(0, 0, d), Bid: b, Ask: a, Mid: m})
}
