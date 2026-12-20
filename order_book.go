package match

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/quagmt/udecimal"

	"github.com/0x5487/matching-engine/protocol"
)

// orderPool is used to reduce Order allocations in the hot path.
var orderPool = sync.Pool{
	New: func() any {
		return &Order{}
	},
}

func acquireOrder() *Order {
	val := orderPool.Get()
	o, ok := val.(*Order)
	if !ok {
		return &Order{}
	}
	return o
}

func releaseOrder(o *Order) {
	*o = Order{}
	orderPool.Put(o)
}

// OrderBookOption configures an OrderBook.
type OrderBookOption func(*OrderBook)

// WithEngineID sets the engine ID for the order book.
func WithEngineID(id string) OrderBookOption {
	return func(book *OrderBook) {
		book.engineID = id
	}
}

// WithPublisher sets the publisher for the order book.
func WithPublisher(publisher Publisher) OrderBookOption {
	return func(book *OrderBook) {
		book.publisher = publisher
	}
}

// WithSkiplistSeed sets the skiplist PRNG seed for deterministic queue ordering.
func WithSkiplistSeed(seed int64) OrderBookOption {
	return func(book *OrderBook) {
		book.skiplistSeed = seed
	}
}

// OrderBook is a pure logic object that maintains the state of an order book.
// It can be run directly (synchronously) or managed by a MatchingEngine event loop.
type OrderBook struct {
	engineID     string
	marketID     string
	skiplistSeed int64 // PRNG seed for price skiplist
	// seqID is this book's depth version. One SDK call that moves visible depth
	// advances it by exactly one; the logs of that call all carry the new value.
	// Per book, never global.
	seqID   atomic.Uint64
	tradeID atomic.Uint64 // Sequential trade ID counter
	// callSeq is the version the call in progress produces: seqID+1 while the call
	// runs. callMoved records whether a log of the call has taken it.
	callSeq   uint64
	callMoved bool
	// batch holds the logs of the call in progress and of the last one. The book
	// reclaims them when its next call starts; see LogBatch.
	batch     LogBatch
	bidQueue  *queue
	askQueue  *queue
	publisher Publisher
}

// NewOrderBook creates a new pure OrderBook instance.
func NewOrderBook(
	marketID string,
	opts ...OrderBookOption,
) *OrderBook {
	book := &OrderBook{
		engineID:     "default",
		marketID:     marketID,
		skiplistSeed: defaultSkiplistSeed,
	}

	for _, opt := range opts {
		opt(book)
	}

	book.bidQueue = newBuyerQueue(book.skiplistSeed)
	book.askQueue = newSellerQueue(book.skiplistSeed)

	return book
}

// newOrderBookWithPublisher creates a new OrderBook with an engine ID and a publisher in one call.
func newOrderBookWithPublisher(
	engineID string,
	marketID string,
	publishTrader Publisher,
) *OrderBook {
	return NewOrderBook(marketID,
		WithEngineID(engineID),
		WithPublisher(publishTrader),
	)
}

// validSTPMode reports whether mode is one of the four modes. Zero is not a mode: it is what a caller that sent none
// leaves behind, and the book refuses it instead of choosing for the caller.
func validSTPMode(mode STPMode) bool {
	return mode >= protocol.STPModeCancelMaker && mode <= protocol.STPModeNone
}

// Restore restores the order book state from a snapshot.
//
// A snapshot does not carry the orders' canonical price keys, so Restore computes
// each one. A price whose coefficient needs more than 128 bits has no such key;
// the book refuses those at entry, so a snapshot holding one predates that rule. The same goes for a resting order
// without a self-trade prevention mode.
// Restore checks every order before it inserts any and returns an error wrapping
// ErrInvalidParam for such a snapshot, leaving the book as it was.
func (book *OrderBook) Restore(snap *OrderBookSnapshot) error {
	for _, side := range [][]*Order{snap.Bids, snap.Asks} {
		for _, o := range side {
			if _, ok := priceKeyOf(o.Price); !ok {
				return fmt.Errorf("%w: snapshot order %s has price %s, whose coefficient needs more than 128 bits",
					ErrInvalidParam, o.ID, o.Price.String())
			}
			if !validSTPMode(o.STPMode) {
				return fmt.Errorf("%w: snapshot order %s has no self-trade prevention mode (%d)",
					ErrInvalidParam, o.ID, o.STPMode)
			}
		}
	}

	book.seqID.Store(snap.SeqID)
	book.tradeID.Store(snap.TradeID)

	for _, o := range snap.Bids {
		book.bidQueue.insertOrder(restoredOrder(o))
	}
	for _, o := range snap.Asks {
		book.askQueue.insertOrder(restoredOrder(o))
	}
	return nil
}

// restoredOrder copies a snapshot order into a pooled order with its canonical
// price key. Restore has already checked that every price has one.
func restoredOrder(o *Order) *Order {
	order := acquireOrder()
	*order = *o
	order.key, _ = priceKeyOf(order.Price)
	order.keySet = true
	return order
}

// MarketID returns the market identifier for this order book.
func (book *OrderBook) MarketID() string {
	return book.marketID
}

// EngineID returns the engine identifier for this order book.
func (book *OrderBook) EngineID() string {
	return book.engineID
}

// SeqID returns the current book depth version: how many SDK calls have moved
// visible depth. A call that moves none, such as a refusal or an admin command,
// does not advance it.
func (book *OrderBook) SeqID() uint64 {
	return book.seqID.Load()
}

// TradeID returns the current trade ID counter of the order book.
func (book *OrderBook) TradeID() uint64 {
	return book.tradeID.Load()
}

// Snapshot creates and returns an in-memory snapshot of the current OrderBook state.
func (book *OrderBook) Snapshot() *OrderBookSnapshot {
	return book.createSnapshot()
}

// GetDepth returns the aggregated market depth up to the specified limit.
func (book *OrderBook) GetDepth(limit uint32) *protocol.GetDepthResponse {
	return book.depth(limit)
}

// PlaceOrder processes an order synchronously and returns the resulting LogBatch.
// The batch belongs to the book: it and its logs are valid until the next call on
// this book, which reclaims them.
func (book *OrderBook) PlaceOrder(req *protocol.PlaceOrderRequest) (*LogBatch, error) {
	if req == nil {
		return nil, ErrInvalidParam
	}
	book.beginCall()
	defer book.endCall()
	book.batch.reclaim()
	if req.Timestamp <= 0 {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonInvalidPayload,
			req.Timestamp,
		)
	}

	// Basic validation
	isValid := true
	if req.OrderType == Market {
		// A market order is sized by exactly one measure: a base quantity (Size) or a
		// quote amount (QuoteSize). Neither leaves nothing to walk; both would leave
		// the reject to say which of the two the order was sized in. Either is refused.
		if req.Size.IsZero() == req.QuoteSize.IsZero() {
			isValid = false
		}
		// A quote-sized order converts by dividing by each level's price, and the
		// result has to be floored to the step size to stay expressible as a base
		// balance. Without a step size there is nothing to floor to and no unit to
		// hold the balance in, so the order cannot be executed as described. This is
		// rejected rather than defaulted: a default unit would silently write
		// balances the ledger cannot represent.
		if req.Size.IsZero() && req.StepSize.Sign() <= 0 {
			isValid = false
		}
		// A market order's Price is an optional protection price, not a limit: zero
		// means none, and a negative bound has no meaning on either side.
		if req.Price.LessThan(udecimal.Zero) {
			isValid = false
		}
	} else if req.Price.IsZero() || req.Size.IsZero() {
		isValid = false
	}

	// A quantity must be a whole number of steps, measured from zero, so a step
	// has to travel with every order that names one: a missing or negative step
	// leaves nothing to measure against and the order is refused. The book never
	// floors the quantity path, so whatever arrives here is what the fills will
	// carry: refusing dust at the door is the only place the book can keep it out.
	//
	// Measured from zero, not from a minimum: the book holds no market rules and
	// never sees minQuantity, so it cannot anchor anywhere else. Callers that own
	// the rules (exchange APIs) check against the minimum; the two agree wherever
	// the minimum is itself a whole number of steps.
	//
	// AmendOrder applies the same check to its new size, against the step it
	// carries.
	if isValid && !req.Size.IsZero() && !isWholeSteps(req.Size, req.StepSize) {
		isValid = false
	}
	// The visible part of an iceberg rests on the book, so it answers the
	// same question as the size itself.
	if isValid && !req.VisibleSize.IsZero() && !isWholeSteps(req.VisibleSize, req.StepSize) {
		isValid = false
	}

	// A missing mode is refused rather than read as any of the four: the book is a general library and does not
	// assume its caller checked. Cancel-both has no meaning for a FOK, which has to fill whole or not at all.
	if !validSTPMode(req.STPMode) || (req.OrderType == FOK && req.STPMode == protocol.STPModeCancelBoth) {
		isValid = false
	}

	if !isValid {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonInvalidPayload,
			req.Timestamp,
		)
	}

	// A price level is keyed by its canonical value, which is the trimmed 128-bit
	// coefficient without trailing zeros. A price whose coefficient needs more than
	// 128 bits has no such key, so it is refused here, before it reaches the book.
	key, keyable := priceKeyOf(req.Price)
	if !keyable {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonInvalidPayload,
			req.Timestamp,
		)
	}

	// Check for duplicate ID
	if book.bidQueue.order(req.OrderID) != nil || book.askQueue.order(req.OrderID) != nil {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonDuplicateID,
			req.Timestamp,
		)
	}

	order := acquireOrder()
	order.ID = req.OrderID
	order.Side = req.Side
	order.Price = req.Price
	order.key = key
	order.keySet = true
	order.Size = req.Size
	order.Type = req.OrderType
	order.UserID = req.UserID
	order.Timestamp = req.Timestamp
	order.OmsShard = req.OmsShard
	order.MakerFeeRate = req.MakerFeeRate
	order.TakerFeeRate = req.TakerFeeRate
	order.BaseAsset = req.BaseAsset
	order.QuoteAsset = req.QuoteAsset
	order.STPGroup = req.STPGroup
	order.STPMode = req.STPMode

	if req.VisibleSize.GreaterThan(udecimal.Zero) && req.VisibleSize.LessThan(req.Size) {
		order.VisibleLimit = req.VisibleSize
	}

	switch order.Type {
	case Limit:
		book.handleLimitOrder(req.CommandID, order, req.Timestamp)
	case FOK:
		book.handleFOKOrder(req.CommandID, order, req.Timestamp)
	case IOC:
		book.handleIOCOrder(req.CommandID, order, req.Timestamp)
	case PostOnly:
		book.handlePostOnlyOrder(req.CommandID, order, req.Timestamp)
	case Market:
		book.handleMarketOrder(req.CommandID, order, req.QuoteSize, req.StepSize, req.Timestamp)
	default:
		releaseOrder(order)
		return nil, ErrInvalidParam
	}

	return &book.batch, nil
}

// isWholeSteps reports whether size is a whole number of step.
//
// A step that is not positive measures nothing, and a size that cannot be
// divided is not a whole number of anything, so both report false and the
// order is refused. Failing closed is the point: an order the book cannot
// measure is not an order the book should fill.
func isWholeSteps(size, step udecimal.Decimal) bool {
	if step.Sign() <= 0 {
		return false
	}
	rem, err := size.Mod(step)
	if err != nil {
		return false
	}
	return rem.IsZero()
}

// CancelResult is what one cancel reports about the order it removed, from the call's single lookup. Batch is the
// call's logs. UserID, FilledSize and Remaining describe the order just before the cancel; they are zero when Found is
// false. Remaining is the order's total resting base size, visible plus hidden.
//
// A found order whose UserID differs from the request's is refused as RejectReasonOrderNotFound with Found true: the
// book held the order, so a caller can tell a wrong owner from an order that is gone. A payload the book refuses
// before it cancels reports the order it found the same way, with the refusal's own reason.
type CancelResult struct {
	Batch      *LogBatch
	UserID     uint64
	FilledSize udecimal.Decimal
	Remaining  udecimal.Decimal
	Found      bool
}

// CancelOrder processes an order cancellation synchronously and returns what the cancel did: the batch of logs and the
// order as the single lookup found it, just before the cancel removed it. The batch belongs to the book: it and its
// logs are valid until the next call on this book, which reclaims them.
func (book *OrderBook) CancelOrder(req *protocol.CancelOrderRequest) (CancelResult, error) {
	if req == nil {
		return CancelResult{}, ErrInvalidParam
	}
	book.beginCall()
	defer book.endCall()
	book.batch.reclaim()

	outcome := book.cancelOne(req.CommandID, req.UserID, req.OrderID, req.Timestamp)
	return CancelResult{
		Batch:      &book.batch,
		UserID:     outcome.UserID,
		FilledSize: outcome.FilledSize,
		Remaining:  outcome.Remaining,
		Found:      outcome.Found,
	}, nil
}

// CancelOrdersRequest asks for several resting orders of one user to be canceled in one call.
type CancelOrdersRequest struct {
	CommandID string
	UserID    uint64
	Timestamp int64
	OrderIDs  []string
}

// CancelOutcome is what CancelOrders did with one order ID. An empty Reason means the order was canceled. Done is false
// when the call ended before finishing that entry, for example because of a panic. The remaining fields match
// CancelResult.
type CancelOutcome struct {
	Done       bool
	Found      bool
	UserID     uint64
	FilledSize udecimal.Decimal
	Remaining  udecimal.Decimal
	Reason     protocol.RejectReason
}

// CancelOrders cancels several resting orders of one user in one call, advancing the book depth version at most once.
// It clears outcomes at entry and writes each CancelOutcome only after that order finishes, so a panic leaves later
// entries zeroed. The returned batch belongs to the book and stays valid until the next call on the same book.
func (book *OrderBook) CancelOrders(req *CancelOrdersRequest, outcomes []CancelOutcome) (*LogBatch, error) {
	if req == nil || len(req.OrderIDs) == 0 || len(outcomes) != len(req.OrderIDs) {
		return nil, ErrInvalidParam
	}
	book.beginCall()
	defer book.endCall()
	book.batch.reclaim()
	clear(outcomes)

	for i, orderID := range req.OrderIDs {
		outcomes[i] = book.cancelOne(req.CommandID, req.UserID, orderID, req.Timestamp)
	}
	return &book.batch, nil
}

// amendChangesDepth reports whether an amend alters the book's visible depth.
//
// An amend moves visible size whenever it relocates the order - a price change
// emits an amend plus an open at the new price - or grows it. A shrink that stays
// inside the hidden part moves no visible size: the order keeps its place, its
// visible part is unchanged, and the book is the same as before. Such an amend
// reuses the current version, exactly like a no-op.
//
// A no-op amend is the one command that reaches the amend log without changing
// the book: the new price and size both resolve to the current ones, so none of
// the three conditions hold and neither AmendOrder branch is taken.
func amendChangesDepth(isPriceChange, isSizeIncrease bool, visibleRemoved udecimal.Decimal) bool {
	return isPriceChange || isSizeIncrease || visibleRemoved.GreaterThan(udecimal.Zero)
}

// AmendOrder processes an order amendment synchronously and returns the resulting LogBatch.
// The batch belongs to the book: it and its logs are valid until the next call on
// this book, which reclaims them.
func (book *OrderBook) AmendOrder(req *protocol.AmendOrderRequest) (*LogBatch, error) {
	if req == nil {
		return nil, ErrInvalidParam
	}
	book.beginCall()
	defer book.endCall()
	book.batch.reclaim()
	// A new size must be a whole number of steps, so naming one requires a positive
	// step. A zero NewSize keeps the size and needs no step.
	offStep := !req.NewSize.IsZero() && !isWholeSteps(req.NewSize, req.StepSize)
	// A new price is keyed at entry, like a new order's. Zero means "keep the
	// price" and adds no price of its own.
	newPriceKey, priceKeyable := priceKeyOf(req.NewPrice)
	if req.Timestamp <= 0 || req.OrderID == "" || offStep || !priceKeyable {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonInvalidPayload,
			req.Timestamp,
		)
	}

	order, ok := book.findOrder(req.OrderID)
	if !ok || order.UserID != req.UserID {
		return book.rejectCall(
			req.CommandID,
			req.OrderID,
			req.UserID,
			protocol.RejectReasonOrderNotFound,
			req.Timestamp,
		)
	}

	newPrice := req.NewPrice
	newSize := req.NewSize

	// 0 means no change
	if newPrice.IsZero() {
		newPrice = order.Price
		newPriceKey = order.key
	}
	if newSize.IsZero() {
		newSize = order.Size.Add(order.HiddenSize)
	}

	myQueue := book.bidQueue
	if order.Side == Sell {
		myQueue = book.askQueue
	}

	oldPrice := order.Price
	oldTotalSize := order.Size.Add(order.HiddenSize)

	isPriceChange := !oldPrice.Equal(newPrice)
	isSizeIncrease := newSize.GreaterThan(oldTotalSize)

	// The visible size this amend takes off the book. Losing priority removes the
	// whole visible part at the old price. An in-place shrink removes only the part
	// of the decrease that reaches past the hidden size; a shrink that stays inside
	// the hidden size removes nothing from depth.
	var visibleRemoved udecimal.Decimal
	switch {
	case isPriceChange || isSizeIncrease:
		visibleRemoved = order.Size
	case newSize.LessThan(oldTotalSize):
		if delta := oldTotalSize.Sub(newSize); delta.GreaterThan(order.HiddenSize) {
			visibleRemoved = delta.Sub(order.HiddenSize)
		}
	default:
		visibleRemoved = udecimal.Zero
	}

	// Computed once and reused for both the version and the branch below, so the
	// two cannot disagree about whether the book changed.
	depthChanged := amendChangesDepth(isPriceChange, isSizeIncrease, visibleRemoved)
	// An amend that changes no visible depth (a no-op, or a shrink inside the
	// hidden size) must not advance the version. Emitting the log is still right -
	// the command happened and an operator wants to see it - but the version
	// belongs to visible depth only.
	amendSeqID := book.seqID.Load()
	if depthChanged {
		amendSeqID = book.depthSeq()
	}
	log := fillAmendLog(
		book.batch.nextLog(),
		amendSeqID,
		req.CommandID,
		book.engineID,
		book.marketID,
		order.ID,
		order.UserID,
		order.Side,
		newPrice,
		newSize,
		oldPrice,
		oldTotalSize,
		order.Type,
		req.Timestamp,
	)
	log.VisibleRemoved = visibleRemoved

	if isPriceChange || isSizeIncrease {
		// Path 1: Priority Loss (Re-match)
		myQueue.removeOrder(order)
		order.Price = newPrice
		order.key = newPriceKey
		order.keySet = true
		order.Timestamp = req.Timestamp

		// The new total is matched whole, as a new limit order is. Splitting it into
		// visible and hidden parts here would match only the visible part, and a
		// crossing amend would then lose its hidden part. prepareIcebergForResting
		// splits the order when it rests.
		order.Size = newSize
		order.HiddenSize = udecimal.Zero

		book.handleLimitOrder(req.CommandID, order, req.Timestamp)
	} else if newSize.LessThan(oldTotalSize) {
		// Path 2: Priority Retention (In-place update)
		delta := oldTotalSize.Sub(newSize)
		if delta.LessThanOrEqual(order.HiddenSize) {
			myQueue.resizeOrder(order.ID, order.Size, order.HiddenSize.Sub(delta))
		} else {
			remainingDelta := delta.Sub(order.HiddenSize)
			myQueue.resizeOrder(order.ID, order.Size.Sub(remainingDelta), udecimal.Zero)
		}
	}

	return &book.batch, nil
}

// LevelSize returns the visible size resting at price on side: the depth of that
// level, not counting hidden iceberg size. It returns zero when no order rests
// there. It does not allocate.
func (book *OrderBook) LevelSize(side Side, price udecimal.Decimal) udecimal.Decimal {
	if side == Sell {
		return book.askQueue.levelSize(price)
	}
	return book.bidQueue.levelSize(price)
}

// BestPrice returns the best price on side: the highest bid or the lowest ask. The
// second result is false when that side is empty. It does not allocate.
func (book *OrderBook) BestPrice(side Side) (udecimal.Decimal, bool) {
	if side == Sell {
		return book.askQueue.bestPrice()
	}
	return book.bidQueue.bestPrice()
}

// Order returns a copy of the order with orderID as the book holds it now, and false when the book holds no such
// order. The copy is the book's current state: a later call changes the book, not the copy.
func (book *OrderBook) Order(orderID string) (Order, bool) {
	order, ok := book.findOrder(orderID)
	if !ok {
		return Order{}, false
	}
	return copyOrder(order), true
}

// OrderCount is how many orders rest on the book, on both sides. It does not allocate.
func (book *OrderBook) OrderCount() int {
	return int(book.bidQueue.orderCount() + book.askQueue.orderCount())
}

// DepthCount is how many price levels rest on side: one per distinct price, however many orders queue there. It reads the
// count the queue keeps, so it does not allocate or walk the book. It is for a metrics reader that needs the size of the
// book without holding a second copy of it.
func (book *OrderBook) DepthCount(side Side) int {
	if side == Sell {
		return int(book.askQueue.depthCount())
	}
	return int(book.bidQueue.depthCount())
}

// copyOrder returns the order's state without its list pointers, which mean nothing outside the book.
func copyOrder(o *Order) Order {
	c := *o
	c.next, c.prev = nil, nil
	return c
}

// Remaining returns the total base size an order still has on the book: its
// visible part plus its hidden iceberg part. The second result is false when the
// book holds no order with that ID, which includes an order that has been filled
// or canceled. It does not allocate.
func (book *OrderBook) Remaining(orderID string) (udecimal.Decimal, bool) {
	order, ok := book.findOrder(orderID)
	if !ok {
		return udecimal.Zero, false
	}
	return order.Size.Add(order.HiddenSize), true
}

// cancelOne processes a single order cancellation inside an active call. The lookup runs before the payload checks so
// a refused cancel still reports the order it found; an invalid payload takes precedence over a missing order or wrong
// owner. A cancel removes only the visible part from depth, while Remaining carries visible plus hidden.
func (book *OrderBook) cancelOne(commandID string, userID uint64, orderID string, timestamp int64) CancelOutcome {
	order, found := book.findOrder(orderID)
	outcome := CancelOutcome{Done: true, Found: found}
	if found {
		outcome.UserID = order.UserID
		outcome.FilledSize = order.FilledSize
		outcome.Remaining = order.Size.Add(order.HiddenSize)
	}
	switch {
	case timestamp <= 0 || orderID == "":
		outcome.Reason = protocol.RejectReasonInvalidPayload
	case !found || order.UserID != userID:
		outcome.Reason = protocol.RejectReasonOrderNotFound
	default:
	}
	if outcome.Reason != "" {
		fillRejectLog(
			book.batch.nextLog(),
			0,
			commandID,
			book.engineID,
			book.marketID,
			orderID,
			userID,
			outcome.Reason,
			timestamp,
		)
		return outcome
	}

	myQueue := book.bidQueue
	if order.Side == Sell {
		myQueue = book.askQueue
	}

	myQueue.removeOrder(order)
	log := fillCancelLog(
		book.batch.nextLog(),
		book.depthSeq(),
		commandID,
		book.engineID,
		book.marketID,
		order.ID,
		order.UserID,
		order.Side,
		order.Price,
		outcome.Remaining,
		order.Type,
		timestamp,
	)
	log.VisibleRemoved = order.Size
	releaseOrder(order)
	return outcome
}

// beginCall starts an SDK call. The call's depth logs take the next version, and
// the book advances to it only if the call moves visible depth (see endCall).
func (book *OrderBook) beginCall() {
	book.callSeq = book.seqID.Load() + 1
	book.callMoved = false
}

// depthSeq returns the version for a log that moves visible depth, and marks the
// call as having moved depth.
func (book *OrderBook) depthSeq() uint64 {
	book.callMoved = true
	return book.callSeq
}

// endCall finishes an SDK call. The version advances by one when the call moved
// visible depth and not otherwise, so a refusal, a no-op amend or a shrink inside
// the hidden size leaves the version where it was.
func (book *OrderBook) endCall() {
	if book.callMoved {
		book.seqID.Store(book.callSeq)
	}
}

func (book *OrderBook) processCommand(ev *InputEvent) {
	req := ev.Request
	switch request := req.(type) {
	case *protocol.PlaceOrderRequest:
		book.handlePlaceOrder(ev, request)
	case *protocol.CancelOrderRequest:
		book.handleCancelOrder(ev, request)
	case *protocol.AmendOrderRequest:
		book.handleAmendOrder(ev, request)
	default:
		base, _ := protocol.GetRequestBase(req)
		book.rejectInvalidPayload(
			base.CommandID,
			book.marketID,
			"unknown",
			base.UserID,
			protocol.RejectReasonUnknownCommand,
			base.Timestamp,
		)
		book.sendResponse(ev.Resp, ErrUnknownCommand)
	}
}

// rejectCall ends a call with one reject log and returns the book's batch.
func (book *OrderBook) rejectCall(
	commandID string,
	orderID string,
	userID uint64,
	reason protocol.RejectReason,
	timestamp int64,
) (*LogBatch, error) {
	fillRejectLog(
		book.batch.nextLog(),
		0,
		commandID,
		book.engineID,
		book.marketID,
		orderID,
		userID,
		reason,
		timestamp,
	)
	return &book.batch, nil
}

func (book *OrderBook) handlePlaceOrder(ev *InputEvent, req *protocol.PlaceOrderRequest) {
	batch, err := book.PlaceOrder(req)
	if err != nil {
		book.sendResponse(ev.Resp, err)
		return
	}
	if batch != nil {
		if len(batch.Logs) > 0 {
			if book.publisher != nil {
				book.publisher.Publish(batch.Logs)
			}
			for _, log := range batch.Logs {
				if log.Type == protocol.LogTypeReject {
					book.sendResponse(ev.Resp, errors.New(string(log.RejectReason)))
					return
				}
			}
		}
	}
	book.sendResponse(ev.Resp, true)
}

func (book *OrderBook) handleCancelOrder(ev *InputEvent, req *protocol.CancelOrderRequest) {
	res, err := book.CancelOrder(req)
	if err != nil {
		book.sendResponse(ev.Resp, err)
		return
	}
	batch := res.Batch
	if batch != nil {
		if len(batch.Logs) > 0 {
			if book.publisher != nil {
				book.publisher.Publish(batch.Logs)
			}
			for _, log := range batch.Logs {
				if log.Type == protocol.LogTypeReject {
					book.sendResponse(ev.Resp, errors.New(string(log.RejectReason)))
					return
				}
			}
		}
	}
	book.sendResponse(ev.Resp, true)
}

func (book *OrderBook) handleAmendOrder(ev *InputEvent, req *protocol.AmendOrderRequest) {
	batch, err := book.AmendOrder(req)
	if err != nil {
		book.sendResponse(ev.Resp, err)
		return
	}
	if batch != nil {
		if len(batch.Logs) > 0 {
			if book.publisher != nil {
				book.publisher.Publish(batch.Logs)
			}
			for _, log := range batch.Logs {
				if log.Type == protocol.LogTypeReject {
					book.sendResponse(ev.Resp, errors.New(string(log.RejectReason)))
					return
				}
			}
		}
	}
	book.sendResponse(ev.Resp, true)
}

func (book *OrderBook) processQuery(ev *InputEvent) {
	switch q := ev.Query.(type) {
	case *protocol.GetDepthQuery:
		book.sendResponse(ev.Resp, book.depth(q.Limit))
	case *protocol.GetStatsQuery:
		book.sendResponse(ev.Resp, book.stats())
	case *snapshotQuery:
		book.sendResponse(ev.Resp, book.createSnapshot())
	default:
		book.sendResponse(ev.Resp, ErrUnknownQuery)
	}
}

func (book *OrderBook) stats() *protocol.GetStatsResponse {
	return &protocol.GetStatsResponse{
		AskDepthCount: book.askQueue.depthCount(),
		AskOrderCount: book.askQueue.orderCount(),
		BidDepthCount: book.bidQueue.depthCount(),
		BidOrderCount: book.bidQueue.orderCount(),
	}
}

// sendResponse sends a value to the response channel if it is not nil.
func (book *OrderBook) sendResponse(resp chan<- any, val any) {
	if resp != nil {
		select {
		case resp <- val:
		default:
		}
	}
}

func (book *OrderBook) rejectInvalidPayload(
	commandID string,
	marketID string,
	orderID string,
	userID uint64,
	reason protocol.RejectReason,
	timestamp int64,
) {
	book.batch.reclaim()
	fillRejectLog(
		book.batch.nextLog(),
		0,
		commandID,
		book.engineID,
		marketID,
		orderID,
		userID,
		reason,
		timestamp,
	)
	book.publisher.Publish(book.batch.Logs)
}

func (book *OrderBook) findOrder(orderID string) (*Order, bool) {
	order := book.bidQueue.order(orderID)
	if order != nil {
		return order, true
	}
	order = book.askQueue.order(orderID)
	if order != nil {
		return order, true
	}
	return nil, false
}

// depth returns the snapshot of the order book depth.
func (book *OrderBook) depth(limit uint32) *protocol.GetDepthResponse {
	return &protocol.GetDepthResponse{
		UpdateID: book.seqID.Load(),
		Asks:     book.askQueue.depth(limit),
		Bids:     book.bidQueue.depth(limit),
	}
}

// createSnapshot internal logic to build the snapshot.
func (book *OrderBook) createSnapshot() *OrderBookSnapshot {
	return &OrderBookSnapshot{
		MarketID: book.marketID,
		SeqID:    book.seqID.Load(),
		TradeID:  book.tradeID.Load(),
		Bids:     book.bidQueue.toSnapshot(),
		Asks:     book.askQueue.toSnapshot(),
	}
}

// handleLimitOrder handles Limit orders.
func (book *OrderBook) handleLimitOrder(commandID string, order *Order, timestamp int64) {
	var myQueue, targetQueue *queue
	if order.Side == Buy {
		myQueue = book.bidQueue
		targetQueue = book.askQueue
	} else {
		myQueue = book.askQueue
		targetQueue = book.bidQueue
	}

	for {
		tOrd := targetQueue.peekHeadOrder()
		if tOrd == nil {
			book.prepareIcebergForResting(order)
			myQueue.insertOrder(order)
			fillOpenLog(
				book.batch.nextLog(),
				book.depthSeq(),
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				order.Side,
				order.Price,
				order.Size,
				order.Size.Add(order.HiddenSize),
				order.Type,
				timestamp,
			)
			return
		}

		if (order.Side == Buy && order.Price.LessThan(tOrd.Price)) ||
			(order.Side == Sell && order.Price.GreaterThan(tOrd.Price)) {
			book.prepareIcebergForResting(order)
			myQueue.insertOrder(order)
			fillOpenLog(
				book.batch.nextLog(),
				book.depthSeq(),
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				order.Side,
				order.Price,
				order.Size,
				order.Size.Add(order.HiddenSize),
				order.Type,
				timestamp,
			)
			return
		}

		if selfTrade(order, tOrd) {
			if book.preventSelfTrade(commandID, order, tOrd, targetQueue, udecimal.Zero, timestamp) {
				return
			}
			continue
		}

		tOrd = targetQueue.popHeadOrder()
		if order.Size.LessThan(tOrd.Size) {
			matchSize := order.Size
			tOrd.Size = tOrd.Size.Sub(matchSize)
			tOrd.FilledSize = tOrd.FilledSize.Add(matchSize)
			fillMatchLog(
				book.batch.nextLog(),
				book.depthSeq(),
				commandID,
				book.engineID,
				book.tradeID.Add(1),
				book.marketID,
				order.ID,
				order.UserID,
				order.Side,
				order.Type,
				tOrd,
				tOrd.Price,
				matchSize,
				timestamp,
			)
			order.FilledSize = order.FilledSize.Add(matchSize)
			targetQueue.pushFront(tOrd)
			releaseOrder(order)
			break
		}

		// The maker is consumed whole: its visible part is gone from the book and its hidden part, if any, is what the
		// log's maker copy reports. A replenish after the log moves hidden size to visible and changes no total.
		matchSize := tOrd.Size
		tOrd.FilledSize = tOrd.FilledSize.Add(matchSize)
		tOrd.Size = udecimal.Zero
		fillMatchLog(
			book.batch.nextLog(),
			book.depthSeq(),
			commandID,
			book.engineID,
			book.tradeID.Add(1),
			book.marketID,
			order.ID,
			order.UserID,
			order.Side,
			order.Type,
			tOrd,
			tOrd.Price,
			matchSize,
			timestamp,
		)
		order.Size = order.Size.Sub(matchSize)
		order.FilledSize = order.FilledSize.Add(matchSize)

		if !book.checkReplenish(commandID, tOrd, targetQueue, timestamp) {
			releaseOrder(tOrd)
		}

		if order.Size.Equal(udecimal.Zero) {
			releaseOrder(order)
			break
		}
	}
}

// prepareIcebergForResting splits an Iceberg order's size into visible and hidden parts
// when the order is about to rest in the order book.
func (book *OrderBook) prepareIcebergForResting(order *Order) {
	if order.VisibleLimit.GreaterThan(udecimal.Zero) && order.HiddenSize.IsZero() &&
		order.Size.GreaterThan(order.VisibleLimit) {
		order.HiddenSize = order.Size.Sub(order.VisibleLimit)
		order.Size = order.VisibleLimit
	}
}

// handleIOCOrder handles Immediate Or Cancel orders.
//
// An IOC is a taker walk whose price is a required bound: Price is the limit the
// order will pay or accept, and a Price of zero is a bound of zero, not "no
// bound". The remainder blocked by that bound is a price mismatch. An IOC is
// always sized in base.
func (book *OrderBook) handleIOCOrder(commandID string, order *Order, timestamp int64) {
	book.takeLiquidity(commandID, order, takerWalk{
		priceRequired: true,
		blockedReason: protocol.RejectReasonPriceMismatch,
	}, timestamp)
}

// handleFOKOrder handles Fill Or Kill orders.
func (book *OrderBook) handleFOKOrder(commandID string, order *Order, timestamp int64) {
	var targetQueue *queue
	if order.Side == Buy {
		targetQueue = book.askQueue
	} else {
		targetQueue = book.bidQueue
	}

	// Phase 1: Check if can be fully filled
	remainingSize := order.Size
	canFill := false
	hasLiquidityAtPrice := false
	it := targetQueue.priceIterator()
	for it.Valid() {
		price, unit := it.PriceUnit()
		if (order.Side == Buy && order.Price.LessThan(price)) ||
			(order.Side == Sell && order.Price.GreaterThan(price)) {
			break
		}
		hasLiquidityAtPrice = true
		// The level can give its visible size and the iceberg size behind it: a
		// taker that eats the visible part reloads the hidden part at the same price.
		levelTotal := unit.totalSize.Add(unit.hiddenSize)
		if remainingSize.LessThanOrEqual(levelTotal) {
			canFill = true
			break
		}
		remainingSize = remainingSize.Sub(levelTotal)
		it.Next()
	}

	if !canFill {
		reason := protocol.RejectReasonInsufficientSize
		if !hasLiquidityAtPrice {
			// If we didn't find ANY order matching the price, it might be PriceMismatch or NoLiquidity
			if targetQueue.peekHeadOrder() == nil {
				reason = protocol.RejectReasonNoLiquidity
			} else {
				reason = protocol.RejectReasonPriceMismatch
			}
		}
		log := fillRejectLog(
			book.batch.nextLog(),
			0,
			commandID,
			book.engineID,
			book.marketID,
			order.ID,
			order.UserID,
			reason,
			timestamp,
		)
		log.Side, log.Price, log.Remaining, log.OrderType = order.Side, order.Price, order.Size, order.Type
		releaseOrder(order)
		return
	}

	// The totals above count every order, the taker's own included. Self-trade prevention takes some of them out of
	// reach, so a taker that prevents one has to be checked again against what it can really fill.
	if (order.STPMode == protocol.STPModeCancelMaker || order.STPMode == protocol.STPModeCancelTaker) &&
		!fokFillableAfterSTP(order, targetQueue) {
		log := fillRejectLog(
			book.batch.nextLog(),
			0,
			commandID,
			book.engineID,
			book.marketID,
			order.ID,
			order.UserID,
			protocol.RejectReasonInsufficientSize,
			timestamp,
		)
		log.Side, log.Price, log.Remaining, log.OrderType = order.Side, order.Price, order.Size, order.Type
		releaseOrder(order)
		return
	}

	// Phase 2: Execute match (same as IOC/Limit logic but guaranteed to finish)
	book.handleIOCOrder(commandID, order, timestamp)
}

// fokFillableAfterSTP reports whether a FOK taker can be filled whole before self-trade prevention stops it. It only
// reads the book: a taker that cannot be filled leaves no trace.
//
//   - cancel_maker skips the orders of its own user or group: they are canceled on the way. Every other order counts
//     its visible and its hidden size, since a reload goes to the back of its level and is still reached.
//   - cancel_taker is stopped at the first order of its own. Levels before that one are eaten whole. At that order's
//     level, only what is ahead of it can fill the taker, and an iceberg ahead of it counts its visible size alone: the
//     reload queues behind the order that stops the taker.
func fokFillableAfterSTP(taker *Order, targetQueue *queue) bool {
	got := udecimal.Zero
	it := targetQueue.priceIterator()
	for it.Valid() {
		price, unit := it.PriceUnit()
		if (taker.Side == Buy && taker.Price.LessThan(price)) ||
			(taker.Side == Sell && taker.Price.GreaterThan(price)) {
			return false
		}
		if taker.STPMode == protocol.STPModeCancelMaker {
			for o := unit.head; o != nil; o = o.next {
				if selfTrade(taker, o) {
					continue
				}
				got = got.Add(o.Size).Add(o.HiddenSize)
				if got.GreaterThanOrEqual(taker.Size) {
					return true
				}
			}
		} else {
			levelTotal, aheadVisible := udecimal.Zero, udecimal.Zero
			stopped := false
			for o := unit.head; o != nil; o = o.next {
				if selfTrade(taker, o) {
					stopped = true
					break
				}
				aheadVisible = aheadVisible.Add(o.Size)
				levelTotal = levelTotal.Add(o.Size).Add(o.HiddenSize)
			}
			if stopped {
				return got.Add(aheadVisible).GreaterThanOrEqual(taker.Size)
			}
			got = got.Add(levelTotal)
			if got.GreaterThanOrEqual(taker.Size) {
				return true
			}
		}
		it.Next()
	}
	return false
}

// handlePostOnlyOrder handles Post-Only orders.
func (book *OrderBook) handlePostOnlyOrder(
	commandID string,
	order *Order,
	timestamp int64,
) {
	var targetQueue *queue
	if order.Side == Buy {
		targetQueue = book.askQueue
	} else {
		targetQueue = book.bidQueue
	}

	tOrd := targetQueue.peekHeadOrder()
	if tOrd != nil {
		if (order.Side == Buy && order.Price.GreaterThanOrEqual(tOrd.Price)) ||
			(order.Side == Sell && order.Price.LessThanOrEqual(tOrd.Price)) {
			log := fillRejectLog(
				book.batch.nextLog(),
				0,
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				protocol.RejectReasonPostOnlyMatch,
				timestamp,
			)
			log.Side, log.Price, log.Remaining, log.OrderType = order.Side, order.Price, order.Size, order.Type
			releaseOrder(order)
			return
		}
	}

	book.handleLimitOrder(commandID, order, timestamp)
}

// handleMarketOrder handles Market orders.
//
// A Market order is a taker walk whose price is an optional protection price:
// a Price of zero means no bound. The remainder blocked by that bound is a price
// protection reject. A Market order may also be sized in quote, in which case
// quoteSize and stepSize drive the walk.
func (book *OrderBook) handleMarketOrder(
	commandID string,
	order *Order,
	quoteSize udecimal.Decimal,
	stepSize udecimal.Decimal,
	timestamp int64,
) {
	book.takeLiquidity(commandID, order, takerWalk{
		blockedReason: protocol.RejectReasonPriceProtection,
		quoteSize:     quoteSize,
		stepSize:      stepSize,
	}, timestamp)
}

// takerWalk carries what differs between the orders that take liquidity. Each
// handler decides these; takeLiquidity never looks at the order's type to decide
// them.
type takerWalk struct {
	// priceRequired makes the order's Price a bound even when it is zero. Without
	// it a zero Price means the walk has no bound.
	priceRequired bool
	// blockedReason is the reject reason when the next level lies beyond the bound.
	blockedReason protocol.RejectReason
	// quoteSize, when non-zero on an order with no base Size, is the quote the walk
	// spends instead of a quantity, and what is left of it is the reject's Size.
	quoteSize udecimal.Decimal
	// stepSize is the unit the quote conversion is floored to.
	stepSize udecimal.Decimal
}

// takeLiquidity walks the side opposite the taker level by level, filling until the
// order is done, the next level lies beyond the price bound, or the book has no
// more liquidity. It is the one place a taker order matches.
func (book *OrderBook) takeLiquidity(
	commandID string,
	order *Order,
	walk takerWalk,
	timestamp int64,
) {
	// quoteLeft is the quote the walk has not spent yet. A quote-sized order is the one
	// with no base Size and a quote amount; that is decided here, once, and every reject
	// below reports its unfilled amount through setUnfilled.
	quoteLeft := walk.quoteSize
	quoteSized := quoteSizedOrder(order, quoteLeft)
	var targetQueue *queue
	if order.Side == Buy {
		targetQueue = book.askQueue
	} else {
		targetQueue = book.bidQueue
	}

	for {
		tOrd := targetQueue.peekHeadOrder()
		if tOrd == nil {
			log := fillRejectLog(
				book.batch.nextLog(),
				0,
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				protocol.RejectReasonNoLiquidity,
				timestamp,
			)
			log.Side, log.Price, log.OrderType = order.Side, order.Price, order.Type
			setUnfilled(log, order, quoteLeft)
			releaseOrder(order)
			break
		}

		// The price bound stops the walk at the first level beyond it, and the
		// remainder goes back unfrozen. The bound is inclusive.
		if (walk.priceRequired || order.Price.GreaterThan(udecimal.Zero)) &&
			beyondProtectionPrice(order.Side, tOrd.Price, order.Price) {
			log := fillRejectLog(
				book.batch.nextLog(),
				0,
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				walk.blockedReason,
				timestamp,
			)
			log.Side, log.Price, log.OrderType = order.Side, order.Price, order.Type
			setUnfilled(log, order, quoteLeft)
			releaseOrder(order)
			break
		}

		matchSize := order.Size
		if quoteSized {
			// Floor first, then take the minimum with the resting order. The order
			// of those two operations is what keeps an offer placed under an older,
			// finer step reachable: flooring the minimum would send 0.0003 to zero at
			// a 0.001 step, reject an order the book could have filled, and let one
			// holder's dust stop every order behind it.
			//
			// Only the quote path needs flooring. When both sizes are whole steps the
			// result already is, so flooring a quantity-based order would change
			// nothing and cost a division on the hot path.
			maxSize, _ := quoteLeft.Div(tOrd.Price)
			steps, _ := maxSize.Div(walk.stepSize)
			matchSize = steps.Floor().Mul(walk.stepSize)
		}

		if matchSize.GreaterThan(tOrd.Size) {
			matchSize = tOrd.Size
		}

		// A quote conversion can floor to zero when the remaining quote no longer
		// buys one step. Matching on would either log a zero-size fill or leave the
		// loop spinning, since the quote would not shrink. Zero is therefore also the
		// loop guard the old lot-size check provided, and a stricter one: after this
		// point a non-zero matchSize is always at least one whole step.
		if matchSize.IsZero() {
			// Produce Reject Log so OMS can unfreeze the remaining funds.
			log := fillRejectLog(
				book.batch.nextLog(),
				0,
				commandID,
				book.engineID,
				book.marketID,
				order.ID,
				order.UserID,
				protocol.RejectReasonNoLiquidity,
				timestamp,
			)
			log.Side, log.Price, log.OrderType = order.Side, order.Price, order.Type
			setUnfilled(log, order, quoteLeft)
			releaseOrder(order)
			break
		}

		if selfTrade(order, tOrd) {
			if book.preventSelfTrade(commandID, order, tOrd, targetQueue, quoteLeft, timestamp) {
				break
			}
			continue
		}

		tOrd = targetQueue.popHeadOrder()
		whole := matchSize.Equal(tOrd.Size)
		tOrd.FilledSize = tOrd.FilledSize.Add(matchSize)
		if whole {
			tOrd.Size = udecimal.Zero
		} else {
			tOrd.Size = tOrd.Size.Sub(matchSize)
		}
		fillMatchLog(
			book.batch.nextLog(),
			book.depthSeq(),
			commandID,
			book.engineID,
			book.tradeID.Add(1),
			book.marketID,
			order.ID,
			order.UserID,
			order.Side,
			order.Type,
			tOrd,
			tOrd.Price,
			matchSize,
			timestamp,
		)

		if quoteSized {
			quoteLeft = quoteLeft.Sub(matchSize.Mul(tOrd.Price))
		} else {
			order.Size = order.Size.Sub(matchSize)
		}
		order.FilledSize = order.FilledSize.Add(matchSize)

		if whole {
			if !book.checkReplenish(commandID, tOrd, targetQueue, timestamp) {
				releaseOrder(tOrd)
			}
		} else {
			targetQueue.pushFront(tOrd)
		}

		// Termination condition
		if (quoteSized && quoteLeft.IsZero()) || (!quoteSized && order.Size.IsZero()) {
			releaseOrder(order)
			break
		}
	}
}

// selfTrade reports whether taker meeting maker is a self trade the taker wants prevented: its mode is one of the
// three that prevent, and the two orders share a user or a group. The taker's mode decides; the maker's own mode is
// read only when an amend makes the maker a taker. A group of zero means no group, so two orders without one are not
// the same group.
func selfTrade(taker, maker *Order) bool {
	switch taker.STPMode {
	case protocol.STPModeCancelMaker, protocol.STPModeCancelTaker, protocol.STPModeCancelBoth:
	default:
		return false
	}
	if maker.UserID == taker.UserID {
		return true
	}
	return taker.STPGroup != 0 && maker.STPGroup == taker.STPGroup
}

// preventSelfTrade acts on a self trade between the taker and the maker at the head of targetQueue, whose price the
// taker can reach. The taker's mode decides:
//
//   - cancel_maker cancels the maker, hidden size included, and reports false: the taker walks on.
//   - cancel_taker ends the taker's remainder and leaves the maker.
//   - cancel_both does both, the maker first.
//
// When it reports true the taker has ended and has been released. quoteLeft is the quote a quote-sized taker has not
// spent, zero for any other taker. Both logs belong to the call's one depth version.
func (book *OrderBook) preventSelfTrade(
	commandID string,
	taker, maker *Order,
	targetQueue *queue,
	quoteLeft udecimal.Decimal,
	timestamp int64,
) bool {
	if taker.STPMode != protocol.STPModeCancelTaker {
		remaining := maker.Size.Add(maker.HiddenSize)
		targetQueue.removeOrder(maker)
		log := fillCancelLog(
			book.batch.nextLog(),
			book.depthSeq(),
			commandID,
			book.engineID,
			book.marketID,
			maker.ID,
			maker.UserID,
			maker.Side,
			maker.Price,
			remaining,
			maker.Type,
			timestamp,
		)
		// The visible part leaves the book at its price; the hidden part never was depth, and no replenish follows:
		// the whole order is gone.
		log.VisibleRemoved = maker.Size
		log.CancelReason = protocol.CancelReasonSTP
		log.MakerOrder = copyOrder(maker)
		releaseOrder(maker)
	}
	if taker.STPMode == protocol.STPModeCancelMaker {
		return false
	}

	log := fillRejectLog(
		book.batch.nextLog(),
		0,
		commandID,
		book.engineID,
		book.marketID,
		taker.ID,
		taker.UserID,
		protocol.RejectReasonSelfTradePrevented,
		timestamp,
	)
	log.Side, log.Price, log.OrderType = taker.Side, taker.Price, taker.Type
	setUnfilled(log, taker, quoteLeft)
	releaseOrder(taker)
	return true
}

// quoteSizedOrder reports whether the walk spends a quote amount rather than a quantity:
// the order has no base Size and a quote is left to spend. The entry check lets a market
// order through with exactly one measure, so this is the order's placement.
func quoteSizedOrder(order *Order, quoteLeft udecimal.Decimal) bool {
	return order.Size.IsZero() && !quoteLeft.IsZero()
}

// setUnfilled records what a reject leaves unfilled, in the unit the order was placed
// in: the quote for a quote-sized order, the base quantity for one sized in quantity.
// The other field stays zero. This is the only place a reject chooses its field.
func setUnfilled(log *OrderBookLog, order *Order, quoteLeft udecimal.Decimal) {
	if quoteSizedOrder(order, quoteLeft) {
		log.QuoteRemaining = quoteLeft
		return
	}
	log.Remaining = order.Size
}

// beyondProtectionPrice reports whether a resting level at makerPrice lies outside
// the protection price for a taker on side. A buyer will not pay above protection
// and a seller will not accept below it; a level exactly at protection is takeable.
func beyondProtectionPrice(side Side, makerPrice, protection udecimal.Decimal) bool {
	if side == Buy {
		return makerPrice.GreaterThan(protection)
	}
	return makerPrice.LessThan(protection)
}

func (book *OrderBook) checkReplenish(
	commandID string,
	order *Order,
	q *queue,
	timestamp int64,
) bool {
	if order.HiddenSize.GreaterThan(udecimal.Zero) {
		reloadQty := order.VisibleLimit
		if order.HiddenSize.LessThan(reloadQty) {
			reloadQty = order.HiddenSize
		}
		order.Size = reloadQty
		order.HiddenSize = order.HiddenSize.Sub(reloadQty)
		order.Timestamp = timestamp
		q.insertOrder(order) // Insert at end (Priority Loss)

		fillOpenLog(
			book.batch.nextLog(),
			book.depthSeq(),
			commandID,
			book.engineID,
			book.marketID,
			order.ID,
			order.UserID,
			order.Side,
			order.Price,
			order.Size,
			order.Size.Add(order.HiddenSize),
			order.Type,
			timestamp,
		)
		return true
	}
	return false
}
