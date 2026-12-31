# Stooq daily bars: US funds and NVDA

Trader builds daily trade-price bars from Stooq's daily history for these US funds:
SPY, QQQ, IWM, EFA, TLT, SHY, GLD, the sector funds XLB, XLE, XLF, XLI, XLK, XLP,
XLU, XLV and XLY, and the inverse ETFs SH and PSQ (ADR-095, #735, #740, #875, #884).
It also builds them for one US common stock, NVDA, which can be backtested as a
research-only run and has limits of its own: see [NVDA](#nvda-892).
Several funds have limits: see [The funds added in #875](#the-funds-added-in-875) and
[SH and PSQ](#sh-and-psq-884). They can be built, optionally refreshed from Stooq, and
read, and SPY, QQQ, SH and PSQ can be backtested as a research-only run (#736, #884,
#886, ADR-099): see `trader backtest --source stooq` in the
[User's Guide](UsersGuide.md#trader-backtest). The other funds have no market in the
engine.

Stooq is the **historical** source. Current equity data comes from Alpaca, with Stooq
supplying the sessions before a scheduled cutover: the `composite` source (ADR-100, #789, #878;
see the [UsersGuide](UsersGuide.md#the-composed-spy-series)) joins the published Stooq
series, rebased, with Alpaca's SIP bars (#793) from 2022-07-05. While live Stooq downloads are unavailable (see below),
the archived bundle `stooq/raw/d_us_txt.zip` is the input of the historical baseline.

## Input

Stooq's own daily format, either the bulk bundle with the symbol's file named inside it,
or that file extracted, unchanged:

```
<TICKER>,<PER>,<DATE>,<TIME>,<OPEN>,<HIGH>,<LOW>,<CLOSE>,<VOL>,<OPENINT>
SPY.US,D,20050225,000000,92.7949,93.8716,92.7097,93.6948,79289004,0
```

or the single-symbol download that `trader data download --source stooq` fetches
([Refresh](#refresh)), which has no ticker column, so the symbol is not checked:

```
Date,Open,High,Low,Close,Volume
2005-02-25,92.7949,93.8716,92.7097,93.6948,79289004
```

The monthly raw-v1 files under `stooq/unzipped/` are **not** inputs: a series is one
whole history from one set of bytes, so its adjusted prices are consistent. The two
formats are different bytes, so they are different snapshots even where every price
agrees (ADR-095). `trader data build` only reads its input.

| Symbol | Member of `d_us_txt.zip` |
|---|---|
| SPY | `data/daily/us/nyse etfs/2/spy.us.txt` |
| QQQ, TLT, SHY | `data/daily/us/nasdaq etfs/<sym>.us.txt` |
| IWM, EFA, GLD | `data/daily/us/nyse etfs/1/<sym>.us.txt` |
| XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY | `data/daily/us/nyse etfs/2/<sym>.us.txt` |

`<sym>` is the symbol in lower case. The members for SH and PSQ are not recorded here;
find them in your bundle:

```sh
unzip -Z1 <bundle> | grep -iE '/(sh|psq)\.us\.txt$'
```

## The funds added in #875

Built from the bundle on 2026-12-25 into a scratch root, `--snapshot-as-of 2026-09-10`,
and counted over 2005-02-01 (QQQ: 1999-03-01) to 2026-09-10:

| Fund | Good bars | Bad records | Missing sessions |
|---|---|---|---|
| QQQ | 6,918 | 0 | 1999-11-16 (known hole) |
| IWM, EFA, TLT, SHY, GLD, XLB, XLE, XLF, XLI, XLK, XLP, XLU, XLV, XLY | 5,418 each | 0 | 2011-02-17 (known hole) |

- **Fractional volumes are rounded** to whole shares, half to even (owner decision,
  2026-12-25). IWM, EFA, SHY, XLF, XLI, XLP and XLV have them before the second half
  of 2022. The largest relative change in these funds is 3.3e-6; the archived input is
  unchanged.
- **2011-02-17** has no row for any of these funds but QQQ, as for SPY. The hole is
  archive-wide (ADR-090 section 7), so it is on the known-holes list for them (#878): a
  read reports it as `known_hole`, and a strict read that covers it succeeds.
- **The dividend adjustment has not been measured** for any fund but SPY and QQQ, so
  their files say `adjustment_evidence` `unverified` (SPY and QQQ: `observed`). On SPY,
  Stooq applies no dividend after March 2025 (#796, ADR-100); the others probably have
  the same fault. It matters most for TLT and SHY, whose return is mostly income.

## SH and PSQ (#884)

SH (ProShares Short S&P500) and PSQ (ProShares Short QQQ) are USD ETFs, built from
their own rows like any other fund. Their prices are never derived from SPY or QQQ.

- **History, gaps and the Stooq/Alpaca overlap have not yet been measured.** The
  snapshot, `trader data status`, `trader data audit` and the composition check report
  them once the series are built.
- **The Stooq adjustment is `unverified`.** Stooq applies no SPY dividend after March
  2025 (#796), and these funds may have the same fault.
- **Splits are not checked.** Whether each source adjusts correctly for the funds'
  splits, including reverse splits, has not been checked.
- **No reviewed known holes.** Stooq lacks 2011-02-17 for the other ETFs, so SH and PSQ
  may lack it too. If they do, a strict read or backtest across that date fails as an
  unexplained gap until the hole is reviewed and listed.
- **Composition is refused** if the level check at the cutover fails.

## NVDA (#892)

NVDA is a US common stock, supported from `stooq`, `alpaca` and `composite`, `d1` only.
Its support has been tested with synthetic bars only; no real NVDA series has been built
or checked for it.

**Recorded read-only coverage** ([equity data
inventory](research/equity-data-inventory.md), #728, inspected 2026-11-24): the
`d_us_txt.zip` bundle (nasdaq stocks) has 6,950 daily rows for NVDA, 1999-01-22 to
2026-09-10. This is a raw row count, not a validated build.

**Older Alpaca files.** The inventory also lists Alpaca **IEX** raw files for NVDA from
2020-07-27. Trader does not read them; the `alpaca` source is SIP with
`adjustment=split,dividend` ([alpaca-daily.md](alpaca-daily.md)).

- **Instrument and source.** `XNAS:NVDA` equity, USD. `composite` is the default:
  Stooq before 2022-07-05, rebased, and Alpaca SIP from that date.
- **Adjustment basis.** Stooq is `unverified` for NVDA (and so is the composite, which
  carries its history); Alpaca is `documented` as split and dividend adjusted. Price
  bases are never mixed except by the recorded composition.
- **Composition.** NVDA composes by the funds' rule. Its tolerances (15 bp level check,
  5 bp later difference) were approved for funds (#878) and are reused without
  measurement. A failed level check refuses the composition.
- **Not yet verified:** split adjustment in both sources (check at least 2021-07-20 and
  2024-06-10, and the earlier splits), gaps, bad records, prices needing more than 8
  decimals, the Stooq/Alpaca overlap and the composition check.
- **No reviewed known holes.** Whether NVDA lacks 2011-02-17 or any other session is
  unknown. An unlisted missing session makes a strict read or backtest across it fail as
  an unexplained gap.
- **Availability.** Stooq bars follow the existing US equity policy, including the
  15-minute delay before 2009-03-01 ([What the data is](#what-the-data-is)).

**Market rules** of a `stooq` or `composite` backtest:

| Rule | Value |
|---|---|
| Tick | 0.00000001 |
| Unit step and minimum | 1 whole share |
| Margin rate | 1 (cash, no leverage) |
| Settlement | USD, multiplier 1 |
| Entry buffer | 2% |
| Shorts | refused, as for any share |

The 2% buffer was measured on SPY only and is **unmeasured for NVDA**. NVDA is a single,
more volatile stock, so more entries (stopless ones included) may be rejected past the
price bound. Fills are not made worse. In a benchmark comparison, a rejected entry
changes the result, so check rejections.

### Operator verification

Still to be done. Use a scratch data root:

```sh
root=$(mktemp -d)
mkdir -p "$root/stooq/raw"
ln -s /srv/data/stooq/raw/d_us_txt.zip "$root/stooq/raw/d_us_txt.zip"

# 1. Find the bundle member.
unzip -Z1 "$root/stooq/raw/d_us_txt.zip" | grep -i '/nvda\.us\.txt$'

# 2. Build and audit Stooq.
trader data build --data-root "$root" --source stooq --instrument NVDA \
  --input stooq/raw/d_us_txt.zip --member '<member found above>' \
  --snapshot-as-of 2026-09-10
trader data audit --data-root "$root" --source stooq --instrument NVDA \
  --from 1999-01-22 --to 2026-09-11 --format json
```

Only after approval for the acquisition, download Alpaca's history (the keys are read
as in [alpaca-daily.md](alpaca-daily.md#download)), compose and audit; `<to>` is the day
after the last session to check:

```sh
trader data download --data-root "$root" --source alpaca --instrument NVDA
trader data build --data-root "$root" --source alpaca --instrument NVDA
trader data build --data-root "$root" --source composite --instrument NVDA
trader data audit --data-root "$root" --source composite --instrument NVDA \
  --from 1999-01-22 --to <to> --format json
trader backtest --data-root "$root" --source composite --instrument NVDA \
  --from 1999-01-22 --to <to> --research-only --results-root "$root/results"
```

Record the coverage, gaps, discrepancies and backtest run in this section.

## Refresh

```sh
trader data download --data-root "$root" --source stooq --instrument SPY
```

This optional historical refresh brings a series up to the latest session Stooq has
published, as a new snapshot. It is not how Trader keeps equity data current (Alpaca,
#789), and it needs a Stooq that answers automated requests with CSV, which it did not on
2026-12-06. Without `--instrument` it refreshes every supported symbol, NVDA included.

- **One request per symbol**, no credential, no retry:
  `https://stooq.com/q/d/l/?i=d&s=spy.us` (`--base-url` changes the host). The whole
  history is downloaded every time, because Stooq re-adjusts all past prices on every
  ex-dividend date (ADR-073).
- **Kept as received.** The response body is archived unchanged at
  `stooq/snapshots/<SYM>/<sha256>.raw`, and its `.json` record adds the `url` and the
  `retrieved_at` time (UTC) to the fields below. The snapshot date is the UTC day it was
  retrieved. No snapshot is ever overwritten: a download identical to one already
  archived is the same snapshot, and its first record stands.
- **A new snapshot, validated before publishing.** The download is built as the whole
  series. Nothing is published, and the series on disk stays as it was, when the
  request fails, Stooq answers with something other than CSV (an HTML page, for
  example), the file cannot be read, any row is a bad record, a month on disk cannot be
  read (so its bars cannot be compared), the download lacks a bar or a month the series
  on disk has, or it leaves a session missing that the series on disk does not lack (a
  new gap, for example a Thursday added after a Tuesday with no Wednesday). The command
  then reports the failure and exits non-zero; a download that was read is still
  archived. Each symbol is refreshed on its own, so one failure does not stop the other.
- **Gaps the series already has are kept, not excused.** A session missing between the
  bars on disk that the download also lacks, such as SPY's 2011-02-17 in the bundle
  (#791), does not stop a refresh. The refresh does not excuse it: reads still report it,
  as a `known_hole` only because it is on the reviewed list (#822). On an
  empty root every missing session is new, so a refresh publishes only a history with
  no gaps; build the archived bundle first ([Build](#build)) to start from its gaps.
- **Published as one version.** The whole series is written as a new version beside
  the one readers use, read back, and switched in by one atomic rename of its pointer
  (ADR-098, [Developer's Guide](DevelopersGuide.md#trade-series-versions)). A reader
  sees the old version or the new one, never a mix and never no series; a load that
  overlaps the switch reads the version it started with. A failure or an exit before
  the switch leaves the previous version current, and the next build or refresh
  removes what it left. The previous version is kept under
  `stooq/versions/<SYM>/d1/`.
- **Changes are counted** against the series on disk, by session: bars whose prices or
  volume changed (a re-adjustment), bars added and bars removed, months that could not
  be compared, and new and kept missing sessions.
- **The previous snapshot stays retrievable** at
  `stooq/snapshots/<SYM>/<previous sha256>.raw`, and the version built from it stays
  under `stooq/versions/<SYM>/d1/<id>/` (the refresh prints its id). Reads use the
  current version only; to read an earlier snapshot through Trader, link its `.raw`
  and `.json` into `stooq/snapshots/<SYM>/` of a scratch root and build it there (see
  [Build](#build)) with `--input stooq/snapshots/<SYM>/<sha256>.raw`; its recorded
  date is reused.

Output, for each symbol:

```
SPY: downloaded N bytes from https://stooq.com/q/d/l/?i=d&s=spy.us at <retrieved, UTC>
SPY: snapshot sha256:<new> as of <date>, archived at <root>/stooq/snapshots/SPY/<new>.raw
SPY: previous snapshot sha256:<old>, still archived under <root>/stooq/snapshots/SPY
SPY: against the series on disk: bars changed N, added N, removed 0[, missing sessions kept N]
SPY: months built N, unchanged N, replaced N; good bars N, bad records 0
SPY: current, last bar <date>, latest expected <date>
```

The last line is `trader data summary`'s judgement of the series. `behind` after a good
refresh means Stooq has not published the latest session yet.

On 2026-12-06 Stooq answered an automated request for this URL with an HTML page that
asks the browser to run a script (a proof-of-work check), not with CSV. The refresh
reports that as a failed download and changes nothing; Trader does not try to get past
the check. Until Stooq serves CSV again, the archived bundle is the historical baseline.

## Build

Writing to the shared data root (`/srv/data`) is the owner's decision. Try it in a
scratch root first; the input path is relative to the root, so link the bundle in:

```sh
root=$(mktemp -d)
mkdir -p "$root/stooq/raw"
ln -s /srv/data/stooq/raw/d_us_txt.zip "$root/stooq/raw/d_us_txt.zip"

trader data build --data-root "$root" --source stooq --instrument QQQ \
  --input stooq/raw/d_us_txt.zip \
  --member 'data/daily/us/nasdaq etfs/qqq.us.txt' \
  --snapshot-as-of 2026-09-10
```

For the shared archive, run the same command with `--data-root /srv/data` and no link.

`--snapshot-as-of` is the date you obtained the file. It is recorded the first time those
bytes are built and reused afterwards, whatever is passed later.

## Output

```
<root>/stooq/snapshots/<SYM>/<sha256>.raw        the input bytes, unchanged
<root>/stooq/snapshots/<SYM>/<sha256>.json       date, file name, member, ZIP hash; URL and retrieval time for a download
<root>/stooq/versions/<SYM>/d1/current.json                         the version reads use
<root>/stooq/versions/<SYM>/d1/<id>/YYYY/MM/<SYM>-YYYY-MM-d1.csv    canonical-trade-v1
```

A series built before versions (ADR-098) is in
`<root>/stooq/canonical/<SYM>/YYYY/MM/` and is read from there, unchanged, until it is
next built or refreshed; that publishes its first version and leaves the old files
where they are. No migration command is needed.

For the bundle inventoried on 2026-11-24 (ZIP sha256 `962aec12...a52c`):

| | SPY | QQQ |
|---|---|---|
| Snapshot sha256 | `54b64bba890d89495bc2108824ba378a3f7f92349d5021595499bbc47696ee6b` | `e5aa016e52bbf693368eafe6c900e7575644567fc14eb9e6017fdf1a4c0d8dc2` |
| Bars | 5,418 in 260 months | 6,918 in 331 months |
| Range | 2005-02-25 to 2026-09-10 | 1999-03-10 to 2026-09-10 |
| Bad records | 0 | 0 |
| Known holes | 2011-02-17 | 1999-11-16 |

Running the command again leaves every month `unchanged`.

- **Bad rows** (a weekend or listed closure, an impossible or unrepresentable price, a
  negative or out-of-range volume, a duplicate, a row out of order) are kept in their month's file as
  bad records, the command fails after publishing, and strict reads refuse those months.
- **A file that cannot be read** (wrong format, ticker or period, a malformed date or
  number) and **a date outside the calendar** (1999 to 2028, `us-equity-calendar-v3`) fail the build with nothing
  written.
- **A new download** replaces the whole series. Old snapshots stay archived. A snapshot
  that lacks a month already on disk is refused. The build prints the previous snapshot
  and the bars that changed, were added or were removed. It is published as one new
  version (see [Refresh](#refresh)).
- **A new calendar version** makes built files stale: run the build again.
- **Rebuilding from the archive** is the same command with
  `--input stooq/snapshots/<SYM>/<sha256>.raw` and no `--member`.

## After upgrading

A new calendar or availability policy makes files built earlier stale: they are reported,
never served, until rebuilt, and a refresh refuses to compare with them. With the new
binary:

1. Rebuild **SPY** and **QQQ** from the archived snapshots they record (ADR-098 §7; the
   `snapshot_fingerprint` in each month's `# meta` line, or the version's `manifest.json`):

   ```sh
   trader data rebuild --data-root /srv/data --source stooq --instrument SPY --snapshot sha256:54b64bba890d89495bc2108824ba378a3f7f92349d5021595499bbc47696ee6b
   trader data rebuild --data-root /srv/data --source stooq --instrument QQQ --snapshot sha256:e5aa016e52bbf693368eafe6c900e7575644567fc14eb9e6017fdf1a4c0d8dc2
   ```

   Each publishes a new version and keeps the previous one (or, for a series built before
   versions, leaves its old files in `stooq/canonical/`). The snapshots are only read.
2. Restart `trader serve`: an older server cannot read the new files.

## What the data is

- **Prices are dividend- and split-adjusted** (total return), observed by comparison, not
  documented by Stooq. They are not what traded on the day.
- **Times are modeled** from the NYSE calendar for both symbols: open 09:30, available at
  16:00 or the 13:00 early close (`us-equity-close-v2`). The calendar,
  `us-equity-calendar-v3`, lists the NYSE's published closures and early closes from
  1999 to 2028; a date after 2028-12-31 is outside it.
- **Before 2009-03-01 a bar is available 15 minutes later**, at 16:15 or 13:15. QQQ (until
  December 2004) and SPY (until late February 2009) were on the American Stock Exchange,
  where they traded until 16:15, and which close Stooq records for those years is not
  established.

## Read

```sh
trader serve --data-root "$root"
curl -s 'http://127.0.0.1:8123/v1/marketdata/bars?source=stooq&instrument=QQQ&interval=d1&from=2024-03-01&to=2024-04-01'
```

See [rest-api.md](rest-api.md#trade-price-data) for the `data` object. A strict read
(`partial=false`) of a range that covers an unexplained gap fails: there is no row for
that session. The sessions on the reviewed known-holes list (2011-02-17, and QQQ's
1999-11-16) are explained and do not fail it.

`trader data status --source stooq` and `trader data audit --source stooq` check a
range: every month, the bar count, missing sessions on the US equity calendar,
bad records by reason (a duplicate date among them), and the snapshot and adjustment
the series was built from; see the [User's Guide](UsersGuide.md#stooq-and-alpaca-daily-bars).
`audit` has no raw cross-check for Stooq, and `trader data verify` covers OANDA only.

## Check against your own copy

An opt-in test builds both symbols from a local bundle into a temporary root and compares
every bar read back with the bundle's rows:

```sh
TRADER_STOOQ_BUNDLE=/srv/data/stooq/raw/d_us_txt.zip \
  go test -tags stooqsmoke ./cmd/trader -run TestSmokeStooq -v -count=1
```
