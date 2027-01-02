# Market-data REST API

An HTTP API over Trader's canonical historical bars (#680) and its corpus
manifest (#806), for programs
such as `investor` that need the data without reading Trader's files, importing its
packages or talking to a provider. It is a transport only: the same
`service.ReadBars` the rest of Trader uses reads the canonical files (and, for the
[coverage state](#coverage-state), the raw files they were built from), and nothing is
fetched from a provider when you read bars. Getting new history into Trader is the
enrolled series' refresh ([below](#enrolled-series-and-refresh), ADR-101), or `trader
data download` and `build` by hand.

```sh
trader serve                                  # listens on 127.0.0.1:8123
trader serve --listen 127.0.0.1:9000 --data-root /srv/data
```

## Request

`GET /v1/marketdata/bars`

| Parameter | Required | Meaning |
|---|---|---|
| `instrument` | yes | `EURUSD`; case-insensitive |
| `interval` | yes | `h1` or `d1` |
| `from` | yes | start, **inclusive**, by the bar's *opening* time. RFC 3339 (any offset is converted to UTC) or a `YYYY-MM-DD` UTC date |
| `to` | yes | end, **exclusive**, by opening time; same formats |
| `source` | no | where the bars come from: `oanda`, `stooq`, `alpaca` or `composite`; without it, the instrument's default source (see [Default source](#default-source)). The last three have `d1` trade bars of US funds and NVDA only (see [Trade-price data](#trade-price-data)) |
| `limit` | no | page size, 1 to 10000, default 1000 |
| `cursor` | no | `next_cursor` of the previous page; keep every other parameter (except `limit`) the same |
| `as_of` | no | RFC 3339; keep only the bars that were available at that instant (see Look-ahead) |
| `partial` | no | `true` (default) serves what exists and describes what is missing; `false` is strict |
| `session` | no | `regular` (default) or `as_recorded`, a diagnostic (see [Regular session](#regular-session)) |
| `switch` | no | continuous futures only: `expiry-week-monday-v1` (default) (see [Continuous futures series](#continuous-futures-series)) |
| `adjustment` | no | continuous futures only: `forward-additive-v1` (default) or `none` |

An unknown or repeated parameter is a `400`, so a typo is never silently ignored.

## Response

```json
{
  "source": "oanda",
  "instrument": "EURUSD",
  "interval": "h1",
  "from": "2024-05-20T00:00:00Z",
  "to": "2024-05-21T00:00:00Z",
  "session": "regular",
  "bars": [
    {
      "time": "2024-05-20T00:00:00Z",
      "available_at": "2024-05-20T01:00:00Z",
      "volume": 1724,
      "bid":  {"open": "1.08719", "high": "1.08765", "low": "1.08683", "close": "1.08744"},
      "ask":  {"open": "1.08734", "high": "1.08780", "low": "1.08698", "close": "1.08760"},
      "mid":  {"open": "1.087265", "high": "1.087725", "low": "1.086905", "close": "1.08752"}
    }
  ],
  "next_cursor": "eyJ2IjoxLC...",
  "coverage": {
    "from": "2024-05-20T00:00:00Z",
    "complete": true,
    "summary": {"months": 1, "loaded": 1, "bad": 0, "missing": 0, "stale": 0,
                "gaps_unexplained": 0, "gaps_known_hole": 0, "gaps_known_closure": 0},
    "months": [],
    "gaps": []
  }
}
```

- **Times** are RFC 3339 UTC with a `Z`. **Prices** are exact decimal strings (never
  floating point); a mid between two ticks can have a sixth decimal. A price basis a bar
  does not have (`bid`, `ask`, `mid`, `trade`) is left out.
- **`time` is when the bar opens; `available_at` is the earliest instant you may use the
  completed bar.** A forming candle is never served as a bar.
- Bars are ordered by `time` ascending, with no duplicates. `next_cursor` is absent on
  the last page. Treat the cursor as an opaque string.
- Nothing provider-specific appears: no credentials, no provider records, no provider
  identifiers beyond the plain source name.

## Trade-price data

`source=stooq` serves daily **trade** bars of US funds and the stock NVDA (ADR-095; [how to build them](stooq-daily.md)).
Each bar has `trade` and no `bid`, `ask` or `mid`. `time` is 09:30 New York and
`available_at` the scheduled close, 16:00 or 13:00 on an early close; before 2009-03-01
it is 15 minutes later (16:15 or 13:15), when these funds stopped trading then. `volume` counts
shares. The response also carries:

```json
"data": {
  "price_basis": "trade", "currency": "USD", "volume_unit": "shares",
  "adjustment": "total-return", "adjustment_evidence": "observed",
  "availability_policy": "us-equity-close-v2", "calendar": "us-equity-calendar-v3",
  "snapshot_fingerprint": "sha256:54b6...ee6b", "snapshot_as_of": "2026-09-10",
  "version": "20261207T170252.303206874Z-54b64bba890d"
}
```

`adjustment_evidence` says how the adjustment is known: `observed` (compared; Stooq and
`composite` SPY and QQQ, composite QQQ's being its Stooq history's), `documented` (stated
by the source; Alpaca) or `unverified` (not checked for this series; the other funds'
and NVDA's Stooq and `composite` series).

### Default source

A request with no `source` reads each instrument from its default (#821): for a US fund
or NVDA the first of `composite`, `alpaca` and `stooq` that Trader supports for it, so every
supported fund reads `composite` (#878); a pair reads `oanda`. There is no fallback to
another source: until a fund's composite is built, a request with no `source` finds
nothing, so name `alpaca` or `stooq`. A `404 no_data` message names the source read.

**Stooq history of QQQ already on disk** is read with `source=stooq` (CLI:
`--source stooq`) until composite QQQ is built (`trader data build --source composite`,
from published Stooq and Alpaca series; downloading alone publishes nothing). Alpaca's
history starts in 2016, so `source=alpaca` has no earlier bars.

`version` is the published version of the series the page was read from (ADR-098):
every bar of one response comes from that one version. It is absent for a series read
where it was before versions.

The prices are dividend-adjusted (see `adjustment_evidence` above for how far that is
established): they are not what traded on the day and are rewritten by later dividends.
A series is one snapshot. Check that every page has the same
`snapshot_fingerprint`; a rebuild between two requests changes it. Weekends and listed
exchange closures are not gaps; any other missing session is an `unexplained` gap.
`data` is absent for `oanda`.

`source=alpaca` serves the same symbols' daily trade bars from Alpaca's consolidated (SIP) feed
(ADR-098; [how to download and build them](alpaca-daily.md)). They are like Stooq's, with
two differences: `available_at` is 04:15 New York on the next day (`"availability_policy":
"us-equity-overnight-v1"`), after the overnight session that follows the bar's date and the
free feed's 15-minute delay, and
`data` names the feed, `"feed": "sip"`. The adjustment is `total-return`, `documented`
(Alpaca's `adjustment=split,dividend`).

`source=composite` serves a fund's or NVDA's daily series composed from the two (ADR-100): Stooq's
bars before the cutover, 2022-07-05, rebased onto Alpaca's prices, and Alpaca's SIP bars
from it on. A composite is published only if the two series pass the checks of its
composition rule. SPY's rule is stricter than the one for the other funds and NVDA, under which
later differences between the two are recorded and not refused (ADR-100 section 12). NVDA's
overlap and composition check have not yet been run on real data, so whether its composite can
be published is unknown ([NVDA](stooq-daily.md#nvda-892)). Every bar is available as Alpaca's are (`us-equity-overnight-v1`); the
adjustment is `total-return`: `observed` for SPY (established by comparing the two over
their overlap) and QQQ (as its Stooq history's), `unverified` for the other funds and NVDA. `data` adds the composition, the identity of the series beyond its own
snapshot:

```json
"composition": {
  "cutover": "2022-07-05",
  "before": {"source": "stooq", "snapshot": "sha256:54b6...ee6b", "version": "20261208T032121.335425356Z-54b64bba890d"},
  "from": {"source": "alpaca", "feed": "sip", "snapshot": "sha256:d647...475e", "version": "20261207T171023.434073024Z-d6472a92a46c"},
  "rebase": "before-ohlc-times-close-ratio-at-cutover-v1",
  "factor": "0.98363647"
}
```

`factor` is what every Stooq price was multiplied by. A session either provider lacks is
a gap (Stooq's 2011-02-17, a `known_hole`, is one); nothing fills it from the other.

## Regular session

By default a read of FX (`oanda`) bars is of the **regular session**: a bar that opens
from Friday 17:00 (inclusive) to Sunday 17:00 (exclusive) in `America/New_York` is left
out. The rule follows New York time, so in UTC it moves with daylight saving time, and
the Sunday 17:00 reopening bar stays. It applies to `h1` and `d1`. It excludes the weekly
close only: year-end holiday hours are served as they are (they are still reported as
`closure` gaps when bars are missing in them).

`session=as_recorded` serves every observation the canonical files hold, for diagnosis.
Nothing is deleted or changed by either selection, and no bar is shifted or filled. The
response's `session` names the selection, `source` and `from`/`to` say what it was read
from, and `coverage.summary.excluded_bars` counts what was left out from `coverage.from`
to `to` (the whole range on the first page, only what remains on a later one), whatever
`as_of`. Trade-price sources
(`stooq`, `alpaca`, `composite`) hold exchange sessions only, so the two selections are the
same for them.

## Continuous futures series

`instrument=ES` or `instrument=MES`, with `source=databento` or no `source`, reads the
contracts of that root joined when read (ADR-104). Nothing is stored for it.
`interval` is `h1` or `d1`. A dated contract, such as `ESH2024`, is read as before.

Two choices are made per request, each on its own:

- `switch`, which contract is active. `expiry-week-monday-v1`: the next quarterly
  contract from the session of the Monday of the expiring contract's expiry week
  (the first trade date after it, when that is a holiday), opening 18:00 New York
  the evening before.
- `adjustment`, the prices given for indicators. `forward-additive-v1` subtracts
  from each contract the sum of the roll offsets from the series' first contract;
  `none` gives actual prices. A roll's offset is the new close minus the old close
  in the latest hour both have in the trade date before the switch. It is available
  when the last expected hour of that date is.

Another value, or either parameter on any other series, is `400 invalid_request`.

The series starts with the March 2024 contract (`ESH2024`, `MESH2024`) from trade
date 2023-12-11, whatever else is held: rolls before 2024 have not been checked
against data, so none is applied. Time before it is not judged (the coverage state
is `unknown`). That contract is also where forward adjustment counts from, so
acquiring older history does not move the levels.

Each bar has two more fields: `contract`, the dated contract it is of, and
`adjusted`, its prices for indicators. `trade` stays that contract's **actual**
prices: take fills and profit from those, never from `adjusted`. The response has
`continuity`, which describes the whole range and is the same on every page **as
long as the data is not rebuilt between requests**. A cursor does not pin it:
compare `continuity.fingerprint` between pages, and start again if it changes.

```json
"continuity": {
  "root": "ES",
  "switch": "expiry-week-monday-v1",
  "adjustment": "forward-additive-v1",
  "first_contract": "ESH2024",
  "contracts": [
    {"symbol": "ESH2024", "version": "...", "snapshot_fingerprint": "sha256:...",
     "hourly_version": "...", "cumulative_offset": "0"},
    {"symbol": "ESM2024", "version": "...", "snapshot_fingerprint": "sha256:...",
     "hourly_version": "...", "cumulative_offset": "64.25"}
  ],
  "rolls": [
    {"trade_date": "2024-03-11", "switch_at": "2024-03-10T22:00:00Z", "from": "ESH2024", "to": "ESM2024",
     "offset": {"measured_at": "2024-03-08T21:00:00Z", "from_close": "5132", "to_close": "5196.25",
                "difference": "64.25", "available_at": "2024-03-08T22:00:00Z"}}
  ],
  "fingerprint": "sha256:..."
}
```

A roll has no `offset` with `none`, before the offset is available at `as_of`, or
when no bar of the read needs it and it cannot be taken. `data.snapshot_fingerprint`
is `continuity.fingerprint`.

A contract with no bar due by `as_of` is not read: it is in no verdict and no
provenance, though its roll's date is listed.

Coverage judges each contract only while it is active: a gap names its `instrument`
and is never filled from another contract, and a contract not held is missing.
Missing bars at the ends are gaps too, so there is no `missing_tail`. Unlike a
single series, `complete` counts only what was due by `as_of`. A forward-adjusted
read that needs an offset when the two contracts share no hour is
`422 no_roll_offset`.

## Pages never repeat or skip

Follow `next_cursor` until it is absent. The same request always returns the same
bars, and the pages together are exactly the whole range. A cursor only works with the
query it came from (`instrument`, `interval`, `from`, `to`, `as_of`, `partial`, `session`,
`switch`, `adjustment`; `limit` may change); anything else is a `400`. A cursor issued before the session
selection existed is also a `400 invalid_cursor`: restart the query without a cursor.

## Coverage: missing data is never hidden

`partial=true` is the default, so a request is answered with the data that exists
**and says what does not**. `coverage` tells you:

- `from`: where the window this `coverage` describes starts (UTC): the response's `from` on
  the first page, and later on a continuation page, whose coverage describes only what remains.
  A saved page is therefore a whole export only if it has no `next_cursor` **and** its
  `coverage.from` equals the response `from`; the final page of a longer read, saved on its own,
  does not (`barclient.Decode` refuses it, below). Responses written before this field existed
  lack it and cannot show that they are whole.
- `complete`: `true` when no month is bad, missing or stale and no bars are missing that
  nothing explains, inside the series or after its last bar. It describes the range **from this page's start to `to`**: the first
  page describes the whole range, a later page only what remains.
- `summary`: counts of months by state and of gaps by kind, and `excluded_bars`
  (see [Regular session](#regular-session)).
- `inputs`: for FX (`oanda`) data, the canonical months read from `coverage.from` to `to`,
  which the bars and `excluded_bars` come from: `year`, `month` (1 to 12),
  `raw_fingerprint`, `builder_version`, `validator_version` and `availability_policy`,
  as the month's file records them. Together with the response's `source`, `instrument`
  and `interval` they identify each partition's inputs: the raw bytes it was built from
  and the rules applied. They are not a digest of the canonical file. A month that was
  not used (missing or stale) is not listed. Trade-price data is identified by `data`
  instead. A change of a month's entry between two reads means it was rebuilt.
- `months`: the months overlapping this page that are not fully loaded, each with its
  `state`: `bad` (the month has bad records; its good bars are served), `missing` (no
  canonical file), or `stale` (a file from another build; it is never served).
- `gaps`: the runs of missing bars that **start in this page**, each with `kind`,
  `start`, `end` (exclusive) and `bars`. Kinds: `closure` (a year-end holiday),
  `known_hole` (bars the provider does not have, on a reviewed list) and `unexplained`.
  Weekends are not reported. Closures and known holes are explained and still
  `complete`; an `unexplained` gap, or a bad, missing or stale month, makes it
  `complete: false`. Every gap appears on exactly one page.
- `missing_tail`: bars expected after the last observed one are not a gap. When there are
  any, the **last page** has `"missing_tail": {"last_bar": "...", "bars": N}` (`last_bar` is
  `null` when the range has no bar), every page has `summary.tail_missing_bars`, and
  `complete` is `false`. Both are absent otherwise. A bar is expected when it opens before
  `to`, the market calendar has it (not a weekend, closure or known hole) and it is
  available now, or by `as_of` if that is earlier.

With `partial=false` an incomplete range is refused (`422 incomplete`, below) instead of
served, with the same `coverage` in the error.

## Coverage state

`coverage.qualification` says how qualified the data of a selection is. `trader data audit`
(per instrument), the [corpus manifest](#corpus-manifest) (per dataset) and this endpoint (per
page) report the same object, computed by one rule. `barclient` gives each page's as served,
and [combines them](#go-client) for a read of several pages:

```json
"qualification": {"state": "incomplete", "invalid_months": 0, "unexplained_bars": 3,
                  "unknown_months": 0, "known_hole_bars": 22,
                  "validated_at": "2026-12-24T10:00:12Z"}
```

| `state` | Meaning |
|---|---|
| `invalid` | data fails validity requirements: a month with bad records or an unreadable file, months that are not one series, or an OANDA month that disagrees with its raw (or whose raw cannot be read) |
| `incomplete` | expected bars are missing and nothing explains them |
| `unknown` | the evidence is insufficient: no data held for the selection, a month whose file is from another build, a date the calendar does not cover, or an OANDA month with no raw to check it against, or one with [no recorded validation](#recorded-validation) of the file read |
| `qualified` | the only expected bars missing are on the reviewed list of known provider holes |
| `complete` | every expected bar of the selection is present |

**Precedence** is the order of the table: when several apply, the first one is the state.
The counts keep the rest, so the example above is `incomplete` although it also has known
holes. A proven defect is stated even when part of the selection cannot be judged, and
what cannot be judged prevents `qualified` and `complete`.

- **Selection.** The bars opening in `[from, to)` that the market calendar expects and
  that are available now. On this endpoint the state describes the same window as
  `complete`: the first page the whole range, a later page what remains. With `as_of` it
  [judges only what was due by then](#the-state-as-of-an-earlier-time).
- **Not missing.** Weekends, year-end holiday closures and exchange holidays are scheduled
  closures; bars the [regular session](#regular-session) leaves out are a policy exclusion.
  Neither changes the state. They stay visible as `closure` gaps and
  `summary.excluded_bars`.
- **Counts.** `invalid_months` and `unknown_months` count UTC months. `unexplained_bars`
  and `known_hole_bars` count bars before the first observed bar, between bars and after
  the last. No bar is judged missing, or a known hole, inside a month of another build.
  A month in which a session could open in the selection on a date the calendar does not
  cover counts as unknown, and the rest is still judged.
- **Month granularity.** A month with bad records makes any selection that touches it
  `invalid`, even one that does not include the bad record's time, and even when the
  month is also from another build.
- **Raw cross-check.** Each loaded OANDA month of the selection is judged by its
  [recorded validation](#recorded-validation) against its raw partition, so each page of
  this endpoint, `trader data audit` and the manifest give the same state for the same
  selection (`barclient`'s state for several pages is [combined](#go-client)). A raw problem
  is reported in the state only: the bars, `complete`, `partial=false` and the response
  status do not change. `coverage.months` does not name the month that disagrees;
  `trader data audit` does. `audit --sample N` limits what the
  audit lists under `raw` and fails on, not the state. Trade-price series have no raw
  partitions.
- **`validated_at`** is when the raw evidence was recorded, UTC: for several months, the
  oldest. The months counted are those judged against raw: the ones that read clean
  (loaded) and are not ignored by `as_of`. Bad, stale and missing months are stated from
  the canonical data alone, so they neither give a time nor take one away. It is absent
  when any month counted has no record of the file read, when none is counted, and for
  trade-price series. It is how old the evidence is, not how fresh the data is.
- **Refusals.** `404 no_data`, `422 incomplete` and `422 mixed_series` carry the state too, in
  their `coverage`. For `mixed_series` it is `invalid`; `complete` is
  `false` and the summary and lists are defaults, which describe nothing.
- **Cost.** A read opens no raw file: it reads the series' small record and compares it
  with the canonical files it loaded anyway. On synthetic EURUSD H1 data on one machine,
  `ReadBars` took 1.2 ms for one month, 0.55 s for ten years in 7 pages (`limit=10000`)
  and 4.8 s in 63 pages (`limit=1000`); checking raw on every read took 2.1 ms, 1.13 s
  and 9.5 s. For long ranges still use a large `limit`.
- **Freshness and warnings are separate.** How recent a series is (`freshness`) and quality
  warnings such as `spread_shifts` never change the state.
- **Manifest.** Bars are judged missing from a dataset's first observed bar to its last, and
  validity over every canonical month it holds, months outside those bars included; how far it reaches is `freshness`. A dataset with no bar to judge is `unknown`,
  unless a month it holds has only bad records or cannot be read, which is `invalid`.
  It matches the other interfaces for a selection with those bounds when every month held
  lies within them.
- `--allow-bad` and `--allow-missing` decide whether an audit passes, not what the state is.

### Recorded validation

Stored data is validated against raw once, and again when it changes, not on every read
(the checks of `trader data verify`). The result of each month, its time and the SHA-256
fingerprints of the raw and canonical files checked are recorded in
`<data root>/oanda/validation`.

- `trader data refresh` and `trader data build` record the months they write.
- `trader data verify --sweep` validates every month held that needs it; the nightly
  systemd unit runs it after the refresh ([Users Guide](UsersGuide.md#validating-the-stored-data)).
- Each entry carries a checksum of its contents. One that is missing or does not match is
  no record: the month is `unknown` and the next sweep checks it again. It guards against
  accidental corruption, not forgery.
- Before a month with a recorded pass is checked again, the pass is withdrawn, so a check
  that finds a mismatch and cannot save it does not leave the pass readable. The month is
  `unknown` while it is checked, and stays so if the result cannot be saved or the run is
  cancelled. If the pass cannot be withdrawn (the record cannot be written at all), the
  month is **not checked**, the attempt fails, and the old pass stays with its old
  `validated_at`.
- A failed validation of newly built or refreshed data is recorded and reads `invalid`;
  the build or refresh itself still succeeds. Only a failure to record fails it.
- A record speaks only of the canonical file it names. A month never validated, or
  published again since, is `unknown` until it is validated; a failed validation is
  `invalid`.
- **A raw file changed without a rebuild is not noticed until the next sweep.**
  `validated_at` shows how old the evidence is.
- **After upgrading, every OANDA month is `unknown`** (unless something else makes the
  selection `invalid` or `incomplete`) until the first sweep has run.

### The state as of an earlier time

When `as_of` is earlier than now, `qualification` judges only what was due by it, on every
page, so the same `as_of` gives the same state for every `to` after it, except when the
load itself is refused or fails (below):

- a missing bar, unexplained or a known hole, counts only if it would have been available
  by `as_of`, wherever it lies; of a gap spanning `as_of` only the bars due by then count;
- months starting after `as_of` are ignored, whether bad, stale, missing or in
  disagreement with their raw. The month containing `as_of` counts.

A selection with no month starting by `as_of` is `unknown`. Two limits:

- **Bad records count by month.** A bad record on January 25 still makes January `invalid`
  for an `as_of` of January 10, and so does a disagreement with the raw anywhere in the
  month.
- **Today's files are judged.** The archive keeps no history of itself, so the state is not
  necessarily what Trader would have reported on that date.

Only the state follows this rule. `complete`, `partial=false`, `summary`, `months` and
`gaps` still count and list what lies later than `as_of`, so a strict replay can be
refused for a later gap. Without `as_of`, or with one that is not earlier than now,
nothing is left out. The audit and the manifest take no `as_of`.

The load comes before the state, so a month starting after `as_of` still counts when it
stops the load:

- months that are not one series are refused (`422 mixed_series`, state `invalid`), even if
  only a later month differs. This is intended
  ([#863](https://github.com/rustyeddy/trader/issues/863)): the replay gets a refusal, not
  misleading bars;
- a file that cannot be read because of an I/O error fails the whole read
  (`500 internal`, no state). A malformed file is different: it is an unreadable month,
  and a later one is ignored.

Setting `to` to `as_of` keeps later months out of the load. It does not cut the month
containing `as_of`: bad records count by month, so one later in a month already in the
range still makes `complete` false and can refuse a strict read.

Examples, for `EURUSD` `h1` over one Tuesday:

| What is held | `state` | `complete` |
|---|---|---|
| every hour | `complete` | `true` |
| every hour but 10:00 | `incomplete` | `false` |
| every hour from 02:00 on, asked from 00:00 | `incomplete` | `true` |
| nothing for the month | `unknown` | (`404 no_data`) |
| a forming candle at 10:00, kept as a bad record | `invalid` | `false` |

### Migrating from `complete`

`coverage.complete` and `partial=false` are unchanged, and so is `audit`'s `ok`. The new
object is added beside them; `manifest_version` stays `1`. Two exceptions:

- A bars read whose tail runs past the dates the calendar covers was a `500 internal`. It
  is now served with `complete: false`, or refused with `422 incomplete` when
  `partial=false`.
- The manifest's `validation` covers every canonical month held. A month of only bad
  records, or an unreadable one, before the first bar or after the last was left out of it,
  and now fails it. A dataset with no readable bar still has no `validation`; its
  `qualification` alone says `invalid`.

`complete: true` is not the same claim as `state: "complete"`:

- known provider holes are `complete: true` and `qualified`;
- bars missing before the first observed bar do not affect `complete`, and are
  `incomplete`.

A consumer that needs every expected bar should test `state == "complete"`. One that
accepted `complete: true` and wants the same tolerance for known holes should accept
`complete` and `qualified`, and decide what to do with data that now reads as
`incomplete` because its range starts before the data does. Treat a response with no
`qualification` (an older server, or a saved export) as `unknown`; do not derive it from
`complete`.

## Look-ahead

`from` and `to` select by **opening** time, so the last bar of a range can open before
`to` and only become available after it. To replay history without look-ahead, pass
`as_of`: only bars with `available_at <= as_of` are returned, and the
[coverage state](#the-state-as-of-an-earlier-time) judges only what was due by then. The
rest of `coverage` describes the whole range.

## Corpus manifest

`GET /v1/marketdata/manifest`

Every dataset Trader holds under the data root, enrolled or not, with its properties,
coverage, freshness and validation (#806). It takes no parameter (any parameter is a
`400`) and returns exactly the JSON that `trader data manifest --format json` prints for
the same data root and time. It reads only, and fetches nothing from a provider.

```json
{
  "manifest_version": 1,
  "as_of": "2026-12-08T23:25:48Z",
  "datasets": [
    {
      "source": "alpaca", "feed": "sip", "instrument": "SPY", "interval": "d1",
      "state": "behind",
      "qualification": {"state": "complete", "invalid_months": 0, "unexplained_bars": 0,
                        "unknown_months": 0, "known_hole_bars": 0},
      "data": {"price_basis": "trade", "currency": "USD", "volume_unit": "shares",
               "adjustment": "total-return", "adjustment_evidence": "documented",
               "availability_policy": "us-equity-overnight-v1", "calendar": "us-equity-calendar-v3",
               "snapshot_fingerprint": "sha256:f504...", "snapshot_as_of": "2026-12-08",
               "feed": "sip", "version": "20261208T043123.225094822Z-f5044857820a"},
      "coverage": {"first_bar": "2016-01-04T14:30:00Z", "last_bar": "2026-12-04T14:30:00Z",
                   "bars": 2747, "gaps": [], "gaps_unexplained": 0,
                   "gaps_known_closure": 0, "gaps_known_hole": 0},
      "freshness": {"state": "behind", "last_bar": "2026-12-04T14:30:00Z",
                    "latest_expected": "2026-12-07T14:30:00Z"},
      "validation": {"ok": true, "months": 132, "months_loaded": 132, "months_bad": 0,
                     "months_missing": 0, "months_stale": 0, "bad_records": 0,
                     "raw_checked": 0, "raw_verified": 0, "raw_failed": 0,
                     "raw_unverifiable": 0, "raw_findings": 0,
                     "raw_skipped": "the alpaca series is built from one snapshot, ..."}
    }
  ]
}
```

- **Order and identity.** `datasets` is sorted by `source`, `interval` (shortest first,
  none last) and `instrument`, and is `[]` for an empty data root. A dataset is one
  `source`, `instrument` and `interval`; `feed` is the provider feed the files record
  (`sip` for Alpaca), absent for a source with one feed. `interval` is `""` for raw files
  that are not bar partitions (Dukascopy ticks). `manifest_version` changes only when a
  field changes meaning or is removed; `as_of` is when freshness was judged.
- **`state`** is the series' state as `trader data summary` counts it: `current`,
  `behind`, `needs_attention`, `raw_only` or `unknown`, with `reason` for the last two
  that need one.
- **`data`** is the dataset's properties as its files record them, including the
  published snapshot fingerprint and `version`, and `composition` for the composed
  series (see [Trade-price data](#trade-price-data)). It is absent for OANDA quote data,
  whose files record none of these, and for a dataset with no canonical bar.
- **`coverage`** is the first and last bar, the bar count and the gaps inside the
  series (`closure`, `known_hole`, `unexplained`; weekends are not gaps), as `trader
  data status` and `audit` report them over the dataset's canonical months. Absent for a
  dataset with only raw files.
- **`qualification`** is the [coverage state](#coverage-state) of the data held. It is on
  every dataset; one with only raw files is `unknown`.
- **`freshness`** is the last bar against the latest bar the market's calendar and the
  dataset's availability policy expect to be available at `as_of`: `current`,
  `behind` or `unknown` (no bar, or the latest expected bar cannot be told). A weekend,
  an exchange holiday and a bar still forming are never `behind`. Trader computes it;
  clients need no calendar. It says nothing about soundness: a series can be `current`
  and fail validation.
- **`validation`** is what `trader data audit` finds over the dataset's canonical
  months, judged strictly: `ok` is false for any bad, missing or stale month, any
  unexplained gap, or a month that disagrees with its OANDA raw partition or has none
  to be checked against. It counts the months by state and the bad records (with
  `bad_reasons`), lists only the `problem_months` and `raw_problems`, counts in
  `raw_unvalidated` the months with no recorded validation of the file held (which also
  makes `ok` false), and gives
  `load_error` when the series could not be loaded. A trade-price series has no raw
  partitions; `raw_skipped` says so. The raw results are the
  [recorded validation](#recorded-validation): building the manifest opens no raw file.
- **`default`** is `true` for the dataset a read that names no source reads (a REST
  bars request, a backtest, a strategy run). See [Default source](#default-source); an instrument
  whose default source holds no data for it has no default row. A client can match an unqualified request to the `default` row without guessing.
- **`enrollment`** is reported for every dataset: its entry in the enrolled-series
  store (ADR-101). `state` is `active`, `pending` (requested and still being acquired,
  ADR-102), `inactive` (withdrawn: no longer refreshed, nothing deleted) or
  `not_enrolled`; `requested_by` names the client of a requested series, and
  `unfetched_history` the history it wants and does not hold yet; `from` is the first day of the history wanted,
  with `enrolled_at` and `withdrawn_at`. `last_refresh` is the last refresh attempt:
  `started`, `ended`, `result` (`ok`, `failed`, `skipped`, `incomplete`), `error`,
  `last_bar` and `state` after it, `cutoff`, the latest bar it aimed for, so a
  check judges the attempt against its own target rather than a later clock, and
  `run`, the refresh run that made it (systemd's `INVOCATION_ID` when the nightly unit
  ran `trader data refresh`, otherwise a generated `refresh-<time>-<hex>`), so a check
  the unit triggers can tell that run's attempts from a manual or REST run's. It is
  absent before the first attempt. An enrolled series that holds no data yet has a
  row too, `state: "unknown"`, `reason: "enrolled; no data held yet"`.

```json
"default": true,
"enrollment": {"state": "active", "from": "2005-01-03", "enrolled_at": "2026-12-09T16:00:13Z",
  "last_refresh": {"started": "2026-12-09T16:00:29Z", "ended": "2026-12-09T16:00:29Z",
    "result": "ok", "last_bar": "2026-12-09T15:00:00Z", "state": "current",
    "cutoff": "2026-12-09T15:00:00Z"}}
```

The store is read after the data, so a `last_refresh` is never older than the
publication its row describes. A row whose `last_refresh.last_bar` is later than its own
coverage (a refresh landed after that row was audited) is read again, data then store,
up to three times; if the two still disagree, its `validation.ok` is false with a
`load_error` saying so, so a check fails closed rather than certify bars the audit did
not see.

Each row describes one publication: a series is judged again after its audit, and a
row that a refresh changed in between is read again (at most three times; a series
that keeps moving is listed with `validation.load_error` saying so).

The manifest audits every dataset, so it is not instant: about 25 seconds for a data
root of some fifty OANDA `h1` and `d1` series from 2005. It therefore has its own
deadline, `trader serve --manifest-timeout` (default 5 minutes), apart from the bars'
`--request-timeout` (default 30 seconds); past it the response is `504 timeout`.
## Enrolled series and refresh

Started with `--manage-data`, the server also keeps the enrolled-series store and starts
refreshes (ADR-101), as `trader data enroll`, `withdraw` and `refresh` do. These
endpoints change the data root; without the flag they are not served (`404`).

| Method and path | Body | Answer |
|---|---|---|
| `POST /v1/marketdata/enrollments` | `{"source", "instrument", "interval", "from"}` | `201` (enrolled or reactivated) or `200` (already active from that start): `{"enrollment": {...}, "changed": true}` |
| `POST /v1/marketdata/enrollments/withdraw` | `{"source", "instrument", "interval"}` | `200`: the entry, now `inactive`. Nothing is deleted |
| `POST /v1/marketdata/refresh` | none | `202`: `{"job_id", "state": "running", "plan": {"as_of", "items": [...]}}`, once the download plan is known |
| `GET /v1/marketdata/refresh/<job_id>` | none | `200`: the job: `state` (`running`, `done`, `failed`), `started`, `ended`, `plan`, `results` and `error` |

Bodies are JSON and strict: an unknown field is `400`. A plan item is a series with its
`action` (`download`, `none`, `skip`), `state`, `last_bar`, `expected`, the window
`from` and `to`, and a `reason` when skipped. A result is a series with its `record`:
`started`, `ended`, `result` (`ok`, `failed`, `skipped`, `incomplete`), `error`, `last_bar`,
`state` and `cutoff`, the latest bar the attempt aimed for. Only one refresh runs at a time: a second `POST` while one runs, here or in
another process (the nightly timer), is `409` with the running job's id when it is this
server's. The server remembers its last twenty jobs; each series' last attempt is also
recorded in the store.

## Dataset requests

Also with `--manage-data`, a client sends its whole desired set of datasets
(ADR-102), as `trader data request` does:

| Method and path | Body | Answer |
|---|---|---|
| `POST /v1/marketdata/requests` | `{"client", "datasets": [{"source", "instrument", "interval", "from"}]}` | `202`: `{"job_id", "state", "answers"}`, once the answers are known. With `?dry_run=true`, `200`: `{"answers"}`, and nothing changes |
| `GET /v1/marketdata/requests/<job_id>` | none | `200`: the job: `kind: "request"`, `state`, `answers`, the acquisition `plan` and `results`, and once it ends `datasets`, each acquired dataset's manifest row |

`answers.datasets` has one entry per dataset: the series and `from`, its `answer`, a
`reason`, and its `enrollment` after the request.

- `available`: held and current, and its published data passes the manifest's audit.
  It is enrolled, `active`, now.
- `will_acquire`: the job downloads, builds and validates it. It is `pending` until
  that passes, then `active`: the refresh enrolls it only when its data passes the
  audit. One that fails stays `pending`, and the nightly refresh retries it. It is the
  answer for a series not held yet, or one held, valid and behind.
- `unsupported`: no source supplies it.
- `unavailable`: a source supports it but cannot supply it now, for the reason given:
  `credentials not configured for alpaca`, a historical source, or held data that
  fails the audit, which a refresh cannot repair (the reason says how). Nothing changes
  for it, and it is not withdrawn.

`datasets` must be present: an omitted or `null` list is `400 invalid_request` and
changes nothing; an explicit `[]` withdraws every series the client requested.
`answers.withdrawn` lists the client's earlier series that the set no longer holds:
`inactive` now, nothing deleted. A series enrolled by hand, or for another client, is
never changed, and enrolling a client's series by hand makes it the operator's.
History wanted before a held series' first bar is recorded as the
enrollment's `unfetched_history` (`{"from", "to"}`) and named in `reason`. `changed`
says whether the store changed. A request takes the refresh lock before changing
anything: while a refresh or another request holds it, here or in another process, the
answer is `409 refresh_running`, naming the holder, and nothing changes. The body may
be up to 1 MiB.

## Errors

Every error is `{"error": {"code": "...", "message": "..."}}`, and `no_data`,
`incomplete` and `mixed_series` also carry `coverage`.

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_parameter` | a missing, unknown, repeated or malformed parameter |
| 400 | `invalid_request` | an unsupported interval, an invalid instrument name, an empty or reversed range, a position outside the range |
| 400 | `invalid_cursor` | a cursor this API did not issue, or one that belongs to a different query |
| 401 | `unauthorized` | a token is required and missing or wrong |
| 404 | `no_data` / `not_found` | no canonical file exists for any month of the range; or no such endpoint |
| 404 | `not_enrolled` | withdraw of a series that is not enrolled |
| 405 | `method_not_allowed` | a method the endpoint does not take (bars take only `GET`) |
| 409 | `refresh_running` | a refresh or dataset request is already running |
| 422 | `no_roll_offset` | a continuous futures read whose roll offset cannot be taken |
| 422 | `unsupported` | enroll of a series no source supplies |
| 422 | `incomplete` | `partial=false` and the range is not complete |
| 422 | `mixed_series` | months of the range come from different snapshots or descriptions; rebuild the series |
| 499 | `cancelled` | the request was cancelled |
| 500 | `internal` | an unexpected failure (its detail is logged, never returned) |
| 504 | `timeout` | the request took longer than `--request-timeout` (bars) or `--manifest-timeout` (manifest) |

## Deployment and authentication

The server is local-only by default: it listens on `127.0.0.1:8123`. Listening on any
other address is refused unless `TRADER_API_TOKEN` is set in the environment; then every
request, including a 404, must carry `Authorization: Bearer <token>` (compared in
constant time; the token is never logged or returned). There is no TLS: put the server
behind a TLS-terminating proxy before it leaves the machine. Without `--manage-data` it is
read-only and holds no provider credentials. With it, the enrollment and refresh
endpoints change the data root, and a refresh needs the provider credentials in the
server's environment (`TRADER_OANDA_TOKEN`, the Alpaca keys), as `trader
data refresh` does. Set the data root with `--data-root`, `TRADER_DATA_ROOT` or
`marketdata.root` in the config file (see the user guide's Configuration). `Ctrl-C` stops it after the requests in flight.

## Examples

```sh
# one page
curl -s 'http://127.0.0.1:8123/v1/marketdata/bars?instrument=EURUSD&interval=h1&from=2024-05-20&to=2024-05-21&limit=24'

# a replay as of a moment, strict
curl -s 'http://127.0.0.1:8123/v1/marketdata/bars?instrument=EURUSD&interval=d1&from=2024-01-01&to=2024-07-01&as_of=2024-03-15T21:00:00Z&partial=false'

# the corpus manifest
curl -s 'http://127.0.0.1:8123/v1/marketdata/manifest'

# with a token
curl -s -H "Authorization: Bearer $TRADER_API_TOKEN" 'http://api.example:8123/v1/marketdata/bars?...'
```

## Go client

`github.com/rustyeddy/trader/marketdata/barclient` is a public client for this API. It
imports only `marketdata`, `num` and the standard library.

```go
c := barclient.Client{BaseURL: "http://127.0.0.1:8123", Token: os.Getenv("TRADER_API_TOKEN")}
res, err := c.Bars(ctx, barclient.Request{Instrument: "EURUSD", Interval: "h1", From: from, To: to})
```

- `Bars` follows `next_cursor` and returns one `marketdata.Series` (embedded in `Result`)
  that passes `Series.Validate` (which applies `Bar.Validate` to each bar; the client has
  no other validator), with exact `num.Price` prices decoded by `num.Price`'s own JSON.
  A price that does not decode, or a basis object sent with no prices, is `ErrInvalidBar`. On any error the result is
  empty: a partial result is never returned.
- `Request.Switch` and `Request.Adjustment` choose a [continuous futures
  series](#continuous-futures-series). The result then has `Continuity`, and
  `Contracts[i]` and `Adjusted[i]` for `Bars[i]`. The bars are one `marketdata.Series`
  of the root and hold **actual** prices, which step at each switch: give indicators
  `Adjusted`. A response that does not follow the request's choices is
  `ErrMismatch`, and so, live or saved, is one whose roll table contradicts itself,
  its `as_of` or its bars. For a study, take indicator input from `Adjusted` and keep
  the contract and its actual prices for anything about execution:

  ```go
  for i, bar := range res.Bars {
    if err := ema.Update(res.Adjusted[i].Close.Float64()); err != nil { // indicators: adjusted
      return err
    }
    contract, fill := res.Contracts[i], bar.Trade.Close // execution: actual
    // ...
  }
  ```
- `Request.AsRecorded` asks for `session=as_recorded`. `Result.Session` is the selection
  the server reported and `Result.ExcludedBars` the first page's count. A response of the
  other selection, or an `AsRecorded` request a server does not echo, is `ErrMismatch`. So
  is, for a live page or a saved export, a `session` other than `regular` or `as_recorded`,
  a negative `excluded_bars`, or a non-zero one without `session: regular`. An
  empty `Session` is a server or saved export from before the selection existed: its bars
  are as recorded.
- Every page must describe the requested series and range, and every bar must open in
  `[from, to)` and, with `AsOf`, be available at it. Any mismatch is `ErrMismatch`.
- Coverage is per page. `Result.Pages` keeps each page's raw `coverage` and `data` in
  order, and `Result.Complete` is true only if every page was complete. `Strict` sends
  `partial=false` and fails with `ErrIncomplete` if any page's coverage is missing or
  incomplete, and also for a 422 `incomplete` refusal, however large its coverage block:
  the client reads only `error.code` and the coverage state, never the lists after them.
  `Result.Coverage` and `Result.Data` are set only for a one-page result.
- `Result.Qualification` is the [coverage state](#coverage-state) of the range, combined
  from the pages. Its `state` is the first page's, unless a later page's takes precedence.
  `ValidatedAt` is the oldest any page reports, and zero when any page reports none (a
  server that predates `validated_at` reports none).
  Each count is the largest any page reports, not their sum: the qualification windows
  overlap (a later page's lies inside the first's), although the bars the pages carry are
  separate. So the counts and the state can come from different pages.
  `Page.Qualification` has each page's own. A server or saved export that reports none
  gives `unknown` with zero counts; a state the client does not know is `ErrMismatch`.
  `Strict` still tests `complete`: to require every expected bar, check
  `Result.Qualification.State == marketdata.CoverageComplete`.
- A range refused for its data (`incomplete`, `no_data`, `mixed_series`) is a
  `*barclient.CoverageError`: use `errors.As` to read its `Qualification`, which is `unknown`
  when the server sent none. `errors.Is` with the sentinels works as before.
- A 404 `no_data` is `ErrNoData`, distinct from `ErrIncomplete` and from any other 404
  (such as an unknown endpoint), which carry only the status and code.
- `Result.Version` and `Result.Fingerprint` are the server's `data.version` and
  `data.snapshot_fingerprint`. A change of either between pages, or one page reporting
  it and another not, is `ErrVersionChanged`. Nothing is hashed by the client, and an
  unversioned source (empty `Version`) is not pinned.
- Redirects are not followed, so the bearer token goes only to `BaseURL`. A request has
  a 30 s timeout unless your `http.Client` sets one, and a response is limited to 64 MiB.
  Errors give the status and a short plain error code, never the server's message.
- `barclient.Decode` reads one saved envelope (including an archived Investor envelope
  with extra top-level metadata) offline. It exposes `RetrievedAt` and `Fingerprint` when
  supplied and accepts it only if it is shown to be the whole range: no `next_cursor`
  (`ErrNextCursor`) and `coverage.from` equal to the envelope's `from`. A continuation page,
  or an export that does not say where its coverage starts (written before `coverage.from`),
  is `ErrNotWholeRange`; nothing is inferred from bar counts or calendars. For an older
  export you independently know is whole, `barclient.DecodeUnverified` is the unchecked read
  (it still refuses a `next_cursor`).

An integration without the client, for `investor` or any Go program (it decodes the documented schema,
follows the cursor and refuses to treat an incomplete range as complete):

```go
type Bar struct {
	Time        time.Time `json:"time"`
	AvailableAt time.Time `json:"available_at"`
	Volume      int64     `json:"volume"`
	Mid         *struct{ Open, High, Low, Close string } `json:"mid"`
}

type Page struct {
	Bars       []Bar  `json:"bars"`
	NextCursor string `json:"next_cursor"`
	Coverage   struct {
		Complete bool `json:"complete"`
		Gaps     []struct {
			Kind       string    `json:"kind"`
			Start, End time.Time
			Bars       int `json:"bars"`
		} `json:"gaps"`
	} `json:"coverage"`
}

func fetchAll(base, instrument, interval, from, to string) ([]Bar, error) {
	var all []Bar
	q := url.Values{"instrument": {instrument}, "interval": {interval}, "from": {from}, "to": {to}}
	for first := true; ; first = false {
		resp, err := http.Get(base + "/v1/marketdata/bars?" + q.Encode())
		if err != nil {
			return nil, err
		}
		var page Page
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("bars: status %d: %v", resp.StatusCode, err)
		}
		if first && !page.Coverage.Complete {
			// The first page describes the whole range: stop, or carry on knowing it.
			log.Printf("range %s..%s is not complete", from, to)
		}
		all = append(all, page.Bars...)
		if page.NextCursor == "" {
			return all, nil
		}
		q.Set("cursor", page.NextCursor)
	}
}
```
