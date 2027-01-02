# Trader User's Guide

This guide lists what `trader` (the command in `cmd/trader`) does today, checked
against its `--help` output. Trader is under active development
([Project Status](../README.md#project-status)); commands and flags will change as
the milestones land. The guide for the earlier, larger command line is kept for
reference in [`_archive/docs/UsersGuide.md`](../_archive/docs/UsersGuide.md); it
does not describe this program.

## Building

```sh
make build            # writes bin/trader
go run ./cmd/trader   # or run without building
```

## Commands

| Command | What it does |
|---|---|
| `trader` | Backtests the six EMAX scenarios in `testdata/emax` and prints a summary of each. Deterministic: the output is the same every run. |
| `trader data download` | Downloads OANDA bid/ask candles into the raw store. Needs a token and the network. With `--source stooq`, optionally refreshes the daily history of [US funds and NVDA](stooq-daily.md) from Stooq as a new snapshot; no token. With `--source alpaca`, downloads a US fund's or NVDA's daily bars from Alpaca's SIP feed into the raw store; needs Alpaca's keys. With `--source composite`, refreshes a composed US fund or NVDA series in one command (Alpaca download, build, composition); needs Alpaca's keys. |
| `trader data build` | Builds canonical bars from the raw store, US fund or NVDA daily bars from a Stooq file or from the Alpaca SIP raw months, or a composed US fund or NVDA series from the published Stooq and Alpaca series (`--source composite`). Needs no token and makes no network call. |
| `trader data rebuild` | Rebuilds a Stooq, Alpaca or composite series from the archived input it was built from, as a new version, after an upgrade made it stale. Needs no token and makes no network call. |
| `trader data status` | Shows which canonical months a range can load (loaded, bad, missing, stale) without changing anything, from OANDA, Stooq (`--source stooq`), Alpaca (`--source alpaca`) or the composed series (`--source composite`). Needs no token and makes no network call. |
| `trader data summary` | Counts the market data the data root holds, one row per source and interval: current, behind, needs attention, raw only, unknown. Needs no instrument, range, token or network. |
| `trader data manifest` | Lists every dataset the data root holds, with its properties, coverage, freshness (current, behind, unknown) and validation: the corpus manifest, also served at `GET /v1/marketdata/manifest`. Needs no instrument, range, token or network. |
| `trader data enroll` / `withdraw` | Adds a series to the enrolled-series store (`<data root>/enrolled.yml`) so the nightly refresh keeps it current, or withdraws it: it is no longer refreshed and nothing is deleted. |
| `trader data request` | Makes the enrolled set follow a client's whole desired set (ADR-102): answers each dataset, acquires what is missing, withdraws what the set dropped. |
| `trader data refresh` | Brings every enrolled series up to date from its watermark: download, build, validate, publish. Prints the download plan first (`--dry-run` prints only the plan). Run nightly by a systemd timer. |
| `trader backtest` | Backtests canonical bars from the data store: EMAX on each instrument, one shared account; `--source stooq --research-only` or `--source composite --research-only` for SPY. Needs no token and makes no network call. |

Global flags, accepted by every command: `--log-level` (DEBUG, INFO, WARN, ERROR;
default INFO), `--log-format` (text or json) and `--log-output` (stderr, stdout or a
file to append to).

## Market data

Data files live under one root, the **data root**. For one instrument, interval
and month:

```
<data root>/oanda/raw/EURUSD/2024/01/EURUSD-2024-01-h1.csv        raw: OANDA's candles
<data root>/oanda/canonical/EURUSD/2024/01/EURUSD-2024-01-h1.csv  canonical: built from raw
```

Months are UTC months of the bar's opening time. Raw is the archive: it is only
ever added to. Canonical is derived from raw and can always be rebuilt.

### Configuration

Each option comes from, in order: the flag, the environment, then the config file.
Without `--config`, the config file is the first that exists of:

1. `$XDG_CONFIG_HOME/trader/trader.yml`, which is `~/.config/trader/trader.yml`
   when `XDG_CONFIG_HOME` is unset;
2. `/etc/trader/trader.yml`, for the whole machine.

`--config` names one file instead, which must exist. Start from
[`etc/trader.example.yml`](../etc/trader.example.yml). A missing default file is
fine when the flags or the environment supply everything. The data root has one
more step: `--data-root`, then `TRADER_DATA_ROOT`, then `marketdata.root`, then the
default `/srv/data`.

| Option | Flag | Environment | Config key |
|---|---|---|---|
| data root | `--data-root` | `TRADER_DATA_ROOT` | `marketdata.root` (default `/srv/data`) |
| results root | `--results-root` (backtest) | `TRADER_RESULTS_ROOT` | `results.root` (default `/srv/trading/backtest/results`) |
| instruments | `--instrument` (repeat or comma-separated) | | `marketdata.instruments` |
| interval | `--interval` | | `marketdata.interval` |
| OANDA host | `--base-url` (download only) | | `marketdata.base_url` |
| OANDA token | none | `TRADER_OANDA_TOKEN` | none |

The data root defaults to `/srv/data` (the `store` package's default), so a bare
`trader data download` writes into that directory: give `--data-root` or
`marketdata.root` to use another. The **token is read only from `TRADER_OANDA_TOKEN`**; there is deliberately no flag
and no config key for it, and a config file containing a secret-looking key is
rejected. The host defaults to OANDA's practice host, so a run with no `base_url`
can only read demo data; name the live host (`https://api-fxtrade.oanda.com`)
explicitly to download from a live account.

Set the token in your own shell without putting it on a command line, and unset it
afterwards:

```sh
read -rs TRADER_OANDA_TOKEN && export TRADER_OANDA_TOKEN
# ... run trader data download ...
unset TRADER_OANDA_TOKEN
```

### trader data download

```sh
trader data download --data-root /srv/data --instrument EURUSD,GBPUSD \
    --interval h1 --from 2024-01-01 --to 2024-04-01
```

`--from` and `--to` are UTC dates or RFC 3339 instants; the range is half-open
(`--to` is not included). Intervals: `m1`, `h1`, `h4`, `d1`. The scope is the 26
audited currency pairs.

- A complete row already on file is never changed: missing rows are added, and a
  file that would gain and change nothing is left alone. If the provider now reports
  different values for a stored complete row, the stored row is kept and the
  difference is counted and logged. A stored row that is still marked forming (an
  older download stored a few) is not a fact yet: once the provider reports the
  candle closed, the download replaces it with the closed candle, in place, and
  counts and logs it (`replaced N`, with the old and new values). A candle still
  forming at the provider is never stored.
- A candle the provider still reports as forming is never stored.
- Requests are paced, and a transient failure (429, 5xx, network) is retried with
  backoff. A rejected token (401) is retried only within the same attempt budget and
  then reported; a 403 is not retried.
- Output: one line per month, `<path>: fetched N, added N, kept N, not stored
  (incomplete) N`, then a total.

`--source stooq` refreshes the Stooq daily history of the [supported US funds](stooq-daily.md) and [NVDA](stooq-daily.md#nvda-892) instead. This
is an optional historical refresh: Stooq supplies the history, Alpaca is to supply
current equity data (#789), and while Stooq refuses automated downloads (it answered
with a browser check on 2026-12-06) the archived bundle is the historical baseline:

```sh
trader data download --data-root /srv/data --source stooq --instrument SPY
```

One request per symbol, no token, and the whole history each time (Stooq rewrites
past prices on every ex-dividend date). Each download is archived as received, with
its URL and retrieval time, and built as a new snapshot; nothing is published unless
the whole download is good (no bad records, every month on disk comparable, no bar
removed and no new missing session), and the series is published as one new version,
switched in atomically, so a failed refresh leaves the last good series in place and
exits non-zero. It prints the new and previous snapshots, the bars that changed,
were added or were removed, and whether the series is now current. Without
`--instrument` every supported symbol is refreshed, NVDA included. See
[Stooq daily bars](stooq-daily.md#refresh).

`--source alpaca --instrument SPY` downloads SPY's (or another [supported fund's, or NVDA's](alpaca-daily.md)) whole daily history from Alpaca's
consolidated (SIP) feed, adjusted for splits and dividends, into raw monthly files
that name the feed and adjustment, beside the IEX files, which it never touches. The
keys come only from `TRADER_ALPACA_KEY_ID` and `TRADER_ALPACA_SECRET_KEY`. See
[Alpaca SIP daily bars](alpaca-daily.md).

`--source composite --instrument SPY` is the one refresh of a composed series (shown for SPY)
(ADR-100): it downloads Alpaca's history as `--source alpaca` does, builds it,
and composes the series again from the published Stooq and Alpaca versions (see [The
composed SPY series](#the-composed-spy-series)). Stooq is not downloaded. It stops at the
first step that fails, leaving the previous composed series current, and ends with the
series' freshness:

```
composite SPY d1: current, last bar 2026-12-04, latest expected 2026-12-04
```

#### CME futures from Databento

`--source databento` buys one futures contract's data from Databento (`GLBX.MDP3`,
[ADR-103](arch/adr-103-cme-futures-bars.org)): ES and MES, named by root, month code
(`H`, `M`, `U`, `Z`) and four-digit year, such as `ESH2024`. The key comes only from
`TRADER_DATABENTO_API_KEY`; there is no flag and no config key.

```sh
trader data download --data-root /srv/data --source databento --instrument ESH2024 --quote-only
trader data download --data-root /srv/data --source databento --instrument ESH2024 --max-cost 2.50
# market status messages of some days (--to is not included)
trader data download --data-root /srv/data --source databento --instrument ESH2024 \
    --from 2024-01-01 --to 2024-02-01 --max-cost 1
```

Without `--from` and `--to` it downloads the contract's definition and its hourly
bars, from the 18:00 New York opening of the first trade date of the month of the
previous quarterly expiry to the contract's last trade date; a live contract up to
the start of the current UTC day. With both (`YYYY-MM-DD`) it downloads only the
status messages of that range, which must lie inside the contract's own (for
`ESH2024`, 2023-11-30 to 2024-03-16). `--interval` does not apply.

Databento charges for every request, so:

- The price is asked for first and printed. `--quote-only` stops there and writes
  nothing.
- `--max-cost <USD>` is the most to spend. There is no default: without it, or with
  a total above it, nothing is bought.
- What a stored response already covers is not bought again; its raw files are
  rewritten from it, free. A live contract that has grown is downloaded again
  whole. A status range that only partly overlaps a stored one is refused.
- `--force` buys again even if stored.
- A request is never retried. A response received whole is saved first, and a later
  run that it covers uses it, free. One cut off while it arrives is not saved, and
  Databento may bill the part it sent.

The definition must agree with Trader's tick size, multiplier, currency and expiry,
or the download stops before the bars are bought. Databento's warnings (degraded or
missing days) are printed and recorded.

Under the data root:

```
databento/responses/<contract>/<sha256>.csv, .json   each billed response as received, and its record
databento/raw/<contract>/<YYYY>/<MM>/...-h1.csv      the bars by UTC month, rows unchanged
databento/raw/<contract>/<YYYY>/<MM>/...-h1-definition.csv, ...-h1-status-<from>-<to>.csv
databento/snapshots/<contract>/<sha256>.raw          raw bytes that a later download replaced
```

`databento/responses/` and `databento/snapshots/` are paid data: **back them up**,
with the raw files.

Build the hourly bars of one downloaded contract, and read them:

```sh
trader data build --data-root /srv/data --source databento --instrument ESH2024
trader data status --data-root /srv/data --source databento --instrument ESH2024 \
    --from 2023-12-01 --to 2024-03-16
trader data audit --data-root /srv/data --source databento --instrument ESH2024 \
    --from 2023-12-01 --to 2024-03-16
```

- The raw months must be one download. The build takes no `--from` or `--to`: the
  whole series is published at once, as a new version under
  `databento/versions/<contract>/h1/`.
- Bars are `h1` trade prices, **unadjusted**, volume in contracts, and each is
  available when its hour ends. The CME equity-index calendar covers trade dates
  to **2024-12-31**; a build with a later row fails.
- A missing open hour or a bad row does not stop the build, and nothing is filled
  or estimated: the hour is a recorded gap and the row a bad record with its
  reason. A strict read then fails; `--allow-missing` accepts the gap and
  `--allow-bad` the bad record. The build says how many hours have no good bar
  (`trader data audit --allow-missing --allow-bad` lists them). With bad records it publishes and then fails.
- A high or low that contradicts the other prices, and a duplicate or
  out-of-order hour, is also kept by the download, which reports how many such
  rows it kept, and is recorded by the build as a bad record. A response that
  cannot be read or trusted is still refused: another symbol, a time outside the
  range, a malformed price, time or volume, or a cut-off file.
- A later download that lacks a bar already published publishes nothing.
- A read names the contract's own range (ADR-103 section 1). A month without a
  file is reported `missing`, also one after the expiry or before the download
  starts, as for every source.
- `trader data rebuild --source databento --instrument ESH2024 --snapshot sha256:<hex>`
  rebuilds the `h1` series from the archived input.
- **A futures contract cannot be backtested**: this makes the data readable, no
  more.

Daily bars are built from the published hourly ones (ADR-103 section 8), and read
with `--interval d1`:

```sh
trader data build --data-root /srv/data --source databento --instrument ESH2024 --interval d1
trader data audit --data-root /srv/data --source databento --instrument ESH2024 --interval d1 \
    --from 2023-12-01 --to 2024-03-16
```

- There is one bar per CME trade date: the first hour's open, the highest high,
  the lowest low, the last hour's close (the last trade, **not** the settlement
  price) and the summed volume.
- A bar opens when its session opens, usually 18:00 New York the evening before,
  and is available when the session's last expected hour is
  (`cme-session-close-v1`): 17:00, 14:00 on an early close, 10:00 on expiry day.
- A bar is in the month, UTC, of the instant it **opens**. The trade date
  2024-03-01 opens 2024-02-29 23:00 UTC, so its bar is in February's file, and
  `--from 2024-03-01` does not include it.
- A trade date missing any expected hour gets **no** bar. The build lists it and
  publishes the other days. A read reports it as a gap, which `--allow-missing`
  accepts, only when it lies **between** two stored daily bars. One before the
  first bar or after the last is not a gap between bars, so check the build's
  list for those.
- The files are under `databento/versions/<contract>/d1/`. They record the `h1`
  version they were built from. **Once the `h1` series changes, the daily months
  are stale and are not read: build `d1` again.** `trader data rebuild` does not
  apply to `d1`.

### trader data build

```sh
trader data build --data-root /srv/data --instrument EURUSD --interval h1 \
    --from 2024-01-01 --to 2024-04-01
```

Builds canonical-v2 files for `h1` or `d1` (ADR-090). For each month:

- a good bar gets its **mid** price (the exact midpoint of bid and ask) and a
  **modeled availability time**: the next interval boundary, for `d1` 17:00
  America/New_York (so a day is 23 or 25 hours across a daylight-saving change). A
  consumer may use a bar only from that time;
- a row that is not a good bar (still forming, off the interval boundary, crossed
  bid/ask, impossible shape, a duplicate or out of order) is **kept in the file as a
  bad record** with its reason and raw row number. A partition with bad records is
  not complete data;
- a month with no raw file is reported as missing and skipped; a month that cannot
  be built (for example a damaged raw file) is reported as failed and the rest carry
  on, with a non-zero exit at the end;
- a file already built from the same raw bytes is left alone; one from a different
  build, or in an old format, is replaced.

Output: one line per month (`<path>: built|unchanged|replaced, good N, bad N`, or
`no raw partition` / `failed: ...`), then `total: built N, unchanged N, replaced N,
missing raw N, failed N; good bars N, bad records N`.

`--source stooq` builds a US fund's or NVDA's daily trade bars from a Stooq file instead, with its own
options and no date range: see [Stooq daily bars](stooq-daily.md).

`--source alpaca --instrument SPY` builds SPY's (or another supported fund's, or NVDA's) daily trade bars from the raw SIP months
and publishes the whole series at once, or nothing: see
[Alpaca SIP daily bars](alpaca-daily.md).

#### The composed SPY series

```sh
trader data build --data-root /srv/data --source composite --instrument SPY
```

Composes SPY's daily series from the current published Stooq and Alpaca SIP series
(ADR-100) and publishes it under `composite/versions/SPY/d1/`. The other 17 US funds
compose the same way under their own rule ([below](#composed-series-of-the-other-funds)).
SPY's rule:

- **Stooq before the cutover, Alpaca from it.** The cutover, 2022-07-05, is the first
  Alpaca SIP session the overlap verifies, recorded in Trader for SPY d1. Every session
  comes from one provider, once; the cutover session is Alpaca's. A session the owning
  provider lacks stays missing, a gap: Stooq's 2011-02-17, a `known_hole`, is one.
- **Rebased.** Every Stooq open, high, low and close is multiplied by Alpaca's close over
  Stooq's on the cutover session (0.98363647 for the inputs of 2026-12-08), so the return
  into the cutover is Stooq's own and a buy-and-hold curve has no step there. Volume is
  not changed (Alpaca's counts run about 2.4% below Stooq's).
- **Verified, or nothing is published.** Each input must load whole from the version it
  resolves to: every month its manifest lists. There must be 20 overlapping sessions
  before the cutover and 20 after it, and on each the ratio of the closes must stay
  within 1 bp of the factor (the adjustment-basis check). Every overlapping daily return
  from the cutover on must agree within 1 bp, or be on the reviewed list with the
  difference that was reviewed, within 1 bp (today Stooq's five unadjusted dividends of
  2025-2026, which Alpaca supplies). No provider's
  data is corrected: Alpaca's two missing dividends (2016, 2018) and its wrong March 2020
  closes are before the cutover, where Stooq supplies the sessions.
- **One version, or none.** The bars are archived as one snapshot under
  `composite/snapshots/SPY/`, deterministic for the same inputs, and published as a new
  version; a failure leaves the previous one current. After the first build, a build that
  would drop a bar or add a gap publishes nothing.

Output: the composition (each input's snapshot and version, the cutover, the factor), the
bars each input supplies, the overlap and the first verified session, the discrepancies
before the cutover (counted, the largest listed) and after it (the reviewed ones), the
gaps kept, then the snapshot, the comparison with the series on disk and the version.
Every bar is available at 04:15 New York the next day, Alpaca's policy.

#### Composed series of the other funds

SH, PSQ, QQQ, IWM, EFA, TLT, SHY, GLD, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV and XLY
share one rule (ADR-100 section 12), with the same cutover (2022-07-05) and rebasing.
The stock NVDA (#892) composes by the same rule; its tolerances were approved for funds
and are reused for it without measurement ([NVDA](stooq-daily.md#nvda-892)):

- **Level check, 15 bp.** The ratio of the closes stays within 0.0015 of the factor
  over 20 overlapping sessions each side of the cutover, or nothing is published.
- **Later differences are recorded, not refused.** A session from the cutover on, among
  those both providers have, whose two daily returns differ by more than 5 bp is recorded
  in the snapshot (`recorded`); the command output shows the five largest and counts the
  rest. Alpaca supplies it. Many are dividends Stooq stopped applying. The list does not
  say which provider is wrong.
- **First verified session** is the first that passes the level check, which may be long
  before the cutover.
- **Known limits.** Stooq's dividends before 2016 are unverified (the adjustment evidence
  is `unverified`, `observed` for QQQ). A later Alpaca error is not refused and may not
  be listed: only differences above 5 bp on sessions both providers have are, and the
  sessions after the Stooq history ends (for the previously reviewed series, that is all
  but SH and PSQ, 2026-09-10 for the bundle held) are Alpaca's alone, checked by nothing
  in this comparison. For those same series, Stooq's missing sessions (QQQ 1999-11-16;
  2011-02-17 for the rest of them) are gaps reported as `known_hole`. SH and PSQ have no
  reviewed known holes, so a session missing from either is an unexplained gap. Where
  their Stooq history ends, and their history, gaps, overlap and split adjustment, have
  not been measured ([Stooq daily bars](stooq-daily.md#sh-and-psq-884)).
- **Backtest markets.** SPY, QQQ, SH, PSQ and NVDA can be backtested; the other funds can
  be read only. NVDA's data is not yet verified and its 2% entry buffer is unmeasured
  ([NVDA](stooq-daily.md#nvda-892)).

**SH and PSQ (#884).** Build in this order: the Stooq and Alpaca series, then the
composite, then enroll it. For each of `SH` and `PSQ` (find the bundle member with
`unzip -Z1`, see [Stooq daily bars](stooq-daily.md#input)):

```sh
trader data build --data-root /srv/data --source stooq --instrument SH \
  --input stooq/raw/d_us_txt.zip --member '<member of sh.us.txt>' --snapshot-as-of <date obtained>
trader data download --data-root /srv/data --source alpaca --instrument SH
trader data build --data-root /srv/data --source alpaca --instrument SH
trader data build --data-root /srv/data --source composite --instrument SH
trader data enroll --data-root /srv/data --source composite --instrument SH \
  --interval d1 --from <first session of the built series>
```

Build and publish the fund's Stooq and Alpaca series first, then
`trader data build --source composite --instrument QQQ`, or refresh with
`data download --source composite` once Stooq's is published. To have the nightly
refresh keep it current, enroll it: `trader data enroll --source composite
--instrument QQQ --interval d1 --from 1999-03-10`.

**Upgrading.** With this version an unqualified read of these funds reads `composite`.
Compose all 15 with the new binary on the data root **before** it replaces the binary that
serves (`trader serve`, the nightly refresh); until a fund's composite is built, a client
must name `source=alpaca` or `source=stooq`. In order:

1. Compose all 15 with the new binary, below. The older binary still running keeps reading
   these funds from Alpaca; its manifest lists each new composite as failing validation,
   since it does not know the series.
2. Replace the serving and refresh binary.
3. Only then enroll the composites (`data enroll`): the older binary cannot refresh them.

```sh
for f in QQQ IWM EFA TLT SHY GLD XLB XLE XLF XLI XLK XLP XLU XLV XLY; do
  ./trader data build --data-root /srv/data --source composite --instrument "$f" || break
done
```

### trader data rebuild

```sh
trader data rebuild --data-root /srv/data --source stooq --instrument SPY --snapshot sha256:54b64bba890d89495bc2108824ba378a3f7f92349d5021595499bbc47696ee6b
```

Rebuilds one published Stooq or Alpaca series (d1) from the archived input it was built
from, under this binary's builder, calendar and availability policy, and publishes it as a
new version, keeping the previous one (ADR-098). Use it after an upgrade makes a series
stale: a new calendar or availability policy makes the published months unreadable, and a
strict refresh (`data download --source stooq`, `data build --source alpaca`) refuses to
compare with them and stays refused.

`--snapshot` pins the input: an archived snapshot under `<source>/snapshots/<SYM>/` that
every month of the published series records: the version's `manifest.json`, or the
`snapshot_fingerprint` in the `# meta` line of any month's file (a stale month no longer
loads, so `data status` cannot print it; a rebuild that names another archived snapshot says which
one the series records). Its bytes are verified against the fingerprint. Nothing is
published, and the series is left as it was, when the snapshot was never archived, the
series was built from another snapshot or there is none, or the rebuilt series has a bad
record or lacks a bar of a month that can still be read. Months that can no longer be read
are counted (`months not compared (unreadable) N`). Output: one line per month, the
snapshot, the comparison, `version <id>, replacing <id>, which is kept`, then a total.
No network and no token.

### trader data status

```sh
trader data status --instrument EURUSD --interval h1 --from 2024-01-01 --to 2024-04-01
```

A read-only check of the canonical bars a range would load, with the same options as
`build` plus `--allow-bad` and `--allow-missing`.

**The default source.** A read that names no `--source` (`status`, `audit`,
`backtest`, a REST bars request) reads each instrument from its default (#821). A
US equity's default is the first of `composite`, `alpaca` and `stooq` that Trader
has the series for: SPY, the other supported US funds (#875, #878) and NVDA (#892) read the
composed series (Stooq before the cutover, Alpaca after), which finds nothing until its
composite is built. Until then name a source: `--source alpaca` (from 2016) or
`--source stooq` (REST `source=`). There is no fallback between sources. Any other
instrument, an FX pair, reads `oanda`. An equity's `--interval` defaults to `d1`.
Instruments with different defaults (EURUSD and SPY, say) are an error that asks
for `--source`. The corpus manifest marks the dataset each series resolves to as
`default`, and `run.json` records the source a backtest resolved.

For each instrument it reads every UTC month the range touches and reports:

- `loaded`: a valid file from the build in force with no bad records;
- `bad`: the file has bad records, so it is not complete data; their reasons
  (`duplicate`, `incomplete`, `non-session` and the rest) are counted;
- `missing`: there is no canonical file for the month;
- `stale`: the file is not from the build in force (another availability policy,
  builder or validator version) or is not canonical-v2. A stale month is **never
  used**: rebuild it with `trader data build`.

It also checks the inside of the series: between its first and last bar every bar the
FX calendar expects must be there. A weekend is not a gap and is not reported. A gap
inside a year-end holiday (around December 25 and January 1) is reported as a
`closure` and is fine. A run on the reviewed list of bars OANDA does not have (it was
checked, and downloaded again, and the candles are not there) is reported as a
`known_hole` and is fine too. Any other missing bar, even one hour, is an
`unexplained` gap. A Stooq or composite series is judged the same way on the US
equity calendar: the sessions missing from Stooq's archived snapshot (SPY and the other
US funds on 2011-02-17, QQQ on 1999-11-16, and the composites' copies of those) are on the
list, since Stooq is a historical source that is never downloaded again.
`status` and `audit` describe what the files hold, so they count every bar, the weekly
close included, unlike a backtest or a bars request (see [Regular session](#regular-session)).
`status` does not judge the ends of the range. `audit` and the REST bars coverage also
count the bars missing after the last one (see [Auditing a range](#auditing-a-range)).

`audit` also warns when the quoted spread changes lastingly (see
[Spread shifts](#spread-shifts)); that never fails it.

For an OANDA series `audit` also counts *suspect observations*: bars with few quotes
or a frozen price (see [Suspect observations](#suspect-observations)); that never
fails it either.

By default the command fails if any month is stale, missing or bad, or if the series
has an unexplained gap. `--allow-bad` accepts months with bad records (their good
bars load, and the month is still reported as bad); `--allow-missing` accepts a month
with no file and unexplained gaps (an allowed gap is still shown). Output: one line
per month (`<instrument> <year>-<month>: loaded, good N`, `bad, good N, bad N`,
`missing`, `stale: <reason>`), one line per gap (`<instrument>: gap closure|unexplained
<start> <end>, N bars`, UTC, the end exclusive), the instrument's coverage, one line per instrument (`N bars` or
`not loadable`) and `total: loaded N, bad N, missing N, stale N; bars N; gaps: N
unexplained, N known closures, N known holes`. A bad month's line ends with its
bad records by reason, such as `bad, good 20, bad 1 (duplicate 1)`. `--format json`
prints the same report as one JSON object (`source`, `instruments` with their
`months`, `bars`, `first_bar`, `last_bar`, `gaps`, `load_error` and, for a trade
series, `data`, then `summary` and `ok`), also when an instrument is not loadable.

The coverage is where the bars actually observed in the range begin and end, not
the range asked for: `<instrument>: coverage: first bar <open>, last bar <open>`
(UTC opening times), and in JSON `first_bar` and `last_bar` as RFC 3339 times. When
no bar was observed it is `coverage: none` and both are `null` (the keys are always
present). A series that is not loadable (a missing month, an unexplained gap) still
shows the bounds of the bars read from its usable months (loaded, and bad ones when
`--allow-bad`), while its bar count is 0; so a Stooq SPY request for all of September
2026 shows `last bar 2026-09-10T13:30Z`, the snapshot's last session.

`status` does not compare a file with the raw it was built from.

#### Stooq, Alpaca and composite daily bars

```sh
trader data status --source stooq --instrument SPY --from 2005-02-01 --to 2026-09-11
trader data audit  --source stooq --instrument SPY,QQQ --from 2005-02-01 --to 2026-09-11 --format json
trader data status --source alpaca --instrument SPY --from 2016-01-01 --to 2026-12-05
```

`--source` (default `oanda`) chooses whose canonical bars `status` and `audit` read.
`--source stooq` reads the US fund and NVDA daily trade bars built by `trader data build
--source stooq` ([Stooq daily bars](stooq-daily.md)), and `--source alpaca` the
daily trade bars built by `trader data build --source alpaca` ([Alpaca SIP daily
bars](alpaca-daily.md)), and `--source composite` the series composed from the two
([The composed SPY series](#the-composed-spy-series)). For each, `--instrument` is required,
`--interval` defaults to `d1`, and the config file's instrument list and interval
(which describe the OANDA data) are not used.

A Stooq or Alpaca series is judged on the US equity session calendar, not the FX calendar:
weekends and exchange holidays are closures and are not reported, and a missing
session is an `unexplained` gap. A duplicate date, an incomplete row or a row dated on
a closed day is a bad record of its month, counted by reason. Each instrument also
gets a line that says what the data is, from its files:

```
SPY: data: trade prices in USD, adjustment total-return (observed), calendar us-equity-calendar-v3; snapshot sha256:54b6... as of 2026-09-10, version 20261207T170252.303206874Z-54b64bba890d
SPY: data: trade prices in USD, adjustment total-return (documented), calendar us-equity-calendar-v3, feed sip; snapshot sha256:... as of 2026-12-07, version ...
```

that is, trade-price bars, split- and dividend-adjusted (`total-return`, established
by observation for Stooq, ADR-073, documented by Alpaca, ADR-098), the feed for
Alpaca (`sip`), the snapshot the whole series was built from: its fingerprint and the
date it was obtained (ADR-095), and the published version that was read (ADR-098;
absent for a Stooq series not rebuilt since versions). A composite series adds
`composed:` and its composition: each input's source, feed, snapshot and version, the
cutover, the factor and the rebase rule. In JSON it is the
instrument's `data` object (`price_basis`, `currency`, `volume_unit`, `adjustment`,
`adjustment_evidence`, `availability_policy`, `calendar`, `snapshot_fingerprint`,
`snapshot_as_of`, and `feed`, `version` and `composition` when they apply); an OANDA series has none.

The ends of the range are judged as for OANDA: a month the range touches with no file
is `missing`. The coverage line shows where the series actually ends.

### Verifying canonical against raw

```sh
trader data verify --instrument EURUSD --interval h1 --from 2013-01-01 --to 2026-01-01
trader data verify --instrument EURUSD --interval h1 --from 2013-01-01 --to 2026-01-01 --sample 6
```

Read-only. Checks each canonical month against the raw partition it was built from,
row by row: every raw row is a bar or a bad record and every bar and bad record has
its raw row; a bar's bid, ask and volume equal the raw row's exactly (there is no
rounding to tolerate) and its mid is their midpoint; each bad record's reason is true
of its row; the file was built from the raw bytes now on disk by the builder in
force and is valid canonical-v2. Bad records the raw bears out (a forming candle, a
crossed quote and so on) are the expected differences: they are counted by reason,
not failed. A month with no raw, or raw but no canonical file, is reported, not
failed. The command exits non-zero if any month disagrees, printing each finding
(`fingerprint`, `unaccounted`, `unexpected`, `mismatch`, `unjustified`, `stale`,
`unreadable`) with its time and raw row. `--sample N` checks N months per instrument
spread from the first to the last of the range, each in full. A raw file edited or
extended after a build shows as a fingerprint finding plus the rows it changed:
rebuild with `trader data build`.

### Validating the stored data

```sh
trader data verify --sweep           # validate what is new or changed, and record it
trader data verify --sweep --full    # validate every month again
```

REST bars, the Go client, the manifest and the coverage state of `data audit` do not open
raw files. They take the raw evidence from a record of past validations, in
`<data root>/oanda/validation`, and say how old it is (`validated_at`). The sweep keeps
that record. It goes over every OANDA `h1` and `d1` month held, enrolled or not, and
validates a month (the checks above) when it has no record, or when the content or the
modification time of its raw or canonical file differs from the one recorded (so a raw
file that has become newer is checked). Other months are skipped. `data refresh` and
`data build` record the months they write, so new data does not wait for the night.

If one of those cannot record a month (the validation directory is not writable, say), the
bars stay published and read as `unknown` (or keep the earlier record, if the canonical
file did not change and its record could not be withdrawn), the other months and series go on, and the
command fails: `data build` prints the month, `data refresh` marks the series `failed`
with `published, but its validation was not recorded`. Fix the cause and run the sweep;
nothing needs downloading again. A month that is recorded and **fails** validation does
not fail the build or refresh: it reads `invalid`, and the sweep reports it.

A sweep, build or refresh withdraws a month's recorded pass before checking it again, so
the month reads `unknown` while it is checked, and a mismatch that cannot be saved leaves
no pass behind. If the record cannot be written at all, the month is not checked, the run
fails, and the old pass stays readable: fix the storage and sweep again.

- **First run, after upgrading:** run `trader data verify --sweep` once. Until then every
  OANDA month reads `unknown` (unless it is `invalid` or `incomplete` for another
  reason). It checks all the data held, so it takes a while.
- `--instrument`, `--interval`, `--from` and `--to` are optional and only narrow the
  sweep. The config file's instruments and interval do not.
- It prints each month it checked and each failed one, then totals. A month it could not
  start to check is printed as `NOT CHECKED` with the reason and counted apart: nothing
  was found wrong with it, and its earlier record may still be read. It exits non-zero if
  any month is failed, newly or on record, or could not be checked or recorded; one such
  month does not stop the rest. To fix a failed
  month, rebuild it (`trader data build`), then sweep.
- A raw file changed with nothing rebuilt is not noticed by reads until the next sweep.
- File times only suggest what to check again; fingerprints decide. `--full` checks every
  month whatever its record says.
- Without `--sweep`, `data verify` checks the range you give and records nothing.

The nightly unit ([below](#keeping-series-current)) runs the sweep after the refresh,
also when a series failed to refresh.

### Migrating the raw archive

```sh
trader data migrate                       # dry run: plan and checks, nothing moves
trader data migrate --apply --checksum    # move, then prove every file unchanged
trader data migrate --apply --reverse     # move everything back
```

The raw archive used to live in `<data root>/raw/<source>/...`; trader now reads and
writes `<data root>/<source>/raw/...`. `migrate` renames each source's directory whole
(no copying: instant, and every file keeps its inode and bytes). It is a **dry run**
unless you pass `--apply`. It refuses, and moves nothing at all, if a destination
already exists, a source holds a symbolic link, or it finds a temporary file (a
download or build is running or was interrupted: stop it first). After each move it
checks the files are the files that were there; `--checksum` also compares the SHA-256
of every file before and after (it reads all the data twice). If verification fails,
nothing is moved back for you: use `--reverse`.

Only raw moves. The old `canonical/<source>` files are canonical-v1; they are listed,
never touched, and rebuilt with `trader data build`. Delete them yourself once
`trader data audit` passes on the rebuilt data. The old layout is not read after the
move: there is no fallback.

### Keeping series current

Investor declares which datasets research wants; Trader keeps them current
(ADR-101). The series to maintain are Trader's state, in `<data root>/enrolled.yml`,
changed only by these commands or the REST API:

```sh
trader data enroll --source oanda --instrument EURUSD --interval h1 --from 2020-01-01
trader data withdraw --source oanda --instrument EURUSD --interval h1   # stops refreshing; deletes nothing
trader data refresh --dry-run    # the download plan only
trader data refresh              # plan, then download, build and publish each series
```

A series can be enrolled when a source supplies it: OANDA at `h1` or `d1`, or a
Stooq, Alpaca or composite series whose market rules Trader has. Enrolling an
active series again only changes `--from`; enrolling a withdrawn one reactivates
it.

`trader data refresh` plans each active (and pending) series from its watermark, the latest
canonical bar (or `--from` when the series has none), and prints the plan: state,
last and expected bar, action and window. A current series is left alone; Stooq
is historical and is skipped; Alpaca and composite series are published whole, as
`data download` does for them. Each series' attempt (start and end, `ok`, `failed`
or `skipped`, the error, the last bar and state afterwards, the cutoff it aimed for,
and the run that made it) is recorded in the store. The run is systemd's
`INVOCATION_ID` when the nightly unit runs the refresh, otherwise a generated id;
`trader data refresh` prints it first. OANDA months are converted first and published only if every one is clean
and no bar is missing from the watermark on that the calendar and the known
provider holes do not explain (the watermark would otherwise move past a hole that
is never fetched again); a write that fails restores the months already written,
best effort, so a failure leaves the published series as it was. Only a failed
restore or a crash mid-publication can leave some months new, each whole and clean. A series that fails keeps its
last usable snapshot, the others go on, and the command exits non-zero; so does a
series that still ends before the latest bar the plan expected (`incomplete`: the
provider had not served it). Only one refresh runs at a time across processes: it
holds an OS lock on `<data root>/refresh.lock`, which the kernel releases if the
process ends. Changes to `enrolled.yml` hold their own OS lock, so a refresh's record
and an enroll never lose each other's update. The credentials come only from the environment, as for `data
download`: a series whose credential is missing fails, and the others go on.

#### Requests from a client

A client such as Investor sends its whole desired set instead of enrolling series
one by one (ADR-102):

```sh
trader data request --file datasets.json --dry-run   # the answers, and what would change
trader data request --file datasets.json             # apply, then acquire what is missing
```

The file is the REST body: `{"client": "strategies", "datasets": [{"source": "oanda",
"instrument": "EURUSD", "interval": "h1", "from": "2005-01-03"}]}`. Each dataset is
answered:
- `available` (held and current: active now);
- `will_acquire` (downloaded, built and validated now; `pending` until that passes);
- `unsupported`;
- `unavailable` (with the reason, such as credentials not configured; nothing changes).

Admission checks a held series against its raw then and there and records nothing, so
`--dry-run` writes nothing and answers as the request would.

The client's earlier series that the set dropped are withdrawn. Series enrolled by
hand or for another client are never changed. A failed acquisition stays `pending`,
and the nightly refresh retries it. History wanted before a held series' first bar is
recorded as `unfetched_history` in the store, for a backfill to schedule. When the
refresh lock is held, the request changes nothing and exits naming the holder.

To run it nightly, install the systemd user units in `etc/systemd/`:

```sh
mkdir -p ~/.config/systemd/user ~/.config/trader
cp etc/systemd/trader-refresh.{service,timer} ~/.config/systemd/user/
# ~/.config/trader/root.env: TRADER_DATA_ROOT=/srv/data (no secrets; checks share it)
# ~/.config/oanda/pat.txt (chmod 600): the OANDA token alone; the unit reads it at
#   start and sets TRADER_OANDA_TOKEN for that run (OANDA_TOKEN_FILE in the unit)
# ~/.config/trader/refresh.env (optional, chmod 600): TRADER_ALPACA_KEY_ID=...,
#   TRADER_ALPACA_SECRET_KEY=...
systemctl --user daemon-reload && systemctl --user enable --now trader-refresh.timer
loginctl enable-linger "$USER"   # run while logged out
journalctl --user -u trader-refresh   # each night's plan and results
```

After the refresh the unit runs `trader data verify --sweep`
([Validating the stored data](#validating-the-stored-data)), whether or not a series
failed; the unit is failed if either command was. Run the sweep once by hand after
installing or upgrading, and after an upgrade copy the unit again and run
`systemctl --user daemon-reload`.

The timer fires at 02:00 America/Los_Angeles, after the US equity session is
final on Alpaca's free feed (04:15 New York) and the FX daily bar has closed.

To back up the data root, and to restore it, see [market-data-backup.org](market-data-backup.org).

### Serving the bars over HTTP

```sh
trader serve                      # REST API on 127.0.0.1:8123
curl -s 'http://127.0.0.1:8123/v1/marketdata/bars?instrument=EURUSD&interval=h1&from=2024-05-20&to=2024-05-21'
```

`trader serve` exposes the canonical bars to other programs over `GET
/v1/marketdata/bars`, paged, with the coverage of what is missing in every response,
and the corpus manifest at `GET /v1/marketdata/manifest` (see
[Listing the corpus manifest](#listing-the-corpus-manifest)). With `--manage-data` it
also serves the enrolled-series and refresh endpoints (ADR-101), which change the
data root; a refresh over REST then needs the provider credentials in the server's
environment, as `data refresh` does. Without it the API only reads. The nightly
refresh runs from the systemd timer, not from the server. It listens on
loopback only unless `TRADER_API_TOKEN` is set. The full contract, errors,
authentication and an integration example are in [the REST API guide](rest-api.md).

To keep the read-only API running, install it as a user service:

```sh
cp etc/systemd/trader-serve.service ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now trader-serve.service
loginctl enable-linger "$USER"        # so it runs while you are logged out
journalctl --user -u trader-serve     # its log
```

The service does not accept strategies. For a strategy backtest, run a second server
beside it on another port: `trader serve --listen 127.0.0.1:8124`. After installing a new
`trader`, restart the service: `systemctl --user restart trader-serve`.

### Summarizing the data root

```sh
trader data summary
trader data summary --format json
```

A one-screen inventory of everything under the data root, read-only, with no
instrument, interval or range to give and no token or network. It takes `--config`,
`--data-root` and `--format`, and finds the data root as the other commands do. It
prints one row per source and interval, sorted by source and then by interval
(shortest first):

```
Source     Interval  Instruments  Current  Behind  Needs attention  Raw only  Unknown
alpaca     d1        15           1        0       0                14        0
dukascopy  -         10           0        0       0                10        0
oanda      m1        24           0        0       0                24        0
oanda      h1        26           0        26      0                0         0
oanda      h4        24           0        0       0                24        0
oanda      d1        26           0        26      0                0         0
stooq      d1        2            0        2       0                0         0
```

A source is a directory of the data root with a `raw`, `unzipped` or `canonical`
stage. A series is one instrument at one interval with a partition file in any
stage. An instrument directory of raw files that are not bar partitions, such as
Dukascopy's hourly tick files, is one series with no interval, shown as `-`. Raw
files outside an instrument directory, such as Stooq's bundles, name no instrument
and are not counted. Each series counts once, in exactly one column:

- **Current**: every canonical month is clean (no bad records) and from the build in
  force, no month is missing between the first and the last, and the last bar is the
  latest one the market calendar expects to be available now.
- **Behind**: the same, but the last bar is older than that, by any amount.
- **Needs attention**: a canonical month is stale (another build, or not readable as
  canonical, including a header whose declared counts or first and last bar are
  impossible) or has bad records, a month is missing between the first and the last,
  bars are missing between one month's last bar and the next month's first that
  neither the calendar nor the known provider holes explain, or the months are not
  one series (two Stooq snapshots).
- **Raw only**: raw (or unzipped) files and no canonical month.
- **Unknown**: the canonical months are sound, but the latest expected bar cannot be
  told: an interval canonical does not support, or a date past the end of the US
  equity calendar (`us-equity-calendar-v3`, which covers 1999-01-01 to 2028-12-31).

The latest expected bar follows the calendar of the files' schema: the FX calendar
for OANDA quote data (the weekly close, the year-end holidays and the reviewed known
provider holes) and the US equity calendar for Stooq and Alpaca trade data. A bar is
expected once its availability policy makes it available (`scheduled-close-v1`,
`us-equity-close-v2`, or `us-equity-overnight-v1` for Alpaca: 04:15 New York the next day), so a bar still forming and a market closure never count as
missing. No extra provider delay is modeled: a series one bar old is Behind until it
is downloaded and built.

The summary reads only the header of each canonical month (its build, bad-record
count and first and last bar), not the bars, so it takes seconds and is not an
audit: gaps inside a month and the raw cross-check are `trader data audit`'s, and
`trader data status` shows each month. The seams between months are checked, since
the headers show them. Run `--log-level DEBUG` to see each series with its last and
expected bar, and the reason when it needs attention or is unknown. `--format json` prints the same rows as one object, `{"root",
"as_of", "rows": [{"source", "interval", "instruments", "current", "behind",
"needs_attention", "raw_only", "unknown"}]}`, with `""` for no interval. An empty
data root prints `no market data under <root>` (JSON: `"rows": []`). The command
always exits zero once it has read the data root: it reports, it does not gate.

### Listing the corpus manifest

```sh
trader data manifest
trader data manifest --format json
```

The corpus manifest is one report of every dataset under the data root, enrolled or
not: what it is, what it covers, how fresh it is and whether it is sound. It reads
only, needs no instrument, interval, range, token or network, takes `--config`,
`--data-root` and `--format`, and finds the data root as the other commands do. The
text form is one row per dataset, in the summary's order (source, interval shortest
first, instrument):

```
manifest v1 as of 2026-12-08T23:22:20Z, data root /srv/data
Source     Feed  Instrument  Interval  State     Freshness  First bar          Last bar           Latest expected    Bars    Unexplained gaps  Bad records  Audit
alpaca     -     AAPL        d1        raw_only  unknown    -                  -                  -                  -       -                 -            -
alpaca     sip   SPY         d1        behind    behind     2016-01-04T14:30Z  2026-12-04T14:30Z  2026-12-07T14:30Z  2747    0                 0            OK
composite  -     SPY         d1        behind    behind     2005-02-25T14:30Z  2026-12-04T14:30Z  2026-12-07T14:30Z  5478    1                 0            FAILED
oanda      -     EURUSD      h1        behind    behind     2005-01-02T18:00Z  2026-11-18T02:00Z  2026-12-08T22:00Z  138786  0                 0            OK
```

For each dataset it gives:

- **State**, as `trader data summary` counts it (see above).
- **Data**: the properties the files record (price basis, adjustment and its
  evidence, currency, volume unit, calendar, availability policy), the published
  snapshot fingerprint and version, and the composition of the composed series. OANDA
  quote data records none of these. JSON only.
- **Coverage**: first and last bar, bar count and the gaps inside the series
  (closures, known provider holes, unexplained), as `trader data status` and `audit`
  report them over the dataset's canonical months, from the first to the last.
- **Freshness**: the last bar against the latest bar the market's calendar and the
  availability policy expect to be available now, as the summary judges it: `current`,
  `behind` or `unknown`. A weekend, an exchange holiday or a bar still forming is never
  behind. Unlike the summary's state, it is judged for a series that needs attention
  too, so freshness and soundness are separate.
- **Validation**: what `trader data audit` finds, judged strictly (`Audit` is `OK` or
  `FAILED`): months bad, missing or stale, the bad records by reason, unexplained gaps
  and, for OANDA, the recorded validation of every month against its raw partition
  ([Validating the stored data](#validating-the-stored-data)). The JSON
  lists only the months and partitions with a problem. It judges the data held, so a
  missing tail does not fail it: how far a series reaches is its freshness.

A dataset with only raw files has a state and nothing else. The manifest audits
every dataset, so it takes some seconds per series: about 25 seconds for `/srv/data`
(`trader serve` gives the endpoint its own `--manifest-timeout`, 5 minutes by default).
Each row describes one publication: a series a refresh republishes while the
manifest reads it is read again.
`--format json` prints the manifest as one object, the same one `trader serve` returns
at `GET /v1/marketdata/manifest`; its fields are in [the REST API guide](rest-api.md#corpus-manifest).
Each row also says whether its dataset is the default an unqualified read resolves to
(today always OANDA), and its enrollment: `active`, `inactive` or `not_enrolled`, with
the last refresh attempt (result, when it ended, the last bar and the cutoff it aimed
for); the table shows the enrollment state and the last result and time. An enrolled
series that holds no data yet is listed too. The command exits zero once it has read the data root:
it reports, it does not gate.

### Auditing a range

```sh
trader data audit --instrument EURUSD,GBPUSD --interval h1 --from 2013-01-01 --to 2026-01-01
trader data audit --instrument EURUSD --interval h1 --from 2013-01-01 --to 2026-01-01 --allow-missing --format json
```

One report for the whole range, read-only, no token or network. For each instrument
it shows every month (`loaded`, `bad`, `missing`, `stale`), the gaps inside the
series (`unexplained`, or a year-end `closure`; weekends are not reported) and the
cross-check of each canonical month against its raw (what `trader data verify`
does), with the instrument's coverage as `status` shows it (`  coverage: first bar
<open>, last bar <open>` or `  coverage: none`; JSON `first_bar`, `last_bar`).
`--source stooq` and `--source alpaca` audit such a series as `status` reads it (see
[Stooq and Alpaca daily bars](#stooq-and-alpaca-daily-bars)), with its `data` line:
the series is built from one snapshot, not raw partition by partition, so there is no
raw cross-check, and the report says so (`note: no raw cross-check: ...`; JSON
`raw_skipped`). The audit also counts the bars the calendar expects after the last
observed one that open before `--to` and are available now (`  missing tail: N expected
bars, last bar <open>`, or `no bar observed`; JSON `missing_tail` with `bars` and
`last_bar`). Weekends, closures and known holes are not counted, nothing is shown when
none is missing, and no tail is judged when a stale month, or a bad one not allowed,
leaves the end of the data unknown. The command exits non-zero when the data is not
sound: a stale month, a bad or missing month, an unexplained gap or a missing tail
(unless `--allow-bad` / `--allow-missing` accept them), a Stooq or Alpaca series with no bar in a range that
expects a trading session already available under its availability policy (`  not loadable: no bars, but the range expects
the session opening <open>`; unless `--allow-missing`; a range of only weekends and
exchange holidays expects none, and its coverage stays `none`), or a file that
disagrees with its raw. `--sample N`
limits the raw cross-check to N months per instrument; months and gaps always cover
the whole range, and the output says so next to the verdict (`note: sampled: the raw
cross-check covered N of M months`; JSON `sample`, `raw_checked`), because an OK then
certifies the raw cross-check only for those months. A month that has a canonical
file but no raw partition is `UNVERIFIABLE` and fails the audit: the audit does not
certify what it cannot check (`trader data verify` only reports it). `--format json` prints the entire report as one JSON object (also
when the audit fails, so a tool can read why); the text output ends with
`audit: OK` or `audit: FAILED`.

Real EURUSD h1 2013-2025 audits as: 156 months loaded, 23 known closures, 10
unexplained gaps (one or two hours each), all 156 months verified against raw; it
passes with `--allow-missing`.

For each instrument the report gives a **coverage state**: `complete`, `qualified` (only
known provider holes are missing), `incomplete`, `invalid` or `unknown`, with the counts
behind it, such as `coverage state: incomplete, 3 unexplained bars`. The manifest shows the
same state for each dataset, and the REST bars endpoint and Go client give the same state
as `audit` for the same range. Its raw evidence is the
[recorded validation](#validating-the-stored-data), in `audit` too (`validated_at` shows
how old it is); `audit`'s `raw` list and verdict still check raw as it runs. `--allow-bad` and
`--allow-missing` change whether the audit passes, not the state, and `--sample` does not
limit it. Definitions, precedence and how it differs from `complete` are in
[the REST API guide](rest-api.md#coverage-state).

### Checking a live account

`make smoke` runs the opt-in live check: it downloads a small bounded range into a
temporary directory using your token from the environment, verifies what landed on
disk and prints only PASS or FAIL (details in `bin/smoke.log`). It is not part of
`make check`.

### Regular session

The canonical FX files can hold bars from the weekly close. A backtest, its warm-up, a
strategy run and a bars request leave them out by default: a bar that opens from Friday
17:00 (inclusive) to Sunday 17:00 (exclusive) New York time, so the rule follows daylight
saving time and the Sunday 17:00 reopening bar stays. An excluded bar cannot warm up a
strategy, signal or fill. Holiday hours are not excluded. Trade-price sources (`stooq`,
`alpaca`, `composite`) hold exchange sessions only and are unaffected.

To diagnose what was recorded, ask for it: `trader backtest --as-recorded`, or
`session=as_recorded` on a [bars request](rest-api.md#regular-session) (Go:
`barclient.Request.AsRecorded`). `data status` and `data audit` always read as recorded.
Neither selection changes a file, and nothing is shifted or filled. `run.json` records
the choice and what it left out:

```json
"session": {"selection": "regular",
            "instruments": [{"instrument": "EURUSD", "excluded_bars": 48, "warmup_excluded_bars": 0,
              "inputs": [{"year": 2024, "month": 1, "raw_fingerprint": "sha256:...",
                          "builder_version": "...", "validator_version": "...",
                          "availability_policy": "..."}],
              "warmup_inputs": [...]}]}
```

`inputs` and `warmup_inputs` identify the canonical months of FX data that were read, as
the [REST API](rest-api.md#coverage-missing-data-is-never-hidden) describes them.
`selection` is `regular` or `as_recorded`; `excluded_bars` counts the range and
`warmup_excluded_bars` the month before it. A count is absent, not zero, when it was not
measured: the range did not load, or the warm-up was never read (the run stopped first) or
could not be (missing, stale or bad months). `instruments` is absent when no load was
attempted. A strategy client's run always takes the regular session.

## trader backtest

```sh
trader backtest --instrument EURUSD,GBPUSD --interval h1 --from 2024-01-01 --to 2024-04-01
```

Backtests the canonical bars of one or more instruments over a UTC range on one
shared account. A run has one source (`--source`, `oanda`, `stooq` or `composite`;
another is refused before a run exists) and one interval. A strategy client names it
as the run request's `source` (package `strategy`), and accepts a research-only run with
`"research_only": true`, as `--research-only` does.
Bars are loaded as `trader data status` describes, with the same options and the same
`--allow-bad` and `--allow-missing`; by default a stale, missing or bad month, or an
unexplained gap inside the series, fails the run, and nothing is replayed unless every instrument loaded.
(Bars missing across the start of the range, after the last bar of the month before, only warn; see the
run record below.) Every bar available
at the same instant reaches the strategy together; an instrument with no bar at that
instant is absent, never carried forward. When a series has known holes or allowed
unexplained gaps between its bars, EMAX is told of each one with the first bar after it,
never earlier, and its EMAs report that they span it for their documented horizon. EMAX
is told only of gaps between bars it is given, not of a hole before a series' first bar or
after its last. Being told changes no EMA value, but a gap can change what is traded: an
entry order decided before the gap's end is cancelled, and EMAX sends no opposite open when
a gap falls between a crossover and that open (rule `entries-not-across-gaps-v1`, described
with the run record below). A strategy client is told of the same gaps at the
same bars if its run request asks with `"gaps": true` (`strategy.WithGaps` in the Go SDK;
the protocol is in the documentation of package `strategy`), and of its cancelled entries,
as of any cancelled order, whether it asks or not. `run.json` records that it asked, as
`strategy.gaps`. A group's bars, events and gaps are one message, at most 16 MiB: if the
gaps take one over, the run fails with `sending bars: message of N bytes exceeds 16777216`
rather than drop any. This takes a message already nearly that large (long order refs
echoed in events, say) or a gap list of an extraordinary span. The scanner and the ATR study are not
told of gaps and place no orders.

*Reading what a run did not observe.* A run whose series list any gap, one in the
warm-up included, adds a `missing` object to the summary (and to run.json's `result`) and
lines to the printed summary; a run with no gap anywhere has neither, and its summary is
as it always was. For a series with a known hole inside the range:

```
  missing: gaps: 1; missing bars: 2
  trades with known exposure: 1 of 1 (holding 1)
  entries cancelled across gaps (rule entries-not-across-gaps-v1): 0
  open positions with known exposure: 1
  realized (observed, each amount floored to cents on its own): with known exposure -$48.78; no known exposure $0.00
  max drawdown uses recorded account values; positions may be valued at their last observed close, and losses during missing bars are unknown
```

`gaps` and `missing bars` count every gap of the run, as many as its gap warnings, and
are followed by `closed in the warm-up` and `after the last bar` when there are such
gaps (subsets of the total). The trades with known exposure have a flag: `entry` (the
order was decided before the gap's end, so it waited through it, and the gap closed on or
before the bar it filled on; it appears in records written before the entry rule, and in a
new run it is a check that no entry crossed a gap, which the rule makes impossible, so a
new run has none), `holding` (open across a gap), `exit` (closed on the first
bar after a gap, at that bar's prices: a stop or target inside that bar can be later than
its open, and nothing shows that it was reached inside the gap) and `signal` (EMAX's EMAs
spanned a gap when it chose the side or when it sent the order, a gap in the warm-up
included). The `trades` and `open` lists in the JSON have one row for each, with the
missing bars they span; a trade's row has its observed P&L, an open position's does not,
and `tail_gap` marks a position open when a gap follows the last bar. The line of
cancelled entries is always there, zero included; other lines show only what is not zero. `realized` splits the observed realized P&L, which is not changed (each
amount is floored to cents on its own, so two printed parts can differ by a cent from the
printed total). Read the flags as where data was missing, not as which results are wrong
or right: a trade with known exposure may differ on complete data, and one without has no
known gap of its instrument where the flags look, which is not a proof that it is right.
A strategy client's signal is not known to the engine: its line says `signal unknown`
(`signal_known: false` in the JSON), rather than a count of zero. `max_drawdown` is never
edited; the drawdown line is printed only when a position was open across a gap or into
one after its last bar (`drawdown_unobserved`).

The scanner and the ATR study are not told of gaps and report nothing about them. The
indicators a strategy client runs itself know of a gap only if the client asks for gaps
and notes them. The result a strategy client receives lists at most the first 1000 rows of
`trades` and of `open`; `trades_affected` and `open_affected` are the full counts, and
run.json has every row, and the printed totals use them all.

The strategy and account are fixed, the ones the EMAX scenarios use: EMAX (windows 2
and 4, a 1% stop) on each instrument and a 10,000 USD account. The engine trades the
instruments it has a market for (AUDUSD, EURUSD, GBPUSD, NZDUSD, USDCAD, USDCHF and
USDJPY today); another instrument is refused with an error naming it.

AUDUSD (#770) is a research market, quoted in USD like the other two, so its profit and
loss need no conversion. Select it by name; nothing selects it for you:

```sh
trader backtest --data-root /srv/data --instrument AUDUSD --interval h1 \
    --from 2015-01-01 --to 2016-01-01
```

Its canonical H1 data, 2005-01 to 2026-11, audits clean (`trader data audit`: 263 months
loaded and verified against raw, no unexplained gaps) and every bar has a bid and an ask.

NZDUSD (#775) is a research market quoted in USD too, so its profit and loss need no
conversion either. Select it by name:

```sh
trader backtest --data-root /srv/data --instrument NZDUSD --interval h1 \
    --from 2015-01-01 --to 2016-01-01
```

Its canonical H1 data, 2005-01 to 2026-11, audits clean (`trader data audit`: 263 months
loaded and verified against raw, no unexplained gaps) and every bar has a bid and an ask.

USDCAD (#771) is quoted in CAD, so its profit and loss are converted into the account's
USD at its own quotes; see [Currency conversion](#currency-conversion). Select it by
name too:

```sh
trader backtest --data-root /srv/data --instrument USDCAD --interval h1 \
    --from 2018-01-01 --to 2018-04-01
```

Its canonical H1 data for 2015-2018 and 2025 audits clean, and every bar has a bid and an
ask, which a USDCAD run requires.

USDCHF and USDJPY (#775) are converted the same way, from their own quotes:

```sh
trader backtest --data-root /srv/data --instrument USDCHF --interval h1 \
    --from 2018-01-01 --to 2018-04-01
trader backtest --data-root /srv/data --instrument USDJPY --interval h1 \
    --from 2018-01-01 --to 2018-04-01
```

USDJPY quotes to three decimals: its tick is 0.001 and its pip 0.01, so its prices,
stops, entry buffer (0.03, 3 pips) and stop spread allowance (0.10, 10 pips) are in yen
at that scale. A strategy's stop for USDJPY must be a whole number of 0.001 ticks; a
five-decimal stop is refused (see [Ticks](#ticks)). Their canonical H1 data for
2010-2018 and 2025 audits clean, and every bar has a bid and an ask.

### SPY from Stooq (research-only)

```sh
trader backtest --data-root /srv/data --source stooq --instrument SPY \
    --from 2011-03-01 --to 2026-09-01 --research-only
```

`--source stooq` backtests Stooq's SPY daily trade bars (ADR-095, ADR-099).
`--instrument` is required, `--interval` defaults to `d1` and the config file's
instruments and interval are not used. The run is **research-only**, and is refused
unless `--research-only` (or a strategy client's `"research_only": true`) accepts it:

- the prices are dividend-adjusted trade prices: share counts, notionals and price
  levels are not historical, and an adjusted price is not one that traded;
- there is no bid or ask: every order trades on the trade series (`price_basis:
  "trade"`), with no spread;
- no commission, spread, slippage or financing is charged. Results are optimistic.

`run.json` says so in `evidence` (`{"class": "research-only", "reasons":
["adjusted-prices", "no-bid-or-ask", "costs-none"]}`), from the start, and records the
bars' `data` (adjustment, calendar, snapshot fingerprint and date, coverage, and the
warm-up's bar count and coverage); the text
summary ends with an `evidence:` line. Execution: the strategy decides at a session's
close, and a market order fills at the next session's open; a stop that the open gaps
through fills at the open. SPY trades whole shares on a cash account (margin rate 1);
its entry buffer is 2% of the sizing price (`entry_buffer_rate`); an opening short is
rejected and journaled ("short sale of a share"), so EMAX trades it long only. SPY's
missing 2011-02-17 session is a known provider hole: a run across it completes and
records it in `run.json`'s `warnings`.

SH and PSQ (#884) have markets too, with SPY's rules: run them with `--instrument SH`
or `--instrument PSQ`, on their own bars. Their 2% entry buffer was measured on SPY
only and is applied to them **without measurement**. A lower coverage for them, PSQ
especially, would mean more entries rejected past the price bound, not worse fills.
They have no reviewed known holes, so a run across a missing session fails. Every Stooq or
composite run records all five markets in `settings.instruments` (`NVDA`, `PSQ`, `QQQ`, `SH`
and `SPY`), even a run that trades `SPY` alone. No other fund has a market.

QQQ (#886) has a market as well: run it with `--instrument QQQ`, on its own bars. Its
venue is Nasdaq (`XNAS`), it settles in USD with a tick of 0.00000001, trades whole
shares (at least 1) at a margin rate of 1, is never sold short and is research-only.
Its 2% entry buffer is SPY's value, **not measured on QQQ**, and there is no
QQQ-specific buffer. Coverage may be lower than on SPY, so more entries, stopless ones
included, may be rejected past the price bound. A run across the known hole 1999-11-16
records it as a warning. A run of QQQ and PSQ needs both histories over its range; an
external strategy can name both in one run request.

NVDA (#892) has a market too: run it with `--instrument NVDA`. It is the equity
`XNAS:NVDA`, with SPY's rules: whole shares, margin rate 1, never sold short,
research-only. Its 2% entry buffer is **unmeasured for NVDA**, so check a run's
rejected entries, above all when comparing with a benchmark. Its data is not yet
verified: see [NVDA](stooq-daily.md#nvda-892).

`--source composite` backtests the composed series ([The composed SPY
series](#the-composed-spy-series), ADR-100) the same way, on the same
markets. Its `evidence` adds the reason `composed-sources`, and its `data` adds the
`composition`: the cutover, each input's source, feed, snapshot and version, and the
rebase rule and factor, beside the composed series' own snapshot and `version`. Every bar is available at 04:15 New York the next day, so the strategy
decides then, before the next session opens, and a market order fills at the next
session's open, as on Stooq. `--source stooq` stays available and unchanged.

A completed trade-price run's summary, `run.json`'s `result` and what a strategy
client receives, carries the same `data`, so the summary alone names the dataset to
replay the run on.

Indicators are prefilled: the bars of the UTC month before `--from`, when they can be
loaded, only warm the strategy up (they are not traded and not counted). A missing
month is simply not there; if the earlier months are stale, or bad and `--allow-bad`
is not given, the run goes without a warm-up (the log says so). A warm-up of trade data
must be of the same data as the range (the same snapshot, version and, for the composed
series, composition): if the data were published again between the two reads, the run fails ("the data changed while the run loaded them") and can simply
be run again. Bars reach the engine
and the strategy as stored, bid, ask and mid included; a mid can sit between two ticks.
Only the prices orders are sized and filled at are rounded to a whole tick (see
[Ticks](#ticks)).

Output: the engine's summary for the run (bars, orders, trades, money, open
positions), then `run <RunID>: <directory>`.

### An external strategy

`trader serve` also accepts strategy clients, on by default at `127.0.0.1:9100`
(`--strategy-listen`; an empty value turns it off; loopback only). A strategy is a
separate process that connects, asks for one backtest (instruments, interval, range),
trades it and receives the result, and Trader stays up for the next client.

```sh
trader serve                                  # terminal 1: Trader, staying up
go run ./examples/emax -instrument EURUSD,GBPUSD -interval h1 \
    -from 2024-01-01 -to 2024-04-01           # terminal 2: a strategy client
```

Trader loads the bars, sends them over TCP and JSON group by group, and the strategy
answers with the orders it wants (it never says how many units); Trader sizes, admits,
fills and journals them as it does for the built-in strategy, under the results root
(`--results-root` on `trader serve`, like `trader backtest`). The strategy is warmed up
like the built-in one: the month before the range is sent first, marked as warm-up, for
it to prefill its indicators; nothing is traded on it, and a client that answers it with
an order fails the run. The client gets the RunID as soon as the run exists and, at the
end, the result: RunID, status and the summary. Trader runs one backtest at a time: a
second client waits until the first is done and gives up after its own timeout. A client
that disconnects, times out or sends something invalid ends only its own run, journaled
as `failed` with the events recorded until then, and the server goes on. Interrupting
`trader serve` cancels the run in progress, journals it as `cancelled`, and exits.
[`examples/emax`](../examples/emax/README.md) is the canonical client (the same EMAX,
written against the public SDK); its README says how to run it and read the journal.

A strategy client can also manage its protective stop (#776). An open may carry
`trail`, a price distance the broker's stop then trails the market by, and an `amend`
order tightens the stop of the position it holds: a new `stop_loss` (a long's only up,
a short's only down, still on the losing side of the latest mark), a shorter `trail`,
or both. On an amend a zero or missing `trail` leaves the trail as it is; only on an
open does it mean a fixed stop. An amend cannot set or move a target: one with
`take_profit` fails the run. Stops, targets, trails and limit or stop triggers must be
whole ticks, and an off-tick one fails the run; a market open's `price` is only a
reference, which Trader replaces with the decision close rounded to a tick. An amend
decided on a group is in force from the next group's bars, so the bars it was decided
on can never trigger it, and a gap past it fills at the next bar's open. It is
journaled as an order of its own, and the client is told with the next group:
`accepted` then `filled`, meaning the requested stop was applied when the amend was
processed (by the time the client hears it, a trail may have tightened the stop
further, or the stop may have filled), or `rejected` with the reason (no position, a
loosening, the wrong side), in which case nothing changed. The trail's later moves are
not reported; the exit is. A limit or stop entry that fills inside a bar trails from
that bar's whole high or low, even if the extreme came before the fill: bars have no
path, so this is an approximation. Trader still sizes from the open's `stop_loss`, and
an ATR or Chandelier stop is the strategy's own calculation, sent as an amend.
Trader v0.6.0 and earlier do not support `trail` or `amend`: they refuse the request
and fail the run. Servers that contain this change support both. The `strategy.Order`
GoDoc is the full contract.

A strategy client can also rest its exit signal as a stop on the position it holds (#881):

```json
{"orders":[{"instrument":"EURUSD","action":"close","type":"stop","price":"1.09500","ref":"exit"}]}
```

It names no direction or size, and `price` must be a whole number of ticks (an off-tick or
otherwise malformed one fails the run). Trader binds it to the position held at that
moment; with no position, or with a stop close already resting on it, it is `rejected`. It
cannot be moved or cancelled. It never fills on the bar it was decided on; from the next bar
it fills at the open of a bar that opens past `price`, or else at `price` when a bar reaches
it, on the exit side of a quoted bar, and until then stays resting, even if the market was
already past `price` when it was decided. A market close fills first; when the protective stop and the stop close are both
reached after a bar's open, the protective stop fills, even if the stop close is the nearer
level. Both come before the take profit. It lasts only as long as its position: any other
exit cancels it (`cancelled`, reason `position closed`), and it never applies to a later
one. Sizing and risk still count the protective stop alone. A server without this support
fails the run on it.

A strategy client can also withdraw an entry that has not filled (#880). A limit or stop
open may carry `expires`, an absolute UTC time: the first bar of its instrument that opens
at or after it cancels the entry (`cancelled`, reason `expired`) before it can fill, also
when that bar follows a closure. Without it the entry waits until filled or cancelled.
A `cancel` order names the entry by `target`, the `id` of its `accepted` event, with its
own `ref`:

```json
{"orders":[{"instrument":"EURUSD","action":"open","direction":"long","type":"limit",
            "price":"1.09500","stop_loss":"1.09000","expires":"2024-01-05T00:00:00Z","ref":"entry"}]}
{"orders":[{"instrument":"EURUSD","action":"cancel","target":"sim-1","ref":"pull"}]}
```

It is processed after the group's bars have executed. If the entry is still waiting, the
next group has the entry's `cancelled` event, then `accepted` and `filled` (meaning
applied) for the cancel, both carrying `target`, and the reserved margin and risk are free
again. Otherwise (it filled, expired or was already cancelled, the id is unknown or of
another instrument, or it names a protective exit) the cancel is `rejected` with the
reason, nothing changes and the run goes on. A cancel never closes a position. A server
without this support refuses `expires` and `target` and fails the run.

### Run settings

`run.json` has a `settings` object from the moment the run exists: the risk and account
settings the engine sizes and admits the run's orders under. It stays however the run
ends, so a failed or cancelled run says what it ran under too (one that stopped before
trading says what it would have traded under). The summary of a completed run, both the
`summary` a strategy client receives and `result` in `run.json`, repeats it as
`settings`. They are read-only facts: a run may ask for a
[research policy](research-policy.md), which Trader resolves and authorizes, and
`settings` records what was in effect (with `settings.policy` for such a run). The starting
balance and currency are the summary's `initial_balance`.

```json
"settings": {
  "source": "oanda",
  "risk_per_trade": "0.01",
  "max_order_notional": {"amount": "50000000", "currency": "USD"},
  "leverage_policy": "caps",
  "max_order_leverage": "5",
  "max_gross_leverage": "10",
  "aggregate_risk_policy": "limit",
  "max_aggregate_risk": "0.03",
  "margin_policy": "default",
  "margin_closeout_level": "0.5",
  "entry_policy": "price_bound",
  "fill_price_policy": "trading_side",
  "conversion_policy": "inverse_own_quotes_side",
  "instruments": [
    {"instrument": "AUDUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0003",
     "quote_currency": "USD", "conversion": "none"},
    {"instrument": "EURUSD", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0002",
     "quote_currency": "USD", "conversion": "none"},
    {"instrument": "GBPUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0003",
     "quote_currency": "USD", "conversion": "none"},
    {"instrument": "NZDUSD", "margin_rate": "0.05", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
     "quote_currency": "USD", "conversion": "none"},
    {"instrument": "USDCAD", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
     "quote_currency": "CAD", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.0015"},
    {"instrument": "USDCHF", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.0004",
     "quote_currency": "CHF", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.0015"},
    {"instrument": "USDJPY", "margin_rate": "0.02", "min_units": "1", "unit_step": "1", "entry_buffer": "0.03",
     "quote_currency": "JPY", "conversion": "inverse_own_quotes", "stop_spread_allowance": "0.1"}
  ]
}
```

| Field | Meaning |
|---|---|
| `source` | the provider whose canonical bars the run traded, the request's or `oanda` when it named none. Absent from runs made before it was recorded |
| `risk_per_trade` | fraction of equity an open is sized to lose at its stop; planned risk, not a cap on the loss |
| `max_order_notional` | largest notional of one opening order |
| `leverage_policy` | `caps`: opens are limited as in [Leverage caps](#leverage-caps); `uncapped`: the caps are bypassed, which only the engine's own tests do. Absent from runs made before the caps existed |
| `max_order_leverage`, `max_gross_leverage` | the caps, as multiples of equity (`"5"` is 5x). Absent under `caps` means unset: every open is refused |
| `aggregate_risk_policy` | `limit`: opens are limited as in [Aggregate risk limit](#aggregate-risk-limit); `unlimited`: the limit is bypassed, which only the engine's own tests do. Absent from runs made before the limit existed |
| `max_aggregate_risk` | the limit, as a fraction of equity (`"0.03"` is 3%). Absent under `limit` means unset: every open is refused |
| `margin_policy` | `default`: the engine's liquidation rules (below the closeout level, one position at a time, worst loser first); `custom`: any of those replaced. Every run Trader makes is `default`: no option replaces them, only the engine's own code and tests |
| `margin_closeout_level` | equity as a fraction of margin in use below which positions are liquidated; absent if the broker decides that by a custom policy |
| `entry_policy` | `price_bound`: entries are sized and limited as in [Entry price bound](#entry-price-bound); `custom`: a market bypasses it, which only the engine's own tests do. Absent from runs made before the bound existed, which had none |
| `fill_price_policy` | `trading_side`: on bars with both a bid and an ask, every order trades on its side, a buy on the ask and a sell on the bid, as in [Fill prices](#fill-prices). Absent from runs made before it was recorded. Runs between #750 and #761 recorded `exit_price_policy` `exit_side` instead (only stops and targets on their side, everything else on the mid); older runs traded everything on the mid |
| `instruments[].entry_buffer` | price distance a market or stop entry may fill past its sizing price, in the instrument's own price units (`"0.0002"` is 2 pips of EURUSD, `"0.03"` 3 pips of USDJPY); `"0"` allows none. Absent means unset: such entries are refused |
| `instruments` | every market the engine could size an order for, which can be more than the run asked for, in key order |
| `instruments[].margin_rate` | fraction of notional held as margin |
| `instruments[].min_units`, `unit_step` | smallest size of an open, and the step a size is rounded down to |
| `instruments[].max_units` | largest size of one order; absent when there is no limit |
| `conversion_policy` | `inverse_own_quotes_side`: amounts in another currency than the account's are converted as in [Currency conversion](#currency-conversion). Absent from runs made before it was recorded |
| `stopless_policy` | `margin_only`: a long open of an equity or an ETF may carry the strategy's `units` and no stop, and is admitted on margin, the unit limits, the order notional limit and the price bound alone, without the risk per trade, leverage caps or aggregate risk limit (ADR-097). Absent from runs made before such opens were allowed |
| `instruments[].quote_currency`, `conversion` | the currency the instrument's prices and profit are in, and how the account values them: `none` (quoted in the account currency) or `inverse_own_quotes` (a pair whose base is the account currency, converted at its own quotes). Absent from runs made before they were recorded |
| `instruments[].stop_spread_allowance` | for a converted market, the spread a short's stop is assumed to fill with when its planned loss is converted, in its own price units (`"0.0015"` is 15 pips of USDCAD, `"0.1"` 10 pips of USDJPY); absent for the others |

To read the settings an instrument traded under, find its entry in `instruments` by
`instrument`, never by position. Runs made since USDCHF and USDJPY were added (#775)
list seven markets; runs since NZDUSD (#775) five, NZDUSD between GBPUSD and USDCAD;
runs since USDCAD (#771) four; runs since AUDUSD (#770) three; earlier runs list EURUSD
and GBPUSD only. The entries of the USD-quoted markets gained only `quote_currency` and
`conversion`, and a run without a converted market trades exactly as before.

There is no limit on correlated or shared-currency exposure, and no risk policy version
or settings hash: Trader has none of these. A strategy's own parameters, such as its stop distance, are not
settings of the run. Runs made before the field existed have none: treat an absent
`settings` as unknown.

### Leverage caps

The risk budget sizes an open over its stop distance, so a tight stop makes a large
position, and a gap through the stop then loses in proportion to that size. Two caps
limit it, as multiples of equity at sizing, whatever the stop (#747):

| Cap | Limits | Value |
|---|---|---|
| `order_leverage` | one open's notional | 5x equity |
| `gross_leverage` | the notional of every open position at its latest mark, plus every pending open at its reference price, plus this open, summed across instruments with no offset between long and short | 10x equity |

- At sizing a cap that allows fewer units than the other limits makes the order smaller,
  like the margin limit, and is recorded as its `binding_limit`. An open is refused
  (`leverage cap`) when no gross room is left or the room is below the minimum size.
- The caps size at the reference price plus the instrument's [entry
  buffer](#entry-price-bound), and are checked again at the fill on the fill's notional,
  with the order's own reservation replaced by it. A fill over either cap is rejected,
  never resized. So a long filling within its bound stays within them, and so does a
  short filling up to the buffer above its price; a short filling further above (better
  for it, but more notional) is rejected.
- They govern new exposure only. Closes and protective exits are never refused, and a
  position that price moves or losses take over the cap is not reduced: only further
  opens are refused.
- Unset caps refuse every open (`no leverage cap set`). The values are the owner's
  provisional research settings, not a validated optimum, and no option changes them.
- **Not a maximum loss.** At 5x a 1% gap through the stop loses about 5% of equity,
  before costs; a larger gap loses more. Before the caps a 0.01% EURUSD stop was sized to
  about 35x and the same gap lost about a third of the account.
- EMAX's stops are a percentage of price, so its leverage is the risk budget over the
  stop: about 1x at a 1% stop and 2x at 0.5%. The caps do not change its results.

### Aggregate risk limit

The 1% budget is per order, so several positions and pending opens could each plan to
lose 1% at once. One limit bounds their sum, as a fraction of equity (#748):

| Counts | As |
|---|---|
| each open position | its units times the distance from its latest mark to its live stop (as amends and trails left it), on the losing side; zero when the mark is at or past the stop |
| each pending open | its risk at its [price bound](#entry-price-bound) (a limit entry has no buffer, so that is its planned risk) |
| this open | its units times its stop distance plus the entry buffer at sizing; its risk from the fill price to its stop at the fill |

The limit is 3% of equity, the owner's provisional research setting, not a validated
optimum; no option changes it.

- A position whose stop has moved past its entry still counts the distance from its
  mark: current equity includes that profit, and a stop-out gives it back. A winner whose
  stop is not trailed uses more room as it gains; tightening a stop frees room.
- At sizing a limit that allows fewer units than the others makes the order smaller and is
  recorded as `binding_limit` `aggregate_risk`. An open is refused (`aggregate risk
  limit`) when no room is left or the room is below the minimum size.
- It is checked again at the fill, at current equity and marks, with the order's own
  reservation replaced by its risk from the fill price to its stop. Equity can fall, or a
  held position's mark move away from its stop, while an order waits; a fill over the
  limit is then rejected, never resized.
- Exposure whose risk Trader cannot tell is refused, not counted as zero: a position with
  no stop or more than one, or a pending open that was never sized.
- It governs new exposure only. Closes, protective exits and amends that tighten a stop
  are never refused, and an account over the limit is not reduced.
- An unset limit refuses every open (`no aggregate risk limit set`).
- **Not a maximum loss.** It is the planned loss if every stop filled at its level from
  the current marks. Gaps, spread, commission and slippage can lose more. A mark is the
  latest price Trader has: at sizing, the close of the instrument's latest bar; at a fill,
  the open of its bar in that frame, which the broker marks before any fill. An instrument
  with no bar in the frame keeps its older mark, which can be stale. Correlation is not
  modelled: positions in correlated instruments count separately.
- EMAX's results do not change. Run on one instrument it never asks to open while it
  holds a position or has another open waiting (none of WFA-02's 31,527 opens did), so
  only the open's own 1% counts. On EURUSD and GBPUSD together (the March 2024 replay in
  [real-data-replay.md](real-data-replay.md)) every open was still bound by its own 1%.

### Margin closeout

An account whose margin level (equity divided by the margin in use) falls below the
closeout level, 50%, has positions closed by the broker, worst loser first, until it is
no longer below it (`margin_policy` `default`).

- **Trigger:** the level is judged once per frame, after the fills, on the positions'
  closing marks, the bars' closes on their own series (the mid for OANDA).
- **Fill:** a closeout fills at the bar's close on its side (#761): on a quoted bar a
  long sells at the bid's close and a short buys at the ask's close; on a bar without
  both quotes, at the mark. See [Fill prices](#fill-prices).
- **Intrabar moves are not judged** (#762). A bar whose low (for a long) or high (for a
  short) took the account below the closeout level, but which recovered by the close,
  closes nothing out. A real broker could have closed out during the bar, earlier and at
  a worse price.
- **An illustration of how far away it is,** not a threshold. Assume the
  [leverage caps](#leverage-caps)' full 10x gross exposure, with margin estimated at the
  entry prices: the margin in use is then about 20% of equity on EURUSD (2% margin) and
  50% on GBPUSD, AUDUSD or NZDUSD (5%), and equity would have to fall to half of that, a
  loss of about 90% (EURUSD) or 75% (GBPUSD, AUDUSD, NZDUSD). The actual level depends on the positions
  held and their marked notional, which moves with the price.
- It matters more with higher leverage caps, higher margin rates or a higher closeout
  level. The engine's test `TestBroker_OnBar_KnownLimit762_CloseoutIsJudgedAtTheCloseNotTheExtreme`
  pins the behaviour, so a change to it is deliberate.

### Entry price bound

An entry that fills at a worse price than it was sized from would risk more than the 1%
budget at its stop. Every open therefore has a **price bound**:

| Order | Sized over | Worst fill accepted |
|---|---|---|
| market | distance from the decision bar's close on its side ([Fill prices](#fill-prices)) to the stop, plus the buffer | the close plus the buffer (long) or minus it (short) |
| stop entry | distance from the trigger to the stop, plus the buffer | the trigger plus or minus the buffer |
| limit entry | distance from its price to the stop (no buffer: it cannot fill worse) | its price |

- A fill at the bound or better is accepted. A worse one rejects the order, with the fill
  price and bound in the reason; it is never resized or retried. No position or
  protective order is made and the reserved margin is released. The strategy gets the
  usual `rejected` event. The summary counts these in `orders.rejected_outside_bound`
  (also part of `orders.rejected`).
- An accepted fill therefore risks no more than 1% of the equity at sizing between the
  fill price and the original stop. **This is not a maximum loss**: a gap through the
  stop, spread, commission, financing and slippage can lose more, and the bound says
  nothing about the price the stop fills at.
- A fill better than the sizing price is unaffected, including one at or beyond the
  stop after a gap.
- The buffer is per instrument: EURUSD 2 pips and GBPUSD 3 pips (#754), AUDUSD 3 pips
  (#770), USDCAD 4 pips (#771), NZDUSD 4 pips (#775; calibrated on 2015-2018, the years of
  the WFA-03 test windows, so a strategy test over those dates uses an execution setting
  informed by them), USDCHF 4 pips and USDJPY 3 pips, 0.03 (#775). Each covers about 99% of hourly bar-to-bar moves, but not weekend gaps (half of
  weekly opens move more than 5 pips), so **an entry that fills across a weekend gap is usually rejected** as a missed
  trade. That is a deliberate choice: a buffer wide enough for weekends would shrink every
  position by about a third. An instrument with no buffer refuses its market and stop
  entries (`no entry buffer set`); its limit entries trade. No option changes a buffer.
- Margin and the order notional limit are judged at the sizing price, and checked again
  at the fill, as before. The leverage caps are judged at the sizing price plus the buffer
  (see [Leverage caps](#leverage-caps)).
- Price side: on quoted bars an entry is sized, bounded and filled on its side, a long
  on the ask and a short on the bid (see [Fill prices](#fill-prices)), as a live order
  would be. On bars without both quotes it uses the bar's own series. A live broker
  would hold the bound itself (OANDA `priceBound`) and cancel the order, which Trader
  would report as this rejection. There is no live trading yet.

### Fill prices

A buy trades at the ask and a sell at the bid. On bars that carry both a bid and an ask
(OANDA's canonical bars do), every order triggers and fills on its side: resting exits
since #750, and entries, strategy closes and margin closeouts since #761. A long opens
on the ask and closes on the bid; a short opens on the bid and closes on the ask. So
every round trip pays the spread, as it would live.

| Order | Triggers when | Fills at |
|---|---|---|
| a market entry or strategy close | at the bar's open | its side's open: a buy the ask's, a sell the bid's |
| a buy limit (a sell limit) entry | the ask's low (the bid's high) reaches it | the limit, or the side's open if it opened past |
| a buy stop (a sell stop) entry | the ask's high (the bid's low) reaches it | the stop, or the side's open if it opened past |
| a long's stop | the bid's low reaches it | the stop, or the bid's open if the bid opened below it |
| a short's stop | the ask's high reaches it | the stop, or the ask's open if the ask opened above it |
| a long's take profit | the bid's high reaches it | the target, or the bid's open if the bid opened above it |
| a short's take profit | the ask's low reaches it | the target, or the ask's open if the ask opened below it |
| a trailing stop | as a stop | as a stop; a long's trails from the bid's high, a short's from the ask's low |
| a margin closeout | at the frame's close | its side's close: a long's the bid's, a short's the ask's |

- A market open is sized from the decision bar's close on its side, a long's ask and a
  short's bid, so its planned risk (1% at the stop) includes the spread it pays to
  enter, and the [entry price bound](#entry-price-bound) is measured from there. An
  ungapped stop fills at its level, so planned risk needs nothing more for the exit.
- Marks, equity, drawdown and the margin level stay on the **mid**: an open position is
  valued at the mid, not at the price it would close at, so equity is half a spread
  better than a liquidation value while a position is open.
- Commission, financing and slippage are **not modelled** (#761). OANDA's standard
  account charges no commission; slippage cannot be seen in bars. That is not the same
  as zero.
- Strategies are shown the whole bar, bid, ask and mid.
- The order within a bar is unchanged. What the bar opened at comes first, so a target
  the bid opened past fills at the open even if the bid later falls through the stop;
  after the open, stops come before targets.
- A stop that is not gapped still fills at its level, so the exit side changes when (and
  whether) an exit triggers and what a gap fills at, not the price of every exit. A
  different exit can change every later trade.
- A bar with only one of the two, or with none (trade or mid data, such as the scenario
  regression's), trades everything on its own series as before. No bid or ask is made up.
- An amended stop is checked against the position's mark, which is the mid. A long's
  new stop just under it can already be at or above the bid: it is accepted, and
  triggers no earlier than the next bar.
- The journal's `filled` lines say which series each fill traded on (`price_basis`) and,
  on a quoted bar, the bar's opening `spread`; half of it estimates what the fill paid.
  The summary says how many traded bars were quoted (`price_series`).
- Results from before this (entries and closes on the mid, before #761; everything on
  the mid, before #750) are not comparable: rerun them before relying on them, as the
  WFA-02 results need to be.

### Currency conversion

The account is in USD. EURUSD, GBPUSD, AUDUSD and NZDUSD are quoted in USD, so their amounts need
no conversion. USDCAD is quoted in CAD: a price is CAD per USD, a stop distance and a
profit or loss are in CAD. It is valued from its own quotes (ADR-096, #771), so a run
needs no second series: one CAD is 1/USDCAD USD, and **USD = CAD / USDCAD**. Each CAD
amount is converted when it arises, once, on the side that gives the account less. The
account never holds CAD. USDCHF and USDJPY (#775) follow the same rules in CHF and JPY,
with USD = CHF / USDCHF and USD = JPY / USDJPY; below, read CAD as the pair's quote
currency.

| Amount | Converted at |
|---|---|
| notional, margin, the order notional limit and the leverage caps | nothing: the notional of 10,000 units is 10,000 USD at any price, and its margin at 2% is 200 USD |
| a gain (realized or unrealized) | the ask at that moment |
| a loss (realized or unrealized) | the bid at that moment |
| a long's planned loss (`planned_risk`, `risk_at_bound`, `risk_at_fill`, the risk of a held position) | its stop: the stop sells at the bid at that price |
| a short's planned loss at sizing | the lower of the price bound (the sizing bid less the entry buffer) and the stop less the stop spread allowance: 15 pips for USDCAD and USDCHF, 10 pips (0.10) for USDJPY |
| a short's `risk_at_fill` | the lower of the entry bid and the stop less the allowance, or less the fill's own opening spread when that is wider. A fill whose `risk_at_fill` is then above its `risk_at_bound` is rejected (`risk at the fill over the risk at the bound`), as a fill past the bound is |
| a held short's risk | the lower of the latest bid and the stop less the allowance |

Which quote, when:

- **At the open** (market orders, and resting orders the bar opened past): the bar's
  opening bid and ask, both observed, exactly as the bar has them: an off-tick quote
  is converted at, even though the trade price is rounded to a tick.
- **Inside the bar** (a stop, target or resting entry that triggers without a gap): the
  fill price is a quote on its own side; the other side is the fill plus or minus the
  bar's opening spread, the last pair known before the fill. The journal marks it
  `conversion_estimated`. Nothing later in the bar, its high, low or close, is used.
- **A margin closeout** at the close: the closing bid and ask, as observed.
- **A mark**: the price stays the mid close; the profit or loss is converted at the
  closing bid (a loss) or ask (a gain). `account.jsonl` lists the quotes as `quotes`.

Every bar of a converted market must have a bid and an ask, positive, with the ask not
below the bid; a bar without them stops the run with an error (`no conversion quote`):
the mid is never used instead, and no rate is made up or carried over. A frame with no
bar for the pair leaves its position at its last mark and quotes, listed in `stale`.

Each conversion is one division at 1e-8, ties to even (ADR-087). Sizing converts the risk
budget into CAD at the planned-loss rate, divides it by the distance, rounds the units
down and then checks their risk again in USD.

Example: 10,000 USD of equity, a long decided at an ask close of 1.32000 with its stop at
1.31500 and the 4-pip buffer: 100 x 1.315 / 0.00540 = 24,351.85, so 24,351 units, which
risk 131.4954 CAD / 1.315 = 99.99650190 USD at the bound. Filled at 1.32010 and stopped at
1.31500 on the bid, it loses 124.1901 CAD / 1.31500 = 94.44114068 USD; had the bid gapped
to 1.31000, 245.9451 CAD / 1.31000 = 187.74435115 USD.

The same in yen: a USDJPY long decided at an ask close of 150.000 with its stop at
149.250 and the 0.03 buffer: 100 x 149.25 / 0.78 = 19,134.6, so 19,134 units, which risk
14,924.52 JPY / 149.25 = 99.99678392 USD at the bound. Filled at 150.010 and stopped at
149.250 on the bid, it loses 14,541.84 JPY / 149.25 = 97.43276382 USD; had the bid gapped
to 149.000, 19,325.34 JPY / 149.000 = 129.70026846 USD. Yen amounts are about a hundred
times larger in number than CAD ones, but the conversion is the same single rounding,
so each USD amount is within 0.5e-8 USD of the exact quotient at any rate.

A short's stop fills on the ask, and its loss is converted at the bid then. A stop that
fills exactly at its trigger with an opening spread wider than the allowance can lose a
little more than `risk_at_bound` (a spread overrun, not a gap); `excess_loss` shows it,
and the stop and fill prices tell it from a gap. With stops of 50 pips or more, the
bound is the lower rate and this cannot happen on the data seen so far.

To recompute a close from its `filled` line: `pnl_quote` is units x (exit fill - entry
fill) for a long, (entry - exit) for a short, in the quote currency (CAD, CHF or JPY), and `pnl` is `pnl_quote` /
`conversion_rate`, rounded to 1e-8. Commission, financing and OANDA's currency
conversion charge are not modelled.

### Ticks

A bar is an observation: its prices are kept exactly as the data has them, and a mid
between two ticks (bid and ask an odd number of ticks apart) is a normal price. An
order is not: what it is sized and filled at must be a price the market can trade, a
whole number of its ticks. The tick is the instrument's own: 0.00001 for the
five-decimal pairs and 0.001 for USDJPY, whose OANDA quotes have three decimals (#775).
One rule rounds every such price, **against the order**: a
buy rounds up and a sell rounds down, so rounding never makes a fill better than the
bar it came from (#750).

- A fill: a market order at the open, a resting order the bar gapped through, a margin
  closeout at the close. A long buys to open and sells to close; a short the reverse.
  A price already on a tick is unchanged, so a stop or target filled at its level is.
- A market open's reference price, the decision bar's close on its side: a long's rounds
  up and a short's down. That moves it away from the stop, so the stop stays on its losing side and
  sizing uses no less than the real distance to it; the
  [entry price bound](#entry-price-bound) is set from it.
- A trailing stop's new level: a long's (a sell) down, a short's (a buy) up, so it is
  never closer than the trail.
- A strategy's own prices (stop, target, trail, a resting entry's trigger) must already
  be whole ticks; an off-tick one is refused, never rounded. A strategy that derives a
  stop from a close between ticks rounds it itself (EMAX rounds it away from the entry).
- Marks, equity and the risk checks use the observed prices unrounded.
- A sell that would round to zero is no price: the run stops with an error rather than
  fill at zero.

Each rounding costs up to a tick, about half a tick on average for a mid between ticks.
On the March 2024 fixture EMAX's results moved from equity $9,910.70 to $9,901.00 with
this: $1.46 because EMAX now decides on the unrounded mids, and $8.23 from rounding its
fills against it over 212 round trips.

### Results

Every run is journaled, whether it completes, fails or is cancelled. It gets a RunID
(`run_` and a sortable ULID that carries the time it began) and a directory of that
name under the results root (`--results-root`, then `TRADER_RESULTS_ROOT`, then
`results.root`, then `/srv/trading/backtest/results`; the root is created if it is
missing). Three files are enough to read a run:

- `run.json`: the RunID, kind (`backtest`), `trader_version` (the Trader that made the
  run, as `trader version` prints it, there from the start; `devel` for a build without
  a version, `unknown` when the program that asked for the run did not give one, and
  absent in runs made before it was recorded), strategy, source, interval, instruments,
  range, [`session`](#regular-session), [`settings`](#run-settings), wall-clock `started_at` and `ended_at`, `status` (`running` while it runs,
  then `completed`, `failed` or `cancelled`), `error` and, for a completed run, the
  engine's `result` (orders, trades, balance, equity, open positions, and the
  metrics below). A run that was cut off, say by a crash, still says `running`. A
  research-only run (Stooq) also has `evidence` from the start and, once its bars
  loaded, `data`; an OANDA run has neither (see
  [SPY from Stooq](#spy-from-stooq-research-only)). A run whose history has a
  `known_hole` (bars the provider does not have) is replayed across it and has
  `warnings`, one per hole: `instrument`, `kind`, `start`, `end` (exclusive) and
  `bars`. The history is the month before the range (the warm-up), the stretch
  between the warm-up and the range, and the range, between bars or at either end of
  the range, so a hole in the warm-up is listed, and a hole that straddles the start
  of the range is one warning from where it began (from the start of the range when
  the warm-up has no bar the run uses). A run that allows missing data
  (`--allow-missing`) also lists the gaps nothing explains, with `kind`
  `unexplained`; the warm-up always allows them. So does the start of the range: of
  the bars missing between the warm-up's last bar and the range's first, each run that
  nothing explains is listed whole and once, wherever the range starts in or after it
  (a known hole between them splits them into several runs, and in FX data so does a
  weekend; missing equity sessions on both sides of a weekend are one run), and the run
  completes even without `--allow-missing` (one exception: a remote run that asked for
  gaps fails if they push a message over the 16 MiB limit, ADR-090 section 11). Missing bars at the start of a range with no warm-up
  bar before them, or after its last bar, are not judged. A year-end closure and a weekend are
  never warnings. A known hole is not counted as a missing bar after the last one, so
  a strict read of a range that ends on one is complete. Each is also logged as a
  warning on stderr. An unexplained gap between two bars of the range still fails the
  run unless missing data is allowed. A gap does not stop the run: the replay goes from the bar before it to the
  bar after it. But an entry order (market, limit or stop) decided before the gap's end
  is cancelled in the frame of the first bar after the gap, with a reason that names the
  gap, and the strategy is told by an ordinary cancelled event (rule
  `entries-not-across-gaps-v1`, ADR-090 section 11). Results over a range with a known
  hole or an allowed unexplained gap can therefore differ from earlier versions, and EMAX
  sends no opposite open when a gap falls between a crossover and that open; it waits for
  its next crossover. The run record's `missing` carries `rule` and `entries_cancelled`
  (zero included) for a run that lists a gap, and the printed summary says the same on an
  `entries cancelled across gaps` line; a run with no gap prints and records neither. Exit
  pricing is unchanged (the same exit fills at the same price as before), but fewer
  entries can mean fewer later exits, and later position sizes can differ. A range that holds a
  [spread shift](#spread-shifts) has a warning of `kind` `spread_shift`: `start` is
  when it began and `spread` holds the median spread `before` and `after` and their
  `ratio`; it has no `end` or `bars`.
- `events.jsonl`: one JSON line for every order transition, in the order it
  happened: `requested` (what was asked: instrument, action, direction, type, price,
  stop, target), `sized` (the account's size; for a market open whose `price` differs
  from the decision bar's close on its side, which it is sized from, that close as `price`; so the
  `requested` line holds the price the strategy asked and the `filled` line's
  `fill_price` the price it got), `submitted` (the broker's id), `filled`
  (units, fill price, what the order was, `price_basis`: the series it filled on,
  `bid` or `ask` on a quoted bar by the order's side, else the bar's own `mid` or
  `trade`, absent from runs made before it was recorded; and on a quoted bar `spread`,
  the bar's opening ask less bid), `rejected` or `cancelled`
  (with the reason). The broker's own orders, protective stops, targets and margin closeouts,
  are in it with their `cause`. Lines carry the simulated time only, so two runs that
  trade the same way write the same lines. A failed run keeps the events it had.
  Some lines also carry the order's [risk record](#order-risk-record).
- `account.jsonl`: the account's equity over time, one JSON line per observation, in
  order. Copy it unchanged to keep the evidence; it needs nothing of Trader to read.

```json
{"seq":1,"time":"2024-01-01T22:00:00Z","kind":"initial","account":"sim123","balance":{"amount":"10000","currency":"USD"},"unrealized":{"amount":"0","currency":"USD"},"equity":{"amount":"10000","currency":"USD"},"open":0}
{"seq":3,"time":"2024-01-02T00:00:00Z","kind":"frame","account":"sim123","balance":{"amount":"10000","currency":"USD"},"unrealized":{"amount":"7.06446","currency":"USD"},"equity":{"amount":"10007.06446","currency":"USD"},"open":1}
```

  The first line (`kind` `initial`) is the account before anything trades, at the
  opening time of the first traded frame (warm-up bars are not traded and not
  observed). Every other line (`frame`) is the account after one replayed frame, at
  that frame's availability time, once its fills, marks and margin rules have settled;
  with several instruments there is one coherent line per frame, never one per
  instrument. `balance` is realized cash, `unrealized` the open positions' P&L at their
  latest mark, `equity` their sum; all are exact amounts in the account's currency,
  and `open` counts the open positions. A frame holds only the instruments that have a
  bar then. An open position whose instrument has none is not marked again, and its
  instrument is listed in `stale` (omitted when empty), so an unchanged value is told
  from a fresh one; no mark is made up. `quotes` names, for each open position of a
  converted market such as USDCAD, USDCHF or USDJPY, the bid and ask its profit or loss was last
  converted at (omitted when there is none; see
  [Currency conversion](#currency-conversion)).

#### Order risk record

`events.jsonl` records why an open got its size, what it planned to lose and whether an
exit lost more. **Planned risk and risk at fill are not a maximum loss**: a gap, spread,
slippage or a closed market can make any exit lose more. Nothing here changes how an
order is sized, admitted or filled.

| Field | On | Meaning |
|---|---|---|
| `binding_limit` | an open's `sized` line; the `rejected` line of an open refused by sizing for margin, leverage, aggregate risk or minimum size, or refused at the fill | the limit that allowed the fewest units, before rounding down to the unit step: `instrument` (maximum units), `risk`, `margin`, `notional`, `order_leverage`, `gross_leverage` or `aggregate_risk`; the first of equals in that order; `quantity` for a stopless open (ADR-097), whose units the strategy named. It also names the limit of an order refused as below the minimum size, is `margin` when no margin was left at all, `gross_leverage` when no gross room was left, and `aggregate_risk` when no risk room was left. An order refused before sizing (a pending open, the closeout guard, or a market open with no decision close or a wrong-side stop or target) has none. It records what limited the size, which on a fill-time rejection need not be why the order was refused: see `reason` |
| `entry_buffer`, `price_bound` | a sized open's `sized` line; `price_bound` also on a rejection for passing it | the [entry price bound](#entry-price-bound) in force; a zero buffer is written |
| `risk_at_bound` | an open's `sized` line | units x (distance from the sizing price to the stop, plus the buffer): the most an accepted fill can risk to that stop. At most the risk budget |
| `planned_risk` | an open's `sized` line, absent for a stopless open (ADR-097), which has no stop | units x distance from the price the order was sized from to its `stop_loss`. That price is the `sized` line's `price` if it has one (a market open whose decision close differs from the price asked), else the `requested` line's `price` (equal to the close, or a resting order's trigger) |
| `risk_at_fill` | an open's `filled` line | units x distance from `fill_price` down to the stop (long) or up to it (short). Zero when the fill is at or beyond the stop, as after a gap: the stop is then due at once. It uses the stop the open carried; it is not recomputed when the stop is amended or trails |
| `open_order` | every `filled` close | the `id` of the open that made the closed position |
| `excess_loss` | a `filled` close that lost more than planned | realized loss minus that open's `planned_risk`, always positive. Absent when the loss is not more than planned (equal, smaller, or a profit) |
| `risk_rate` | a converted open's `sized` and `filled` lines | the rate its planned risk and risk at the bound, or its risk at fill, were converted at ([Currency conversion](#currency-conversion)) |
| `spread_allowance` | a converted short's `filled` line | the stop spread allowance its `risk_at_fill` used: the market's, or the fill's opening spread when wider |
| `pnl_quote`, `pnl` | a converted `filled` close | the profit or loss in the quote currency (CAD) and in the account's (USD) |
| `conversion_rate`, `conversion_side`, `conversion_estimated` | a converted `filled` close | the rate `pnl` was converted at, which side it is (`ask` for a gain, `bid` for a loss), and `true` when that side was estimated from the fill and the bar's opening spread |

The amounts are exact money (`{"amount": "...", "currency": "USD"}`), rounded only as
units x price distance is, and for a converted market as its one conversion is (to
1e-8, ties to even), and leave out spread, commission, financing and slippage, which
Trader does not model. The conversion fields are absent for a market quoted in the
account currency.

- `excess_loss` compares with the planned risk at sizing, for every kind of close
  (stop loss, take profit, strategy, margin closeout). It does not compare with
  `risk_at_fill`, so an adverse entry fill shows in it, and it does not follow a
  tightened or trailing stop: an exit that loses more than a moved stop implied, but no
  more than first planned, has none.
- `risk_at_bound` can exceed `risk_per_trade` x equity by at most 0.5e-8 (rounding),
  and is below it when another limit binds. With a buffer, `planned_risk` is below
  `risk_at_bound`, so an entry filled inside the bound can still show `excess_loss`.
- To join an exit to its sizing, within one run directory (named by its RunID): find
  the `sized` line whose `order` is that of the lines with `id` equal to `open_order`
  (a `sized` line has no `id` yet). The limits in force are `settings` in `run.json`.
- Runs made before these fields existed have none: treat an absent field there as
  unknown, not as zero or "no excess".

```sh
cd /srv/trading/backtest/results/run_ID        # one run: order ids repeat across runs
jq -c 'select(.excess_loss)' events.jsonl      # exits that lost more than planned
```

The summary in `result` keeps its earlier fields and adds [`settings`](#run-settings)
and, all computed from the
account observations and the run's trade counts (nothing else is measured):

```json
"net_return_pct": "1.5045263",
"win_rate": "0.32608696",
"max_drawdown": {
  "amount": {"amount": "218.501", "currency": "USD"},
  "pct": "2.15839646",
  "peak_equity": {"amount": "10123.30236", "currency": "USD"},
  "trough_equity": {"amount": "9904.80136", "currency": "USD"},
  "peak_time": "2024-01-05T16:00:00Z",
  "trough_time": "2024-01-23T03:00:00Z"
},
"max_percent_drawdown": {
  "amount": {"amount": "218.501", "currency": "USD"},
  "pct": "2.15839646",
  "peak_equity": {"amount": "10123.30236", "currency": "USD"},
  "trough_equity": {"amount": "9904.80136", "currency": "USD"},
  "peak_time": "2024-01-05T16:00:00Z",
  "trough_time": "2024-01-23T03:00:00Z"
}
```

- `price_series`: per instrument, the traded `bars` and how many of them were
  `quoted_bars`, with both a bid and an ask (see [Fill prices](#fill-prices)). A run on
  trade or mid data has `quoted_bars` 0. Absent from runs made before it was recorded.
- `net_return_pct`: (final equity - initial equity) / initial equity, in percent
  (`1.5` is 1.5%). Equity includes open positions at their latest mark.
- `win_rate`: `wins / trades` as a fraction, `null` when no trade closed. A trade is
  a closed position; break-even trades count in `trades`, not in `wins`.
- `average_win`, `average_loss`, `expectancy` (money) and `profit_factor` (a rate),
  over the closed trades' realized P&L, in the account currency, from the fills:
  - `average_win` = gross profit / `wins` (positive); `null` with no winners.
  - `average_loss` = gross loss / `losses`, signed (negative); `null` with no losers.
  - `expectancy` = `realized` / `trades`; a break-even trade counts in `trades`.
    `null` with no trades.
  - `profit_factor` = gross profit / |gross loss|. It is `0` when there are losses and
    no winning trade, and `null` when there is no loss (nothing to divide by).
  - A bid/ask spread is in the P&L when the bar is quoted; an unquoted bar has no
    spread. No commission, financing or standalone slippage is modeled.
  - The four keys are always present. A division error fails the run rather than
    reading as `null`. The text summary and the six scenario summaries are unchanged.
- `max_drawdown` and `max_percent_drawdown`: mark-to-market equity drawdowns, not
  balance drawdowns, so open-position losses count. Replaying `account.jsonl`: the
  peak is the highest `equity` so far (the first line takes part, and a later equal
  equity does not move the peak time), the depth is peak minus `equity`, and the
  percentage is the depth over that peak, to eight places.
  - `max_drawdown` is the fall with the largest `amount`. Its `pct` belongs to that
    fall and is not necessarily the run's largest percentage.
  - `max_percent_drawdown` is the fall with the largest `pct`: use it for the maximum
    percentage drawdown. Its `amount` belongs to that fall.

  For equity `100, 80, 200, 170`, `max_drawdown` is 30 (15%, from 200) and
  `max_percent_drawdown` is 20% (20, from 100). The two are often the same fall, as
  above. Each takes the first of equals and has that fall's peak and trough `time`
  and equity. A run that never falls (no trades, or only rising equity) reports zero,
  and the peak and trough are the first line. A fall that never recovers still
  counts. Equity is sampled at frame close, not intrabar: an excursion inside a bar
  is not seen. Missing marks are never replaced, and an observation that cannot be
  valued fails the run rather than giving a statistic. The last line equals the
  summary's final `balance`, `unrealized` and `equity`; the run fails if it does not.

```sh
ls /srv/trading/backtest/results                       # one directory per run
jq . /srv/trading/backtest/results/run_*/run.json      # status, error, settings, result
jq -c 'select(.state=="filled")' /srv/trading/backtest/results/run_*/events.jsonl
```

## Backtests

`trader` with no command runs the EMAX scenarios (one per `testdata/emax`
directory): a reversal exit, three stop cases (wick, cross, gap), a reversal and a
short stop. Each prints its bar count, orders and result. Scenario bars are
synthetic design data with a single price series, treated as the mid price. Running
a backtest on canonical bars is not available yet.

## Spread shifts

OANDA narrowed the spreads it serves on all 26 pairs held here in two steps (#834):
CADCHF, CADJPY, EURAUD and GBPNZD from 2026-11-15, the others from 2026-12-06 23:00
UTC. EURUSD h1 fell from about 1.6 pips to nearly zero. Trader keeps such bars as served (ADR-090) and
warns: a run's costs come from bid and ask, so the cost of a run that spans a shift
is not one cost.

A *spread shift* is a lasting change of the median spread, found by one rule
(`marketdata.SpreadShifts`). The spread of a bar is its close ask less its close
bid, as a fraction of its mid, so a change of price level is not a shift. The bars
with both sides are cut into blocks of consecutive bars (24 for h1, 5 for d1) and a
block is its median spread, which ignores the few very wide bars (the rollover, the
Sunday open) and repeats day to day. A block is compared with the baseline, the
median of the block medians before it (the last 10 blocks, at least 5). Five blocks
in a row at least three times wider, or at most a third as wide, are a shift,
reported at the bar it began (the first bar of the change, refined within the block
before). The baseline then restarts from them, so one lasting shift is reported
once. Bars with only a trade price are skipped, and a range with too little history
says nothing.

On all 26 pairs from 2007 to 2026-12-18, h1 bars give 17 warnings: the SNB's removal
of the franc floor on 2015-01-15 (six CHF pairs, 3 to 8 times wider) and the 2026
narrowing (11 pairs). The 2026 change was less than a factor of 3 on the other 15,
so they give none. The crises of 2008 and 2020 and the 2016 sterling crash give none.
d1 bars give six: AUDUSD and AUDNZD widening in October 2008, and EURJPY, USDJPY,
NZDUSD and NZDJPY narrowing in early 2021, when their spread at the daily close fell
to about a fifth. d1 is judged at the rollover, so its spreads are wider than h1's.
Weaker settings were tried: at a factor of 2 for three blocks the crises of
2008 and 2020 and dozens of d1 episodes are reported.

Where it is shown: `trader data audit` prints `warning: spread narrowed from ...` per
instrument and, in `--format json`, an instrument's `spread_shifts` (absent when
there are none); it never changes the verdict or the exit code, so the refresh and
`investor data check` are unaffected. The manifest has no such field. A backtest
adds a `spread_shift` entry to `warnings` for each shift inside its range, judged on
the range and the month of warm-up before it.

Limits: a shift is seen only when it is followed by five blocks, so about a week at
h1 and five weeks at d1, and a d1 series needs about ten weeks of history. A backtest
whose range starts after a shift, with less than five days of warm-up before it, or
a d1 backtest (its warm-up of about 20 sessions is too short), cannot see it from its
own bars; read `trader data audit` of the data for that. A shift of less than a
factor of 3 is not reported. Whether affected bars need a cost assumption is a
separate decision.

## Suspect observations

A *suspect observation* is an OANDA bar in the regular session whose prices rest on
little evidence. It is a heuristic for review, not proof of a bad price: Trader keeps
the bar as served, changes nothing, and a flag never changes a verdict, a coverage
state or an exit code. The rule is one function (`marketdata/service.Suspects`,
ADR-090 section 12), run on the bars the audit already loaded, and `trader data
audit` shows the result. There is no option: the limit of few quotes is fixed at 3.

A bar is flagged for any of three reasons, and for every one that applies:

| Reason | In the text | What it means |
|---|---|---|
| `few_quotes` | `few quotes` | at most 3 quotes (OANDA's activity count, `Bar.Volume`) |
| `flat_bid_ask` | `flat bid and ask` | bid and ask each have open, high, low and close equal |
| `repeated_bid_ask` | `same bid and ask as the previous bar` | see below |

A repeat needs the bar exactly one interval earlier, with a bid and an ask in both
bars, and the same bid and ask open, high, low and close. It is never compared across
a missing bar or the weekly close, so the first bar after a gap is not a repeat.

Each flag also has a context, because quiet markets make the same bars. `regular` is
every other hour and is listed first. `week_open` and `week_close` are the scheduled
h1 hours (Sunday 17:00 and Friday 16:00 New York time; d1 has no week edges, so d1
shows none), and `year_end` is the Christmas and New Year window, which takes
precedence over a week edge. These last three are listed after the regular ones.
Outside the year-end window, a first stored bar of the week that opens at a different
hour, such as 23:00 UTC after a hole, is `regular`.

```
$ trader data audit --instrument GBPUSD --interval h1 --from 2005-01-01 \
      --to 2026-12-24 --allow-missing
GBPUSD
  ...
  coverage state: incomplete, 10 unexplained bars, 13 known hole bars
  coverage: first bar 2005-01-02T19:00:00Z, last bar 2026-12-23T09:00:00Z
  missing tail: 10 expected bars, last bar 2026-12-23T09:00:00Z
  warning: spread narrowed from 2026-12-06T23:00:00Z: median 0.000145 to 1.54e-05 ...
  suspect observations: 15 of 136785 checked bars flagged (regular 2, week edge 0, year end 13); few quotes 14, flat bid and ask 10, repeated bid and ask 1
    2019-10-20T23:00:00Z  1 quote  few quotes, flat bid and ask
    2019-10-21T00:00:00Z  2 quotes  few quotes, flat bid and ask, same bid and ask as the previous bar
    2005-12-26T14:00:00Z  2 quotes  few quotes  [year-end window]
    ...
    and 5 more not shown (--format json lists up to 100)
  OK: 139199 bars
total: months 264 (loaded 264, ...)
suspect observations: 15 of 136785 checked bars flagged in 1 instrument (regular 2, week edge 0, year end 13)
note: suspect observations are heuristics for review, not proof of a bad price; they change no bar, verdict or exit code
audit: OK
```

This was run on 2026-12-23 before 21:00 UTC; the missing tail depends on when the audit
runs. `--allow-missing` is why it passes although the coverage state is `incomplete`: the
bars after the last one are not yet there. The suspect counts say nothing of that.

For one instrument the text lists at most 10 bars, regular ones first. For several it
gives one line per instrument that has something to show, with counts and no bars, and
a total. Over all 26 pairs from 2005 to 2026-12-23 the h1 total is:

```
suspect observations: 560 of 3556052 checked bars flagged in 26 instruments (regular 175, week edge 86, year end 299); audit one instrument to list its bars
```

and at d1 `20 of 148387 checked bars` (regular 2, week edge 0, year end 18). A
clean instrument has no line of its own; the total counts it.

In `--format json` an instrument's `suspect_observations` has `few_quotes_max`,
`checked`, `flagged`, `unjudged`, `by_reason`, `by_context`, `observations` (up to
100, each with `time`, `quotes`, `reasons` and `context`), `omitted` (flagged bars not
listed) and `partial_months`. The summary's `suspect_observations` adds the
instruments up, with `instruments_judged` (the check ran on the loaded bars, which
may be none) and `instruments_not_judged`. The counts are always exact.

**What the counts cover.** `checked` is the number of regular-session bars that were
loaded in the range and judged, not the number the range should have: a range entirely
in the weekly close, or a loaded month with no bar in the range, has none, and the text then says
`no regular-session bars checked` instead of `0 of 0`, so that it never reads as clean.
`partial_months` counts only the canonical months you allowed to be bad
(`--allow-bad`, only their good bars were judged) or missing (`--allow-missing`). Zero
does not say that the range is covered: gaps inside the series, a missing tail, known
holes and time before the first data are not in it. Read the coverage state and the
gaps for those. `unjudged` counts bars with a bid or an ask missing, whose prices could
not be judged; the text says so even when nothing is flagged.

**What is not judged** is said, never shown as zero:

- A trade-price source (`--source stooq`, `alpaca` or `composite`) has no quotes:
  `note: suspect observations not judged: ...` (JSON `suspect_skipped`, and no
  `suspect_observations`).
- `not judged: the series was not loaded`: a stale month, or a bad or missing one
  you did not allow, so there are no bars. Its other findings are kept.
- `not judged: the loaded data has trade prices`: an OANDA instrument whose files are
  trade-price files, for example a Stooq partition stored under an OANDA name.
- `not judged: the check failed: ...`: the check refused its input (a bar in the
  judged hours with a trade price, unsorted bars); a different case from the two
  above.

Each of these leaves the other instruments judged, and none changes the verdict.

**What to do with a flag.** Look at the bar and its neighbours in the canonical or raw
file. What was measured on the archive (ADR-090 section 12): few-quote `regular` bars
concentrate at the 17:00 New York rollover; some year-end and week-open flags had
active ticks in an outside reference, so a flag there is not always a quiet market;
`repeated_bid_ask` is the weakest reason. What a flag cannot tell: that the price is
wrong (nothing is compared with another feed), that a bar with more than 3 quotes is
right, or why the market was quiet. The rule does not run in a backtest, in REST or in
the manifest.
