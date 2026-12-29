# Trader server and strategy clients

**Status:** Direction accepted by the owner (#720). Implemented for one backtest at a time (#722): `trader serve` listens for strategy clients (`--strategy-listen`, on by default, loopback), `strategy.Run` is the client, and `trader backtest --worker` and the listening worker are gone. What is described here as the example shape below is now real except where it says otherwise; "Future" is not done, and each piece needs its own issue. When the direction is settled this becomes an ADR.

## Where we were

Until #722, `trader backtest --worker host:port` (#703 to #717) connected *out* to a strategy process that was already listening. The connection carried one run: the warm-up bars, then each completed-bars group with the execution feedback since the last one, answered with requested orders. The worker had to be started first, by hand, for each run, and could not choose what to run. The exchange inside the run is unchanged by the inversion; what changed is who dials and who starts the run.

## Direction

**Trader is the persistent server. A strategy is a client that connects, starts a run, and leaves when the run is done.**

```mermaid
flowchart LR
    subgraph clients["Strategy / research clients (own processes, any language)"]
        C1["strategy client"]
        C2["strategy or study client"]
    end

    subgraph server["Trader server (long-lived)"]
        direction TB
        L["listener<br/>loopback TCP, length-prefixed JSON"]
        subgraph run["one run per connection"]
            direction LR
            E["engine"] --> R["sizing and risk"] --> B["broker and account"]
        end
        L --> run
    end

    MD[("market data store<br/>shared, read only")]
    OUT[("results root<br/>Trader-owned, written per run:<br/>run.json, events.jsonl, account.jsonl")]

    C1 <-->|"start run, bars and events, orders, result"| L
    C2 <-.->|"future: concurrent runs"| L
    MD --> E
    run -->|"journal"| OUT
```


### One run, in sequence

```mermaid
sequenceDiagram
    participant C as Strategy client
    participant T as Trader server
    participant E as Engine (this run)
    participant J as Journal (RunID dir)

    C->>T: connect
    C->>T: start run (instruments, interval, from, to)
    T->>T: check the request, make the RunID, open the run
    T->>J: run.json (status running)
    T-->>C: accepted (RunID)
    T->>E: load bars, warm-up bars before from
    loop each warm-up group
        T-->>C: warm-up bars
        C-->>T: ack, no orders
    end
    loop each completed-bars group
        E->>T: bars and execution feedback since the last group
        T-->>C: bars and events
        C-->>T: requested orders (may be none)
        T->>E: size, admit, submit
        E->>J: every order transition
    end
    T->>J: run.json (status completed, result)
    T-->>C: result (RunID, status, summary)
    C--xT: disconnect
```

The messages inside the loops are the ones that exist today (`strategy.Client.Warm` and `OnBars`, `strategy.Serve`). What this direction adds is the first few: the client says what to run, the server answers with the RunID, and the server ends the run with a terminal result instead of just closing the connection.

### Who owns what

| Trader server | Strategy client |
|---|---|
| Listens, accepts connections, refuses a non-loopback one | Connects, and says what it wants to run |
| Validates the request, makes the RunID and the run directory | Receives the RunID in the answer; never makes one |
| Loads the bars (the market-data service's policy for missing, bad and stale months) | Never reads market data files |
| Decides when bars are complete, so what the client may know and when | Sees only completed bars and what Trader did with its earlier requests |
| Sizes, applies the account's risk rules, executes, keeps account and positions | Asks for orders: instrument, action, direction, prices, an expiry, or the cancel of a waiting entry by the id it was told (#880). Never sized units (bar a stopless open), new ids or fills |
| Writes the journal and `run.json`, and ends the run with a status | Reads the terminal result; may keep its own notes |
| Ends the run on any protocol violation | Ends its own side by disconnecting |

This is ADR-093 unchanged: moving which side listens changes who starts a run, not who has authority over risk and execution.

### A run's lifetime and failure isolation

- The server outlives its runs. Starting, finishing, failing or abandoning a run never stops the server.
- A run belongs to its connection. If the client disconnects, crashes, times out or sends something invalid, the run ends as `failed` (or `cancelled` when it was asked to stop), its journal keeps what had happened until then, `run.json` says why, and the server goes on accepting connections. This is what `--worker` does today for a worker that dies.
- Graceful shutdown is a goal, not something that exists yet: a server asked to stop should cancel the runs in progress and finalize their records (`cancelled`, journal flushed) before it exits, and a client should see the connection close with no terminal result. A forced termination (a kill, a crash, a power loss) cannot guarantee that. The record of such a run is left as it was last written, which is why `run.json` is written atomically at the start and a run's status is `running` until it is finalized; deciding how a restarted server treats such a run is part of the future work.
- A client sees only its own run. It cannot read, stop or influence another client's run, the account of another run, or the results root.

### Examples

```sh
# Terminal 1: Trader runs and stays up (--strategy-listen 127.0.0.1:9100 is the default)
trader serve

# Terminal 2: a strategy connects, runs once, prints the result, exits
go run ./examples/emax -trader 127.0.0.1:9100 \
    -instrument EURUSD,GBPUSD -interval h1 -from 2024-01-01 -to 2024-04-01
```

The client's Go shape (package `strategy`): the handler is the one the example already has, and the run is a value the client asks for.

```go
result, err := strategy.Run(ctx, "127.0.0.1:9100",
    strategy.RunRequest{
        Instruments: []string{"EURUSD", "GBPUSD"},
        Interval:    "h1",
        From:        from,
        To:          to,
    },
    onBars,                          // func(bars, events) ([]strategy.Order, error), as today
    strategy.WithWarmup(s.Warm),     // as today
)
// result carries the RunID, the status and the summary; the journal is on Trader's side.
```

## Future

Not part of this direction's first implementation, and not decided here.

- **Several runs at once.** A backtest or study per connection, each with its own engine, broker, account, journal and RunID, sharing only the read-only market data and the results root. This needs the engine to hold no package-level state, a limit on runs in flight and per-run cancellation. Until then a second client waits or is refused.
- **Studies and scanners as runs.** The same request, with a different kind of run; `run.json` already records the kind.
- **REST control and reading of runs** (#700) on top of the same run records, so a run can be listed, read or cancelled without the client that started it.
- **One process.** The strategy listener runs inside `trader serve` next to the read-only REST server, on its own port; it is on by default and `--strategy-listen ""` turns it off.

## Scope limits

This direction, and the work that implements it first, does **not** include:

- concurrency: one run at a time;
- live trading, or any broker other than the simulated one;
- remote (non-loopback) clients, authentication or encryption; the server stays loopback-only;
- the client choosing sizing, risk, accounts, fees or the strategy's identity in the registry, or a registration or negotiation protocol;
- warm-up lengths or per-strategy lookbacks other than today's fixed month;
- changing the wire framing, the order and event types, or the journal format;
- a framework: no plugin system, no strategy registry, no process manager (the archived gRPC design in ADR-062 and ADR-063 is not being restored).

The first implementation increment (#722) is protocol inversion alone: the server listens, a client connects and asks for one run, and the rest of the run is as it was. A second client waits in the listener's backlog and bounds its own wait (`strategy.WithQueueTimeout`); there is no busy protocol.
