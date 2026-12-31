# Alpaca SIP daily bars: US funds and NVDA

Trader downloads the daily bars of SPY, SH, PSQ, QQQ, IWM, EFA, TLT, SHY, GLD, XLB,
XLE, XLF, XLI, XLK, XLP, XLU, XLV and XLY (#875, #884), and of the stock NVDA (#892;
its split adjustment and history are [not yet verified](stooq-daily.md#nvda-892)), one
`--instrument` at a time; the examples use SPY. Each has a `composite` series too (#878), which is its default source (#821): until it
is built, name `--source alpaca`.

The bars come from Alpaca's consolidated (SIP) feed, from 2016,
when Alpaca's history starts, through the latest final session, and builds them as
canonical daily trade bars (ADR-098, #793). SPY's is the Alpaca half of the combined
SPY series of #789, the `composite` source (ADR-100): Stooq's history before
2022-07-05, rebased, and these bars from it on. `trader data download --source
composite --instrument SPY` downloads and builds these bars and composes that series
in one command; see the [UsersGuide](UsersGuide.md#the-composed-spy-series).

## Download

```sh
export TRADER_ALPACA_KEY_ID=...  TRADER_ALPACA_SECRET_KEY=...
trader data download --data-root /srv/data --source alpaca --instrument SPY
```

- The keys come only from those two variables, never a flag or the config file, and
  are never printed. Alpaca's free plan is enough.
- Every request asks explicitly for `timeframe=1Day`, `feed=sip` and
  `adjustment=split,dividend` (not `all`, which also adjusts for spin-offs), from
  2016-01-01. There is no fallback to IEX: a refused request (for example 403) fails
  the download and writes nothing.
- The request ends 28 hours 15 minutes before now: a daily bar is stamped at midnight
  New York and is taken as final at 04:15 New York the next day, after the overnight
  session that follows it (21:00 to 04:00, on the SIP feed since 2026-12-06) and the
  free plan's 15-minute delay ([Availability](#availability)).
- `--base-url` defaults to `https://data.alpaca.markets`. `--from`, `--to` and
  `--interval` do not apply: the whole history is downloaded each time.

### Raw files

```
<root>/alpaca/raw/SPY/YYYY/MM/SPY-YYYY-MM-d1-sip-split-dividend.csv

# schema=alpaca-bars-v1 source=alpaca symbol=SPY timeframe=1Day feed=sip adjustment=split,dividend year=2024 month=03 retrieved=2026-12-07T02:34:36Z
t,o,h,l,c,v,n,vw
2024-03-01T05:00:00Z,...
```

The numbers are Alpaca's JSON text, unchanged. The IEX files beside them
(`SPY-YYYY-MM-d1.csv`, `feed=iex`) are never read or written.

Adjusted prices change at every ex-dividend date, so each download rewrites every
month, and each month records the retrieval time. The output says what each month
came to: `added`, `changed` (its bars differ: a new session or a revision) or `same`.
If a download fails part way, the months are of two retrievals and the build refuses
them until a download succeeds.

## Build

```sh
trader data build --data-root /srv/data --source alpaca --instrument SPY
```

The raw months, joined in order, are one snapshot: archived unchanged under
`alpaca/snapshots/SPY/<sha256>.raw` with its record, dated by the retrieval's UTC
date. The series is published only if:

- no row is a bad record (a weekend or closure, an impossible or unrepresentable
  price, a duplicate, a bar not yet final);
- every month already published can be read to compare;
- every bar already published is still there; and
- there is no new unexplained gap (missing session).

Otherwise the command prints `SPY: nothing published; the series on disk is
unchanged` and fails, with the snapshot archived. A date after the end of the US
equity calendar (2028-12-31, `us-equity-calendar-v3`) fails the build
before anything is written.

The series is replaced whole, never month by month, by the one mechanism Stooq uses
too (ADR-098, [Developer's Guide](DevelopersGuide.md#trade-series-versions)): the new
version is written beside the current one, read back, and switched in by one atomic
rename of the series' pointer. Readers see one version or the other, never a mix, and
a load that overlaps the switch reads the version it started with. The replaced
version stays for the runs that used it. A rebuild of the same raw months changes
nothing.

```
<root>/alpaca/versions/SPY/d1/current.json                          the version reads use
<root>/alpaca/versions/SPY/d1/<id>/YYYY/MM/SPY-YYYY-MM-d1.csv       canonical-trade-v1
```

## What the data is

- **Trade prices, adjusted for splits and dividends** (`total-return`, documented by
  Alpaca's `adjustment=split,dividend`), rounded by Alpaca to the cent. Past prices are
  rewritten by every later dividend.
- **Session.** A bar is stamped at midnight New York of its session date (05:00Z or
  04:00Z). Its high and low are the regular session's; its open and close are the
  official opening and closing prints. Its **volume includes extended-hours trades**.
- **Times.** `time` is 09:30 New York, as for Stooq (14:30Z or 13:30Z). `available_at`
  is 04:15 New York on the next calendar day, on early-close days too
  (`us-equity-overnight-v1`). See [Availability](#availability).
- The canonical header records `"feed":"sip"`; the REST `data` object, `trader data
  build` and the `data:` line of `trader data status` and `audit` print it.

After an upgrade (a new calendar or availability policy) the published months are
stale and the strict build refuses to compare with them; rebuild the series from the
snapshot it records, as a new version that keeps the previous one (ADR-098 §7):

```sh
trader data rebuild --data-root /srv/data --source alpaca --instrument SPY --snapshot sha256:<the snapshot in alpaca/versions/SPY/d1/<current>/manifest.json>
```

## Availability

Until 2026-12-05 a daily bar was final at 20:00 New York: its volume counts pre-market
and after-hours trades, and nothing traded on the SIP feed between 20:00 and 04:00.
On 2026-12-06 Alpaca's SIP feed gained an overnight session, 21:00 to 04:00 New York,
and its FAQ moves the trade date to a 20:00-to-20:00 day. Which daily bar an
overnight trade lands in, and so when a bar is final, is not verified yet (ADR-098,
open item). Until it is, a bar is taken as available at **04:15 New York the next
day**: by 04:00 every trade that could belong to the bar of a date has happened,
whichever bar the overnight session after it is assigned to, and the free plan
delays SIP data by 15 minutes. This makes every bar, also those before 2026-12-06,
available about eight hours later than before: a strategy acting at the next open
still has the bar, one acting the same evening does not. If the verification shows
a bar is final at 20:00 the cutoff can move back, under a new policy name.

As built on 2026-12-07 (retrieved 2026-12-07T02:34:36Z, version
`20261207T171023.434073024Z-d6472a92a46c`), the series has 2,747 bars in 132 months,
2016-01-04 to 2026-12-04, no bad records and no missing session; `trader data audit`
passes and `trader data summary` counts it as current. The output of this PR's first
build (old layout, `us-equity-extended-v1`, calendar v2) was moved to
`alpaca/pre-versions/canonical/` first, since a strict build cannot compare with
months it cannot read (ADR-098, Consequences).

## Read

```sh
curl -s 'http://127.0.0.1:8123/v1/marketdata/bars?source=alpaca&instrument=SPY&interval=d1&from=2024-03-01&to=2024-04-01'
```

```sh
trader data status --data-root /srv/data --source alpaca --instrument SPY --from 2016-01-01 --to 2026-12-05
trader data audit  --data-root /srv/data --source alpaca --instrument SPY --from 2016-01-01 --to 2026-12-05
```

Both name the feed and the version read on their `data:` line (and in `--format json`),
and a strict audit of a range that expects a session available under
`us-equity-overnight-v1` and has no bar fails, as for Stooq.
