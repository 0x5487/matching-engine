package match

// Regression tests for cloud-prep 62. They pin the two hot-path changes:
// the book owns the storage of its logs instead of taking them from a global
// pool, and a price's canonical key is computed once at entry and kept on the
// order. A price the key cannot represent is refused at entry.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// beyond128Price is 1e45: its coefficient needs 46 decimal digits, well past the
// 128 bits udecimal keeps without a big.Int.
const beyond128Price = "1000000000000000000000000000000000000000000000"

func placeAt(t *testing.T, book *OrderBook, id string, side Side, price string, size string, ts int64) *LogBatch {
	t.Helper()
	batch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
		STPMode:  protocol.STPModeNone,
		StepSize: testStepSize,
		BaseCommand: protocol.BaseCommand{
			CommandID: "cmd-" + id,
			MarketID:  book.marketID,
			UserID:    1,
			Timestamp: ts,
		},
		OrderID:   id,
		OrderType: Limit,
		Side:      side,
		Price:     udecimal.MustParse(price),
		Size:      udecimal.MustParse(size),
	})
	require.NoError(t, err)
	require.NotNil(t, batch)
	return batch
}

func requireReject(t *testing.T, batch *LogBatch, reason protocol.RejectReason) {
	t.Helper()
	require.Len(t, batch.Logs, 1)
	require.Equal(t, protocol.LogTypeReject, batch.Logs[0].Type)
	require.Equal(t, reason, batch.Logs[0].RejectReason)
}

// TestPriceBeyond128BitsIsRefused: a price whose coefficient needs more than 128
// bits has no canonical key without a string, so entry refuses it as
// invalid_payload before anything moves. The book, its depth and its depth
// version are exactly as they were.
func TestPriceBeyond128BitsIsRefused(t *testing.T) {
	t.Parallel()

	t.Run("place", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("P128")
		placeAt(t, book, "rest", Sell, "100", "1", 1)
		beforeSeq := book.SeqID()
		beforeDepth := book.GetDepth(10)

		batch := placeAt(t, book, "huge", Buy, beyond128Price, "1", 2)
		requireReject(t, batch, protocol.RejectReasonInvalidPayload)
		assert.Equal(t, beforeSeq, book.SeqID(), "a refusal does not advance the depth version")
		assert.Equal(t, beforeDepth, book.GetDepth(10), "a refusal leaves every level where it was")
		assert.Equal(t, 1, book.OrderCount(), "the refused order did not rest")
	})

	t.Run("market protection price", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("P128")
		placeAt(t, book, "rest", Sell, "100", "1", 1)
		beforeSeq := book.SeqID()

		batch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
			STPMode:  protocol.STPModeNone,
			StepSize: testStepSize,
			BaseCommand: protocol.BaseCommand{
				CommandID: "cmd-market", MarketID: book.marketID, UserID: 1, Timestamp: 2,
			},
			OrderID:   "market",
			OrderType: Market,
			Side:      Buy,
			Price:     udecimal.MustParse(beyond128Price),
			Size:      udecimal.MustParse("1"),
		})
		require.NoError(t, err)
		requireReject(t, batch, protocol.RejectReasonInvalidPayload)
		assert.Equal(t, beforeSeq, book.SeqID())
		assert.Equal(t, "1", book.LevelSize(Sell, udecimal.MustParse("100")).String(),
			"the market order did not consume the resting level")
	})

	t.Run("amend", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("P128")
		placeAt(t, book, "rest", Sell, "100", "2", 1)
		beforeSeq := book.SeqID()
		beforeDepth := book.GetDepth(10)

		batch, err := book.AmendOrder(&protocol.AmendOrderRequest{
			BaseCommand: protocol.BaseCommand{
				CommandID: "cmd-amend", MarketID: book.marketID, UserID: 1, Timestamp: 2,
			},
			OrderID:  "rest",
			NewPrice: udecimal.MustParse(beyond128Price),
		})
		require.NoError(t, err)
		requireReject(t, batch, protocol.RejectReasonInvalidPayload)
		assert.Equal(t, beforeSeq, book.SeqID())
		assert.Equal(t, beforeDepth, book.GetDepth(10))
		order, ok := book.Order("rest")
		require.True(t, ok)
		assert.Equal(t, "100", order.Price.String(), "the amend did not move the order")
	})
}

// TestLogBatchOwnsItsLogStorage pins the ownership change: LogBatch keeps a
// value array of logs and its Logs slice points into it. There is no global log
// pool between the book and its own storage.
func TestLogBatchOwnsItsLogStorage(t *testing.T) {
	t.Parallel()

	storage, ok := reflect.TypeFor[LogBatch]().FieldByName("storage")
	require.True(t, ok, "LogBatch must hold the book's value array of logs")
	require.Equal(t, reflect.Slice, storage.Type.Kind())
	require.Equal(t, "OrderBookLog", storage.Type.Elem().Name())

	src, err := os.ReadFile("order_book_log.go")
	require.NoError(t, err)
	require.NotContains(t, string(src), "sync.Pool", "the book's log path must not recycle through a pool")

	book := NewOrderBook("OWN-LOG")
	batch := placeAt(t, book, "one", Sell, "100", "1", 1)
	require.Len(t, batch.Logs, 1)
	require.Len(t, batch.storage, 1)
	require.Same(t, batch.Logs[0], &batch.storage[0], "Logs points into the batch's own storage")

	first := batch.Logs[0]
	second := placeAt(t, book, "two", Sell, "101", "1", 2)
	require.Same(t, first, second.Logs[0], "the next call reuses the same storage slot")
	require.Equal(t, "two", second.Logs[0].OrderID, "and the slot now holds the next call's log")
}

// TestPriceKeyHasNoText pins the key's shape: a canonical key is only the
// trimmed 128-bit coefficient, its scale and its sign. No string may take part,
// because a string makes map hashing slow and hides a price the book cannot key.
func TestPriceKeyHasNoText(t *testing.T) {
	t.Parallel()

	_, ok := reflect.TypeFor[priceKey]().FieldByName("text")
	require.False(t, ok, "priceKey must not carry a string")
}

// TestOrderCarriesItsPriceKey pins that the key is computed at entry and kept on
// the order, so insert, remove and resize use it instead of recomputing it.
func TestOrderCarriesItsPriceKey(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"key", "keySet"} {
		_, ok := reflect.TypeFor[Order]().FieldByName(name)
		require.True(t, ok, "Order must keep %s", name)
	}

	book := NewOrderBook("OWN-KEY")
	placeAt(t, book, "rest", Sell, "100.00", "1", 1)
	order, ok := book.findOrder("rest")
	require.True(t, ok)
	require.True(t, order.keySet, "an order that entered the book has its key")
	want, ok := priceKeyOf(udecimal.MustParse("100"))
	require.True(t, ok)
	require.Equal(t, want, order.key, "100.00 is kept under the key of 100")
	unit, ok := book.askQueue.priceList[order.key]
	require.True(t, ok, "the level is keyed by the order's key")
	require.Same(t, order, unit.head)
}

// TestQueueDoesNotRecomputePriceKeys pins the other half of the key rule: the
// queue's hot-path operations read the key the order already carries, or the
// level the ordered index carries. They must not call priceKeyOf again. levelSize
// is not in this list: a lookup by a caller's price keys that price once per call.
func TestQueueDoesNotRecomputePriceKeys(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("queue.go")
	require.NoError(t, err)
	for _, name := range []string{"doInsert", "removeOrder", "resizeOrder"} {
		body := functionSource(t, string(src), name)
		assert.NotContains(t, body, "priceKeyOf", "%s must use the order's key", name)
		assert.Contains(t, body, "order.key", "%s must read the order's key", name)
	}
	// The match loop reads the best level on every step, and depth and snapshots
	// walk the levels in order: the ordered index carries each level's unit, so
	// none of them keys a price again.
	for _, name := range []string{"peekHeadOrder", "popHeadOrder", "toSnapshot", "PriceUnit"} {
		body := functionSource(t, string(src), name)
		assert.NotContains(t, body, "priceKeyOf", "%s must take the level from the ordered index", name)
	}
}

// functionSource returns the source text of one function in src.
func functionSource(t *testing.T, src, name string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "queue.go", src, 0)
	require.NoError(t, err)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name {
			continue
		}
		start := fset.Position(fn.Pos()).Offset
		end := fset.Position(fn.End()).Offset
		return src[start:end]
	}
	t.Fatalf("function %s not found", name)
	return ""
}

// TestLogBatch_ReusedSlotStartsClean: reusing a slot must not leave a field of
// the previous log behind. Each call recycles the same storage, so a Match slot
// later used by a Reject must not report the earlier match's amount, trade or
// maker.
func TestLogBatch_ReusedSlotStartsClean(t *testing.T) {
	t.Parallel()

	book := NewOrderBook("REUSE-LOG")
	placeAt(t, book, "maker", Sell, "100", "1", 1)
	batch := placeAt(t, book, "taker", Buy, "100", "1", 2)
	require.Len(t, batch.Logs, 1)
	match := batch.Logs[0]
	require.Equal(t, protocol.LogTypeMatch, match.Type)
	require.Equal(t, "maker", match.MakerOrder.ID)
	require.False(t, match.Amount.IsZero())

	batch = placeAt(t, book, "bad", Buy, "0", "1", 3)
	require.Len(t, batch.Logs, 1)
	reject := batch.Logs[0]
	require.Equal(t, protocol.LogTypeReject, reject.Type)
	assert.True(t, reject.Amount.IsZero(), "the match amount did not survive into the reject")
	assert.True(t, reject.MatchSize.IsZero())
	assert.True(t, reject.Remaining.IsZero())
	assert.Zero(t, reject.TradeID)
	assert.Empty(t, reject.MakerOrder.ID, "the match maker did not survive into the reject")
	assert.Zero(t, reject.SeqID)
}

// TestCancelAfterPartialFill: a cancel after a maker has traded part of its size
// reports the remaining total and removes exactly the visible part still resting.
func TestCancelAfterPartialFill(t *testing.T) {
	t.Parallel()

	book := NewOrderBook("CANCEL-PARTIAL")
	placeAt(t, book, "maker", Sell, "100", "5", 1)
	batch := placeAt(t, book, "taker", Buy, "100", "2", 2)
	require.Len(t, batch.Logs, 1)
	require.Equal(t, protocol.LogTypeMatch, batch.Logs[0].Type)

	cancel, err := cancelBatch(book, &protocol.CancelOrderRequest{
		BaseCommand: protocol.BaseCommand{
			CommandID: "cmd-cancel", MarketID: book.marketID, UserID: 1, Timestamp: 3,
		},
		OrderID: "maker",
	})
	require.NoError(t, err)
	require.Len(t, cancel.Logs, 1)
	log := cancel.Logs[0]
	assert.Equal(t, protocol.LogTypeCancel, log.Type)
	assert.Equal(t, "maker", log.OrderID)
	assert.Equal(t, "100", log.Price.String())
	assert.Equal(t, "3", log.Remaining.String(), "the part that traded is gone")
	assert.Equal(t, "3", log.VisibleRemoved.String(), "all remaining visible size leaves the book")
	assert.Equal(t, uint64(3), book.SeqID())
	assert.Zero(t, book.OrderCount())
	assert.True(t, book.LevelSize(Sell, udecimal.MustParse("100")).IsZero())
	assert.Empty(t, book.GetDepth(10).Asks)
}

// TestRestoreRefusesAPriceWithoutAKey: a snapshot holding a price the book cannot
// key is refused as a whole. Restore checks every order before it inserts any, so
// a refused snapshot leaves the book exactly as it was: no order, no level, the
// same depth version.
func TestRestoreRefusesAPriceWithoutAKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		bids []*Order
		asks []*Order
	}{
		{name: "only order", asks: []*Order{hugeAsk()}},
		{
			name: "after a valid order",
			bids: []*Order{{ID: "ok", Side: Buy, Price: udecimal.MustParse("100"), Size: udecimal.MustParse("1")}},
			asks: []*Order{hugeAsk()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			book := NewOrderBook("RESTORE-KEY")
			err := book.Restore(&OrderBookSnapshot{MarketID: "RESTORE-KEY", SeqID: 9, Bids: tt.bids, Asks: tt.asks})
			require.ErrorIs(t, err, ErrInvalidParam)
			assert.Zero(t, book.SeqID(), "a refused snapshot does not set the depth version")
			assert.Zero(t, book.bidQueue.orderCount()+book.askQueue.orderCount(), "no order was inserted")
			assert.Zero(t, book.bidQueue.depthCount()+book.askQueue.depthCount(), "no level was created")
		})
	}
}

// hugeAsk is a resting ask whose price needs more than 128 coefficient bits.
func hugeAsk() *Order {
	return &Order{ID: "huge", Side: Sell, Price: udecimal.MustParse(beyond128Price), Size: udecimal.MustParse("1")}
}
