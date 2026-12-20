package match

import (
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

func assertOutcome(t *testing.T, got, want CancelOutcome, msg string) {
	t.Helper()
	assert.Equal(t, want.Done, got.Done, "%s: Done", msg)
	assert.Equal(t, want.Found, got.Found, "%s: Found", msg)
	assert.Equal(t, want.UserID, got.UserID, "%s: UserID", msg)
	assert.True(
		t,
		want.FilledSize.Equal(got.FilledSize),
		"%s: FilledSize got %s want %s",
		msg,
		got.FilledSize,
		want.FilledSize,
	)
	assert.True(
		t,
		want.Remaining.Equal(got.Remaining),
		"%s: Remaining got %s want %s",
		msg,
		got.Remaining,
		want.Remaining,
	)
	assert.Equal(t, want.Reason, got.Reason, "%s: Reason", msg)
}

func assertDepthMatches(t *testing.T, book *OrderBook, agg *AggregatedBook) {
	t.Helper()
	assert.Equal(t, book.SeqID(), agg.SequenceID(), "depth version")
	want := book.GetDepth(1000)
	got := agg.GetDepth(1000)
	require.Len(t, got.Asks, len(want.Asks), "asks level count")
	for i := range want.Asks {
		assert.Equal(t, want.Asks[i].Price, got.Asks[i].Price, "ask[%d] price", i)
		assert.Equal(t, want.Asks[i].Size, got.Asks[i].Size, "ask[%d] size", i)
	}
	require.Len(t, got.Bids, len(want.Bids), "bids level count")
	for i := range want.Bids {
		assert.Equal(t, want.Bids[i].Price, got.Bids[i].Price, "bid[%d] price", i)
		assert.Equal(t, want.Bids[i].Size, got.Bids[i].Size, "bid[%d] size", i)
	}
}

func outcomeFromSingleResult(res CancelResult) CancelOutcome {
	var reason protocol.RejectReason
	if len(res.Batch.Logs) == 1 && res.Batch.Logs[0].Type == protocol.LogTypeReject {
		reason = res.Batch.Logs[0].RejectReason
	}
	return CancelOutcome{
		Done:       true,
		Found:      res.Found,
		UserID:     res.UserID,
		FilledSize: res.FilledSize,
		Remaining:  res.Remaining,
		Reason:     reason,
	}
}

func callCancelOrdersRecover(book *OrderBook, req *CancelOrdersRequest, outcomes []CancelOutcome) (panicked any) {
	defer func() {
		panicked = recover()
	}()
	_, _ = book.CancelOrders(req, outcomes)
	return nil
}

func TestCancelOrders_CancelsThreeOrdersInOneVersion(t *testing.T) {
	t.Parallel()
	book := NewOrderBook("BTC-USDT")
	placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 5, 1))
	iceberg := routedPlace("o2", 7, Buy, 101, 10, 1)
	iceberg.VisibleSize = udecimal.MustParse("4")
	placeCopy(t, book, iceberg)
	placeCopy(t, book, routedPlace("o3", 7, Buy, 99, 3, 1))
	placeCopy(t, book, routedPlace("t1", 8, Sell, 101, 2, 2))
	require.Equal(t, uint64(4), book.SeqID())

	outcomes := make([]CancelOutcome, 3)
	batch, err := book.CancelOrders(&CancelOrdersRequest{
		CommandID: "cmd-batch",
		UserID:    7,
		Timestamp: 10,
		OrderIDs:  []string{"o1", "o2", "o3"},
	}, outcomes)
	require.NoError(t, err)

	assertOutcome(
		t,
		outcomes[0],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("5"),
		},
		"o1",
	)
	assertOutcome(
		t,
		outcomes[1],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.MustParse("2"),
			Remaining:  udecimal.MustParse("8"),
		},
		"o2",
	)
	assertOutcome(
		t,
		outcomes[2],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("3"),
		},
		"o3",
	)
	assert.Equal(t, uint64(5), book.SeqID())

	require.Len(t, batch.Logs, 3)
	wantLogs := []struct {
		orderID        string
		price          string
		remaining      string
		visibleRemoved string
	}{
		{"o1", "100", "5", "5"},
		{"o2", "101", "8", "2"},
		{"o3", "99", "3", "3"},
	}
	for i, w := range wantLogs {
		l := batch.Logs[i]
		assert.Equal(t, protocol.LogTypeCancel, l.Type, "log[%d] type", i)
		assert.Equal(t, uint64(5), l.SeqID, "log[%d] seq", i)
		assert.Equal(t, "cmd-batch", l.CommandID, "log[%d] commandID", i)
		assert.Equal(t, protocol.CancelReasonUser, l.CancelReason, "log[%d] cancelReason", i)
		assert.Equal(t, w.orderID, l.OrderID, "log[%d] orderID", i)
		assert.Equal(t, uint64(7), l.UserID, "log[%d] userID", i)
		assert.Equal(t, int64(10), l.Timestamp, "log[%d] timestamp", i)
		assert.True(t, l.Price.Equal(udecimal.MustParse(w.price)), "log[%d] price %s", i, l.Price)
		assert.True(t, l.Remaining.Equal(udecimal.MustParse(w.remaining)), "log[%d] remaining %s", i, l.Remaining)
		assert.True(
			t,
			l.VisibleRemoved.Equal(udecimal.MustParse(w.visibleRemoved)),
			"log[%d] visibleRemoved %s",
			i,
			l.VisibleRemoved,
		)
	}
	for _, id := range []string{"o1", "o2", "o3"} {
		_, held := book.Order(id)
		assert.False(t, held, "order %s should be removed", id)
	}
	assert.Equal(t, 0, book.OrderCount())
}

func TestCancelOrders_MissingOrders(t *testing.T) {
	t.Parallel()

	t.Run("middle order missing", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
		placeCopy(t, book, routedPlace("o3", 7, Buy, 99, 4, 1))
		require.Equal(t, uint64(2), book.SeqID())

		outcomes := make([]CancelOutcome, 3)
		batch, err := book.CancelOrders(&CancelOrdersRequest{
			CommandID: "cmd-batch",
			UserID:    7,
			Timestamp: 10,
			OrderIDs:  []string{"o1", "missing", "o3"},
		}, outcomes)
		require.NoError(t, err)

		assertOutcome(
			t,
			outcomes[0],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("2"),
			},
			"o1",
		)
		assertOutcome(
			t,
			outcomes[1],
			CancelOutcome{Done: true, Found: false, Reason: protocol.RejectReasonOrderNotFound},
			"missing",
		)
		assertOutcome(
			t,
			outcomes[2],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("4"),
			},
			"o3",
		)
		assert.Equal(t, uint64(3), book.SeqID())
		assert.Equal(t, 0, book.OrderCount())

		require.Len(t, batch.Logs, 3)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[0].Type)
		assert.Equal(t, uint64(3), batch.Logs[0].SeqID)
		assert.Equal(t, "o1", batch.Logs[0].OrderID)
		assert.Equal(t, protocol.LogTypeReject, batch.Logs[1].Type)
		assert.Equal(t, uint64(0), batch.Logs[1].SeqID)
		assert.Equal(t, "missing", batch.Logs[1].OrderID)
		assert.Equal(t, protocol.RejectReasonOrderNotFound, batch.Logs[1].RejectReason)
		assert.Equal(t, "cmd-batch", batch.Logs[1].CommandID)
		assert.Equal(t, uint64(7), batch.Logs[1].UserID)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[2].Type)
		assert.Equal(t, uint64(3), batch.Logs[2].SeqID)
		assert.Equal(t, "o3", batch.Logs[2].OrderID)
	})

	t.Run("all orders missing", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeCopy(t, book, routedPlace("other", 9, Sell, 105, 1, 1))
		require.Equal(t, uint64(1), book.SeqID())

		ids := []string{"m1", "m2", "m3"}
		outcomes := make([]CancelOutcome, len(ids))
		batch, err := book.CancelOrders(&CancelOrdersRequest{
			CommandID: "cmd-batch",
			UserID:    7,
			Timestamp: 10,
			OrderIDs:  ids,
		}, outcomes)
		require.NoError(t, err)

		require.Len(t, batch.Logs, 3)
		for i, id := range ids {
			assertOutcome(
				t,
				outcomes[i],
				CancelOutcome{Done: true, Found: false, Reason: protocol.RejectReasonOrderNotFound},
				id,
			)
			l := batch.Logs[i]
			assert.Equal(t, protocol.LogTypeReject, l.Type, "log[%d] type", i)
			assert.Equal(t, uint64(0), l.SeqID, "log[%d] seq", i)
			assert.Equal(t, id, l.OrderID, "log[%d] orderID", i)
			assert.Equal(t, "cmd-batch", l.CommandID, "log[%d] commandID", i)
			assert.Equal(t, uint64(7), l.UserID, "log[%d] userID", i)
			assert.Equal(t, protocol.RejectReasonOrderNotFound, l.RejectReason, "log[%d] reason", i)
		}
		assert.Equal(t, uint64(1), book.SeqID())
		assert.Equal(t, 1, book.OrderCount())
		_, held := book.Order("other")
		assert.True(t, held)
	})
}

func TestCancelOrders_WrongOwnerKeepsOrder(t *testing.T) {
	t.Parallel()
	book := NewOrderBook("BTC-USDT")
	placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
	placeCopy(t, book, routedPlace("o2", 8, Buy, 99, 5, 1))
	placeCopy(t, book, routedPlace("o3", 7, Buy, 98, 4, 1))
	require.Equal(t, uint64(3), book.SeqID())

	outcomes := make([]CancelOutcome, 3)
	batch, err := book.CancelOrders(&CancelOrdersRequest{
		CommandID: "cmd-batch",
		UserID:    7,
		Timestamp: 10,
		OrderIDs:  []string{"o1", "o2", "o3"},
	}, outcomes)
	require.NoError(t, err)

	assertOutcome(
		t,
		outcomes[0],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("2"),
		},
		"o1",
	)
	assertOutcome(
		t,
		outcomes[1],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     8,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("5"),
			Reason:     protocol.RejectReasonOrderNotFound,
		},
		"o2",
	)
	assertOutcome(
		t,
		outcomes[2],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("4"),
		},
		"o3",
	)
	assert.Equal(t, uint64(4), book.SeqID())

	require.Len(t, batch.Logs, 3)
	assert.Equal(t, protocol.LogTypeCancel, batch.Logs[0].Type)
	assert.Equal(t, uint64(4), batch.Logs[0].SeqID)
	assert.Equal(t, "o1", batch.Logs[0].OrderID)
	assert.Equal(t, protocol.LogTypeReject, batch.Logs[1].Type)
	assert.Equal(t, uint64(0), batch.Logs[1].SeqID)
	assert.Equal(t, "o2", batch.Logs[1].OrderID)
	assert.Equal(t, uint64(7), batch.Logs[1].UserID)
	assert.Equal(t, protocol.RejectReasonOrderNotFound, batch.Logs[1].RejectReason)
	assert.Equal(t, protocol.LogTypeCancel, batch.Logs[2].Type)
	assert.Equal(t, uint64(4), batch.Logs[2].SeqID)
	assert.Equal(t, "o3", batch.Logs[2].OrderID)

	_, held1 := book.Order("o1")
	assert.False(t, held1)
	rem2, held2 := book.Remaining("o2")
	assert.True(t, held2)
	assert.True(t, rem2.Equal(udecimal.MustParse("5")))
	_, held3 := book.Order("o3")
	assert.False(t, held3)
}

func TestCancelOrders_DuplicateEmptyAndBadTimestamp(t *testing.T) {
	t.Parallel()

	t.Run("duplicate order ID", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
		placeCopy(t, book, routedPlace("o2", 7, Buy, 99, 3, 1))

		outcomes := make([]CancelOutcome, 3)
		batch, err := book.CancelOrders(&CancelOrdersRequest{
			CommandID: "cmd-batch",
			UserID:    7,
			Timestamp: 10,
			OrderIDs:  []string{"o1", "o1", "o2"},
		}, outcomes)
		require.NoError(t, err)

		assertOutcome(
			t,
			outcomes[0],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("2"),
			},
			"first o1",
		)
		assertOutcome(
			t,
			outcomes[1],
			CancelOutcome{Done: true, Found: false, Reason: protocol.RejectReasonOrderNotFound},
			"second o1",
		)
		assertOutcome(
			t,
			outcomes[2],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("3"),
			},
			"o2",
		)
		assert.Equal(t, uint64(3), book.SeqID())
		assert.Equal(t, 0, book.OrderCount())

		require.Len(t, batch.Logs, 3)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[0].Type)
		assert.Equal(t, uint64(3), batch.Logs[0].SeqID)
		assert.Equal(t, "o1", batch.Logs[0].OrderID)
		assert.Equal(t, protocol.LogTypeReject, batch.Logs[1].Type)
		assert.Equal(t, uint64(0), batch.Logs[1].SeqID)
		assert.Equal(t, "o1", batch.Logs[1].OrderID)
		assert.Equal(t, protocol.RejectReasonOrderNotFound, batch.Logs[1].RejectReason)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[2].Type)
		assert.Equal(t, uint64(3), batch.Logs[2].SeqID)
		assert.Equal(t, "o2", batch.Logs[2].OrderID)
	})

	t.Run("empty order ID", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT")
		placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
		placeCopy(t, book, routedPlace("o2", 7, Buy, 99, 3, 1))

		outcomes := make([]CancelOutcome, 3)
		batch, err := book.CancelOrders(&CancelOrdersRequest{
			CommandID: "cmd-batch",
			UserID:    7,
			Timestamp: 10,
			OrderIDs:  []string{"o1", "", "o2"},
		}, outcomes)
		require.NoError(t, err)

		assertOutcome(
			t,
			outcomes[0],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("2"),
			},
			"o1",
		)
		assertOutcome(
			t,
			outcomes[1],
			CancelOutcome{Done: true, Found: false, Reason: protocol.RejectReasonInvalidPayload},
			"empty",
		)
		assertOutcome(
			t,
			outcomes[2],
			CancelOutcome{
				Done:       true,
				Found:      true,
				UserID:     7,
				FilledSize: udecimal.Zero,
				Remaining:  udecimal.MustParse("3"),
			},
			"o2",
		)
		assert.Equal(t, uint64(3), book.SeqID())
		assert.Equal(t, 0, book.OrderCount())

		require.Len(t, batch.Logs, 3)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[0].Type)
		assert.Equal(t, uint64(3), batch.Logs[0].SeqID)
		assert.Equal(t, protocol.LogTypeReject, batch.Logs[1].Type)
		assert.Equal(t, uint64(0), batch.Logs[1].SeqID)
		assert.Empty(t, batch.Logs[1].OrderID)
		assert.Equal(t, protocol.RejectReasonInvalidPayload, batch.Logs[1].RejectReason)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[2].Type)
		assert.Equal(t, uint64(3), batch.Logs[2].SeqID)
	})

	for _, tc := range []struct {
		name string
		ts   int64
	}{
		{name: "zero timestamp", ts: 0},
		{name: "negative timestamp", ts: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := NewOrderBook("BTC-USDT")
			placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
			placeCopy(t, book, routedPlace("o2", 7, Buy, 99, 3, 1))

			ids := []string{"o1", "missing", "o2"}
			outcomes := make([]CancelOutcome, len(ids))
			batch, err := book.CancelOrders(&CancelOrdersRequest{
				CommandID: "cmd-batch",
				UserID:    7,
				Timestamp: tc.ts,
				OrderIDs:  ids,
			}, outcomes)
			require.NoError(t, err)

			assertOutcome(
				t,
				outcomes[0],
				CancelOutcome{
					Done:       true,
					Found:      true,
					UserID:     7,
					FilledSize: udecimal.Zero,
					Remaining:  udecimal.MustParse("2"),
					Reason:     protocol.RejectReasonInvalidPayload,
				},
				"o1",
			)
			assertOutcome(
				t,
				outcomes[1],
				CancelOutcome{Done: true, Found: false, Reason: protocol.RejectReasonInvalidPayload},
				"missing",
			)
			assertOutcome(
				t,
				outcomes[2],
				CancelOutcome{
					Done:       true,
					Found:      true,
					UserID:     7,
					FilledSize: udecimal.Zero,
					Remaining:  udecimal.MustParse("3"),
					Reason:     protocol.RejectReasonInvalidPayload,
				},
				"o2",
			)

			require.Len(t, batch.Logs, 3)
			for i, id := range ids {
				l := batch.Logs[i]
				assert.Equal(t, protocol.LogTypeReject, l.Type, "log[%d] type", i)
				assert.Equal(t, uint64(0), l.SeqID, "log[%d] seq", i)
				assert.Equal(t, id, l.OrderID, "log[%d] orderID", i)
				assert.Equal(t, "cmd-batch", l.CommandID, "log[%d] commandID", i)
				assert.Equal(t, tc.ts, l.Timestamp, "log[%d] timestamp", i)
				assert.Equal(t, protocol.RejectReasonInvalidPayload, l.RejectReason, "log[%d] reason", i)
			}
			assert.Equal(t, uint64(2), book.SeqID())
			assert.Equal(t, 2, book.OrderCount())
		})
	}
}

func TestCancelOrders_InvalidParamsLeaveStateAndPreviousBatch(t *testing.T) {
	t.Parallel()
	sentinel := CancelOutcome{
		Done:       true,
		Found:      true,
		UserID:     999,
		FilledSize: udecimal.MustParse("1"),
		Remaining:  udecimal.MustParse("2"),
		Reason:     protocol.RejectReasonOrderNotFound,
	}

	tests := []struct {
		name     string
		req      *CancelOrdersRequest
		outcomes []CancelOutcome
	}{
		{name: "nil request empty outcomes", req: nil, outcomes: []CancelOutcome{}},
		{name: "nil request with outcome slot", req: nil, outcomes: []CancelOutcome{sentinel}},
		{
			name:     "nil order IDs",
			req:      &CancelOrdersRequest{CommandID: "c", UserID: 7, Timestamp: 10},
			outcomes: []CancelOutcome{},
		},
		{
			name:     "empty order IDs",
			req:      &CancelOrdersRequest{CommandID: "c", UserID: 7, Timestamp: 10, OrderIDs: []string{}},
			outcomes: []CancelOutcome{},
		},
		{
			name:     "shorter outcomes slice",
			req:      &CancelOrdersRequest{CommandID: "c", UserID: 7, Timestamp: 10, OrderIDs: []string{"o1", "o2"}},
			outcomes: []CancelOutcome{sentinel},
		},
		{
			name:     "longer outcomes slice",
			req:      &CancelOrdersRequest{CommandID: "c", UserID: 7, Timestamp: 10, OrderIDs: []string{"o1"}},
			outcomes: []CancelOutcome{sentinel, sentinel},
		},
		{
			name:     "nil outcomes slice",
			req:      &CancelOrdersRequest{CommandID: "c", UserID: 7, Timestamp: 10, OrderIDs: []string{"o1"}},
			outcomes: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := NewOrderBook("BTC-USDT")
			prevBatch, err := book.PlaceOrder(batchPlace("BTC-USDT", "o1", Buy, 100, 1))
			require.NoError(t, err)
			require.Equal(t, uint64(1), book.SeqID())

			batch, err := book.CancelOrders(tc.req, tc.outcomes)
			require.ErrorIs(t, err, ErrInvalidParam)
			assert.Nil(t, batch)
			assert.Equal(t, uint64(1), book.SeqID())
			assert.Equal(t, 1, book.OrderCount())
			require.Len(t, prevBatch.Logs, 1)
			assert.Equal(t, protocol.LogTypeOpen, prevBatch.Logs[0].Type)
			assert.Equal(t, "cmd-o1", prevBatch.Logs[0].CommandID)
			assert.Equal(t, "o1", prevBatch.Logs[0].OrderID)
			for i := range tc.outcomes {
				assertOutcome(t, tc.outcomes[i], sentinel, "unchanged outcome")
			}
		})
	}
}

func TestCancelOrders_PanicReportsDoneOrdersAndZeroesRest(t *testing.T) {
	t.Parallel()
	book := NewOrderBook("BTC-USDT")
	placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))
	placeCopy(t, book, routedPlace("o2", 7, Buy, 99, 3, 1))
	placeCopy(t, book, routedPlace("o3", 7, Buy, 98, 4, 1))
	require.Equal(t, uint64(3), book.SeqID())

	o2, ok := book.findOrder("o2")
	require.True(t, ok)
	delete(book.bidQueue.priceList, o2.key)

	stale := CancelOutcome{
		Done:       true,
		Found:      true,
		UserID:     999,
		FilledSize: udecimal.MustParse("1"),
		Remaining:  udecimal.MustParse("2"),
		Reason:     protocol.RejectReasonInvalidPayload,
	}
	outcomes := []CancelOutcome{stale, stale, stale}

	panicked := callCancelOrdersRecover(book, &CancelOrdersRequest{
		CommandID: "cmd-batch",
		UserID:    7,
		Timestamp: 10,
		OrderIDs:  []string{"o1", "o2", "o3"},
	}, outcomes)

	require.Equal(t, "matching-engine: order o2 has no price level", panicked)
	assertOutcome(
		t,
		outcomes[0],
		CancelOutcome{
			Done:       true,
			Found:      true,
			UserID:     7,
			FilledSize: udecimal.Zero,
			Remaining:  udecimal.MustParse("2"),
		},
		"o1",
	)
	assert.Equal(t, CancelOutcome{}, outcomes[1], "second outcome must be zero value")
	assert.Equal(t, CancelOutcome{}, outcomes[2], "third outcome must be zero value")

	_, held1 := book.Order("o1")
	assert.False(t, held1)
	assert.Equal(t, uint64(4), book.SeqID())

	res, err := book.CancelOrder(cancelResultOf("o3", 7))
	require.NoError(t, err)
	require.True(t, res.Found)
	assert.Equal(t, uint64(5), book.SeqID())
}

func TestCancelOrders_MatchesSingleCancelsAndAggregatedBook(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(20261220, 7)) //nolint:gosec // fixed seed: every run replays the same stream
	bookBatch := NewOrderBook("BTC-USDT")
	bookSingle := NewOrderBook("BTC-USDT")
	builder := NewDepthDeltaBuilder()
	agg := NewAggregatedBook()
	var delta protocol.DepthDelta

	placed := make([]string, 0, 512)
	nextOrder := 0
	var canceled, notFound, wrongOwner, dupInBatch, emptyID, badTS, icebergs, noopBatches, multiCancelBatches int

	for step := range 2000 {
		ts := int64(step + 1)
		if len(placed) == 0 || rng.IntN(100) < 55 {
			nextOrder++
			id := "o" + strconv.Itoa(nextOrder)
			side := Buy
			if rng.IntN(2) == 1 {
				side = Sell
			}
			price := float64(95 + rng.IntN(11))
			size := float64(1 + rng.IntN(10))
			userID := 1 + rng.Uint64N(3)
			req := routedPlace(id, userID, side, price, size, 1)
			req.MarketID = "BTC-USDT"
			req.CommandID = "cmd-" + id
			req.Timestamp = ts
			if size >= 2 && rng.IntN(5) == 0 {
				req.VisibleSize = udecimal.MustFromInt64(int64(1+rng.IntN(int(size)-1)), 0)
				icebergs++
			}
			reqCopy := *req

			batchA, err := bookBatch.PlaceOrder(req)
			require.NoError(t, err)
			batchB, err := bookSingle.PlaceOrder(&reqCopy)
			require.NoError(t, err)
			require.Len(t, batchB.Logs, len(batchA.Logs))

			builder.AddBatch(batchA.Logs)
			if builder.Flush(bookBatch, &delta) {
				require.NoError(t, agg.ApplyDelta(&delta))
			}
			builder.Reset()
			placed = append(placed, id)
		} else {
			n := 1 + rng.IntN(8)
			ids := make([]string, n)
			seen := make(map[string]struct{}, n)
			for i := range ids {
				switch r := rng.IntN(100); {
				case r < 5:
					ids[i] = ""
					emptyID++
				case r < 15:
					ids[i] = "unknown-" + strconv.Itoa(rng.IntN(20))
				case i > 0 && r < 30:
					ids[i] = ids[i-1]
				default:
					ids[i] = placed[rng.IntN(len(placed))]
				}
				if ids[i] != "" {
					if _, ok := seen[ids[i]]; ok {
						dupInBatch++
					}
					seen[ids[i]] = struct{}{}
				}
			}
			userID := 1 + rng.Uint64N(3)
			cancelTS := ts
			if rng.IntN(25) == 0 {
				cancelTS = 0
				badTS++
			}
			cmdID := "cmd-cancel-" + strconv.Itoa(step)
			beforeSeq := bookBatch.SeqID()

			gotOutcomes := make([]CancelOutcome, n)
			batch, err := bookBatch.CancelOrders(&CancelOrdersRequest{
				CommandID: cmdID,
				UserID:    userID,
				Timestamp: cancelTS,
				OrderIDs:  ids,
			}, gotOutcomes)
			require.NoError(t, err)
			batchLogs := make([]OrderBookLog, len(batch.Logs))
			for i, l := range batch.Logs {
				batchLogs[i] = *l
			}
			require.Len(t, batchLogs, len(ids))

			builder.AddBatch(batch.Logs)
			if builder.Flush(bookBatch, &delta) {
				require.NoError(t, agg.ApplyDelta(&delta))
			}
			builder.Reset()

			stepCanceled := 0
			for i, id := range ids {
				res, err := bookSingle.CancelOrder(&protocol.CancelOrderRequest{
					BaseCommand: protocol.BaseCommand{
						CommandID: cmdID,
						MarketID:  "BTC-USDT",
						UserID:    userID,
						Timestamp: cancelTS,
					},
					OrderID: id,
				})
				require.NoError(t, err)
				require.Len(t, res.Batch.Logs, 1)
				singleLog := *res.Batch.Logs[0]
				gotLog := batchLogs[i]
				if gotLog.Type == protocol.LogTypeReject {
					assert.Equal(t, uint64(0), gotLog.SeqID, "step %d idx %d batch reject seq", step, i)
					assert.Equal(t, uint64(0), singleLog.SeqID, "step %d idx %d single reject seq", step, i)
				} else {
					assert.Equal(t, beforeSeq+1, gotLog.SeqID, "step %d idx %d batch cancel seq", step, i)
				}
				gotLog.SeqID = 0
				singleLog.SeqID = 0
				assert.Equal(t, singleLog, gotLog, "step %d idx %d log", step, i)
				want := outcomeFromSingleResult(res)
				assertOutcome(t, gotOutcomes[i], want, "step "+strconv.Itoa(step)+" idx "+strconv.Itoa(i))
				switch {
				case want.Reason == "":
					canceled++
					stepCanceled++
				case want.Reason == protocol.RejectReasonOrderNotFound && want.Found:
					wrongOwner++
				case want.Reason == protocol.RejectReasonOrderNotFound && !want.Found:
					notFound++
				default:
				}
			}
			if stepCanceled == 0 {
				noopBatches++
				assert.Equal(t, beforeSeq, bookBatch.SeqID(), "noop batch must not advance seq")
			} else if stepCanceled > 1 {
				multiCancelBatches++
				assert.Equal(t, beforeSeq+1, bookBatch.SeqID(), "multi-cancel batch must advance seq by 1")
			}
		}

		snapBatch := bookBatch.Snapshot()
		snapSingle := bookSingle.Snapshot()
		snapBatch.SeqID = 0
		snapSingle.SeqID = 0
		require.Equal(t, snapSingle, snapBatch, "snapshot mismatch at step %d", step)
		assertDepthMatches(t, bookBatch, agg)
	}

	assert.Positive(t, canceled)
	assert.Positive(t, notFound)
	assert.Positive(t, wrongOwner)
	assert.Positive(t, dupInBatch)
	assert.Positive(t, emptyID)
	assert.Positive(t, badTS)
	assert.Positive(t, icebergs)
	assert.Positive(t, noopBatches)
	assert.Positive(t, multiCancelBatches)
}

func TestCancel_LogsCarryEngineAndMarketID(t *testing.T) {
	t.Parallel()

	t.Run("single CancelOrder", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT", WithEngineID("eng-1"))
		placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))

		cancelRes, err := book.CancelOrder(cancelResultOf("o1", 7))
		require.NoError(t, err)
		require.Len(t, cancelRes.Batch.Logs, 1)
		assert.Equal(t, protocol.LogTypeCancel, cancelRes.Batch.Logs[0].Type)
		assert.Equal(t, "eng-1", cancelRes.Batch.Logs[0].EngineID)
		assert.Equal(t, "BTC-USDT", cancelRes.Batch.Logs[0].MarketID)
		assert.Equal(t, Buy, cancelRes.Batch.Logs[0].Side)
		assert.True(t, cancelRes.Batch.Logs[0].Price.Equal(udecimal.MustParse("100")))

		rejectRes, err := book.CancelOrder(cancelResultOf("missing", 7))
		require.NoError(t, err)
		require.Len(t, rejectRes.Batch.Logs, 1)
		assert.Equal(t, protocol.LogTypeReject, rejectRes.Batch.Logs[0].Type)
		assert.Equal(t, "eng-1", rejectRes.Batch.Logs[0].EngineID)
		assert.Equal(t, "BTC-USDT", rejectRes.Batch.Logs[0].MarketID)
	})

	t.Run("batch CancelOrders", func(t *testing.T) {
		t.Parallel()
		book := NewOrderBook("BTC-USDT", WithEngineID("eng-1"))
		placeCopy(t, book, routedPlace("o1", 7, Buy, 100, 2, 1))

		outcomes := make([]CancelOutcome, 2)
		batch, err := book.CancelOrders(&CancelOrdersRequest{
			CommandID: "cmd-batch",
			UserID:    7,
			Timestamp: 10,
			OrderIDs:  []string{"o1", "missing"},
		}, outcomes)
		require.NoError(t, err)
		require.Len(t, batch.Logs, 2)
		assert.Equal(t, protocol.LogTypeCancel, batch.Logs[0].Type)
		assert.Equal(t, "eng-1", batch.Logs[0].EngineID)
		assert.Equal(t, "BTC-USDT", batch.Logs[0].MarketID)
		assert.Equal(t, Buy, batch.Logs[0].Side)
		assert.True(t, batch.Logs[0].Price.Equal(udecimal.MustParse("100")))
		assert.Equal(t, protocol.LogTypeReject, batch.Logs[1].Type)
		assert.Equal(t, "eng-1", batch.Logs[1].EngineID)
		assert.Equal(t, "BTC-USDT", batch.Logs[1].MarketID)
	})
}
