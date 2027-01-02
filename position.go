package trader

import (
	"time"

	"github.com/rustyeddy/trader/num"
)

type position struct {
	instrument string
	direction  direction
	units      num.Quantity
	entryPrice num.Price
	entryTime  time.Time // the bar the open filled on
	markPrice  num.Price // latest price the position was valued at: the fill, then each bar's close
	// markQuote is the bid and ask the position was valued with at markPrice: the
	// fill's, then each bar's close. Only a converted market uses it (ADR-096).
	markQuote bidAsk

	// openOrder is the id of the open that made the position and plannedRisk what
	// that order planned to lose when it was sized (see orderRisk); a later amend
	// or trail of the stop changes neither. They are only recorded.
	openOrder   string
	plannedRisk num.Money
	// stopless is set when a stopless open (ADR-097) made the position: it has
	// no stop and no planned risk, and the aggregate risk limit leaves it out.
	stopless bool
	// entryFee is the fee the open paid, unset in a market with no fee.
	entryFee num.Money
}

// trade is a position that actually closed. An open position is not a trade
// yet, and is not a win or a loss.
type trade struct {
	instrument string
	direction  direction
	units      num.Quantity
	entryPrice num.Price
	entryTime  time.Time
	exitPrice  num.Price
	exitTime   time.Time
	// openOrder is the id of the open that made the trade, to find its decision time
	// and signal (see exposure.go). It only identifies.
	openOrder string
	reason    orderReason // what closed it
	pnl       num.Money   // realized, exact; floored to cents only when printed
	// fees is what the entry and the exit fills paid, unset in a market with no
	// fee. pnl is gross: it does not include them.
	fees num.Money
}
