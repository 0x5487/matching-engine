package match

import (
	"context"
	"errors"

	"github.com/quagmt/udecimal"

	"github.com/0x5487/matching-engine/protocol"
)

const (
	// EngineVersion is the current version of the matching engine.
	EngineVersion = "v0.9.0"

	// SnapshotSchemaVersion is the current version of the snapshot schema
	// Increment this when the snapshot format changes in a backward-incompatible way.
	SnapshotSchemaVersion = 1
)

// Side represents the order side (Buy or Sell).
type Side = protocol.Side

const (
	// Buy side.
	Buy Side = protocol.SideBuy
	// Sell side.
	Sell Side = protocol.SideSell
)

// OrderType represents the type of order.
type OrderType = protocol.OrderType

const (
	// Market order.
	Market OrderType = protocol.OrderTypeMarket
	// Limit order.
	Limit OrderType = protocol.OrderTypeLimit
	// FOK order (Fill or Kill).
	FOK OrderType = protocol.OrderTypeFOK
	// IOC order (Immediate or Cancel).
	IOC OrderType = protocol.OrderTypeIOC
	// PostOnly order.
	PostOnly OrderType = protocol.OrderTypePostOnly
	// Cancel order.
	Cancel OrderType = protocol.OrderTypeCancel
)

// STPMode is how a taker reacts to a resting order of the same user or STP group.
type STPMode = protocol.STPMode

// Order represents the state of an order in the order book.
// This is the serializable state used for snapshots.
type Order struct {
	ID        string           `json:"id"`
	Side      Side             `json:"side"`
	Price     udecimal.Decimal `json:"price"`
	Size      udecimal.Decimal `json:"size"` // Remaining visible size
	Type      OrderType        `json:"type"`
	UserID    uint64           `json:"user_id"`
	Timestamp int64            `json:"timestamp"` // Unix nano, creation time

	// Iceberg fields
	VisibleLimit udecimal.Decimal `json:"visible_limit,omitzero"`
	HiddenSize   udecimal.Decimal `json:"hidden_size,omitzero"`

	// Routing fields. The caller of PlaceOrder sets them and the book never reads them: it keeps them with the order
	// so that whoever settles a fill of this order can find its shard, fee rates and assets from the book alone.
	OmsShard     uint32           `json:"oms_shard"`
	MakerFeeRate udecimal.Decimal `json:"maker_fee_rate,omitzero"`
	TakerFeeRate udecimal.Decimal `json:"taker_fee_rate,omitzero"`
	BaseAsset    string           `json:"base_asset,omitempty"`
	QuoteAsset   string           `json:"quote_asset,omitempty"`
	// FilledSize is the base size this order has traded so far, over its whole life: each match adds to it, and an
	// amend does not change it.
	FilledSize udecimal.Decimal `json:"filled_size,omitzero"`

	// STPGroup and STPMode are the order's self-trade prevention. A taker's own mode decides what happens when it meets
	// a resting order of its user or group; the mode a resting order carries is read only when an amend makes it a
	// taker again. Zero STPGroup means no group.
	STPGroup uint64  `json:"stp_group,omitzero"`
	STPMode  STPMode `json:"stp_mode,omitzero"`

	// key is the canonical key of Price, computed once when the order enters the
	// book (PlaceOrder, AmendOrder or Restore). Insert, remove and resize use it so
	// the price is not keyed again on every lookup.
	key    priceKey
	keySet bool

	// Intrusive linked list pointers (ignored by JSON)
	next *Order
	prev *Order
}

// DepthChange represents a change in the order book depth.
type DepthChange struct {
	Side     Side
	Price    udecimal.Decimal
	SizeDiff udecimal.Decimal
}

// InputEvent is the internal wrapper for all events entering the OrderBook Actor.
type InputEvent struct {
	// Request is the typed business request entering the write path.
	Request any

	// Internal Query fields (Read Path)
	Query any // e.g. *protocol.GetDepthRequest
	Resp  chan any
}

// Future represents a placeholder for an asynchronous operation result.
type Future[T any] struct {
	engine   *MatchingEngine
	respChan chan any
	err      error // Error during the submission phase
}

// Wait blocks until the operation completes or the context is canceled.
func (f *Future[T]) Wait(ctx context.Context) (T, error) {
	var zero T
	if f.err != nil {
		return zero, f.err
	}

	defer func() {
		// Only return channel to pool if we successfully received the response.
		// If we timed out or were canceled, the engine might still send a late response
		// to this channel. Abandoning the channel is safer to prevent pollution of the pool.
		if f.engine != nil && f.respChan != nil && ctx.Err() == nil {
			f.engine.releaseResponseChannel(f.respChan)
		}
	}()

	select {
	case res := <-f.respChan:
		if err, ok := res.(error); ok {
			return zero, err
		}
		if val, ok := res.(T); ok {
			return val, nil
		}
		return zero, errors.New("unexpected response type")
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
