package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// testStepSize is the unit tests give an order whose step is not what it checks.
// It is fine enough that every size the tests use is a whole number of it.
var testStepSize = udecimal.MustParse("0.00000001")

// TestPlaceStepSizeRequired pins that a quantity is only accepted when a positive
// step travels with it: a missing or negative unit leaves nothing to measure the
// quantity against, so the order is refused and the book is untouched.
func TestPlaceStepSizeRequired(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		size        string
		visibleSize string
		stepSize    string
		refused     bool
	}{
		{name: "zero step with dust size", size: "0.0003", stepSize: "0", refused: true},
		{name: "zero step with whole size", size: "0.001", stepSize: "0", refused: true},
		{name: "negative step", size: "0.001", stepSize: "-0.001", refused: true},
		{
			name: "iceberg visible size with zero step", size: "0.001", visibleSize: "0.0003",
			stepSize: "0", refused: true,
		},
		{name: "whole steps", size: "0.001", stepSize: "0.001"},
		{name: "dust size with a step", size: "0.0003", stepSize: "0.001", refused: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog()))
			req := &protocol.PlaceOrderRequest{
				STPMode:     protocol.STPModeNone,
				BaseCommand: protocol.BaseCommand{UserID: 1, CommandID: "cmd-1", MarketID: "BTC-USDT", Timestamp: 1},
				OrderID:     "o1",
				OrderType:   Limit,
				Side:        Buy,
				Price:       udecimal.MustParse("100"),
				Size:        udecimal.MustParse(tc.size),
				StepSize:    udecimal.MustParse(tc.stepSize),
			}
			if tc.visibleSize != "" {
				req.VisibleSize = udecimal.MustParse(tc.visibleSize)
			}
			batch, err := book.PlaceOrder(req)
			require.NoError(t, err)
			if tc.refused {
				requireInvalidPayload(t, batch, "o1")
				assert.Equal(t, int64(0), book.bidQueue.orderCount(), "a refused order must not rest")
				return
			}
			require.Len(t, batch.Logs, 1)
			assert.Equal(t, protocol.LogTypeOpen, batch.Logs[0].Type)
			assert.Equal(t, int64(1), book.bidQueue.orderCount())
		})
	}
}

// TestAmendStepSizeRequired pins that an amend naming a new size needs a positive
// step, while a price-only amend needs none.
func TestAmendStepSizeRequired(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		newSize  string
		newPrice string
		stepSize string
		refused  bool
	}{
		{name: "new size with zero step", newSize: "0.0003", stepSize: "0", refused: true},
		{name: "new size with negative step", newSize: "4", stepSize: "-1", refused: true},
		{name: "price only with zero step", newPrice: "99", stepSize: "0"},
		{name: "new size with whole steps", newSize: "4", stepSize: "1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := amendStepBook(t)
			req := &protocol.AmendOrderRequest{
				BaseCommand: protocol.BaseCommand{
					UserID: 1, CommandID: "cmd-amend", MarketID: "BTC-USDT", Timestamp: 2,
				},
				OrderID:  "rest",
				StepSize: udecimal.MustParse(tc.stepSize),
			}
			if tc.newSize != "" {
				req.NewSize = udecimal.MustParse(tc.newSize)
			}
			if tc.newPrice != "" {
				req.NewPrice = udecimal.MustParse(tc.newPrice)
			}
			batch, err := book.AmendOrder(req)
			require.NoError(t, err)
			rest, ok := book.findOrder("rest")
			require.True(t, ok)
			if tc.refused {
				requireInvalidPayload(t, batch, "rest")
				assert.Equal(t, "10", rest.Size.String(), "a refused amend leaves the order as it was")
				assert.Equal(t, "100", rest.Price.String())
				return
			}
			require.NotEmpty(t, batch.Logs)
			assert.Equal(t, protocol.LogTypeAmend, batch.Logs[0].Type)
			if tc.newPrice != "" {
				assert.Equal(t, tc.newPrice, rest.Price.String(), "a price-only amend moves the order")
			}
		})
	}
}
