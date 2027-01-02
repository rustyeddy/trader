# Trader: instructions for AI agents and contributors

Trader is a Go trading framework (backtesting, market data, simulated broker; live
execution is not available). This file says how to work in the repository. The
process (issue, branch, pull request, merge) is in
[docs/CONTRIBUTING.org](docs/CONTRIBUTING.org); the Go testing rules are in
[docs/workflows/ai-skills.org](docs/workflows/ai-skills.org); the decisions behind
the structure are the ADRs in [docs/arch/](docs/arch/adr-decisions.org).

AI agents may propose architecture. They must not introduce or implement a new
architectural abstraction (a layer, a registry, a general interface, a new
package for its own sake) without the owner's approval. Keep a design question in
the issue until it is approved, then implement it.

## Principles

1. Simplicity is the primary architectural objective: one readable call path.
2. Design the API before the implementation; the API should be clear from its
   GoDoc alone.
3. Prefer concrete types, ordinary functions and small interfaces. No
   abstraction for a hypothetical future requirement, and every interface needs a
   present use.
4. Prefer deleting code to adding layers. Do not add a package for a single file;
   add one when the code is reasonably complex.
5. Preserve deterministic behavior and causal backtest timing: time, identifiers
   and data order are controllable; a bar is usable only from its `AvailableAt`.
6. Exact numbers: prices, quantities and money are `num` values (ADR-004), never
   floats on the authoritative path.
7. Never invent data: no synthetic or carried-forward bars, and a partition with
   bad records is not complete data (ADR-090).

## Layering (ADR-091, implemented)

This is the structure the code has and the tests enforce; preserve it. ADR-091
records it and is Accepted; ADR-092, which records the package moves against
ADR-089, is still *Proposed* until the owner accepts it (#643), and ADR-089 is
accepted and amended in part. A change to a boundary, or a new layer, needs the
owner's approval, and do not treat a Proposed ADR as Accepted.

```
cmd/trader            transport: flags, environment, config file; no domain logic
  service/            application services: coordinate providers and domain services
    <domain>/service  domain service (marketdata/service): the domain's rules
      <domain>/internal   private implementation (marketdata/internal/canonical)
provider/<name>       one external system's integration (provider/oanda)
store                 the only place data files are read and written
marketdata, num, instrument   public models and values
indicators            public streaming indicators (EMA, SMA, ATR, WilderATR, ADX, RSI, RollingStdDev, ZScore, Efficiency)
```

- Dependencies point down only. Domain services do not call each other; an
  application service coordinates them. Public models import no service,
  transport or provider.
- A provider parses and maps; it applies no domain rule (rejection, availability,
  mid prices belong to the domain service).
- Paths are built by `internal/marketdata/layout` and are relative to the store's
  root. Nothing outside `store` opens, renames or walks data files.
  One exception (ADR-089, owner approval, #926): the operational backup job
  (`etc/backup/`: the copy, raw packing and their check) may traverse and read
  source data files directly to copy and verify exact bytes. It creates, changes
  and deletes nothing in the data root; destinations, manifests, locks and scratch
  restores stay outside it. No other application or script gets this exception.
- Each boundary is an architecture test (`marketdata/marketdata_test.go`,
  `provider/oanda/oanda_test.go`, `service/marketdata_test.go`,
  `internal/store/store_test.go`, `cmd/trader/build_test.go`, `cmd/trader/status_test.go`). When you add a boundary, add
  its test and check that it fails when violated.
- The root package (`trader`) is the engine: orders, broker, account, strategy,
  scanner, scenarios. It runs on `marketdata.Bar`.
- `_archive/` is a donor of earlier code and documents, not live code. Port from it
  by moving and adapting, one layer at a time; do not import it.

## Security (ADR-078)

- Secrets come only from the environment (`TRADER_OANDA_TOKEN`), never a flag or
  the config file. A secret never appears in an error, a log or rendered output.
- Domain packages never call `os.Getenv`. `cmd/trader` is the only reader of the
  environment and the config file.
- Tests write only to temporary directories, never to `/srv/data` or
  `/srv/trading`. Give each test package `TestMain` with `storetest.Main` and call
  `storetest.Root(t)` in tests that touch data.
- When the owner requests or approves market-data acquisition, agents may run
  Trader's supported provider download and refresh commands using credentials
  already configured in the environment. Use an explicit data root. Use a
  scratch root for verification unless the owner authorizes writes to the
  shared data root or changes to its enrollments.
- This permission covers market data only. Do not place live orders, operate
  broker accounts, or run other live-network commands for the owner. Never
  print or commit credentials or downloaded private data.

## Working rules

- Work from a GitHub issue: `gh issue develop N --name <type>/N-<short> --base main
  --checkout`, one branch per iteration, and a pull request whose body says
  `Closes #N` (partial work gets its own issue, or says "Part of #M (does not
  close it)"). Leave the owner's uncommitted edits alone.
- Exception, small changes: a straightforward change that affects nothing critical may
  go straight to `main` with no issue, branch, pull request or review, but only when
  the owner gives the go-ahead for that change. Critical means trading, risk or
  backtest behavior, market data, security, a public API or file format, or an
  architecture decision. Propose it, say what it touches, and wait; if in doubt, use a
  pull request. The checks below still apply (`make check` may be skipped for a
  documentation-only change).
- Keep `docs/todo.org` current: a change that finishes an item there, or opens
  follow-up work for one, updates it in the same pull request or push.
- Every new or changed function has tests: error and boundary cases, and a
  regression test that fails without the fix. Test layout: one test file per
  source file, named after it; cross-file tests and shared helpers in
  `<package>_test.go`.
- Before every pull request or direct push: `make check`, and the six EMAX backtest summaries
  must be unchanged: `go run ./cmd/trader 2>/dev/null | md5sum` prints
  `94b6850539868a8b8a0edc9618cce9e6`. A test pins this checksum; `make emax-check`
  runs it alone.
- In an `agency develop` run, the evidence is the checks in `.agency.json`. They
  include `make emax-check`, `make backup-test` and `make lint-offline`, which runs
  an installed golangci-lint at the Makefile's pinned version without the network
  (CI still runs `make lint`). A plan for such a run asks for those checks, not for
  `make check`.
- Merge only when the owner says "merge", only after reading the reviews and inline
  comments, and not after a new commit has been pushed since the owner's review.
- By default Claude Sonnet implements an issue and GPT Sol reviews its pull request,
  each the newest version available, in separate sessions. Sonnet makes the fixes and
  Sol checks them. The owner can name others; if one is not available, ask, do not
  substitute.
- **Keep fixes in proportion.** One review round by default; the implementer's fixes are
  then checked, not reviewed from scratch. A finding blocks only if it would give wrong or
  misleading results, lose data, weaken security or trading safety, or fail in a case that
  occurs in our data or normal operation. Before building for a rare case, measure how
  often it occurs and whether it changes a result. Otherwise record it as a known limit in
  the pull request. If a second round still finds blockers, or a fix grows well past the
  issue, stop and ask the owner.
- After a merge, clean up without being asked: update local `main`, remove the issue's
  worktree, then delete its local branch (`git worktree remove`, `git branch -d`) and
  the remote branch if it is still there. Never force either: if git refuses, there is
  uncommitted or unmerged work, so report it.
- Report outcomes faithfully: a check not run, a failure, a skipped step.

## Review questions

- Can the API be understood from GoDoc alone?
- Does the change reduce conceptual complexity, or only move it?
- Is every interface justified by an actual use?
- Does it preserve deterministic behavior and the layering above?
- Could it be done more simply?
