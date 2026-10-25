package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// cancelBatch is the batch of one cancel for tests that read only the logs. The facts about the order are pinned by
// the tests in this file.
func cancelBatch(book *OrderBook, req *protocol.CancelOrderRequest) (*LogBatch, error) {
	res, err := book.CancelOrder(req)
	return res.Batch, err
}

// cancelResultOf is a cancel of id sent by user at the book's second logical instant. Its CommandID is non-empty, as
// every command's is, and the market is the book's own.
func cancelResultOf(id string, user uint64) *protocol.CancelOrderRequest {
	return &protocol.CancelOrderRequest{
		BaseCommand: protocol.BaseCommand{CommandID: "cancel-" + id, UserID: user, Timestamp: 2},
		OrderID:     id,
	}
}

// TestCancelOrderReportsTheOrderBeforeItRemovesIt pins the facts one cancel reports from its single lookup: the owner,
// the filled base and the total remaining base before the cancel, visible plus hidden. The expected values are the
// placements' own literals, not another read of the book.
func TestCancelOrderReportsTheOrderBeforeItRemovesIt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		side          Side
		size          float64
		visible       string  // zero means a whole order, not an iceberg
		take          float64 // zero means nothing trades before the cancel
		wantRemaining string
		wantFilled    string
	}{
		{
			name: "unfilled buy", side: Buy, size: 5, wantRemaining: "5", wantFilled: "0",
		},
		{
			name: "unfilled sell", side: Sell, size: 5, wantRemaining: "5", wantFilled: "0",
		},
		{
			name: "partly filled sell", side: Sell, size: 5, take: 2, wantRemaining: "3", wantFilled: "2",
		},
		{
			name: "iceberg keeps its hidden part in the reported remaining",
			side: Sell, size: 10, visible: "4", take: 6, wantRemaining: "4", wantFilled: "6",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := NewOrderBook("BTC-USDT")
			resting := newPlaceCmd("resting", Limit, tc.side, 100, tc.size)
			resting.UserID = 7
			if tc.visible != "" {
				resting.VisibleSize = udecimal.MustParse(tc.visible)
			}
			placeCopy(t, book, resting)
			if tc.take != 0 {
				taker := newPlaceCmd("taker", Limit, oppositeSide(tc.side), 100, tc.take)
				taker.UserID = 8
				placeCopy(t, book, taker)
			}

			res, err := book.CancelOrder(cancelResultOf("resting", 7))
			require.NoError(t, err)

			require.Len(t, res.Batch.Logs, 1)
			assert.Equal(t, protocol.LogTypeCancel, res.Batch.Logs[0].Type)
			assert.True(t, res.Found, "the book held the order")
			assert.Equal(t, uint64(7), res.UserID, "the order's owner, not the request's")
			assert.True(t, res.FilledSize.Equal(udecimal.MustParse(tc.wantFilled)),
				"filled base before the cancel: %s", res.FilledSize)
			assert.True(t, res.Remaining.Equal(udecimal.MustParse(tc.wantRemaining)),
				"total remaining before the cancel: %s", res.Remaining)
			_, held := book.Order("resting")
			assert.False(t, held, "the acknowledged cancel removed the order")
		})
	}
}

// TestCancelOrderReportsNoFoundOrderWhenItHoldsNone: an ID the book does not hold, whether it never did or its order
// traded away whole, is an OrderNotFound reject with no order facts. The book is unchanged.
func TestCancelOrderReportsNoFoundOrderWhenItHoldsNone(t *testing.T) {
	t.Parallel()

	t.Run("an id the book never held", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		res, err := book.CancelOrder(cancelResultOf("missing", 7))
		require.NoError(t, err)

		assert.False(t, res.Found)
		assert.Zero(t, res.UserID)
		assert.True(t, res.FilledSize.IsZero())
		assert.True(t, res.Remaining.IsZero())
		require.Len(t, res.Batch.Logs, 1)
		assert.Equal(t, protocol.LogTypeReject, res.Batch.Logs[0].Type)
		assert.Equal(t, protocol.RejectReasonOrderNotFound, res.Batch.Logs[0].RejectReason)
		assert.Equal(t, 0, book.OrderCount())
	})

	t.Run("an order that traded away whole", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeCopy(t, book, routedPlace("maker", 7, Sell, 100, 5, 3))
		placeCopy(t, book, routedPlace("taker", 8, Buy, 100, 5, 4))

		res, err := book.CancelOrder(cancelResultOf("maker", 7))
		require.NoError(t, err)

		assert.False(t, res.Found)
		assert.Zero(t, res.UserID)
		assert.True(t, res.Remaining.IsZero())
		require.Len(t, res.Batch.Logs, 1)
		assert.Equal(t, protocol.RejectReasonOrderNotFound, res.Batch.Logs[0].RejectReason)
		assert.Equal(t, 0, book.OrderCount())
	})
}

// TestCancelOrderReportsTheOrderItFoundForAnotherUser: the request names another user than the order's owner. The
// answer stays an OrderNotFound reject and the order stays on the book, but the lookup found it, so the caller can
// tell a wrong owner (a state divergence for a caller that owns the order index) from an order that is gone.
func TestCancelOrderReportsTheOrderItFoundForAnotherUser(t *testing.T) {
	t.Parallel()
	book := NewOrderBook("BTC-USDT")
	placeCopy(t, book, routedPlace("maker", 7, Sell, 100, 5, 3))

	res, err := book.CancelOrder(cancelResultOf("maker", 8))
	require.NoError(t, err)

	assert.True(t, res.Found, "the lookup found the order; only its owner differs")
	assert.Equal(t, uint64(7), res.UserID)
	assert.True(t, res.Remaining.Equal(udecimal.MustParse("5")))
	assert.True(t, res.FilledSize.IsZero())
	require.Len(t, res.Batch.Logs, 1)
	assert.Equal(t, protocol.LogTypeReject, res.Batch.Logs[0].Type)
	assert.Equal(t, protocol.RejectReasonOrderNotFound, res.Batch.Logs[0].RejectReason)
	remaining, held := book.Remaining("maker")
	assert.True(t, held, "a cancel that named the wrong user removes nothing")
	assert.True(t, remaining.Equal(udecimal.MustParse("5")))
}

// TestCancelOrderReportsTheOrderItRefusedForAnInvalidTimestamp: a request the book refuses before canceling still
// reports the order its one lookup found, so a caller can answer with the order's quantities. The order is untouched.
func TestCancelOrderReportsTheOrderItRefusedForAnInvalidTimestamp(t *testing.T) {
	t.Parallel()
	book := NewOrderBook("BTC-USDT")
	placeCopy(t, book, routedPlace("maker", 7, Sell, 100, 5, 3))

	req := cancelResultOf("maker", 7)
	req.Timestamp = 0
	res, err := book.CancelOrder(req)
	require.NoError(t, err)

	assert.True(t, res.Found)
	assert.Equal(t, uint64(7), res.UserID)
	assert.True(t, res.Remaining.Equal(udecimal.MustParse("5")))
	require.Len(t, res.Batch.Logs, 1)
	assert.Equal(t, protocol.LogTypeReject, res.Batch.Logs[0].Type)
	assert.Equal(t, protocol.RejectReasonInvalidPayload, res.Batch.Logs[0].RejectReason)
	remaining, held := book.Remaining("maker")
	assert.True(t, held, "an invalid payload removes nothing")
	assert.True(t, remaining.Equal(udecimal.MustParse("5")))
}

// oppositeSide is the side an order crossing side must have.
func oppositeSide(side Side) Side {
	if side == Buy {
		return Sell
	}
	return Buy
}
