# Account risk

How Trader sizes and admits an opening order, and what limits an account while
positions are open. It describes the engine in the root package as it is now. The
details, with examples and the journal fields, are in the
[Users Guide](UsersGuide.md); binding decisions are in the ADRs
([adr-decisions.org](arch/adr-decisions.org)) and the owner decisions of the risk
audit ([risk-audit-743.org](reviews/risk-audit-743.org)).

**Planned risk is not a maximum loss.** The 1% risk per trade is a budget
ceiling, a fraction of equity at sizing. It covers the modelled loss from the worst
entry fill the [price bound](#at-the-fill) permits to the specified stop, assuming
the stop fills at its price. Other sizing limits can make the position smaller, and
its planned risk with it. A realized loss can be larger: when a bar opens past a
stop, Trader fills the stop at that open (a gap), and a closed market or slippage
can do worse. The journal records a realized loss beyond planned risk as
`excess_loss`.

## The path of an open

1. **Reference price** (`trader.priceAtDecision`). A market open is sized from the
   close of the bar it was decided on, on the side it trades: the ask for a long,
   the bid for a short, on a bar with both quotes (#745, #761). The strategy's own
   price changes neither the size nor whether the order is legal. A resting entry
   is sized at its trigger.
2. **Sizing** (`account.sizeOpen`). Every limit below gives a number of units; the
   smallest wins, rounded down to the instrument's step. Below the instrument's
   minimum the open is rejected, naming the limit. A limit never resizes an order
   after sizing.
3. **Queued** (`broker.reserved`). Until it fills, the open reserves its margin,
   notional and risk, so later opens are sized against what is left.
4. **Fill** (`broker.fill`, `account.applyFill`). An entry is rechecked at its
   actual fill price and rejected, never resized, when it is past the entry price
   bound (#746), needs more margin than is available, exceeds the maximum order
   notional, would breach the leverage caps or the aggregate risk limit, or would
   risk more at the fill than at its bound (a converted short whose fill saw a wider
   spread, ADR-096). A filled open places its stop and target as resting exits.
5. **Every frame** (`broker.enforceMargin`). The margin level is judged on the
   positions' closing marks; below the closeout level the broker liquidates.

## Limits at sizing

| Limit (`binding_limit`) | Units it allows | Default |
|---|---|---|
| `risk` | equity × risk per trade ÷ (stop distance + entry buffer) | 1% |
| `margin` | (equity − margin used − margin reserved) ÷ margin rate ÷ price | EURUSD, USDCAD, USDCHF and USDJPY 2%, GBPUSD, AUDUSD and NZDUSD 5% |
| `notional` | maximum order notional ÷ price | USD 50m |
| `order_leverage` | equity × cap ÷ (price + entry buffer) | 5x (#747) |
| `gross_leverage` | (equity × cap − held − pending notional) ÷ (price + entry buffer) | 10x (#747) |
| `aggregate_risk` | (equity × limit − held − pending risk) ÷ (stop distance + entry buffer) | 3% (#748) |
| `instrument` | the instrument's maximum units, when it has one | none |

- **Entry buffer** in the formulas is the instrument's buffer for a market or stop
  entry and zero for a limit entry ([At the fill](#at-the-fill)).
- **Held and pending:** positions count at their marks and their live stops; pending
  opens at their reference prices and their price bounds.
- **Missing inputs:** an account with no gross or risk room left, an unset cap, or
  equity that is not positive, refuses the open.
- **Where the defaults live:** `numeric.go` and the instrument catalog (`catalog.go`).
  They are the owner's provisional research settings, not validated optima, and
  every run records them (`settings` in `run.json`; "Run settings" in the Users
  Guide).

## At the fill

- **Entry price bound** (#746). A market or stop entry may fill at most its buffer
  past its sizing price: EURUSD 2 pips, GBPUSD and AUDUSD 3 pips, NZDUSD, USDCAD and USDCHF 4 pips,
  USDJPY 3 pips (0.03). NZDUSD's 4 pips was calibrated on 2015-2018, the years of the WFA-03
  test windows, so a strategy test over those dates uses an execution setting informed by
  them (#775). A limit entry's buffer is
  zero, so its limit price is its bound; the sizing formulas above use that zero
  for it. Past the bound, the fill is rejected as a missed trade. The risk to the
  stop at the bound is `risk_at_bound`.
- **Prices.** On a bar with both quotes every order trades on its side, a buy at the
  ask and a sell at the bid (#750, #761); otherwise on the bar's own series. Fills
  are rounded to whole ticks against the order. See "Fill prices" and "Ticks" in
  the Users Guide.

## Currency (ADR-096)

Every amount above is in the account's currency, USD. USDCAD is quoted in CAD and valued
at its own quotes (#771); USDCHF and USDJPY, quoted in CHF and JPY, are valued the same
way (#775). Prices, buffers and allowances are in each pair's own units: USDJPY's tick is
0.001 and its pip 0.01.

- Its notional is its units in USD at any price, so in `margin`, `notional` and the
  leverage limits "price" and "price + entry buffer" are 1 (2% margin: 10,000 units hold
  200 USD).
- The `risk` and `aggregate_risk` budgets are converted into CAD at the planned-loss
  rate before they are divided by the distance: a long's stop; for a short the lower of
  the price bound and the stop less the stop spread allowance (15 pips for USDCAD and
  USDCHF, 10 pips, 0.10, for USDJPY). Planned risk, risk at
  the bound, risk at fill and held risk are converted back at that rate.
- Realized and unrealized profit and loss are converted when they arise: a gain at the
  ask and a loss at the bid, at the fill (inside a bar, the other side is the fill plus or
  minus the bar's opening spread) or at the mark's close.
- At the entry fill a short's risk is valued with the spread the fill observed; when
  that puts `risk_at_fill` above `risk_at_bound` the fill is rejected, as one past the
  bound is.
- A bar of a converted market without a valid bid and ask stops the run. A short's stop that fills at its
  trigger with an opening spread wider than the allowance can exceed `risk_at_bound`;
  `excess_loss` reports it. See "Currency conversion" in the Users Guide.

## While positions are open

- **Marks and equity** are on the mid (the bar's own series).
- **Resting exits** (stops, trailing stops, take profits) trigger and fill on their
  exit side.
- **Margin.** Below a margin level (equity ÷ margin used) of 100% the run logs a
  warning. Below 50% the broker closes positions, the worst loser first, until the
  level recovers, and refuses opens decided on that frame. A closeout fills at its
  side's close. The level is judged at closes only, not at a bar's extremes (#762,
  a known limitation; see "Margin closeout" in the Users Guide).

## What a run records

- `settings`: every limit above, the policies (`leverage_policy`,
  `aggregate_risk_policy`, `margin_policy`, `entry_policy`, `fill_price_policy`)
  and each instrument's margin rate, units and entry buffer.
- Each open's `sized` line: `binding_limit`, `planned_risk`, `price_bound` and
  `risk_at_bound`. Its `filled` line: `risk_at_fill`, `price_basis` and `spread`. A
  converted market's also `risk_rate`, and a short's `spread_allowance`.
- A close's `filled` line: `excess_loss` when it lost more than planned; a converted
  market's also `pnl_quote`, `pnl`, `conversion_rate`, `conversion_side` and
  `conversion_estimated`.
- `settings` names each instrument's `quote_currency` and `conversion`, the
  `conversion_policy` and each converted market's `stop_spread_allowance`.
- See "Order risk record" in the Users Guide.

## Not modelled

- Commission, financing and slippage (#761, deferred). The spread is paid on quoted
  bars; marks stay on the mid.
- Margin closeout at a bar's extremes (#762).
- Per-currency exposure, correlation, daily or drawdown loss limits, and kill
  switches (#692). The catalog holds AUDUSD, EURUSD, GBPUSD and NZDUSD, quoted in the account
  currency, USD, and USDCAD, USDCHF and USDJPY, converted at their own quotes. A cross that would need a
  separate conversion series (EURGBP) is refused.
- OANDA's currency conversion charge on realized profit and loss.

## Where it lives

| Concern | Code |
|---|---|
| Reference price | `trader.go` (`priceAtDecision`, `closeOf`) |
| Sizing and its rounding check | `account.go` (`sizeOpen`, `overBudget`) |
| Reservations for pending opens | `broker.go` (`reserved`) |
| Fill, fill-time checks | `broker.go` (`fill`), `account.go` (`applyFill`) |
| Price side and ticks | `prices.go` (`seriesFor`, `executable`), `account.go` (`side`) |
| Margin and closeout | `margin.go`, `broker.go` (`enforceMargin`), `account.go` (`usedMargin`) |
| Defaults and settings | `numeric.go`, `catalog.go`, `settings.go` |
| Currency conversion | `conversion.go` (`lossRate`, `toAccount`, `bidAsk.atFill`), `account.go` (`pnlAt`, `unrealizedOf`) |

This document replaces an earlier primer that described the archived
`internal/risk` pipeline (`risk.Sizer`, `risk.Engine`) and the Account Margin
Admission milestone (#409). That text is in the Git history; ADR-066 records the
initial-margin design it led to.
