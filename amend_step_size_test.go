package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// amendStepBook rests one buy of 10 at 100 for user 1.
func amendStepBook(t *testing.T) *OrderBook {
	t.Helper()
	book := NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog()))
	_, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
		STPMode:     protocol.STPModeNone,
		BaseCommand: protocol.BaseCommand{UserID: 1, CommandID: "cmd-rest", MarketID: "BTC-USDT", Timestamp: 1},
		OrderID:     "rest",
		OrderType:   Limit,
		Side:        Buy,
		Price:       udecimal.MustParse("100"),
		Size:        udecimal.MustParse("10"),
		StepSize:    udecimal.MustParse("1"),
	})
	require.NoError(t, err)
	return book
}

// TestAmendStepSize pins the step check on amendments. NewSize that is not a whole
// number of StepSize is refused as invalid payload and changes nothing, and so is
// a NewSize carried with a zero StepSize, which measures nothing. A zero NewSize
// means no size change, so it is never checked.
func TestAmendStepSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		newSize  string
		stepSize string
		refused  bool
		wantSize string
	}{
		{name: "zero step is refused", newSize: "2.5", stepSize: "0", refused: true, wantSize: "10"},
		{name: "fraction of the step is refused", newSize: "2.5", stepSize: "1", refused: true, wantSize: "10"},
		{name: "whole steps are accepted", newSize: "4", stepSize: "1", wantSize: "4"},
		{name: "half steps are accepted at a 0.5 step", newSize: "2.5", stepSize: "0.5", wantSize: "2.5"},
		{name: "zero new size is no size change and is not checked", newSize: "0", stepSize: "1", wantSize: "10"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			book := amendStepBook(t)
			batch, err := book.AmendOrder(&protocol.AmendOrderRequest{
				BaseCommand: protocol.BaseCommand{
					UserID:    1,
					CommandID: "cmd-amend",
					MarketID:  "BTC-USDT",
					Timestamp: 2,
				},
				OrderID:  "rest",
				NewSize:  udecimal.MustParse(tc.newSize),
				StepSize: udecimal.MustParse(tc.stepSize),
			})
			require.NoError(t, err)
			if tc.refused {
				requireInvalidPayload(t, batch, "rest")
				// The helper only inspects the batch. The batch is owned here and
				// released once by the defer above; a helper that released it would
				// put it in the pool twice, and two later owners would share it.
				require.Len(t, batch.Logs, 1, "the helper must leave the batch to its caller")
			} else {
				require.Len(t, batch.Logs, 1)
				require.Equal(t, protocol.LogTypeAmend, batch.Logs[0].Type)
			}
			rest, ok := book.findOrder("rest")
			require.True(t, ok)
			require.Equal(t, tc.wantSize, rest.Size.Add(rest.HiddenSize).String())
		})
	}
}
