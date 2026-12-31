# Research risk policies

A simulated backtest is sized under a research policy (ADR-093). It is resolved
once, before the run exists, in this order:

1. the account's defaults (the engine's, then `research.account`);
2. the named policy the run selects, if any;
3. the run's own overrides, if any.

With no `research` settings and no selection or override, a run is sized as it
always was. Nothing here applies to paper or live accounts.

## Configuration

The owner writes it in the config file (`trader.yml`). Unknown keys and invalid
values refuse the file or the run; nothing is clamped or replaced by a default.

```yaml
research:
  # Account defaults. Omitted settings keep the engine's: stop_risk sizing, 1% per
  # trade, 3% aggregate, 50000000 USD per order, 5x per order and 10x gross.
  account: {}

  # Named policies. "version" is required: change it when the settings change.
  policies:
    cash_equity:
      version: "1"
      sizing: equity_fraction
      equity_fraction: "1"
      disable: [per_trade_risk, aggregate_risk]

  # How far a run's overrides may loosen the settings it would otherwise have.
  # Overrides that only tighten them need none of this.
  authorized:
    sizing: []                # rules an override may switch to
    may_disable: []           # per_trade_risk, aggregate_risk
    # max_risk_per_trade, max_equity_fraction, max_aggregate_risk,
    # max_order_notional, max_order_leverage, max_gross_leverage
```

There is no built-in `cash_equity`: the preset exists once the owner adds it.

A key that is left out inherits. One under `research` that is written with no
value, `null` or `""` refuses the file, and a strategy client's `policy` or
override sent that way refuses the run.

A `max_*` ceiling also bounds a value that turns a disabled control back on. An
override that switches to `equity_fraction` needs `max_equity_fraction` to cover
the fraction it brings into effect, even one a lower layer set.

## Sizing rules

| Rule | Target |
|------|--------|
| `stop_risk` | units that lose `risk_per_trade` of equity from the worst permitted entry price to the stop. Needs `per_trade_risk` enabled. |
| `equity_fraction` | notional of `equity_fraction` (at most 1) of equity. |

Both use the sizing price plus the instrument's entry buffer (the decision close
and 2% for SPY; a limit entry has no buffer). So `equity_fraction: "1"` allocates
about 98% of equity to SPY when it fills at the close, and never exactly the
target. Units are rounded down to the instrument's step. Margin (buying power),
notional, the price bound and, when enabled, the loss and leverage limits are
checked again at the fill, and an order over one is rejected, never resized.

## Limits and what can be disabled

Each limit applies to the target whichever rule made it. Changing the rule turns
none off. Only `per_trade_risk` and `aggregate_risk` can be disabled; zero is
invalid, not "off", and a later layer that sets a value turns the control back on.
The leverage and notional limits can be changed but not disabled. A protected
open keeps its stop, and its planned risk is still recorded. A stopless open
(ADR-097) has no stop to size from, so no sizing rule applies to it.

## Selecting

```sh
trader backtest --source stooq --research-only --instrument SPY \
  --from 2020-01-01 --to 2025-01-01 --policy cash_equity
```

Overrides are `--sizing`, `--risk-per-trade`, `--equity-fraction`,
`--max-aggregate-risk`, `--max-order-notional`, `--max-order-leverage`,
`--max-gross-leverage` and `--disable`. A strategy client sends `policy` and
`overrides` in its run request (package `strategy`).

## The record

`run.json` and the summary hold the effective values under `settings`, and
`settings.policy` holds the record's `schema_version`, the sizing rule, the named
policy's name and version (absent when none was selected), the target's price
basis, the disabled controls and which settings the run overrode. A disabled
control's value is absent.

On the journal's `sized` and `rejected` lines, `target_units` is what the rule
asked for before rounding to the unit step, `units` what was admitted, and
`binding_limit` or `reason` why. A calculated zero is written as `"0"`. A target
too large for a quantity has `target_overflow: true` instead. An open refused
for want of any margin or room has its target too; one refused before sizing
(a short sale of a share, say) has none.
