package match

import (
	"testing"
	"time"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

const (
	orderIDIceberg = "ice-1"
)

func TestIceberg_Placement(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	// Iceberg: Total 100, Visible 10
	testPlace(orderBook, 101, "cmd-ice-1", time.Now().UnixNano(), &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Buy,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	depth := orderBook.depth(1)
	assert.Len(t, depth.Bids, 1)
	assert.Equal(t, "10", depth.Bids[0].Size)
}

func TestIceberg_Replenishment(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Place Iceberg: Total 100, Visible 10
	testPlace(orderBook, 101, "cmd-ice-1", tsNano, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Sell,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	// 2. Place Taker: Buy 10
	testPlace(orderBook, 201, "cmd-taker-1", tsNano+100, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-1",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	// 3. Verify Match and Replenish
	depth := orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "10", depth.Asks[0].Size)

	// Check logs
	logs := publishTrader.Logs()
	matchFound := false
	openFound := false
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.MakerOrder.ID == orderIDIceberg {
			matchFound = true
			assert.Equal(t, "10", l.MatchSize.String())
		}
		if l.Type == protocol.LogTypeOpen && l.OrderID == orderIDIceberg {
			openFound = true
			assert.Equal(t, "10", l.VisibleAdded.String())
		}
	}
	assert.True(t, matchFound, "Match log not found")
	assert.True(t, openFound, "Replenishment (Open) log not found")
}

func TestIceberg_ReplenishmentPriority(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Place Iceberg: Total 100, Visible 10 @ 100
	testPlace(orderBook, 101, "cmd-ice-1", tsNano, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Sell,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	// 2. Place Normal Order: 10 @ 100 (queued after ice-1)
	testPlace(orderBook, 102, "cmd-norm-1", tsNano+1, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "norm-1",
		OrderType: Limit,
		Side:      Sell,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	depth := orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "20", depth.Asks[0].Size)

	// 3. Taker buys 10. This exhausts ice-1's visible part.
	// ice-1 should replenish and move BEHIND norm-1.
	testPlace(orderBook, 201, "cmd-taker-1", tsNano+100, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-1",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	// 4. Taker buys another 10. This should match with norm-1, NOT ice-1.
	testPlace(orderBook, 202, "cmd-taker-2", tsNano+200, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-2",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	logs := publishTrader.Logs()
	matchedWithNorm := false
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.MakerOrder.ID == "norm-1" && l.OrderID == "taker-2" {
			matchedWithNorm = true
		}
	}
	assert.True(t, matchedWithNorm, "taker-2 should match with norm-1")
}

func TestIceberg_Amend(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Iceberg: Total 100, Visible 10 @ 100
	testPlace(orderBook, 101, "cmd-ice-1", tsNano, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Sell,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	// 2. Normal: 10 @ 100
	testPlace(orderBook, 102, "cmd-norm-1", tsNano+1, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "norm-1",
		OrderType: Limit,
		Side:      Sell,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	// 3. Amend Iceberg: Decrease total to 50
	testAmend(orderBook, 101, "cmd-amend-ice-1", tsNano+100, &protocol.AmendOrderRequest{
		StepSize: testStepSize,
		OrderID:  orderIDIceberg,
		NewPrice: udecimal.MustFromInt64(100, 0),
		NewSize:  udecimal.MustFromInt64(50, 0),
	})

	// Taker buys 5. Should match with ice-1.
	testPlace(orderBook, 201, "cmd-taker-1", tsNano+200, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-1",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(5, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	logs := publishTrader.Logs()
	matchedWithIce := false
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.MakerOrder.ID == orderIDIceberg &&
			l.OrderID == "taker-1" {
			matchedWithIce = true
		}
	}
	assert.True(t, matchedWithIce, "taker-1 should match with ice-1")

	// 4. Amend Iceberg: Increase total to 200
	testAmend(orderBook, 101, "cmd-amend-ice-1-2", tsNano+300, &protocol.AmendOrderRequest{
		StepSize: testStepSize,
		OrderID:  orderIDIceberg,
		NewPrice: udecimal.MustFromInt64(100, 0),
		NewSize:  udecimal.MustFromInt64(200, 0),
	})

	// Taker buys 10. Should match with norm-1.
	testPlace(orderBook, 202, "cmd-taker-2", tsNano+400, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-2",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	logs = publishTrader.Logs()
	matchedWithNorm := false
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.MakerOrder.ID == "norm-1" && l.OrderID == "taker-2" {
			matchedWithNorm = true
		}
	}
	assert.True(t, matchedWithNorm, "taker-2 should match with norm-1")
}

// TestIceberg_PartialFillNoReplenish verifies that partial fill does NOT trigger replenishment.
func TestIceberg_PartialFillNoReplenish(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Place Iceberg: Total 60, Visible 10, Hidden 50
	testPlace(orderBook, 101, "cmd-ice-1", tsNano, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Sell,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	depth := orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "10", depth.Asks[0].Size)

	// 2. Taker buys only 5 (partial fill of visible part)
	testPlace(orderBook, 201, "cmd-taker-1", tsNano+100, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-1",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(5, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	// 3. Verify: Visible should be 5 (10 - 5), NOT replenished to 10.
	depth = orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "5", depth.Asks[0].Size)

	// Verify no Open (replenishment) log was generated for ice-1 after the match
	logs := publishTrader.Logs()
	replenishCount := 0
	for _, l := range logs {
		if l.Type == protocol.LogTypeOpen && l.OrderID == orderIDIceberg {
			replenishCount++
		}
	}
	assert.Equal(t, 1, replenishCount, "Should not have replenishment log for partial fill")
}

// TestIceberg_TakerAggressiveMatch verifies Iceberg as Taker uses FULL size (not just visible) for matching.
func TestIceberg_TakerAggressiveMatch(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Place multiple Sell orders as liquidity
	for i := range 5 {
		testPlace(
			orderBook,
			/* #nosec G115 */
			uint64(100+i),
			"cmd-sell-"+string(rune('A'+i)),
			tsNano+int64(i),
			&protocol.PlaceOrderRequest{
				STPMode:   protocol.STPModeNone,
				StepSize:  testStepSize,
				OrderID:   "sell-" + string(rune('A'+i)),
				OrderType: Limit,
				Side:      Sell,
				Size:      udecimal.MustFromInt64(20, 0),
				Price:     udecimal.MustFromInt64(100, 0),
			},
		)
	}

	depth := orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "100", depth.Asks[0].Size)

	// 2. Place Iceberg BUY order as TAKER: Total 80, Visible 10
	testPlace(orderBook, 999, "cmd-ice-buyer", tsNano+100, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     "ice-buyer",
		OrderType:   Limit,
		Side:        Buy,
		Size:        udecimal.MustFromInt64(80, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	// 3. Verify: All 80 should be matched
	logs := publishTrader.Logs()
	totalMatched := udecimal.Zero
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.OrderID == "ice-buyer" {
			totalMatched = totalMatched.Add(l.MatchSize)
		}
	}
	assert.Equal(t, "80", totalMatched.String())

	// Verify only 20 remains in the order book (100 - 80)
	depth = orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)
	assert.Equal(t, "20", depth.Asks[0].Size)

	// The iceberg buyer should be fully filled, NOT resting in the book
	assert.Equal(
		t,
		int64(0),
		orderBook.bidQueue.orderCount(),
		"Iceberg taker should be fully filled, not resting",
	)
}

// TestIceberg_SnapshotRestore verifies Iceberg state is correctly preserved across Snapshot/Restore.
func TestIceberg_SnapshotRestore(t *testing.T) {
	publishTrader := NewMemoryPublishLog()
	orderBook := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader)

	tsNano := time.Now().UnixNano()

	// 1. Place Iceberg: Total 100, Visible 10
	testPlace(orderBook, 101, "cmd-ice-1", tsNano, &protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		StepSize:    testStepSize,
		OrderID:     orderIDIceberg,
		OrderType:   Limit,
		Side:        Sell,
		Size:        udecimal.MustFromInt64(100, 0),
		VisibleSize: udecimal.MustFromInt64(10, 0),
		Price:       udecimal.MustFromInt64(100, 0),
	})

	depth := orderBook.depth(1)
	assert.Len(t, depth.Asks, 1)

	// 2. Take a snapshot
	snapshot := orderBook.createSnapshot()
	assert.NotNil(t, snapshot)

	// Verify snapshot contains the iceberg order with correct fields
	assert.Len(t, snapshot.Asks, 1)
	iceOrder := snapshot.Asks[0]
	assert.Equal(t, orderIDIceberg, iceOrder.ID)
	assert.Equal(t, "10", iceOrder.Size.String(), "Visible size should be 10")
	assert.Equal(t, "90", iceOrder.HiddenSize.String(), "Hidden size should be 90")
	assert.Equal(t, "10", iceOrder.VisibleLimit.String(), "VisibleLimit should be 10")

	// 3. Create a new order book and restore from snapshot
	publishTrader2 := NewMemoryPublishLog()
	orderBook2 := newOrderBookWithPublisher("test-engine", "BTC-USDT", publishTrader2)
	require.NoError(t, orderBook2.Restore(snapshot))

	// 4. Verify restored state
	depth2 := orderBook2.depth(1)
	assert.Len(t, depth2.Asks, 1)
	assert.Equal(t, "10", depth2.Asks[0].Size)

	// 5. Verify replenishment still works on restored order book
	testPlace(orderBook2, 201, "cmd-taker-restore", tsNano+1000, &protocol.PlaceOrderRequest{
		STPMode:   protocol.STPModeNone,
		StepSize:  testStepSize,
		OrderID:   "taker-restore",
		OrderType: Limit,
		Side:      Buy,
		Size:      udecimal.MustFromInt64(10, 0),
		Price:     udecimal.MustFromInt64(100, 0),
	})

	// After replenishment, visible should be 10 again (from hidden)
	depth2 = orderBook2.depth(1)
	assert.Len(t, depth2.Asks, 1)
	assert.Equal(t, "10", depth2.Asks[0].Size)

	// Verify match + replenishment logs
	logs := publishTrader2.Logs()
	matchFound := false
	replenishFound := false
	for _, l := range logs {
		if l.Type == protocol.LogTypeMatch && l.MakerOrder.ID == orderIDIceberg {
			matchFound = true
		}
		if l.Type == protocol.LogTypeOpen && l.OrderID == orderIDIceberg {
			replenishFound = true
		}
	}
	assert.True(t, matchFound, "Match log should be generated")
	assert.True(t, replenishFound, "Replenishment log should be generated after restore")
}
