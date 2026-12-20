# Matching Engine SDK

A high-performance, in-memory matching engine SDK written in Go. Designed for crypto exchanges, trading simulations, and financial systems requiring precise and fast order execution.

## 🚀 Features

- **High Performance**: Pure in-memory matching using efficient SkipList data structures ($O(\log N)$) and **Disruptor** pattern (RingBuffer) for **microsecond latency**.
- **Deterministic Execution (RSM Ready)**: **100% free of `time.Now()`** in engine logic. All state transitions and event timestamps strictly derive from authoritative external logical clocks (e.g. sequencer timestamps), guaranteeing bit-for-bit deterministic replay across nodes in Replicated State Machines (RSM) and event sourcing architectures.
- **Dual Integration Modes**:
  - **Synchronous `OrderBook`**: Direct in-memory matching without background workers, ideal for embedding into single-goroutine state machines, Raft loops, or partitioned workers.
  - **Asynchronous `MatchingEngine`**: Complete multi-market actor with Disruptor MPSC ring buffer for high-concurrency standalone services.
- **Market Data Depth Feed (`DepthDeltaBuilder` / `AggregatedBook`)**: The book produces one `DepthDelta` per SDK call that moves visible depth, with the new absolute size of each changed level. A downstream `AggregatedBook` applies it with `ApplyDelta`, which checks the version, skips resends, and reloads a snapshot on a gap (`OnRebuild`). Thread-safe depth queries (`GetDepth`).
- **Single Thread Actor**: Adopts a **Lock-Free** architecture where a single pinned goroutine processes all state mutations. This eliminates context switching and mutex contention, maximizing CPU cache locality.
- **Concurrency Safe**: All state mutations are serialized through the RingBuffer or single-actor loops, eliminating race conditions without mutex lock contention.
- **Low Allocation Hot Paths**: Uses `udecimal` (uint64-based), intrusive lists, and object pooling to achieve **0 allocs/op** on core matching paths.
- **Multi-Market Support**: Manages multiple trading pairs (e.g., BTC-USDT, ETH-USDT) within a single `MatchingEngine` instance.
- **Comprehensive Order Types**:
  - `Limit`, `Market` (Size or QuoteSize), `IOC`, `FOK`, `Post Only`
  - **Iceberg Orders**: Support for hidden size with automatic replenishment.
- **Event Sourcing**: Generates detailed `OrderBookLog` events allowing for deterministic replay and state reconstruction.

## 📦 Installation

```bash
go get github.com/0x5487/matching-engine
```

## 🛠 Usage

### 1. Synchronous OrderBook (Direct State Machine / Event Sourcing)

For Replicated State Machines (RSM), event-sourced loops, or partitioned single-goroutine workers, use `match.OrderBook` directly. Matching executes synchronously on the caller's goroutine with zero queue hops, returning the resulting `*LogBatch` immediately.

```go
package main

import (
	"fmt"

	match "github.com/0x5487/matching-engine"
	"github.com/0x5487/matching-engine/protocol"
	"github.com/quagmt/udecimal"
)

func main() {
	// 1. Initialize OrderBook with optional configurations
	book := match.NewOrderBook(
		"BTC-USDT",
		match.WithEngineID("engine-1"),
	)

	// 2. Place a Sell Order synchronously
	// Note: Timestamp must come from your sequencer (e.g. NATS JetStream meta.Timestamp)
	sellBatch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
		STPMode: protocol.STPModeNone,
		BaseCommand: protocol.BaseCommand{
			CommandID: "cmd-sell-1",
			MarketID:  "BTC-USDT",
			UserID:    1001,
			Timestamp: 1774000000000000000, // Authoritative logical timestamp
		},
		OrderID:   "sell-1",
		OrderType: protocol.OrderTypeLimit,
		Side:      protocol.SideSell,
		Price:     udecimal.MustFromInt64(50000, 0),
		Size:      udecimal.MustFromInt64(1, 0),
		StepSize:  udecimal.MustFromInt64(1, 8),
	})
	if err != nil {
		panic(err)
	}
	// sellBatch is the book's own batch: valid until the next call on this book.

	// 3. Place a Matching Buy Order synchronously (matches immediately)
	buyBatch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
		STPMode: protocol.STPModeNone,
		BaseCommand: protocol.BaseCommand{
			CommandID: "cmd-buy-1",
			MarketID:  "BTC-USDT",
			UserID:    1002,
			Timestamp: 1774000000000001000,
		},
		OrderID:   "buy-1",
		OrderType: protocol.OrderTypeLimit,
		Side:      protocol.SideBuy,
		Price:     udecimal.MustFromInt64(50000, 0),
		Size:      udecimal.MustFromInt64(1, 0),
		StepSize:  udecimal.MustFromInt64(1, 8),
	})
	if err != nil {
		panic(err)
	}

	// 4. Immediately inspect match results (e.g. for atomic balance settlement)
	for _, log := range buyBatch.Logs {
		if log.Type == protocol.LogTypeMatch {
			fmt.Printf("[MATCH] TradeID: %d, Price: %s, Size: %s, Maker: %s, Taker: %s\n",
				log.TradeID, log.Price, log.MatchSize, log.MakerOrder.ID, log.OrderID)
		}
	}

	// 5. Query Depth or Take In-Memory Snapshot
	depth := book.GetDepth(10)
	if len(depth.Asks) > 0 {
		fmt.Printf("Best Ask: %s\n", depth.Asks[0].Price)
	}

	snapshot := book.Snapshot()
	restoredBook := match.NewOrderBook("BTC-USDT")
	if err := restoredBook.Restore(snapshot); err != nil {
		panic(err)
	}
}
```

### 2. Asynchronous Matching Engine (Disruptor / Actor Pattern)

```go
package main

import (
	"context"
	"fmt"
	"time"

	match "github.com/0x5487/matching-engine"
	"github.com/0x5487/matching-engine/protocol"
	"github.com/quagmt/udecimal"
)

func main() {
	ctx := context.Background()

	// 1. Create a PublishLog handler (implement your own for non-memory usage)
	publish := match.NewMemoryPublishLog()

	// 2. Initialize the Matching Engine
	engine := match.NewMatchingEngine("engine-1", publish)

	// 3. Start the Engine (Actor Loop)
	// This must be run in a separate goroutine
	go func() {
		if err := engine.Run(); err != nil {
			panic(err)
		}
	}()

	// 4. Markets arrive with a snapshot. There is no create-market command: the
	// market list belongs to whoever serves the API, and this library's job is
	// matching. To start from scratch rather than from a snapshot, drive
	// NewOrderBook directly and register it.

	// 5. Place a Sell Limit Order
	sellReq := &protocol.PlaceOrderRequest{
		STPMode: protocol.STPModeNone,
		BaseCommand: protocol.BaseCommand{
			CommandID: "sell-1-cmd",
			MarketID:  "BTC-USDT",
			UserID:    1001,
			Timestamp: time.Now().UnixNano(),
		},
		OrderID:   "sell-1",
		OrderType: protocol.OrderTypeLimit,
		Side:      protocol.SideSell,
		Price:     udecimal.MustFromInt64(50000, 0), // 50000
		Size:      udecimal.MustFromInt64(1, 0),     // 1.0
		StepSize:  udecimal.MustFromInt64(1, 8),     // 0.00000001
	}
	if err := engine.PlaceOrderAsync(ctx, sellReq); err != nil {
		fmt.Printf("Error placing sell order: %v\n", err)
	}

	// 6. Place a Buy Limit Order (Matches immediately)
	buyReq := &protocol.PlaceOrderRequest{
		STPMode: protocol.STPModeNone,
		BaseCommand: protocol.BaseCommand{
			CommandID: "buy-1-cmd",
			MarketID:  "BTC-USDT",
			UserID:    1002,
			Timestamp: time.Now().UnixNano(),
		},
		OrderID:   "buy-1",
		OrderType: protocol.OrderTypeLimit,
		Side:      protocol.SideBuy,
		Price:     udecimal.MustFromInt64(50000, 0), // 50000
		Size:      udecimal.MustFromInt64(1, 0),     // 1.0
		StepSize:  udecimal.MustFromInt64(1, 8),     // 0.00000001
	}
	if err := engine.PlaceOrderAsync(ctx, buyReq); err != nil {
		fmt.Printf("Error placing buy order: %v\n", err)
	}

	// Allow some time for async processing
	time.Sleep(100 * time.Millisecond)

	// 7. Check Logs
	fmt.Printf("Total events: %d\n", publish.Count())
	logs := publish.Logs()
	for _, log := range logs {
		switch log.Type {
		case protocol.LogTypeMatch:
			fmt.Printf("[MATCH] TradeID: %d, Price: %s, Size: %s\n",
				log.TradeID, log.Price, log.MatchSize)
		case protocol.LogTypeOpen:
			fmt.Printf("[OPEN] OrderID: %s, Price: %s\n", log.OrderID, log.Price)
		}
	}
}
```

### 3. Depth Feed: `DepthDeltaBuilder` and `AggregatedBook` (Downstream Market Data)

Downstream read services (Market Data Services, WebSocket gateways, Redis snapshot updaters) keep a live, aggregated view of the depth. The book itself produces the changes; the view only applies them.

Key capabilities:
- **One version per call**: `OrderBook.SeqID()` is the depth version. One SDK call (`PlaceOrder`, `CancelOrder`, `CancelOrders`, `AmendOrder`) that moves visible depth advances it by exactly one, and every depth log of that call carries the new value. A refusal, an admin command, a no-op amend or a shrink inside the hidden size does not advance it.
- **Producer (`DepthDeltaBuilder`)**: `Add` or `AddBatch` the logs of a call, then `Flush(book, &delta)` reads the touched levels from the book and fills a `protocol.DepthDelta` (`Seq`, `Asks` ascending, `Bids` descending; a size of zero means the level is gone), then `Reset`. Which levels a log moves comes from `CalculateDepthChange`, the single depth rule. Flush must run before the next call changes the book, because it reads sizes as they are then. Several calls may be added before one Flush; the delta then holds each level once at its final size and carries the last version.
- **Follower (`AggregatedBook.ApplyDelta`)**: a delta with `Seq` one past the follower's version sets each level and advances the version. A resend (`Seq` at or below the version) is skipped. A gap calls `OnRebuild` for a snapshot; the snapshot is applied only if it reaches the delta, and otherwise `ErrSequenceGap` is returned with the book unchanged. A malformed delta is refused with `ErrInvalidDepthDelta` before anything changes. A snapshot is a `protocol.DepthDelta` that lists every level, with `Seq` the version it was taken at; `ApplySnapshot` checks it as a whole, so a negative size or a price written twice on one side leaves the book as it was.
- **Prices are compared by value**: `100` and `100.00` are one level, on the book and in the delta. The book keys its price maps by a canonical form, so the second order written at the same price joins the first instead of resting on a level of its own.
- **Queries on the book**: `LevelSize(side, price)` is the visible size at one price, `BestPrice(side)` the best price of a side, `Remaining(orderID)` the total base size an order still has on the book, visible plus hidden, `OrderCount()` how many orders rest on the book, `DepthCount(side)` how many price levels rest on one side, and `Order(orderID)` a copy of the order as the book holds it: its user, side, price, sizes, its routing (`OmsShard`, `MakerFeeRate`, `TakerFeeRate`, `BaseAsset`, `QuoteAsset`) and `FilledSize`, the base it has traded over its life. The second result of each is false for an order that is gone. All are read from the book, so a caller holds no second copy of depth, of an order's remaining size or of its routing. A cancel answers the same quantities as `Order` would, from its own single lookup, in `CancelResult`; it does not need a query first.
- **Routing travels with the order**: the caller of `PlaceOrder` sets the routing fields of `PlaceOrderRequest`, and the book keeps them on the order and never reads them. A Match log names its maker once, in `MakerOrder`, as the trade left it: the maker's ID and user, its shard, fee rate and assets, so a consumer that settles a fill finds them on the log itself, including for a maker that the same call consumes whole.
- **Thread-Safe Queries**: `AggregatedBook` is protected by an internal `sync.RWMutex`; `GetDepth` and `Depth` may run beside `ApplyDelta`, which has one writer.

```go
package main

import (
	"fmt"

	"github.com/quagmt/udecimal"

	match "github.com/0x5487/matching-engine"
	"github.com/0x5487/matching-engine/protocol"
)

func main() {
	book := match.NewOrderBook("BTC-USDT")
	feed := match.NewDepthDeltaBuilder()
	view := match.NewAggregatedBook()

	// 1. Configure OnRebuild for a gap: a snapshot at the version the follower missed.
	view.OnRebuild = func() (*protocol.DepthDelta, error) {
		return &protocol.DepthDelta{
			Seq:  100,
			Asks: []protocol.DepthLevel{{Price: udecimal.MustParse("50100"), Size: udecimal.MustParse("2.5")}},
			Bids: []protocol.DepthLevel{{Price: udecimal.MustParse("50000"), Size: udecimal.MustParse("1.2")}},
		}, nil
	}

	// 2. After each call on the book, turn its logs into a delta and apply it.
	batch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{ /* ... */ })
	if err != nil {
		panic(err)
	}
	feed.AddBatch(batch.Logs)

	var delta protocol.DepthDelta
	if feed.Flush(book, &delta) {
		if err := view.ApplyDelta(&delta); err != nil {
			panic(err)
		}
	}
	feed.Reset()

	// 3. Query top N depth levels (e.g. to write to Redis or push via WebSocket)
	depth := view.GetDepth(20)
	fmt.Printf("UpdateID: %d\n", depth.UpdateID)
	if len(depth.Asks) > 0 {
		fmt.Printf("Best Ask: %s (%s)\n", depth.Asks[0].Price, depth.Asks[0].Size)
	}
	if len(depth.Bids) > 0 {
		fmt.Printf("Best Bid: %s (%s)\n", depth.Bids[0].Price, depth.Bids[0].Size)
	}
}
```

### Wire Transport (MQ / Cross-Process)

`MarshalRequest` and `UnmarshalRequest` serialize typed requests to and from a compact binary format for use in message queues and cross-process communication.

```go
// Serialize a request for MQ publishing.
// MarshalRequest derives the wire CommandType from the concrete Go type,
// so cross-process dispatch is always correct.
req := &protocol.PlaceOrderRequest{
    STPMode: protocol.STPModeNone,
    BaseCommand: protocol.BaseCommand{
        CommandID: "sell-1-cmd",
        MarketID:  "BTC-USDT",
        UserID:    1001,
        Timestamp: time.Now().UnixNano(),
    },
    OrderID:   "sell-1",
    OrderType: protocol.OrderTypeLimit,
    Side:      protocol.SideSell,
    Price:     udecimal.MustFromInt64(50000, 0),
    Size:      udecimal.MustFromInt64(1, 0),
}

data, err := protocol.MarshalRequest(req)
// ... publish data to MQ ...

// On the consumer side:
decoded, err := protocol.UnmarshalRequest(data)
// decoded is typed as any; use GetRequestBase or a type switch to dispatch.
```

### Request Semantics

- **Strict Authoritative Timestamp**: Every state-changing request (`PlaceOrderRequest`, `CancelOrderRequest`, `AmendOrderRequest`, management commands) must carry an upstream-assigned non-zero logical `Timestamp` (Unix nanoseconds, e.g. from sequencer metadata). Requests with `Timestamp <= 0` are strictly rejected with `protocol.RejectReasonInvalidPayload`. The engine never calls `time.Now()` internally.
- **Synchronous vs. Asynchronous**:
  - **Synchronous Mode (`book.PlaceOrder`, `book.CancelOrder`, `book.CancelOrders`, `book.AmendOrder`)**: Immediately performs in-memory matching on the caller's goroutine. `PlaceOrder` and `AmendOrder` return `(*LogBatch, error)`. `CancelOrder` returns `(CancelResult, error)`: its `Batch` is the call's batch, and its other fields are the order as the call's single lookup found it just before the cancel, its owner (`UserID`), its filled base (`FilledSize`) and its total remaining base, visible plus hidden (`Remaining`). A caller that needs those quantities for its answer reads them here instead of calling `Order(orderID)` first, so a cancel is one lookup and no copy of the order. `Found` is false when the book held no such order, and the batch then holds the reject. A found order whose owner differs from the request's user is refused as `RejectReasonOrderNotFound` with `Found` still true, so a caller can tell a wrong owner from an order that is gone; a payload refused before the cancel reports the order it found with the refusal's own reason. `CancelOrders` cancels several resting orders of one user in one call using the same per-order rules and advances the depth version at most once; it clears the caller's `outcomes` slice at entry and writes each `CancelOutcome` with `Done: true` only after that order finishes, so a panic leaves unreached entries zeroed (`Done: false`) while already-canceled orders stay done and the depth version still advances if an earlier order moved depth. A nil request, empty `OrderIDs`, or mismatched `outcomes` length returns `ErrInvalidParam` without touching the book, its version, or the previous batch. The batch belongs to the book, so there is nothing to release: the batch and its logs stay valid until the next call on the same book, which reclaims them when it starts. Consume them before that call, and do not retain any `*OrderBookLog` or the `Logs` slice across it. Different books have different batches, so calls on several books may interleave.
  - **Asynchronous Mode (`engine.PlaceOrderAsync`, etc.)**: Enqueues work into the Disruptor MPSC ring buffer. A returned `error` means enqueue failure, not business rejection.
- Every request must carry an upstream-assigned non-empty `CommandID`. Engine helpers reject empty command IDs before enqueue.
- Business-level failures are emitted as `OrderBookLog` entries with `Type == protocol.LogTypeReject`.
- **Self-trade prevention mode is required**: every `PlaceOrderRequest` names an `STPMode`. Zero is refused with `invalid_payload` (the book does not guess), and so is `CancelBoth` with a `FOK` order. See [Self-Trade Prevention](#self-trade-prevention).
- **Canonical price levels**: `100`, `100.0` and `100.00` are one level. The book keys each price by its canonical value (the 128-bit coefficient with trailing zeros removed) and computes that key once when the order enters, at placement or amend. A price whose coefficient needs more than 128 bits has no such key; `PlaceOrder` and `AmendOrder` refuse it with `invalid_payload` before the book or the depth version moves. Keep prices within that range and write them without a huge run of trailing zeros. A snapshot containing a price the book now refuses is not restorable; discard it and rebuild from the command log.
- Requests sent to a missing market generate a reject event with `RejectReasonMarketNotFound`.
- Unknown query types will return `ErrUnknownQuery` through the `Future.Wait()` call.
- The `Query()` method uses a `*protocol.Query` request and returns `ErrNotFound` immediately when the market does not exist.

### Querying Market State

Query the engine for read-only state such as order book depth or statistics:

```go
// 1. Query Market Statistics
statsQuery := &protocol.Query{
	Type:     protocol.QueryGetStats,
	MarketID: "BTC-USDT",
}
future, err := engine.Query(ctx, statsQuery)
res, err := future.Wait(ctx)
if err == nil {
	stats := res.(*protocol.GetStatsResponse)
	fmt.Printf("Bids: %d, Asks: %d\n", stats.BidOrderCount, stats.AskOrderCount)
}

// 2. Query Order Book Depth
depthQuery := &protocol.Query{
	Type:     protocol.QueryGetDepth,
	MarketID: "BTC-USDT",
	Payload:  &protocol.GetDepthRequest{Limit: 10},
}
future, err = engine.Query(ctx, depthQuery)
res, err = future.Wait(ctx)
if err == nil {
	depth := res.(*protocol.GetDepthResponse)
	if len(depth.Bids) > 0 {
		fmt.Printf("Top Bid: %s\n", depth.Bids[0].Price)
	}
}
```

### Market Lifecycle

There is none, by design. Market creation, suspension and configuration are not
this library's business: an order book matched orders that were already routed
to it, and the set of tradeable markets is decided upstream. The top-level
`MatchingEngine` therefore has one way to obtain a book - restoring it from a
snapshot - and the synchronous `OrderBook` API is the entry point for callers
that manage books themselves.

### Supported Order Types

| Type | Description |
|------|-------------|
| `Limit` | Buy/sell at a specific price or better |
| `Market` | Execute immediately at best available price. Sized by exactly one of `Size` (base quantity) or `QuoteSize` (quote amount); sending both, or neither, is refused as `invalid_payload`. `StepSize` is required with either — see [Step Size](#step-size). |
| `IOC` | Fill immediately, cancel unfilled portion. |
| `FOK` | Fill entirely immediately or cancel completely. |
| `PostOnly` | Add to book as maker only, reject if would match immediately. |

Only a market order reads `QuoteSize`. A `Limit`, `IOC`, `FOK` or `PostOnly` order is sized by `Size` alone, and a `QuoteSize` on it is ignored.

A fill never crosses its order's price rule. The maker always fills at exactly
its own resting price. A limit taker (limit GTC, IOC or FOK) fills at that price
only when it is no worse than its limit: a buy at or below it, a sell at or above
it. A market order's `Price`, when non-zero, is its protection price and bounds
the fill the same way. An amended order's new price is the one that counts. The
tests pin this for every order type, including post-only and iceberg makers,
market orders by size and by quote, several levels, partial fills and an amended
price.

### Self-Trade Prevention

An order carries an `STPMode` and an `STPGroup`. When a taker would trade with a resting order of the **same `UserID`, or of the same non-zero `STPGroup`**, the taker's mode decides; the resting order's own mode is never read for that.

| `STPMode` | Value | What happens to the resting order | What happens to the taker |
|-----------|-------|-----------------------------------|---------------------------|
| `STPModeCancelMaker` | 1 | Cancelled (hidden iceberg size included, no reload) | Walks on to the next order |
| `STPModeCancelTaker` | 2 | Stays | Its remainder ends with a Reject, `self_trade_prevented` |
| `STPModeCancelBoth` | 3 | Cancelled | Its remainder ends with a Reject, `self_trade_prevented` |
| `STPModeNone` | 4 | Stays | Trades as if there were no prevention |
| zero, or any value outside 1-4 | 0, 5, ... | not a mode | The whole order is refused, `invalid_payload`, and the book does not move |

- **Group zero is no group.** Two orders that both have `STPGroup == 0` are not the same group; only the same `UserID` counts then.
- **Cancelled resting order.** The book writes a Cancel log with `CancelReason == stp`. Its `OrderID`, `UserID`, `Side`, `Price` and `Type` are the cancelled order's; `Remaining` is its whole total, visible plus hidden; `VisibleRemoved` is the visible part, the only part that was depth; `MakerOrder` is a copy with the order's `OmsShard` and `FilledSize`. A user's own cancel has `CancelReason == user` and no `MakerOrder`.
- **Ended taker.** A Reject log with `RejectReason == self_trade_prevented`, carrying `Side`, `Price`, `OrderType` and the unfilled `Remaining` (or `QuoteRemaining` for a quote-sized market order). What the taker traded before it met the order stands. With `cancel_both` the Cancel log comes first.
- **Depth version.** One call moves the version by one, as everywhere: a cancelled order, the trades and the rest of the taker share it. A `cancel_taker` that only ends the taker moves no depth.
- **Where it is checked.** After the price bound (a market order's protection price, an IOC or limit price), so an order beyond the bound is never cancelled. Post-only is unchanged: if it would trade it is refused whole, whoever the other side is, and nothing is cancelled.
- **FOK.** The price-level totals are checked first, with the same reasons as ever. With `cancel_maker` or `cancel_taker` the book then walks the orders and checks what the taker can really fill: `cancel_maker` leaves its own orders out; `cancel_taker` can only fill what lies before its first own order, and an iceberg at that order's price counts its visible size alone (its reload queues behind). A taker that cannot be filled whole is refused `insufficient_size` and the book is untouched.
- **Amend.** An amend that loses priority matches again with the `STPMode` and `STPGroup` the order was placed with.
- **Snapshots.** Both fields are saved with a resting order. `Restore` refuses a resting order whose `STPMode` is zero.
- **Wire.** `MarshalRequest` writes `STPGroup` (8 bytes) and `STPMode` (1 byte) right after `OmsShard`.

### Step Size

`StepSize` is the unit of account for the base asset. A base balance has to be a
whole number of steps or it cannot be reconciled against a ledger, which makes it
more than an order-size rule: it is what the balance is denominated in.

It travels on `PlaceOrderRequest` rather than living on the book. That means a
replay cannot disagree with itself about which unit was in force, and no producer
can pick a unit the market does not use — the caller that fills it in is the one
that knows the market's rules.

**It is required whenever a quantity has to be checked**: `Size` or `VisibleSize`
on a new order, `QuoteSize`, and `NewSize` on an amend. A quantity must be a whole
number of steps, so an order that names one with a zero or negative `StepSize`
has nothing to be measured against and is refused as `invalid_payload`, with the
book unchanged. A quote-sized order additionally divides the quote by each level's
price and floors the result to the step. A price-only amend (`NewSize` zero)
checks no quantity and needs no step.

```go
// Buy as much as 100 USDT buys. The step size floors each level's conversion so
// the resulting balance is a whole number of steps; anything left over stays as
// quote and is reported back to the caller through the reject log.
req := &protocol.PlaceOrderRequest{
	STPMode: protocol.STPModeNone,
	OrderType: protocol.OrderTypeMarket,
	Side:      protocol.SideBuy,
	QuoteSize: udecimal.MustFromInt64(100, 0), // 100 USDT
	StepSize:  udecimal.MustFromInt64(1, 4),   // 0.0001
}
```

The floor happens **before** the minimum with the resting order, not after. That
ordering is what keeps an offer placed under an older, finer step reachable:
flooring after sends `0.0003` to zero at a `0.001` step, rejects an order the book
could have filled, and lets one holder's dust refuse every order behind it.

### Event Handling

Implement `Publisher` interface to handle order book events.

`Publish` **must not** retain anything it is given. The logs stay valid until the next call on the book that produced them (or the engine's next event), and that call reclaims them: the logs are zeroed and their storage is reused for the next call's logs. A log that is read after that point reads recycled memory — usually zeros. `Publish` receives only `[]*OrderBookLog`, not the `*LogBatch`, so an implementation cannot reclaim the logs itself and never needs to.

If the logs are needed beyond the call — for a channel, a goroutine, or a queue — copy them before returning:

```go
type MyHandler struct {
	mu   sync.Mutex
	kept []match.OrderBookLog
}

func (h *MyHandler) Publish(logs []*match.OrderBookLog) {
	for _, log := range logs {
		copyLog := *log // copy before returning; the original is reused on the book's next call
		h.mu.Lock()
		h.kept = append(h.kept, copyLog)
		h.mu.Unlock()
	}
}
```

A user event's `SeqID` is 0, since a user event has no depth version. The book keeps no upstream command sequence: a caller that needs its message queue offset keeps it itself and saves it with its own state.

#### Log quantity fields

Each quantity field of `OrderBookLog` has one meaning. A log leaves the fields that do not apply at zero, so a field that is non-zero says what its log did:

| Field | Meaning | Set by |
| :--- | :--- | :--- |
| `MatchSize` | the base quantity traded; the visible size the maker gives up (a match never consumes an iceberg's hidden part) | `Match` |
| `Remaining` | the order's total remaining base size, visible plus hidden: the total after an open rests, the new total of an amend, the total a cancel removes, the base quantity a reject did not get | `Open`, `Amend`, `Cancel`, `Reject` (quantity-sized; never set on a quote-sized reject) |
| `OldRemaining` | the total before the amend | `Amend` |
| `VisibleAdded` | the visible size an open puts on the book (the visible part of `Remaining`) | `Open` |
| `VisibleRemoved` | the visible size a cancel or an amend takes off the book, at `OldPrice` | `Cancel`, `Amend` |
| `QuoteRemaining` | the quote a quote-sized market order did not spend | `Reject` (quote-sized; never set on a quantity-sized reject) |
| `MakerOrder` | the maker of the trade as it is after the trade and before any replenish it triggers: its `ID` and `UserID`, its routing, its `Size` (visible) and `HiddenSize` left, and its `FilledSize`. It is the only place a match names its maker. A cancel with `CancelReason` `stp` fills it with the cancelled order as it was | `Match`, `Cancel` (stp) |
| `CancelReason` | why a cancel removed its order: `user` (the owner asked) or `stp` (the book prevented a self trade). Empty on every other log | `Cancel` |

`Price`, `OldPrice`, `Amount` and the identifiers keep their usual meaning. `Open` and `Cancel` do not use `Amount`; `Amount` is the quote of a match only.

A publisher that only inspects the logs in place, as below, is also correct:

```go
func (h *MyHandler) Publish(logs []*match.OrderBookLog) {
	for _, log := range logs {
		if log.Type == protocol.LogTypeUser {
			fmt.Printf("User Event: %s, Data: %s\n", log.EventType, string(log.Data))
		} else if log.Type == protocol.LogTypeAdmin {
			fmt.Printf("Admin Event: %s | Market: %s\n", log.EventType, log.MarketID)
		} else {
			fmt.Printf("Event: %s | OrderID: %s\n", log.Type, log.OrderID)
		}
	}
}
```

### Generic User Events (Extension Protocol)

Inject custom events into the matching engine's log stream. 

```go
// Example: Sending an End-Of-Block signal
userEventReq := &protocol.UserEventRequest{
	BaseCommand: protocol.BaseCommand{
		CommandID: "block-100-event",
		UserID:    999,
		Timestamp: time.Now().UnixNano(),
	},
	EventType: "EndOfBlock",
	Key:       "block-100",
	Data:      []byte("0x123abc..."),
}
err := engine.SendUserEvent(ctx, userEventReq)
```

### Snapshot and Restore

#### 1. Synchronous OrderBook (In-Memory Struct)
For custom storage layers, Raft state machines, or embedding into external snapshots:

```go
// 1. Capture in-memory snapshot
snapshot := book.Snapshot()

// 2. Restore state into a new OrderBook instance. Restore checks every order
// first: a snapshot it cannot hold (a price beyond 128 coefficient bits) returns
// an error wrapping ErrInvalidParam and leaves the book as it was.
restoredBook := match.NewOrderBook("BTC-USDT")
if err := restoredBook.Restore(snapshot); err != nil {
	return err
}
```

#### 2. MatchingEngine (Disk-based Multi-Market Snapshot)
Persist full multi-market engine state to disk and restore after restarts:

```go
// Take disk snapshot. The logical timestamp is required and is stored as given;
// a call without a positive one returns an error and writes nothing.
meta, err := engine.TakeSnapshot(ctx, "./snapshot", seqTimestamp)
if err != nil {
	panic(err)
}

// Restore entire engine from disk snapshot
restored := match.NewMatchingEngine("engine-1-restored", publish)
meta, err = restored.RestoreFromSnapshot("./snapshot")
if err != nil {
	panic(err)
}
_ = meta // meta.Timestamp is the timestamp the snapshot was taken with
```

## Benchmark

Run engine benchmarks:
```bash
make bench
```

Run aggregated book read-replica benchmarks:
```bash
make bench-aggrbook
```

Please refer to [docs](./docs/benchmark.md) for detailed benchmarks.
