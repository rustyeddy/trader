# Trader Developer's Guide

How the code is organized, how the layers fit and how to change them. The
decisions behind it are the ADRs ([registry](arch/adr-decisions.org)); the rules
every contributor follows are in [AGENTS.md](../AGENTS.md) and
[CONTRIBUTING.org](CONTRIBUTING.org). The guide for the earlier, larger runtime is
kept in [`_archive/docs/DevelopersGuide.md`](../_archive/docs/DevelopersGuide.md);
it does not describe this tree.

## The tree

```
cmd/trader/                transport: commands, flags, environment, config file
service/                   application services (marketdata.go)
marketdata/                public model: Bar, OHLC, MidOf, SourcePartition
  service/                 domain service: Build (classify, availability, publish)
  internal/canonical/      canonical-v2 files, availability rule (private)
provider/oanda/            OANDA: raw store, REST client, raw-to-source mapping
provider/stooq/            Stooq: daily file reader (no network)
provider/alpaca/           Alpaca: SIP daily bars client, raw monthly files, raw-to-source mapping
internal/store/              the only data-file I/O (internal: not importable from outside the module); storetest for tests
internal/marketdata/layout/  the one data path resolver
internal/logging/          structured logging on log/slog
num/  instrument/          exact numbers; instrument identity
(root package trader)      engine: orders, broker, account, strategy, scenarios
_archive/                  earlier code and docs, a donor; never imported
```

## Layering

```
cmd/trader  ->  service  ->  marketdata/service  ->  marketdata/internal/canonical  ->  store
                   |
                   +------>  provider/oanda  ->  store
```

- **Transport** (`cmd/trader`) parses flags, reads the environment and the config
  file, sets the store's root and calls an application service. It imports no
  provider: for a download it hands `service.Download` the base URL, the request
  gap and a `service.Credential` that reads the token from the environment on each
  request, and the service builds the client (a test enforces the import rule). It contains no
  domain logic and is the only place that reads the environment (ADR-078).
- **Application service** (`service`) carries out one use case by coordinating a
  provider and a domain service. It reads no environment. Today there is one,
  `BuildCanonical`; a package per service waits until the services are not small.
- **Domain service** (`marketdata/service`) owns the domain's rules. Domain
  services never call each other. `marketdata/internal` may be imported only from
  `marketdata/service` (Go's `internal` rule, plus an architecture test).
- **Provider** (`provider/oanda`) is one external system: its HTTP client, its raw
  file format, its symbols. It parses and maps; it applies no domain rule. It
  imports only public models, `store`, `layout`, `num` and `instrument`.
- **Store** (`store`) reads and writes bytes at paths relative to its root:
  `Read`, `Write` and `Create` and `Update` (atomic, under a per-path lock), and
  `List`. Nothing else opens, renames or walks data files; a test enforces it.
- **Public models** (`marketdata`, `num`, `instrument`) import no service,
  transport or provider.
- **Indicators** (`indicators`) are concrete types, `NewX(period)`, `Update`, `Ready`,
  `Value`, with no common interface. Trader's EMAX, its scanner and ATR study, and
  the `examples/emax` worker all use them, so there is one EMA. They import only the
  standard library and `num` (ATR keeps its true ranges as exact prices); a test
  enforces it. `NewATR` is the simple average of the last N true ranges and
  `NewWilderATR` is Wilder's recursive one; they share a first value and generally
  differ after it. `NewLogEfficiency` and `NewPriceEfficiency` measure how straight
  a path of closes was, on log and raw prices; their values are not interchangeable.

Each boundary has an architecture test that fails when it is crossed; when you add
a boundary, add its test and prove it fails (see AGENTS.md).

## The market-data pipeline

```
download:  OANDA REST --provider/oanda--> raw partition  (<root>/oanda/raw/...)
refresh:   Stooq CSV  --provider/stooq--> snapshot + whole series (<root>/stooq/snapshots/..., stooq/canonical/...)
build:     raw partition --ReadSourcePartition--> marketdata.SourcePartition
             --marketdata/service.Build--> canonical file (<root>/oanda/canonical/...)
```

- A raw partition is the provider's own format (raw-v1). It stores only complete
  candles. A complete row is never changed; a forming row stored by an older download
  is replaced by the closed candle when the provider reports it (a forming candle is
  not a fact), and nothing else is rewritten.
- `SourcePartition` carries what a bare `[]Bar` would lose: the raw row numbers,
  the provider's complete flag and the fingerprint of the raw bytes. Its bars are
  unvalidated: the provider sets no mid and no `AvailableAt`.
- `Build` classifies each row (incomplete, misaligned, invalid, crossed, duplicate,
  out of order), derives the mid and the availability time, keeps every rejected
  row as a bad record, and publishes. `canonical.Publish` writes nothing when the
  same build (raw fingerprint, builder, validator, availability policy) is already
  there.
- Reading is the other direction: `marketdata/service.Load` reads the canonical
  files of a range and returns a `marketdata.Series` (one instrument's bars at one
  interval, strictly ascending by time and by availability) with the state of every
  month: `loaded`, `bad` (has bad records), `missing`, or `stale` (another build in
  force, never used). Strict by default: a stale month always fails the load, and a
  missing or bad one fails it unless the request allows it. `AvailableAt` is the
  stored one, never recomputed. `service.LoadSeries` is the application-service
  path, for OANDA or Stooq (`LoadRequest.Source`, checked by `readableSource`, which
  `ReadBars` shares); `service.Status` (`trader data status`) turns its results into a
  `StatusReport` that marshals to JSON, with a trade series' `DataInfo` (snapshot,
  adjustment) as `SeriesData` and the coverage (`LoadResult.FirstBar` and
  `LastBar`, set by `Load` from the bars it selected, also when it fails; `null` in JSON
  when it selected none; bars the regular session left out count only in
  `LoadResult.ObservedEnds`).
- `marketdata/service.Verify` (`trader data verify`, ADR-090 section 8) checks a file
  against its raw partition independently of `Build`'s code; `service.VerifyCanonical`
  reads the raw (`oanda.ReadSourcePartition`), calls it per month, and `--sample`
  picks months evenly (`sampleMonths`).
- `service.RefreshStooq` (`trader data download --source stooq`, the optional
  Stooq historical refresh; #789 tracks Alpaca for current data) fetches each
  symbol's whole Stooq history through `provider/stooq.Client` (one request, no
  credential), parses it with `stooq.Parse` and builds it with
  `marketdata/service.BuildSeries`, the same path as `BuildStooq`, with `Strict` set:
  the bytes are archived with their URL and retrieval time, and a snapshot with bad
  records, an unreadable month on disk, fewer bars than the series on disk or a new
  missing session is not published. `BuildSeries` compares the new bars, and the
  sessions missing between them, with those on disk (`Changes`) before publishing,
  publishes the series as a new version with `canonical.PublishVersion` (see
  [Trade-series versions](#trade-series-versions)), and the series is judged afterwards
  with `InventorySeries`. Tests inject a `DailyFetcher` or
  an `httptest` server.
- `rest` (`trader serve`, [REST API](rest-api.md)) is the HTTP transport: it normalizes
  the query parameters, calls `service.ReadBars` and writes JSON; reading, paging, the
  partial-by-default policy and the report of what is missing are `ReadBars`' (which
  uses `Load` with `SkipStale`). `rest` imports only `service` and the public
  `marketdata` model, and no provider (a test enforces it); `cmd/trader/serve.go` reads
  the environment (`TRADER_API_TOKEN`) and refuses a non-loopback address without it.
- `service.MigrateLayout` (`trader data migrate`, ADR-092) moves `raw/<source>` to
  `<source>/raw` with `store.Move` (one rename, never overwrites), the mapping in
  `layout.LegacyRawDir` and verification by `store.Inventory`; it is a dry run unless
  asked to apply, and file I/O stays in `store` (the architecture test covers `service`).
- `service.Audit` (`trader data audit`, ADR-090 section 9) composes `LoadSeries` (months,
  gaps, reported as `Status` reports them) and `VerifyCanonical` into one `AuditReport`
  that marshals to JSON; it adds no rule. A Stooq series has no raw partitions, so its
  raw cross-check is skipped and the report says so (`RawSkipped`). The command only chooses the format and exits non-zero on `ErrAuditFailed`.
- Recorded validation (#846, ADR-090 section 10): `marketdata/service` owns the record
  (`Validation`, fingerprints, lock); `service.SweepValidation` (`data verify --sweep`),
  build and refresh write it through `validateMonth`; `service.qualify` and the manifest's
  audit read it and open no raw file. Each selection reads a series' records once. `validateMonth` withdraws a pass
  (`WithdrawPass`) before checking; entries carry a checksum set by `WriteValidation`. The
  operator audit's `raw` list and a dataset request's admission read raw and record nothing.
- `marketdata/service.Inventory` (`trader data summary`) lists every series under the
  root (`canonical.Partitions` over each source's stages) and judges each from the
  headers of its canonical months (`canonical.ReadHeader`: build, bad-record count,
  first and last bar, checked for what the header alone can show; the seam between
  months goes through `interiorGaps`, the calendar rule `Load` uses) against the latest bar the calendar expects (`canonical.LatestExpected`,
  `canonical.LatestUSEquitySession`); `service.SummarizeData` counts the states per
  source and interval. It reads no rows, so it is not an audit.
- `Load` also checks the interior of the series with the market calendar
  (`canonical.ClosureAt` and `Gaps`, ADR-090 section 7): the weekly close is not a
  gap, a year-end holiday is a reported `KnownClosure`, a run on the reviewed list
  `canonical/known_holes.csv` (bars the provider does not have) is a reported
  `KnownHole`, any other missing bar is `Unexplained` and fails the load unless `AllowMissing`. The ends of the range are
  not judged (a forming candle is never stored). `Load` puts the missing ones in
  `Series.Gaps` (`marketdata.Gap`, beside the bars: known holes and allowed
  unexplained gaps, with the known holes before the first and after the last bar,
  never a closure or a weekend; ADR-090 section 11), and `RunBacktest` lists them,
  over the warm-up, the range and what lies between, in `RunWarning`s. No load judges
  the stretch between the warm-up and the range, so `runGaps` has
  `marketdata/service.UnexplainedBetween` judge it, from the last observed bar of one
  to the first of the other (`LoadResult.ObservedEnds`, excluded bars included),
  when both are bars of the source's own schema. `Load` does not call
  `Series.Validate`: every file is validated as it is read and months are read in
  order, so the series is already valid; a consumer that needs the guarantee
  (`runSeries`) validates it itself.
- `marketdata.SpreadShifts` (next to `Bar.Validate`) reports lasting changes of the
  quoted spread in ordered bars, as a pure function: it never changes, drops or
  refuses a bar. `Audit` lists them per instrument (`SpreadShifts`, a warning that
  does not affect `OK`) and `RunBacktest` adds them to `RunWarning`s (kind
  `WarnSpreadShift`), from the range plus its warm-up. The rule and thresholds are in
  the Users Guide, "Spread shifts".
- Suspect observations (#841, ADR-090 section 12): `marketdata/service.Suspects` judges
  bars of an OANDA quote series (few quotes, flat or repeated bid and ask) as a pure
  function; `service.Audit` runs it on the bars it already loaded and fills
  `InstrumentAudit.Suspect` or `SuspectNotJudged` and `AuditSummary.Suspect`
  (`service/suspect.go`; the types are aliased there for the transport), and
  `cmd/trader/suspect.go` prints them. A flag or a failed check never changes `OK`
  or the exit code. The Users Guide, "Suspect observations", has the reading.
- `Bar.Instrument` names a bar. Readers set it from the file's key; it is never a
  column of a row.
- Alpaca SIP daily bars (ADR-098, [alpaca-daily.md](alpaca-daily.md)):
  `service.DownloadAlpaca` builds `alpaca.Client` (`feed=sip`,
  `adjustment=split,dividend`, the request `end` `alpaca.FinalAfter`, 28h15m, before the retrieval, which a test holds
  equal to the `us-equity-overnight-v1` availability) and
  `alpaca.WriteRaw` rewrites every raw month of the download
  (`layout.VariantPath`: `-d1-sip-split-dividend.csv`, beside the IEX partitions).
  `service.BuildAlpaca` joins them (`alpaca.ReadRaw`), parses them as one download
  (`alpaca.Parse`) and calls `marketdata/service.BuildSeries` with `Strict`, which
  refuses bad records, an unreadable month on disk, lost bars and new gaps
  (`ErrNotPublished`) and publishes the whole series as a new version with
  `canonical.PublishVersion`, as for Stooq. The availability policy comes from the
  series' profile (`us-equity-overnight-v1` for Alpaca, `canonical.TradeAvailable`).

### Trade-series versions

Every trade-price series (Stooq and Alpaca; ADR-098) is published as immutable
versions behind one pointer, by one mechanism, `canonical.PublishVersion`:

```
<source>/versions/<SYM>/<interval>/current.json               {"version": "<id>", ...}
<source>/versions/<SYM>/<interval>/<id>/manifest.json         files and SHA-256, written last
<source>/versions/<SYM>/<interval>/<id>/YYYY/MM/<SYM>-YYYY-MM-<interval>.csv
```

`<id>` is the build time and the start of the snapshot's hash. A publication removes
the series' incomplete versions (no manifest: an earlier publication stopped part
way), writes every month into a new `<id>/`, reads each back byte for byte, writes the
manifest, and then replaces `current.json` atomically (a synced temporary file renamed
over it), only if it still names the version the build compared against
(`ErrPublishConflict` otherwise). A reader resolves the pointer once
(`canonical.Current`) and reads every month from that version (`Series.Read`,
`Series.ReadHeader`, `Series.Months`): `Load` and `InventorySeries` do, so a load that
overlaps a publication reads the version it started with, whole. A version's months are
its manifest's, and `Series.Read` checks each month's SHA-256 against the manifest
(`ErrDigest`, also `ErrMalformedData`), so a file changed after publication is never
served or compared with; `ReadHeader` does not check. No version a pointer has named is
changed or removed, so the previous one stays for the runs that used it.
`trader data rebuild` (`service.RebuildSeries`, `mdservice.Snapshot.Rebuild`) is the only
way to publish over months that cannot be read: it rebuilds from the archived snapshot
every month records (`canonical.ReadSnapshot`, `Series.RecordedSnapshots`) and publishes
through the same `PublishVersion`; a strict refresh stays fail-closed.
A series with no `current.json` is read where it was before versions,
`<source>/canonical/<SYM>/...`: OANDA always (its layout and load path are unchanged),
and a Stooq series built before versions until its next build or refresh, which
publishes its first version and leaves the old files untouched. The guarantees,
and what they do not cover (one publisher per series, no directory fsync), are in
ADR-098.

### Composed series

A composed series (ADR-100, the `composite` source) is built like the others, from a
snapshot, but its snapshot is made by Trader: `mdservice.Compose` loads two published
series whole (`Load`), checks them against the reviewed rule in
`mdservice.compositions` (the cutover, the level and return tolerances, the level window,
the reviewed discrepancies and whether a later one refuses or is recorded; the funds of
`usFunds` and the stocks of `usStocks`, NVDA, share one rule), rebases the earlier one (`RebaseCloseRatioV1`) and writes the composed
bars as a `composite-v1` snapshot, deterministic for the same inputs. `BuildSeries`
archives and publishes it like any snapshot, recording the `canonical.Composition`
(both inputs' snapshots and versions, the cutover, the factor) in every month's meta,
and `mdservice.ParseComposite` reads it back for `trader data rebuild`.
`service.BuildComposite` composes; `service.RefreshComposite` downloads and builds
Alpaca first. A rule is per instrument and interval and changes only by review; the
fixtures in `marketdata/service/compose_test.go` replace it with a small one
(`withRule`).

## The engine

The root package runs on `marketdata.Bar` and replays `marketdata.Series` values
that a reader (`Load`) has already loaded; it has no series type of its own and
opens no file, resolves no path and knows no provider. Prices are read through
`Bar.OHLC()` (mid first). The scenario files in `testdata/emax` are read into a
`Series` (source `synthetic`) as mid.

`backtest.runSeries` replays one or more series on one trader with one shared
account and broker (`replay.go`, `backtest.go`):

- A run has one interval; series of different intervals are refused. Series are of
  different instruments, and an empty series contributes nothing.
- `mergedBars` orders bars by their stored `AvailableAt`, then by instrument name,
  so the order does not depend on the order of the series. `AvailableAt` is never
  recomputed from the opening time or the interval, and an opening time never
  authorises early delivery.
- `frames` groups the bars with the same `AvailableAt`: one group per distinct
  instant, holding only fresh bars. An instrument with no bar at that instant is
  absent; nothing is forward-filled or reused.
- Per group the trader advances the broker through the whole group, then calls
  `strategy.onBars(ctx, bars)` once with the whole fresh group (instrument order).
  The strategy sees every bar of the group before any of its orders is submitted;
  the trader then submits the returned orders in order. `eachBar` adapts a decision
  made one bar at a time (`emax`, `emaxEach`). A single-instrument run is the same
  path with one-bar groups. `backtest.run` keeps the per-bar access the research
  tests and studies use.
- `backtest.runSeries` validates every series (`marketdata.Series.Validate`) before
  replaying; `mergedBars` trusts its input and checks only what the merge needs.
- `trader.RunSeries(ctx, name, series...)` is the engine's entry for series a reader
  loaded: it works on copies, normalizes instrument keys, refuses an instrument it
  has no market for, runs EMAX on each instrument with the scenarios' fixed
  settings and returns a `Result` (`Write` prints the summary, `Summary` has the numbers).
  The engine opens no file; `RunSeriesWith` takes an `io.Writer` for the journal, which
  `order.record` feeds (`journal.go`; only `service.RunBacktest` journals every run, a direct
  `RunSeries` call writes one only if given a writer) so every order transition of every order,
  the broker's exits included, is written as it happens. `service.RunBacktest` is the
  application service that joins the two and journals every run: it makes the RunID
  and the run directory (`internal/results`, the one package that opens those files),
  records `trader.RunSettingsWith` of the source and research policy it resolved (read from a broker and
  account built as the run builds its own; `trader.RunSettings()` is an FX run's), with
  that source as `settings.source`, and `trader.RunEvidence` of a research-only run
  (ADR-099), in `run.json`, with `trader_version`, which comes from the caller
  (`BacktestRequest.Version`, `unknown` when empty; `cmd/trader` passes `version()`,
  and `service` reads no build information),
  then `LoadSeries` (the market-data service's policy for missing, bad and stale
  months), then `RunSeriesWith`, then finalizes `run.json`; `trader backtest` only
  parses flags and prints. `RunOptions.Remote` swaps the built-in strategy
  for a strategy client that connected to Trader (`strategy_remote.go`, the transport
  in package `strategy`) with everything else unchanged. `trader serve` accepts those
  clients (`strategy.ServeRuns`, one connection and one run at a time; its handler,
  `cmd/trader/strategyserver.go`, calls `service.RunBacktest` with the session as the
  strategy and `OnStart` sending the RunID); the client side is `strategy.Run`.
  `examples/emax` is the canonical client, and its parity with the built-in EMAX is
  tested (`trader_test.go`, `service/backtest_test.go`, `cmd/trader`).
- Mid prices and ticks (#667). A canonical mid is the exact midpoint of bid and
  ask, so it can sit half a tick from a whole tick (1.100005 for ticks of 0.00001).
  A bar is an observation and is never rounded (#750): `trader.RunSeries` validates
  each series and passes every bar whole (bid, ask, mid, trade) to the broker and
  the strategy, local or remote. Only order prices are rounded, by one helper,
  `market.executable`, against the order (a buy up, a sell down): fills
  (`broker.fill`), a market open's decision reference (`trader.priceAtDecision`)
  and trailing-stop levels (`broker.trailStops`). A strategy's own order prices
  must already be whole ticks (`market.checkOrderPrices`); EMAX rounds a stop
  derived from an off-tick close away from the entry. On a quoted bar every order
  reads its side of the bar's own `Bid`/`Ask` (#761): `account.side` says whether it
  buys, `seriesFor` (`prices.go`) picks the ask for a buy and the bid for a sell, and
  the same choice gives a market open's sizing reference (`trader.closeOf`) and a
  margin closeout's price (`broker.enforceMargin`). Marks stay on `Bar.OHLC()`.
- Warm-up. `trader.RunSeries` takes `tradeFrom`: a bar that opens before it is a
  warm-up bar, shown to a strategy that implements `warmer` only to prefill its
  indicators (EMAX feeds its EMAs, takes no position, places no order), never
  replayed on the broker and not counted. After the warm-up EMAX finds its EMAs
  seeded, so it trades the trend as it stands. `service.RunBacktest` supplies the
  bars of the UTC month before `From` when they can be loaded: it uses the loader
  and the run's `AllowBad`, treats a missing month as simply absent, and runs an
  instrument without warm-up (logged) when its earlier months are stale or bad.
  Only the traded range is strict: an unexplained gap in the warm-up, or across the
  start of the range, is a warning, and the run completes (#869). The range and the warm-up are two loads, so a
  warm-up whose data description (`SeriesData`, snapshot fingerprint included)
  differs from the range's fails the run with `ErrDataChanged`: data published
  between the reads never mix into one run. `run.json`'s `data` records the warm-up
  bars too. A remote strategy is a `warmer` too: each
  warm-up group is sent over the same connection as `{"bars":..., "events":[],
  "warmup":true}` (`Client.Warm`), the client's `strategy.WithWarmup` function learns
  from it, and it answers with no orders; an order in that answer fails the run.
- Gaps. `Series.Gaps` reaches the replay through `gapRevealer` (`replay.go`), the one
  place the engine reads it. Its cursor passes over every selected bar of a series,
  warm-up bars included, whatever the strategy, and attaches each gap to the first bar
  for its instrument with `Time >= End`, the first bar included, so a gap before it is
  attached to it (the entry rule, #849, uses that); a gap with no bar after it is
  attached to nothing. A gap on a warm-up first bar belongs to that warm-up bar, not to a
  live frame. `frame.gaps` is that record for the live bars, the same
  for every strategy (it is what the entry rule, #849, and the exposure step read); `frame.told` is the
  part a strategy that implements the unexported optional `gapAware` (`onGaps`) is told:
  gaps that follow a bar it was given (never one before its first bar). In
  `trader.onFrame` the order is: broker, then `onGaps`, then feedback, then the bars. In
  the broker, `cancelAcrossGaps` runs right after the frame checks, before expiry and
  fills: for each gap in `frame.gaps` it cancels, with `cancelWhere`, the opens of that
  instrument whose `decidedAt` (the availability of the frame the strategy saw, stamped
  by `trader.onFrame`) is before the gap's End, so the cancelled event reaches the
  strategy's feedback in the same frame. The rule never cancels a close, or a stop or
  target a fill placed. A frame the broker refuses tells it nothing, and
  the callback cannot influence the frame's execution; it gets borrowed, read-only gaps,
  only updates the strategy's own state and orders come from `onBars`. The gaps of a
  warm-up bar are told before `warm`. EMAX calls `NoteGap` on its EMAs and, when a gap
  is told while an opposite open is pending, treats the signal as used and sends no open
  (`emax.onGaps`). A remote strategy implements `gapAware` too
  (`remoteStrategy.onGaps`): it has `strategy.Client` send the gaps with the next message,
  the one with the bars that close them, but only when the worker's run request asked
  (`RunRequest.Gaps`, carried by `BacktestRequest.RemoteGaps` and
  `RunOptions.RemoteGaps`). A strategy that is not told, because it does not implement
  `gapAware` or did not ask, has its entries cancelled by the broker like any other, and
  sees the cancelled event. The scanner, the ATR study and
  `backtest.run` take bare bars and are not told and have no broker rule to apply.
  `NoteGap` alone changes no value and no trade. The rule does, for a run that crosses a
  gap with an entry waiting or an EMAX flip half done, and any run that lists a gap records
  the rule and its count. Do not read `Series.Gaps` elsewhere in the engine.
- Exposure. `trader.noteClosed` (`exposure.go`) keeps each traded frame's `frame.gaps`
  with the closing bar's opening time once the broker accepted the frame, and
  `runSeriesFrom` stores `gapRevealer.counts` (every gap of the run, the warm-up's too)
  and `gapRevealer.unclosed` (the gaps after an instrument's last bar) in the trader: the
  only readers of `Series.Gaps` in the replay stay in `replay.go`. After the run
  `trader.missing` decides, for each trade and open position, `entry` (the open was decided
  before the gap's `End` and the gap closed on or before the entry bar; since the entry
  rule, #849, cancels such an open, it is a check that no entry crossed a gap and a field
  of older records, and in a new run it never fires), `holding` (closed
  after the entry bar, up to the exit bar), `exit` (closed on the exit bar) and `signal`
  (`order.gapSignal`: EMAX combines the EMA marks at the crossover, kept in `pendingSpan`,
  and at the order; `trade.openOrder` finds the order), and `Summary.Missing` carries only
  the affected ones (ADR-090 section 11 has the definitions and the cases beside the
  boundaries). The report reads and changes no fill or money (the entry rule, #849, is the
  broker's, not the report's), and `missing` is nil, so absent from the summary and its
  text, when no series lists a gap. A strategy other than `emaxEach` does
  not report a signal: `signal_known` is false. `cmd/trader`'s `wireSummary` cuts the
  result message to a strategy client to 1000 rows of each list; nothing else does.

## Tests

- Every new or changed function has tests, including error and boundary cases.
- One test file per source file, named after it; cross-file tests and shared helpers
  in `<package>_test.go` (rules in [ai-skills.org](workflows/ai-skills.org)).
- Tests never touch `/srv/data`: each package that uses the store has
  `func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }`, and tests that
  write call `storetest.Root(t)` for a fresh temporary root.
- Fixtures: shared ones in the root `testdata/`, package ones in the package's
  `testdata/` ([testing architecture](arch/testing.md)).
- `make check` before every pull request, and the EMAX summaries unchanged
  (`go run ./cmd/trader 2>/dev/null | md5sum` prints
  `94b6850539868a8b8a0edc9618cce9e6`).

## Adding things

- **A command:** a file in `cmd/trader` that resolves options and calls a service;
  import nothing but the service, the store and logging, and add the import-guard
  test (see `build_test.go`).
- **A provider capability:** in `provider/<name>`; map to the public model and add
  nothing domain-specific. Wire it in an application service.
- **A domain rule:** in the domain service, with a test per rule.
- **A file format or path:** a new version name and a rebuild, never a silent
  change; paths come from `layout`.
- **An ADR:** one decision per record; do not edit an accepted ADR silently, add an
  amendment or a new record.
