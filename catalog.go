package trader

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	instr "github.com/rustyeddy/trader/instrument"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/num"
)

// errUnsupportedInstrument reports a catalog entry the engine cannot value: a
// kind other than a currency pair, an equity, an ETF or a dated ES or MES
// contract; a pair whose settlement currency is not its quote currency; a
// contract multiplier other than 1 on anything but a future; or a future whose
// terms are not its root's (ADR-088, ADR-099, ADR-105). An account values only a
// market priced in its own currency or, converting at the pair's own quotes, a
// pair whose base is its currency (ADR-096); account.size refuses others. It
// also reports an order for a future: dated ES and MES positions are valued, but
// their orders are refused (ADR-105).
var errUnsupportedInstrument = errors.New("instrument not supported")

// errInvalidHolding reports a futures position or price that cannot be valued
// (ADR-105): a zero price, or a size that is zero or not a whole number of
// contracts.
var errInvalidHolding = errors.New("invalid holding")

// errNotTradable reports an order for a market whose listing is not tradable.
// It is a configuration error, not a trading outcome.
var errNotTradable = errors.New("instrument is not tradable")

// errCatalog reports a catalog that is inconsistent: a conflicting mapping
// between engine keys, symbols and instrument IDs, or invalid trading rules.
var errCatalog = errors.New("invalid instrument catalog")

// tradingRules are the broker and account policy for one instrument: not
// properties of the economic Instrument, and not of its Spec.
type tradingRules struct {
	marginRate num.Rate
	minUnits   num.Quantity // smallest tradable size; zero means one unit
	maxUnits   num.Quantity // largest order size; zero means no limit

	// entryBuffer is how far past its sizing price a market or stop entry may
	// fill, as a price distance: the account sizes its risk over the stop distance
	// plus this, and a worse fill is rejected. Zero is a deliberate setting that
	// allows no adverse move. Nil is unset, and such entries are refused, unless
	// entryBufferRate is set.
	entryBuffer *num.Price
	// entryBufferRate is the entry buffer as a fraction of the sizing price, for a
	// market whose prices are scaled by an adjustment (ADR-099): the buffer of an
	// entry is its price times this, rounded up to the tick. A market sets at most
	// one of entryBuffer and entryBufferRate.
	entryBufferRate *num.Rate
	// unbounded bypasses the price bound: entries are sized on the stop distance
	// alone and fill at any price. It exists for the engine's own tests; no market
	// a run trades sets it.
	unbounded bool

	// stopSpreadAllowance is the spread a short's stop is assumed to fill with in
	// a market whose amounts are converted at its own quotes (ADR-096): a short's
	// planned loss is converted at no more than its stop less this, the bid when
	// the stop's ask trades. It is separate from the entry buffer. Nil is unset,
	// and such a market's shorts are refused; a market that needs no conversion
	// ignores it.
	stopSpreadAllowance *num.Price

	// fee is the fee of each fill, in USD per unit (contract) per side. Nil means
	// no fee is modelled; a pointer to zero is an explicit zero. A future must set
	// it (ADR-105), and only a USD-quoted market may. A market of another kind may
	// carry one, but no production catalog sets it; tests use it to exercise entry
	// fills.
	fee *num.Price
}

// marketConfig is what a catalog entry is built from: one engine key, the
// economic instrument, how a venue lists it, and its trading rules.
type marketConfig struct {
	key        string
	instrument instr.Instrument
	listing    instr.Listing
	rules      tradingRules
}

// market is one validated catalog entry. Its key is the one string the engine
// uses for the instrument: in bars, orders, positions, queues and reports.
type market struct {
	key        string
	instrument instr.Instrument
	listing    instr.Listing
	rules      tradingRules

	base     num.Currency // the currency one unit is an amount of; none for an equity or an ETF
	quote    num.Currency // the currency prices and profit are denominated in: an equity's settlement currency
	tick     num.Price    // from the listing's Spec
	unitStep num.Quantity // from the listing's Spec

	multiplier num.Rate // money per unit of price and quantity: 1 except for a future
}

// catalog is the per-run set of markets, built once and never changed. It has
// no global state, and a run that needs another instrument builds its own.
// Within a run one instrument has exactly one engine key (ADR-088).
type catalog struct {
	byKey    map[string]*market
	bySymbol map[string]*market // engine key or the listing's provider symbol

	// researchOnly, when not empty, is why a run on these markets is not evidence
	// of executable performance (ADR-095): the Evidence reasons every such run
	// records. Only a catalog built for such data sets it.
	researchOnly []string
}

// newCatalog validates the entries and returns the catalog, or an error if any
// entry is unsupported or the entries conflict: the same instrument twice
// (whatever its keys), the same key twice, a listing for a different
// instrument, or a symbol, whether an engine key or a provider symbol,
// claimed by two entries. Conflicts are found here, when the run is
// configured, not when an order is submitted.
func newCatalog(entries ...marketConfig) (*catalog, error) {
	c := &catalog{byKey: make(map[string]*market), bySymbol: make(map[string]*market)}
	byID := make(map[instr.ID]*market)
	for _, e := range entries {
		m, err := newMarket(e)
		if err != nil {
			return nil, err
		}
		id := m.instrument.ID()
		if other, dup := byID[id]; dup {
			return nil, fmt.Errorf("%w: %s is configured twice, as %q and %q", errCatalog, id, other.key, m.key)
		}
		byID[id] = m
		c.byKey[m.key] = m
		for _, symbol := range []string{m.key, m.listing.Symbol()} {
			if other, taken := c.bySymbol[symbol]; taken && other != m {
				return nil, fmt.Errorf("%w: symbol %q is claimed by %q and %q", errCatalog, symbol, other.key, m.key)
			}
			c.bySymbol[symbol] = m
		}
	}
	return c, nil
}

func newMarket(e marketConfig) (*market, error) {
	if e.key == "" {
		return nil, fmt.Errorf("%w: an entry has no engine key", errCatalog)
	}
	id := e.instrument.ID()
	if id.IsZero() {
		return nil, fmt.Errorf("%w: %q has no instrument", errCatalog, e.key)
	}
	if !e.listing.InstrumentID().Equal(id) {
		return nil, fmt.Errorf("%w: %q lists %s, not its instrument %s", errCatalog, e.key, e.listing.InstrumentID(), id)
	}

	// The supported valuation contract (ADR-088, ADR-099, ADR-105): a currency
	// pair settling in its quote currency, or an equity or an ETF priced in its
	// settlement currency, with a multiplier of 1; or a dated ES or MES contract
	// on its root's terms, with its root's multiplier. A future's orders are not
	// enabled: account.size refuses them; account.applyFill refuses opens
	// but can close a held position to realize its P&L. Nor may a future bypass
	// the entry price bound, so a market or stop entry with no buffer is refused.
	spec := e.listing.Spec()
	var base, quote num.Currency
	multiplier := rateOne
	switch k := e.instrument.Kind(); k {
	case instr.KindCurrencyPair:
		base, _ = e.instrument.Base() // a pair has both
		quote, _ = e.instrument.Quote()
		if !spec.SettlementCurrency().Equal(quote) {
			return nil, fmt.Errorf("%w: %q settles in %s, not its quote currency %s", errUnsupportedInstrument, e.key, spec.SettlementCurrency(), quote)
		}
	case instr.KindEquity, instr.KindETF:
		quote = spec.SettlementCurrency() // a share has no base currency
	case instr.KindFuture:
		terms, err := futureTerms(e.instrument, spec)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", errUnsupportedInstrument, e.key, err)
		}
		quote, multiplier = terms.Currency, spec.Multiplier()
	default:
		return nil, fmt.Errorf("%w: %q is a %s; only currency pairs, equities, ETFs and ES and MES futures are valued", errUnsupportedInstrument, e.key, k)
	}
	if e.instrument.Kind() != instr.KindFuture && spec.Multiplier().Cmp(rateOne) != 0 {
		return nil, fmt.Errorf("%w: %q has a contract multiplier of %s; only 1 is valued", errUnsupportedInstrument, e.key, spec.Multiplier())
	}

	r := e.rules
	if e.instrument.Kind() == instr.KindFuture && r.fee == nil {
		return nil, fmt.Errorf("%w: %q is a future and states no fee per contract per side", errCatalog, e.key)
	}
	if r.fee != nil && !quote.Equal(usdCurrency) {
		return nil, fmt.Errorf("%w: %q has a fee in USD but is quoted in %s", errCatalog, e.key, quote)
	}
	if r.marginRate.Sign() <= 0 {
		return nil, fmt.Errorf("%w: %q needs a positive margin rate", errCatalog, e.key)
	}
	if !r.maxUnits.IsZero() && r.minUnits.Cmp(r.maxUnits) > 0 {
		return nil, fmt.Errorf("%w: %q has a minimum of %s above its maximum of %s", errCatalog, e.key, r.minUnits, r.maxUnits)
	}
	if r.unbounded && e.instrument.Kind() == instr.KindFuture {
		return nil, fmt.Errorf("%w: %q is a future and bypasses the price bound", errCatalog, e.key)
	}
	if r.entryBuffer != nil && r.entryBufferRate != nil {
		return nil, fmt.Errorf("%w: %q has an entry buffer both as a price and as a rate", errCatalog, e.key)
	}
	if b := r.entryBufferRate; b != nil {
		if r.unbounded {
			return nil, fmt.Errorf("%w: %q has an entry buffer and bypasses the price bound", errCatalog, e.key)
		}
		if b.Sign() < 0 || b.Cmp(rateOne) >= 0 {
			return nil, fmt.Errorf("%w: %q has an entry buffer rate of %s, not in [0, 1)", errCatalog, e.key, b)
		}
	}
	if b := r.entryBuffer; b != nil {
		if r.unbounded {
			return nil, fmt.Errorf("%w: %q has an entry buffer and bypasses the price bound", errCatalog, e.key)
		}
		if b.Cmp(maxPrice) > 0 {
			return nil, fmt.Errorf("%w: %q has an entry buffer of %s, above %s", errCatalog, e.key, b, maxPrice)
		}
		if !b.IsZero() {
			if ok, err := b.DivisibleBy(spec.TickSize()); err != nil || !ok {
				return nil, fmt.Errorf("%w: %q has an entry buffer of %s, not a multiple of its tick %s", errCatalog, e.key, b, spec.TickSize())
			}
		}
	}
	if a := r.stopSpreadAllowance; a != nil {
		if a.Cmp(maxPrice) > 0 {
			return nil, fmt.Errorf("%w: %q has a stop spread allowance of %s, above %s", errCatalog, e.key, a, maxPrice)
		}
		if !a.IsZero() {
			if ok, err := a.DivisibleBy(spec.TickSize()); err != nil || !ok {
				return nil, fmt.Errorf("%w: %q has a stop spread allowance of %s, not a multiple of its tick %s", errCatalog, e.key, a, spec.TickSize())
			}
		}
	}
	return &market{
		key: e.key, instrument: e.instrument, listing: e.listing, rules: r,
		base: base, quote: quote, tick: spec.TickSize(), unitStep: spec.QuantityIncrement(),
		multiplier: multiplier,
	}, nil
}

// futureTerms is the terms of ins's root, or an error unless ins is a contract
// Trader knows (a quarterly ES or MES month, from the root's first) and spec
// has its root's tick, multiplier and currency, in whole contracts.
func futureTerms(ins instr.Instrument, spec instr.Spec) (marketdata.FuturesRoot, error) {
	var none marketdata.FuturesRoot
	root, _ := ins.Root() // a future has both
	exp, _ := ins.Expiration()
	r, ok := marketdata.FuturesRootOf(root)
	if !ok {
		return none, fmt.Errorf("unknown futures root %q", root)
	}
	contract := marketdata.FuturesContract{Root: r, Year: exp.Year(), Month: exp.Month()}
	if _, err := marketdata.ParseFuturesContract(contract.Symbol()); err != nil {
		return none, fmt.Errorf("no %s contract of %s %d: %w", root, exp.Month(), exp.Year(), err)
	}
	multiplier := num.MustParseRate(strconv.Itoa(r.Multiplier))
	switch {
	case spec.TickSize().Cmp(r.Tick) != 0:
		return none, fmt.Errorf("tick %s, want %s", spec.TickSize(), r.Tick)
	case spec.Multiplier().Cmp(multiplier) != 0:
		return none, fmt.Errorf("contract multiplier %s, want %s", spec.Multiplier(), multiplier)
	case !spec.SettlementCurrency().Equal(r.Currency):
		return none, fmt.Errorf("settles in %s, want %s", spec.SettlementCurrency(), r.Currency)
	case spec.QuantityIncrement().Cmp(oneUnit) != 0:
		return none, fmt.Errorf("quantity increment %s, want %s", spec.QuantityIncrement(), oneUnit)
	}
	return r, nil
}

// isFuture reports whether m is a dated futures contract.
func (m *market) isFuture() bool {
	return m.instrument.Kind() == instr.KindFuture
}

// checkHolding reports an error unless units of m can be valued at p. Only a
// future is checked: p and units must not be zero, and units must be a whole
// number of contracts. p need not be on tick: a valuation price is an
// observation (ADR-105).
func (m *market) checkHolding(p num.Price, units num.Quantity) error {
	if !m.isFuture() {
		return nil
	}
	if p.IsZero() {
		return fmt.Errorf("%w: %s has a zero price", errInvalidHolding, m.key)
	}
	if units.IsZero() {
		return fmt.Errorf("%w: %s has no contracts", errInvalidHolding, m.key)
	}
	if ok, err := units.DivisibleBy(m.unitStep); err != nil || !ok {
		return fmt.Errorf("%w: %s contracts of %s are not a multiple of %s", errInvalidHolding, units, m.key, m.unitStep)
	}
	return nil
}

// notional is the notional of units of m at p, in currency: p times units (units
// alone for a pair whose base is currency, ADR-096) times m's multiplier.
func (m *market) notional(p num.Price, units num.Quantity, currency num.Currency) (num.Money, error) {
	if err := m.checkHolding(p, units); err != nil {
		return num.Money{}, err
	}
	n, err := m.unitNotional(p, currency).MulQuantity(units, currency)
	if err != nil {
		return num.Money{}, err
	}
	return n.MulRate(m.multiplier)
}

// perContract is p, a price or a price distance of one unit of m, times m's
// multiplier: what sizing divides a budget by, and the notional of a unit at the
// leverage caps. An amount for a number of units takes the multiplier from
// notional, lossAt or riskToStop instead, never from both.
func (m *market) perContract(p num.Price) (num.Price, error) {
	return p.MulRate(m.multiplier)
}

// riskToStop is the package function riskToStop in m's quote currency, times
// m's contract multiplier.
func (m *market) riskToStop(d direction, units num.Quantity, entry, stop num.Price) (num.Money, error) {
	risk, err := riskToStop(d, units, entry, stop, m.quote)
	if err != nil {
		return num.Money{}, err
	}
	return risk.MulRate(m.multiplier)
}

// isEquity reports whether m is an equity or an ETF: a share, not a currency pair.
func (m *market) isEquity() bool {
	k := m.instrument.Kind()
	return k == instr.KindEquity || k == instr.KindETF
}

// minUnits is the smallest size an open in m may have: the configured minimum,
// or one unit when there is none.
func (m *market) minUnits() num.Quantity {
	if m.rules.minUnits.IsZero() {
		return oneUnit
	}
	return m.rules.minUnits
}

// lookup is the market under exactly this engine key. There is no fallback to
// another spelling: a key the catalog does not hold is not an instrument.
func (c *catalog) lookup(key string) (*market, bool) {
	m, ok := c.byKey[key]
	return m, ok
}

// keyFor is the engine key of the market a symbol names: the key itself or the
// listing's provider symbol. A symbol no market claims is an error.
func (c *catalog) keyFor(symbol string) (string, error) {
	m, ok := c.bySymbol[symbol]
	if !ok {
		return "", fmt.Errorf("%w: %q", errUnknownInstrument, symbol)
	}
	return m.key, nil
}

// checkOrderPrices reports an error unless the open's reference or trigger
// price, stop, optional target and trailing distance are each a whole number of
// the market's ticks. Off-tick values are refused, never rounded: rounding would
// change the strategy's risk, and an off-tick stop could execute at a price the
// market cannot trade.
func (m *market) checkOrderPrices(o *order) error {
	for name, p := range map[string]num.Price{"price": o.price, "stop loss": o.stopLoss, "take profit": o.takeProfit, "trail": o.trail} {
		if p.IsZero() {
			continue // not set
		}
		if ok, err := p.DivisibleBy(m.tick); err != nil || !ok {
			return fmt.Errorf("%w: %s %s is not a multiple of %s's tick %s", errInvalidOrder, name, p, m.key, m.tick)
		}
	}
	return nil
}

// checkStopless refuses a stopless open (ADR-097) that m cannot take: m is not an
// equity or an ETF (a pair's margin allows 20x to 50x leverage), or the quantity
// is not a whole number of m's unit step (it is the strategy's, like its prices:
// refused, never rounded). Either is an invalid order, a strategy bug that stops
// the run, so the trader checks it before anything can reject the order instead
// (handleOrder); sizing checks it again for an order submitted directly. Any
// other order passes.
func (m *market) checkStopless(o *order) error {
	if !o.stopless() {
		return nil
	}
	if !m.isEquity() {
		return fmt.Errorf("%w: %s is a %s; only an equity or an ETF may be opened without a stop",
			errInvalidOrder, m.key, m.instrument.Kind())
	}
	if ok, err := o.quantity.DivisibleBy(m.unitStep); err != nil || !ok {
		return fmt.Errorf("%w: quantity %s is not a multiple of %s's unit step %s", errInvalidOrder, o.quantity, m.key, m.unitStep)
	}
	return nil
}

// checkFrame is the engine's boundary check: every bar of the frame must carry
// exactly a configured engine key. A provider spelling is an error here, not a
// second instrument, so a bar that was not normalized can never be silently
// missed by the queues and positions held under the engine key. Its prices are
// observations, not orders, and need not be whole ticks: a mid can sit between
// two (executable rounds what an order trades at). It changes nothing.
func (c *catalog) checkFrame(f frame) error {
	for _, b := range f.bars {
		if _, ok := c.byKey[b.Instrument]; !ok {
			return fmt.Errorf("%w: a bar for %q is not under an engine key; normalize the bars first", errUnknownInstrument, b.Instrument)
		}
	}
	return nil
}

// normalize rewrites loaded bars to the engine key of their instrument, before
// the engine sees them. A provider spelling therefore never reaches the engine
// as a second instrument. Every bar is checked before any is changed, so a
// refused set is left exactly as it was. The prices are left exactly as they
// were: a bar is an observation, and every series it has goes to the engine.
func (c *catalog) normalize(md *marketdata.Series) error {
	key, err := c.keyFor(md.Instrument)
	if err != nil {
		return fmt.Errorf("bars: %w", err)
	}
	for _, b := range md.Bars {
		if b.Instrument != "" {
			if bk, err := c.keyFor(b.Instrument); err != nil || bk != key {
				return fmt.Errorf("bars: a %q bar is in the %q set", b.Instrument, key)
			}
		}
	}
	md.Instrument = key
	for i := range md.Bars {
		md.Bars[i].Instrument = key
	}
	if len(md.Gaps) > 0 { // on a copy: the caller's series keeps its own
		md.Gaps = slices.Clone(md.Gaps)
		for i := range md.Gaps {
			md.Gaps[i].Instrument = key
		}
	}
	return nil
}

// keys lists the engine keys in a fixed order.
func (c *catalog) keys() []string {
	keys := make([]string, 0, len(c.byKey))
	for k := range c.byKey {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// fillFee is the fee of one fill of units of m, in currency. It is unset for a
// market that models no fee, which is not a fee of zero.
func (m *market) fillFee(units num.Quantity, currency num.Currency) (num.Money, error) {
	if m.rules.fee == nil {
		return num.Money{}, nil
	}
	return m.rules.fee.MulQuantity(units, currency)
}

// marginFor is the margin units of the market under key need at price p, in
// currency: notional * marginRate, with the notional of market.notional. The
// whole-unit product is exact, so the only rounding is the one at the end, on a
// value of account size (ADR-087). Sizing refuses an unknown market, so only a
// bug can reach here with one.
func (c *catalog) marginFor(key string, units num.Quantity, p num.Price, currency num.Currency) (num.Money, error) {
	m, ok := c.byKey[key]
	if !ok {
		panic(fmt.Sprintf("margin for %q: %v", key, errUnknownInstrument))
	}
	notional, err := m.notional(p, units, currency)
	if err != nil {
		return num.Money{}, fmt.Errorf("margin for %s: %w", key, err)
	}
	margin, err := notional.MulRate(m.rules.marginRate)
	if err != nil {
		return num.Money{}, fmt.Errorf("margin for %s: %w", key, err)
	}
	return margin, nil
}

// defaultCatalog is the simulated broker's markets: EURUSD at 50:1 and GBPUSD at
// 20:1, the ones the EMAX scenarios were worked out for, AUDUSD and NZDUSD at
// 20:1, USD-quoted pairs for research (#770, #775), and USDCAD, USDCHF and USDJPY
// at 50:1, USD-base pairs valued at their own quotes (#771, #775, ADR-096); one
// unit step, each settling in its quote currency. A pair's tick is its quotes'
// resolution: 0.00001, or 0.001 for USDJPY, whose OANDA quotes have three
// decimals. Its entry buffer and stop spread allowance are price distances in its
// own quote currency, so USDJPY's pip is 0.01, not 0.0001.
func defaultCatalog() (*catalog, error) {
	fiveDecimals, threeDecimals := num.MustParsePrice("0.00001"), num.MustParsePrice("0.001")
	pair := func(base, quote string, tick num.Price, margin num.Rate, entryBuffer *num.Price) (marketConfig, error) {
		ins, err := instr.NewCurrencyPair(num.MustParseCurrency(base), num.MustParseCurrency(quote))
		if err != nil {
			return marketConfig{}, err
		}
		spec, err := instr.NewSpec(tick, oneUnit, rateOne, num.MustParseCurrency(quote))
		if err != nil {
			return marketConfig{}, err
		}
		key := base + quote
		listing, err := instr.NewListing(instr.ListingParams{
			Instrument: ins, Provider: "SIM", Symbol: key, Spec: spec, Tradable: true,
		})
		if err != nil {
			return marketConfig{}, err
		}
		return marketConfig{key: key, instrument: ins, listing: listing,
			rules: tradingRules{marginRate: margin, minUnits: oneUnit, entryBuffer: entryBuffer}}, nil
	}
	// The owner's choice (#754): small buffers that cover about 99% of hourly
	// opens, so an entry that fills across a weekend gap is usually rejected.
	// EURUSD 2 pips, GBPUSD 3 pips.
	eurBuffer := num.MustParsePrice("0.0002")
	eur, err := pair("EUR", "USD", fiveDecimals, rateTwoPercent, &eurBuffer)
	if err != nil {
		return nil, err
	}
	gbpBuffer := num.MustParsePrice("0.0003")
	gbp, err := pair("GBP", "USD", fiveDecimals, rateFivePercent, &gbpBuffer)
	if err != nil {
		return nil, err
	}
	// AUDUSD (#770): 3 pips, measured on its trading side as #754 did on the
	// mid (about 99% of hourly opens), and GBPUSD's 5% margin.
	audBuffer := num.MustParsePrice("0.0003")
	aud, err := pair("AUD", "USD", fiveDecimals, rateFivePercent, &audBuffer)
	if err != nil {
		return nil, err
	}
	// NZDUSD (#775): 4 pips, which covers 99.12% of 2015-2018 weekday next opens
	// on the trading side (3 pips: 98.85%), as USDCAD's 4 pips does; AUDUSD's 5%
	// margin. The buffer was calibrated on 2015-2018, the years of the WFA-03 test
	// windows, so a strategy test over those dates runs with an execution setting
	// informed by them (on 2010-2014 alone, 3 pips covers 99.66%).
	nzdBuffer := num.MustParsePrice("0.0004")
	nzd, err := pair("NZD", "USD", fiveDecimals, rateFivePercent, &nzdBuffer)
	if err != nil {
		return nil, err
	}
	// USDCAD (#771, ADR-096), valued in a USD account at its own quotes: 4 pips,
	// which covers 99.17% of 2015-2018 weekday next opens on the trading side;
	// EURUSD's 2% margin; and a 15-pip stop spread allowance for shorts, which
	// covers 99.89% of 2015-2018 weekday opening spreads and every one from 2025
	// on, when OANDA's spreads appear capped at 15 pips (owner decisions, #771).
	cadBuffer := num.MustParsePrice("0.0004")
	cad, err := pair("USD", "CAD", fiveDecimals, rateTwoPercent, &cadBuffer)
	if err != nil {
		return nil, err
	}
	cadAllowance := num.MustParsePrice("0.0015")
	cad.rules.stopSpreadAllowance = &cadAllowance
	// USDCHF and USDJPY (#775, ADR-096), measured as USDCAD was on OANDA canonical
	// H1, calibrated on 2015-2018 and checked on 2025. The owner approved these
	// values on #775: https://github.com/rustyeddy/trader/issues/775#issuecomment-7377114638
	//
	// USDCHF: 4 pips, the smallest whole pip covering 99% of 2015-2018 weekday next
	// opens on the trading side (99.01%; 98.40% in 2025); 2% margin; a 15-pip
	// allowance: no USDCHF spread above 15.0 pips was observed in the archive from
	// 2025 on (100% of 2025 opens; 99.69% of 2015-2018 weekday opens).
	chfBuffer := num.MustParsePrice("0.0004")
	chf, err := pair("USD", "CHF", fiveDecimals, rateTwoPercent, &chfBuffer)
	if err != nil {
		return nil, err
	}
	chfAllowance := num.MustParsePrice("0.0015")
	chf.rules.stopSpreadAllowance = &chfAllowance
	// USDJPY: a 0.001 tick and a 0.01 pip. 3 pips (0.03), covering 99.37% of
	// 2015-2018 weekday next opens (98.47% in 2025); 2% margin; a 10-pip (0.10)
	// allowance: no USDJPY spread above 10.0 pips was observed in the archive from
	// 2025 on (100% of 2025 opens; 99.90% of 2015-2018 weekday opens).
	jpyBuffer := num.MustParsePrice("0.03")
	jpy, err := pair("USD", "JPY", threeDecimals, rateTwoPercent, &jpyBuffer)
	if err != nil {
		return nil, err
	}
	jpyAllowance := num.MustParsePrice("0.10")
	jpy.rules.stopSpreadAllowance = &jpyAllowance
	return newCatalog(eur, gbp, aud, nzd, cad, chf, jpy)
}

// sourceStooq is the source whose bars the engine trades on stooqCatalog. Which
// markets a run trades is chosen by the source of its bars
// (marketdata.Series.Source): the US ETFs and NVDA are in the catalog only of a
// Stooq or composite run, so the settings an FX run records do not change (ADR-095). Which
// sources a run may name is the application's to check, not the engine's.
const sourceStooq = "stooq"

// sourceComposite is the source of the series composed from Stooq's history and
// Alpaca's SIP bars (ADR-100), traded on compositeCatalog.
const sourceComposite = "composite"

// catalogFor is the catalog of a run on bars from source: stooqCatalog for
// Stooq, compositeCatalog for the composed series, and defaultCatalog, the FX
// markets, for any other source. The first two hold the same share markets, the
// US ETFs and the stock NVDA (#892), so NVDA is backtested only on those two
// sources. NVDA's 2% entry buffer is unmeasured: it was measured on SPY only
// (etfEntryBufferRate).
func catalogFor(source string) (*catalog, error) {
	switch source {
	case sourceStooq:
		return stooqCatalog()
	case sourceComposite:
		return compositeCatalog()
	}
	return defaultCatalog()
}

// futuresRoots are the roots futuresCatalog takes a fee for.
var futuresRoots = []string{"ES", "MES"}

// futuresCatalog is the markets of the given dated contracts, each under its
// Trader symbol, at a 10% margin rate and at least one contract (ADR-105). fees
// is the fee per contract per side in USD, by root: both ES and MES must be
// stated, even when only one is traded, and an explicit zero is allowed. Every
// run on these markets is research-only. Entry buffers are left unset.
//
// No production code calls it yet, and catalogFor holds no futures: orders for a
// future are refused (account.size).
func futuresCatalog(fees map[string]num.Price, contracts ...marketdata.FuturesContract) (*catalog, error) {
	for _, root := range futuresRoots {
		if _, ok := fees[root]; !ok {
			return nil, fmt.Errorf("%w: no fee per contract per side for %s", errCatalog, root)
		}
	}
	for _, root := range slices.Sorted(maps.Keys(fees)) {
		if !slices.Contains(futuresRoots, root) {
			return nil, fmt.Errorf("%w: a fee for %q, which is not a futures root", errCatalog, root)
		}
	}
	var entries []marketConfig
	for _, contract := range contracts {
		root, symbol := contract.Root, contract.Symbol()
		ins, err := instr.NewFuture(root.Root, time.Date(contract.Year, contract.Month, 1, 0, 0, 0, 0, time.UTC))
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", errCatalog, symbol, err)
		}
		multiplier, err := num.ParseRate(strconv.Itoa(root.Multiplier))
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", errCatalog, symbol, err)
		}
		spec, err := instr.NewSpec(root.Tick, oneUnit, multiplier, root.Currency)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", errCatalog, symbol, err)
		}
		listing, err := instr.NewListing(instr.ListingParams{
			Instrument: ins, Provider: "SIM", Symbol: symbol, Spec: spec, Tradable: true,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", errCatalog, symbol, err)
		}
		fee := fees[root.Root]
		entries = append(entries, marketConfig{key: symbol, instrument: ins, listing: listing,
			rules: tradingRules{marginRate: futuresMarginRate, minUnits: oneUnit, fee: &fee}})
	}
	c, err := newCatalog(entries...)
	if err != nil {
		return nil, err
	}
	c.researchOnly = []string{ReasonNoBidOrAsk, ReasonAssumedMargin, ReasonNoDailySettlement}
	if fees["ES"].IsZero() && fees["MES"].IsZero() {
		c.researchOnly = append(c.researchOnly, ReasonCostsNone)
	}
	return c, nil
}

// futuresMarginRate is the margin rate of an ES or MES contract: an assumption,
// not the exchange's margin (ADR-105, ReasonAssumedMargin).
var futuresMarginRate = num.MustParseRate("0.1")

// etfEntryBufferRate is the entry buffer of a US ETF market as a fraction of its
// sizing price (ADR-099). The 2% was measured on SPY only: it is the smallest
// whole percent that covers 99% of the next-session opens of the Stooq SPY
// series, 2005-02-25 to 2026-09-10, on the side a long buys (99.06%; 1%:
// 95.40%). It is applied to SH, PSQ (#884) and QQQ (#886) without measurement.
// QQQ and PSQ track the more volatile Nasdaq-100, so their coverage may be
// lower. That would mean more entries rejected past the price bound (stopless
// opens included), not worse fills. NVDA's market (#892) uses it too, and there it
// is unmeasured: NVDA is a single, more volatile stock, so more entries may be
// rejected past the bound. In a benchmark comparison a rejected entry changes the
// result, so check rejections. A rate, not a price, because the dividend
// adjustment scales every earlier price: a rate admits the same entries whatever
// the adjustment factor, and a price distance would not.
var etfEntryBufferRate = num.MustParseRate("0.02")

// stooqCatalog is the markets of a run on Stooq's daily trade bars (ADR-095,
// ADR-099), etfCatalog's SPY, QQQ, SH, PSQ and NVDA, and every run on them is
// research-only: Stooq's daily prices are dividend-adjusted trade prices
// (ADR-073, ADR-095; unverified for NVDA), and no commission, spread or slippage
// is charged on them. NVDA's entry buffer is unmeasured (etfEntryBufferRate).
// The other funds Stooq also serves have no market yet.
func stooqCatalog() (*catalog, error) {
	return etfCatalog(ReasonAdjustedPrices, ReasonNoBidOrAsk, ReasonCostsNone)
}

// compositeCatalog is the markets of a run on the composed series (ADR-100):
// stooqCatalog's markets, and every run on them is research-only for the same
// reasons and one more, that their history joins two providers' series at a
// cutover, the earlier rebased (ReasonComposedSources).
func compositeCatalog() (*catalog, error) {
	return etfCatalog(ReasonAdjustedPrices, ReasonNoBidOrAsk, ReasonCostsNone, ReasonComposedSources)
}

// etfCatalog is the US share markets of a run on daily trade bars (ADR-099),
// whose runs are research-only for the reasons given: the ETFs SPY, QQQ (#886)
// and the inverse SH and PSQ (#884), and the common stock NVDA (#892). QQQ and
// NVDA are listed on Nasdaq (XNAS) and the other three on NYSE Arca (ARCX). Each
// settles in USD with a multiplier of 1. A market's tick
// is 0.00000001, the scale of the canonical prices, so adjusted prices are never
// rounded; it trades whole shares, at least one; its margin rate is 1, a cash
// account with no leverage; and its entry buffer is etfEntryBufferRate, which is
// unmeasured for NVDA (measured on SPY only).
func etfCatalog(researchOnly ...string) (*catalog, error) {
	spec, err := instr.NewSpec(num.MustParsePrice("0.00000001"), oneUnit, rateOne, usdCurrency)
	if err != nil {
		return nil, err
	}
	var entries []marketConfig
	for _, share := range []struct {
		symbol, venue string
		newInstrument func(venue, symbol string) (instr.Instrument, error)
	}{
		{"SPY", "ARCX", instr.NewETF}, {"QQQ", "XNAS", instr.NewETF},
		{"SH", "ARCX", instr.NewETF}, {"PSQ", "ARCX", instr.NewETF},
		{"NVDA", "XNAS", instr.NewEquity},
	} {
		symbol, venue := share.symbol, share.venue
		ins, err := share.newInstrument(venue, symbol)
		if err != nil {
			return nil, err
		}
		listing, err := instr.NewListing(instr.ListingParams{
			Instrument: ins, Provider: "SIM", Venue: venue, Symbol: symbol, Spec: spec, Tradable: true,
		})
		if err != nil {
			return nil, err
		}
		buffer := etfEntryBufferRate
		entries = append(entries, marketConfig{key: symbol, instrument: ins, listing: listing,
			rules: tradingRules{marginRate: rateOne, minUnits: oneUnit, entryBufferRate: &buffer}})
	}
	c, err := newCatalog(entries...)
	if err != nil {
		return nil, err
	}
	c.researchOnly = researchOnly
	return c, nil
}
