package match

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// placeDepthTest places a limit order and keeps the batch away from the caller: the book reclaims it on the next call.
func placeDepthTest(t *testing.T, book *OrderBook, id string, side Side, price, size float64) {
	t.Helper()
	req := newPlaceCmd(id, protocol.OrderTypeLimit, side, price, size)
	req.MarketID = book.marketID
	req.CommandID = "cmd-" + id
	req.Timestamp = 1
	_, err := book.PlaceOrder(req)
	require.NoError(t, err)
}

// cancelDepthTest cancels an order and keeps the batch away from the caller.
func cancelDepthTest(t *testing.T, book *OrderBook, id string) {
	t.Helper()
	req := newCancelCmd(id)
	req.MarketID = book.marketID
	req.Timestamp = 1
	_, err := cancelBatch(book, req)
	require.NoError(t, err)
}

// TestOrderBookDepthCountIsTheBooksPriceLevels: DepthCount is the book's own count of price levels on a side. One level is
// one price however many orders rest on it, and the count follows an add, a partial fill, a full fill and a cancel.
func TestOrderBookDepthCountIsTheBooksPriceLevels(t *testing.T) {
	t.Parallel()

	t.Run("an empty book has no levels", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		assert.Zero(t, book.DepthCount(Buy))
		assert.Zero(t, book.DepthCount(Sell))
	})

	t.Run("orders at one price are one level and a new price adds one", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeDepthTest(t, book, "b1", Buy, 100, 1)
		placeDepthTest(t, book, "b2", Buy, 100, 2)
		placeDepthTest(t, book, "b3", Buy, 99, 1)
		placeDepthTest(t, book, "a1", Sell, 101, 1)

		assert.Equal(t, 2, book.DepthCount(Buy), "100 and 99")
		assert.Equal(t, 1, book.DepthCount(Sell), "101")
		assert.Equal(t, 4, book.OrderCount(), "two orders share the bid at 100")
	})

	t.Run("a partial fill leaves the level and a full fill removes it", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeDepthTest(t, book, "b1", Buy, 100, 1)
		placeDepthTest(t, book, "b2", Buy, 100, 1)
		placeDepthTest(t, book, "b3", Buy, 99, 1)

		// The sell takes b1 whole and half of b2: the bid at 100 still has an order, and the taker fills in full.
		placeDepthTest(t, book, "a1", Sell, 100, 1.5)
		assert.Equal(t, 2, book.DepthCount(Buy), "100 still has b2's remainder, and 99 has b3")
		assert.Zero(t, book.DepthCount(Sell), "a1 filled in full")

		// A second sell takes the rest of 100 whole: that level is gone, and 99 is the only bid left.
		placeDepthTest(t, book, "a2", Sell, 100, 0.5)
		assert.Equal(t, 1, book.DepthCount(Buy), "99 is the only bid level left")
		assert.Zero(t, book.DepthCount(Sell))

		// A third sell takes 99 whole and rests its remainder there, which is one new ask level.
		placeDepthTest(t, book, "a3", Sell, 99, 1.5)
		assert.Zero(t, book.DepthCount(Buy))
		assert.Equal(t, 1, book.DepthCount(Sell), "a3's remainder rests at 99")
	})

	t.Run("a cancel removes a level only when its last order goes", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeDepthTest(t, book, "b1", Buy, 99, 1)
		placeDepthTest(t, book, "b2", Buy, 99, 1)
		cancelDepthTest(t, book, "b1")
		assert.Equal(t, 1, book.DepthCount(Buy), "b2 still holds the level")
		cancelDepthTest(t, book, "b2")
		assert.Zero(t, book.DepthCount(Buy))
	})

	t.Run("a restore rebuilds the levels", func(t *testing.T) {
		t.Parallel()
		live := NewOrderBook("BTC-USDT")
		placeDepthTest(t, live, "b1", Buy, 100, 1)
		placeDepthTest(t, live, "b2", Buy, 100, 2)
		placeDepthTest(t, live, "b3", Buy, 99, 1)
		placeDepthTest(t, live, "a1", Sell, 101, 1)

		restored := NewOrderBook("BTC-USDT")
		require.NoError(t, restored.Restore(live.Snapshot()))
		assert.Equal(t, live.DepthCount(Buy), restored.DepthCount(Buy))
		assert.Equal(t, live.DepthCount(Sell), restored.DepthCount(Sell))
		assert.Equal(t, live.OrderCount(), restored.OrderCount())
	})
}
