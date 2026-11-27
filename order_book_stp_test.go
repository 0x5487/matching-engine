package match

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// The fixture of the self-trade prevention tests: A is a main account, S its sub-account (same group) and B another
// user. A rests m1 (sell 1 @ 50000) and B rests m2 (sell 1 @ 50010).
const (
	stpUserA  uint64 = 2000010001
	stpUserS  uint64 = 2000010002
	stpUserB  uint64 = 2000010003
	stpGroupA uint64 = 2000010001
	stpGroupB uint64 = 2000010003
)

const (
	cancelMaker = protocol.STPModeCancelMaker
	cancelTaker = protocol.STPModeCancelTaker
	cancelBoth  = protocol.STPModeCancelBoth
	stpNone     = protocol.STPModeNone
)

// stpOrder is one order of a test, in the units the test reads: decimal strings.
type stpOrder struct {
	id      string
	user    uint64
	group   uint64
	side    Side
	typ     OrderType
	price   string
	size    string
	visible string
	quote   string
	mode    STPMode
	shard   uint32
}

type stpBook struct {
	t    *testing.T
	book *OrderBook
	ts   int64
	seq  int
}

func newSTPBook(t *testing.T) *stpBook {
	t.Helper()
	return &stpBook{t: t, book: NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog())), ts: 1000}
}

func dec(s string) udecimal.Decimal {
	if s == "" {
		return udecimal.Zero
	}
	return udecimal.MustParse(s)
}

func (b *stpBook) request(o stpOrder) *protocol.PlaceOrderRequest {
	b.seq++
	b.ts++
	return &protocol.PlaceOrderRequest{
		BaseCommand: protocol.BaseCommand{
			CommandID: fmt.Sprintf("stp-%d", b.seq),
			MarketID:  "BTC-USDT",
			UserID:    o.user,
			Timestamp: b.ts,
		},
		OrderID:     o.id,
		Side:        o.side,
		OrderType:   o.typ,
		Price:       dec(o.price),
		Size:        dec(o.size),
		VisibleSize: dec(o.visible),
		QuoteSize:   dec(o.quote),
		StepSize:    dec("0.001"),
		OmsShard:    o.shard,
		STPMode:     o.mode,
		STPGroup:    o.group,
	}
}

// place sends the order and returns copies of its logs; the book reuses the originals on its next call.
func (b *stpBook) place(o stpOrder) []OrderBookLog {
	b.t.Helper()
	return b.send(b.request(o))
}

func (b *stpBook) send(req *protocol.PlaceOrderRequest) []OrderBookLog {
	b.t.Helper()
	batch, err := b.book.PlaceOrder(req)
	require.NoError(b.t, err)
	out := make([]OrderBookLog, 0, len(batch.Logs))
	for _, l := range batch.Logs {
		out = append(out, *l)
	}
	return out
}

// rest puts a maker on an empty-enough book without a taker meeting anything.
func (b *stpBook) rest(id string, user, group uint64, side Side, price, size string) {
	b.t.Helper()
	logs := b.place(stpOrder{id: id, user: user, group: group, side: side, typ: Limit, price: price, size: size, mode: stpNone, shard: uint32(user % 7)})
	require.Len(b.t, logs, 1)
	require.Equal(b.t, protocol.LogTypeOpen, logs[0].Type, "%s rests", id)
}

// fixture rests m1 and m2.
func (b *stpBook) fixture() {
	b.t.Helper()
	b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
	b.rest("m2", stpUserB, stpGroupB, Sell, "50010", "1")
}

func logsOf(logs []OrderBookLog, typ protocol.LogType) []OrderBookLog {
	var out []OrderBookLog
	for _, l := range logs {
		if l.Type == typ {
			out = append(out, l)
		}
	}
	return out
}

// TestSTP_SnapshotRoundTrip: the group and mode of a resting order survive Snapshot and Restore, the restored book
// goes on exactly as the original, a snapshot with a resting order that has no mode is refused, and the JSON keys are
// the names the trading-poc msgpack snapshot falls back to.
func TestSTP_SnapshotRoundTrip(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T) *stpBook {
		b := newSTPBook(t)
		b.place(stpOrder{id: "m1", user: stpUserA, group: stpGroupA, side: Sell, typ: Limit, price: "50000", size: "1", mode: cancelTaker})
		b.place(stpOrder{id: "m2", user: stpUserB, group: stpGroupB, side: Sell, typ: Limit, price: "50010", size: "5", visible: "1", mode: cancelBoth})
		b.place(stpOrder{id: "b1", user: stpUserB, group: 0, side: Buy, typ: Limit, price: "49000", size: "1", mode: stpNone})
		return b
	}

	t.Run("fields survive", func(t *testing.T) {
		t.Parallel()
		src := build(t)
		snap := src.book.Snapshot()
		restored := NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog()))
		require.NoError(t, restored.Restore(snap))
		for id, want := range map[string]struct {
			group uint64
			mode  STPMode
		}{"m1": {stpGroupA, cancelTaker}, "m2": {stpGroupB, cancelBoth}, "b1": {0, stpNone}} {
			got, ok := restored.Order(id)
			require.True(t, ok, id)
			assert.Equal(t, want.group, got.STPGroup, id)
			assert.Equal(t, want.mode, got.STPMode, id)
		}
	})

	t.Run("restored book continues like the original", func(t *testing.T) {
		t.Parallel()
		src := build(t)
		restored := &stpBook{t: t, book: NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog())), ts: src.ts, seq: src.seq}
		require.NoError(t, restored.book.Restore(src.book.Snapshot()))
		next := stpOrder{id: "s1", user: stpUserS, group: stpGroupA, side: Buy, typ: Limit, price: "50010", size: "1.5", mode: cancelMaker}
		want, err := json.Marshal(src.place(next))
		require.NoError(t, err)
		got, err := json.Marshal(restored.place(next))
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(got))
		assert.Equal(t, src.book.Snapshot(), restored.book.Snapshot())
	})

	t.Run("raw keys", func(t *testing.T) {
		t.Parallel()
		src := build(t)
		raw, err := json.Marshal(src.book.Snapshot())
		require.NoError(t, err)
		var m struct {
			Asks []map[string]any `json:"asks"`
		}
		require.NoError(t, json.Unmarshal(raw, &m))
		require.NotEmpty(t, m.Asks)
		assert.EqualValues(t, stpGroupA, m.Asks[0]["stp_group"])
		assert.EqualValues(t, cancelTaker, m.Asks[0]["stp_mode"])
	})

	t.Run("a resting order without a mode is refused", func(t *testing.T) {
		t.Parallel()
		snap := build(t).book.Snapshot()
		snap.Asks[0].STPMode = 0
		book := NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog()))
		require.ErrorIs(t, book.Restore(snap), ErrInvalidParam)
		assert.Zero(t, book.OrderCount(), "the refused snapshot left the book as it was")
	})
}

// bookState is what a refused order must leave alone.
type bookState struct {
	snap   *OrderBookSnapshot
	seq    uint64
	orders int
	depth  int
}

func (b *stpBook) state() bookState {
	return bookState{snap: b.book.Snapshot(), seq: b.book.SeqID(), orders: b.book.OrderCount(), depth: b.book.DepthCount(Sell)}
}

// TestSTP_ZeroModeRefused (AC-18, SDK part): an order without a mode, or with a value that is not a mode, is refused as
// a whole and the book does not move.
func TestSTP_ZeroModeRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		typ  OrderType
		mode STPMode
		o    stpOrder
	}{
		{name: "limit zero", o: stpOrder{typ: Limit, price: "50010", size: "1"}},
		{name: "ioc zero", o: stpOrder{typ: IOC, price: "50010", size: "1"}},
		{name: "fok zero", o: stpOrder{typ: FOK, price: "50010", size: "1"}},
		{name: "market zero", o: stpOrder{typ: Market, size: "1"}},
		{name: "market quote zero", o: stpOrder{typ: Market, quote: "60000"}},
		{name: "post only zero", o: stpOrder{typ: PostOnly, price: "49000", size: "1"}},
		{name: "limit out of range", o: stpOrder{typ: Limit, price: "50010", size: "1", mode: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newSTPBook(t)
			b.fixture()
			before := b.state()
			tc.o.id, tc.o.user, tc.o.group, tc.o.side = "s1", stpUserS, stpGroupA, Buy
			logs := b.place(tc.o)
			require.Len(t, logs, 1)
			assert.Equal(t, protocol.LogTypeReject, logs[0].Type)
			assert.Equal(t, protocol.RejectReasonInvalidPayload, logs[0].RejectReason)
			assert.Equal(t, before, b.state(), "the book did not move")
		})
	}
}

// TestSTP_CancelBothFOKRefused (AC-26, SDK part): cancel_both cannot be sent with FOK; every other pairing works.
func TestSTP_CancelBothFOKRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		typ    OrderType
		mode   STPMode
		reject bool
	}{
		{"fok cancel_both", FOK, cancelBoth, true},
		{"fok cancel_maker", FOK, cancelMaker, false},
		{"fok cancel_taker", FOK, cancelTaker, false},
		{"fok none", FOK, stpNone, false},
		{"limit cancel_both", Limit, cancelBoth, false},
		{"ioc cancel_both", IOC, cancelBoth, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newSTPBook(t)
			b.fixture()
			before := b.state()
			logs := b.place(stpOrder{id: "s1", user: stpUserB, group: stpGroupB, side: Buy, typ: tc.typ, price: "50010", size: "1", mode: tc.mode})
			if tc.reject {
				require.Len(t, logs, 1)
				assert.Equal(t, protocol.RejectReasonInvalidPayload, logs[0].RejectReason)
				assert.Equal(t, before, b.state(), "the book did not move")
				return
			}
			for _, l := range logs {
				assert.NotEqual(t, protocol.RejectReasonInvalidPayload, l.RejectReason)
			}
		})
	}
}
