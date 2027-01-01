package marketdata

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/num"
)

// ErrFuturesSymbol reports text that names no futures contract Trader knows.
var ErrFuturesSymbol = errors.New("marketdata: not a futures contract")

// FuturesRoot is what every contract of one futures market shares (ADR-103).
type FuturesRoot struct {
	Root, Exchange string
	Currency       num.Currency
	Tick           num.Price
	Multiplier     int
	// ExpiryMonths are the contract months listed, in order.
	ExpiryMonths []time.Month
	// FirstYear and FirstMonth are the first contract Trader knows.
	FirstYear  int
	FirstMonth time.Month
}

// FuturesRootOf returns the root's terms, and false for a root Trader does not
// know. The result is the caller's own copy.
func FuturesRootOf(root string) (FuturesRoot, bool) {
	r := FuturesRoot{
		Root: root, Exchange: "CME", Currency: num.MustParseCurrency("USD"),
		Tick:         num.MustParsePrice("0.25"),
		ExpiryMonths: []time.Month{time.March, time.June, time.September, time.December},
	}
	switch root {
	case "ES":
		// The first quarterly contract with data in Databento's GLBX.MDP3, which
		// starts on 2010-06-06.
		r.Multiplier, r.FirstYear, r.FirstMonth = 50, 2010, time.June
	case "MES":
		// MES was launched on 2019-05-06.
		r.Multiplier, r.FirstYear, r.FirstMonth = 5, 2019, time.June
	default:
		return FuturesRoot{}, false
	}
	return r, true
}

// FuturesContract is one contract month of a root.
type FuturesContract struct {
	Root  FuturesRoot
	Year  int
	Month time.Month
}

// futuresMonthCodes are the exchange's letters of the contract months.
var futuresMonthCodes = map[byte]time.Month{'H': time.March, 'M': time.June, 'U': time.September, 'Z': time.December}

// ParseFuturesContract reads a Trader contract symbol: the root, the month code
// (H, M, U or Z) and the four-digit year, such as ESH2024.
func ParseFuturesContract(symbol string) (FuturesContract, error) {
	fail := func(why string) (FuturesContract, error) {
		return FuturesContract{}, fmt.Errorf("%w: %q: %s", ErrFuturesSymbol, symbol, why)
	}
	n := len(symbol)
	if n < 6 {
		return fail("want the root, the month code and the four-digit year, such as ESH2024")
	}
	digits := symbol[n-4:]
	if strings.Trim(digits, "0123456789") != "" {
		return fail("want a four-digit year, such as ESH2024")
	}
	year, err := strconv.Atoi(digits)
	if err != nil {
		return fail("want a four-digit year, such as ESH2024")
	}
	root, ok := FuturesRootOf(symbol[:n-5])
	if !ok {
		return fail("unknown root")
	}
	month, ok := futuresMonthCodes[symbol[n-5]]
	if !ok || !slices.Contains(root.ExpiryMonths, month) {
		return fail("not a contract month code of " + root.Root)
	}
	if year < root.FirstYear || year == root.FirstYear && month < root.FirstMonth {
		return fail(fmt.Sprintf("before the first contract of %s, %s %d", root.Root, root.FirstMonth, root.FirstYear))
	}
	return FuturesContract{Root: root, Year: year, Month: month}, nil
}

// Symbol is the contract's Trader symbol, such as ESH2024. It is empty for a
// month that has no code.
func (c FuturesContract) Symbol() string {
	for code, m := range futuresMonthCodes {
		if m == c.Month {
			return fmt.Sprintf("%s%c%04d", c.Root.Root, code, c.Year)
		}
	}
	return ""
}

// LastTradeDate is the third Friday of the contract month, at UTC midnight.
func (c FuturesContract) LastTradeDate() time.Time {
	first := time.Date(c.Year, c.Month, 1, 0, 0, 0, 0, time.UTC)
	toFriday := (int(time.Friday) - int(first.Weekday()) + 7) % 7
	return first.AddDate(0, 0, toFriday+14)
}
