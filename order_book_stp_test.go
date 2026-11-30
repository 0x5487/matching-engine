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
	logs := b.place(
		stpOrder{
			id:    id,
			user:  user,
			group: group,
			side:  side,
			typ:   Limit,
			price: price,
			size:  size,
			mode:  stpNone,
			shard: uint32(user % 7),
		},
	)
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
// stp_group and stp_mode.
func TestSTP_SnapshotRoundTrip(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T) *stpBook {
		t.Helper()
		b := newSTPBook(t)
		b.place(
			stpOrder{
				id:    "m1",
				user:  stpUserA,
				group: stpGroupA,
				side:  Sell,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  cancelTaker,
			},
		)
		b.place(
			stpOrder{
				id:      "m2",
				user:    stpUserB,
				group:   stpGroupB,
				side:    Sell,
				typ:     Limit,
				price:   "50010",
				size:    "5",
				visible: "1",
				mode:    cancelBoth,
			},
		)
		b.place(
			stpOrder{
				id:    "b1",
				user:  stpUserB,
				group: 0,
				side:  Buy,
				typ:   Limit,
				price: "49000",
				size:  "1",
				mode:  stpNone,
			},
		)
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
		restored := &stpBook{
			t:    t,
			book: NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog())),
			ts:   src.ts,
			seq:  src.seq,
		}
		require.NoError(t, restored.book.Restore(src.book.Snapshot()))
		next := stpOrder{
			id:    "s1",
			user:  stpUserS,
			group: stpGroupA,
			side:  Buy,
			typ:   Limit,
			price: "50010",
			size:  "1.5",
			mode:  cancelMaker,
		}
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
	return bookState{
		snap:   b.book.Snapshot(),
		seq:    b.book.SeqID(),
		orders: b.book.OrderCount(),
		depth:  b.book.DepthCount(Sell),
	}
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
			logs := b.place(
				stpOrder{
					id:    "s1",
					user:  stpUserB,
					group: stpGroupB,
					side:  Buy,
					typ:   tc.typ,
					price: "50010",
					size:  "1",
					mode:  tc.mode,
				},
			)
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

// assertSTPCancel checks the Cancel log of a resting order that the book removed to prevent a self trade.
func assertSTPCancel(t *testing.T, l OrderBookLog, id, remaining, visible string) {
	t.Helper()
	const user = stpUserA
	assert.Equal(t, protocol.LogTypeCancel, l.Type)
	assert.Equal(t, protocol.CancelReasonSTP, l.CancelReason)
	assert.Equal(t, id, l.OrderID)
	assert.Equal(t, user, l.UserID)
	assert.Equal(t, dec(remaining).String(), l.Remaining.String(), "Remaining is the whole order, hidden size included")
	assert.Equal(t, dec(visible).String(), l.VisibleRemoved.String(), "only the visible part was depth")
	assert.Equal(t, id, l.MakerOrder.ID)
	assert.Equal(t, user, l.MakerOrder.UserID)
}

func assertReject(t *testing.T, l OrderBookLog, reason protocol.RejectReason, remaining string) {
	t.Helper()
	assert.Equal(t, protocol.LogTypeReject, l.Type)
	assert.Equal(t, reason, l.RejectReason)
	assert.Equal(t, dec(remaining).String(), l.Remaining.String())
}

func types(logs []OrderBookLog) []protocol.LogType {
	out := make([]protocol.LogType, 0, len(logs))
	for _, l := range logs {
		out = append(out, l.Type)
	}
	return out
}

// TestSelfTrade_Decision: the pair is a self trade when the taker has a mode other than none and the two orders share
// a user or a non-zero group. Only the taker's mode is read.
func TestSelfTrade_Decision(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		taker, maker Order
		want         bool
	}{
		{"same group, other user", Order{UserID: 1, STPGroup: 9, STPMode: cancelMaker}, Order{UserID: 2, STPGroup: 9}, true},
		{"same user, other group", Order{UserID: 1, STPGroup: 9, STPMode: cancelMaker}, Order{UserID: 1, STPGroup: 8}, true},
		{"same user and group", Order{UserID: 1, STPGroup: 9, STPMode: cancelTaker}, Order{UserID: 1, STPGroup: 9}, true},
		{"neither", Order{UserID: 1, STPGroup: 9, STPMode: cancelBoth}, Order{UserID: 2, STPGroup: 8}, false},
		{"both without a group, other user", Order{UserID: 1, STPMode: cancelMaker}, Order{UserID: 2}, false},
		{"both without a group, same user", Order{UserID: 1, STPMode: cancelMaker}, Order{UserID: 1}, true},
		{"taker mode none", Order{UserID: 1, STPGroup: 9, STPMode: stpNone}, Order{UserID: 1, STPGroup: 9}, false},
		{"taker mode missing", Order{UserID: 1, STPGroup: 9}, Order{UserID: 1, STPGroup: 9}, false},
		{"only the taker's mode counts", Order{UserID: 1, STPGroup: 9, STPMode: stpNone}, Order{UserID: 1, STPGroup: 9, STPMode: cancelBoth}, false},
		{"maker mode none does not protect it", Order{UserID: 1, STPGroup: 9, STPMode: cancelMaker}, Order{UserID: 1, STPGroup: 9, STPMode: stpNone}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, selfTrade(&tc.taker, &tc.maker))
		})
	}
}

// TestSTP_CancelMaker_Limit (AC-1, AC-5, AC-6 SDK part): the taker meets m1 of its own group, which is canceled, and
// goes on to trade with m2.
func TestSTP_CancelMaker_Limit(t *testing.T) {
	t.Parallel()

	t.Run("same group cancels the maker and walks on", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50010",
				size:  "1.5",
				mode:  cancelMaker,
			},
		)
		require.Equal(
			t,
			[]protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeMatch, protocol.LogTypeOpen},
			types(logs),
		)
		assertSTPCancel(t, logs[0], "m1", "1", "1")
		assert.Equal(t, uint32(stpUserA%7), logs[0].MakerOrder.OmsShard)
		assert.Equal(t, Sell, logs[0].Side)
		assert.Equal(t, "50000", logs[0].Price.String())
		assert.Equal(t, "m2", logs[1].MakerOrder.ID)
		assert.Equal(t, "50010", logs[1].Price.String())
		assert.Equal(t, "1", logs[1].MatchSize.String())
		assert.Equal(t, "0.5", logs[2].Remaining.String())
		_, ok := b.book.Order("m1")
		assert.False(t, ok)
		got, ok := b.book.Order("s1")
		require.True(t, ok)
		assert.Equal(t, "0.5", got.Size.String())
	})

	t.Run("a maker that already traded reports its filled size", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "2")
		fill := b.place(
			stpOrder{
				id:    "b1",
				user:  stpUserB,
				group: stpGroupB,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "0.5",
				mode:  cancelMaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeMatch}, types(fill))
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  cancelMaker,
			},
		)
		assertSTPCancel(t, logs[0], "m1", "1.5", "1.5")
		assert.Equal(t, "0.5", logs[0].MakerOrder.FilledSize.String())
	})

	t.Run("another group and user trades normally (AC-5)", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "b1",
				user:  stpUserB,
				group: stpGroupB,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  cancelMaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeMatch}, types(logs))
		assert.Equal(t, "m1", logs[0].MakerOrder.ID)
	})

	t.Run("the same account under another group is still a self trade (AC-6)", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "a2",
				user:  stpUserA,
				group: stpGroupB,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  cancelMaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeOpen}, types(logs))
		assertSTPCancel(t, logs[0], "m1", "1", "1")
	})

	t.Run("mode none trades with the group's own order", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  stpNone,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeMatch}, types(logs))
	})
}

// TestSTP_CancelTaker (AC-2, AC-3 SDK part): the taker's remainder ends, the resting order stays, and what the taker
// had already traded stands.
func TestSTP_CancelTaker(t *testing.T) {
	t.Parallel()

	t.Run("nothing traded first", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		before := b.state()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50010",
				size:  "1.5",
				mode:  cancelTaker,
			},
		)
		require.Len(t, logs, 1)
		assertReject(t, logs[0], protocol.RejectReasonSelfTradePrevented, "1.5")
		assert.Equal(t, "s1", logs[0].OrderID)
		assert.Equal(t, Buy, logs[0].Side)
		assert.Equal(t, "50010", logs[0].Price.String())
		assert.Equal(t, Limit, logs[0].OrderType)
		assert.Equal(t, before, b.state(), "m1 and m2 are untouched and the taker does not rest")
	})

	t.Run("partly traded first", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		b.rest("m0", stpUserB, stpGroupB, Sell, "49990", "0.4")
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50010",
				size:  "1.5",
				mode:  cancelTaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeMatch, protocol.LogTypeReject}, types(logs))
		assert.Equal(t, "0.4", logs[0].MatchSize.String())
		assertReject(t, logs[1], protocol.RejectReasonSelfTradePrevented, "1.1")
		assert.Equal(t, 2, b.book.OrderCount())
	})
}

// TestSTP_CancelBoth (AC-4 SDK part): the maker is canceled first, then the taker ends.
func TestSTP_CancelBoth(t *testing.T) {
	t.Parallel()

	b := newSTPBook(t)
	b.fixture()
	seq := b.book.SeqID()
	logs := b.place(
		stpOrder{
			id:    "s1",
			user:  stpUserS,
			group: stpGroupA,
			side:  Buy,
			typ:   Limit,
			price: "50010",
			size:  "1.5",
			mode:  cancelBoth,
		},
	)
	require.Equal(t, []protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeReject}, types(logs))
	assertSTPCancel(t, logs[0], "m1", "1", "1")
	assertReject(t, logs[1], protocol.RejectReasonSelfTradePrevented, "1.5")
	assert.Equal(t, seq+1, b.book.SeqID())
	assert.Equal(t, 1, b.book.OrderCount(), "only m2 is left")
}

// TestSTP_PostOnly_NotCancelled (AC-9): a post-only order that would trade is refused whole, whoever the other side
// is, and cancels nothing.
func TestSTP_PostOnly_NotCancelled(t *testing.T) {
	t.Parallel()

	b := newSTPBook(t)
	b.rest("a1", stpUserA, stpGroupA, Buy, "49000", "1")
	before := b.state()
	logs := b.place(
		stpOrder{
			id:    "s1",
			user:  stpUserS,
			group: stpGroupA,
			side:  Sell,
			typ:   PostOnly,
			price: "49000",
			size:  "1",
			mode:  cancelMaker,
		},
	)
	require.Len(t, logs, 1)
	assertReject(t, logs[0], protocol.RejectReasonPostOnlyMatch, "1")
	assert.Equal(t, before.snap, b.book.Snapshot(), "a1 is as it was")
	assert.Empty(t, logsOf(logs, protocol.LogTypeCancel))
}

// TestSTP_MarketAndIOC (AC-10 SDK part): the takers that never rest meet the same rule, and it is applied after the
// price bound, so an order beyond the bound is not canceled.
func TestSTP_MarketAndIOC(t *testing.T) {
	t.Parallel()

	t.Run("market cancel_maker", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{id: "s1", user: stpUserS, group: stpGroupA, side: Buy, typ: Market, size: "1", mode: cancelMaker},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeMatch}, types(logs))
		assertSTPCancel(t, logs[0], "m1", "1", "1")
		assert.Equal(t, "50010", logs[1].Price.String())
	})

	t.Run("market with a protection price stops after canceling", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Market,
				size:  "1",
				price: "50000",
				mode:  cancelMaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeReject}, types(logs))
		assertReject(t, logs[1], protocol.RejectReasonPriceProtection, "1")
	})

	t.Run("a maker beyond the protection price is not canceled", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		before := b.state()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Market,
				size:  "1",
				price: "49999",
				mode:  cancelMaker,
			},
		)
		require.Equal(t, []protocol.LogType{protocol.LogTypeReject}, types(logs))
		assertReject(t, logs[0], protocol.RejectReasonPriceProtection, "1")
		assert.Equal(t, before, b.state())
	})

	t.Run("quote-sized market cancel_maker", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Market,
				quote: "60000",
				mode:  cancelMaker,
			},
		)
		require.Equal(
			t,
			[]protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeMatch, protocol.LogTypeReject},
			types(logs),
		)
		assert.Equal(t, "1", logs[1].MatchSize.String())
		assert.Equal(t, "9990", logs[2].QuoteRemaining.String())
	})

	t.Run("quote-sized market cancel_taker reports the quote", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Market,
				quote: "60000",
				mode:  cancelTaker,
			},
		)
		require.Len(t, logs, 1)
		assert.Equal(t, protocol.RejectReasonSelfTradePrevented, logs[0].RejectReason)
		assert.Equal(t, "60000", logs[0].QuoteRemaining.String())
		assert.True(t, logs[0].Remaining.IsZero())
	})

	t.Run("ioc cancel_maker", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   IOC,
				price: "50010",
				size:  "1.5",
				mode:  cancelMaker,
			},
		)
		require.Equal(
			t,
			[]protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeMatch, protocol.LogTypeReject},
			types(logs),
		)
		assert.Equal(t, "1", logs[1].MatchSize.String())
		assertReject(t, logs[2], protocol.RejectReasonNoLiquidity, "0.5")
	})

	t.Run("ioc and market cancel_taker", func(t *testing.T) {
		t.Parallel()
		for _, o := range []stpOrder{
			{typ: IOC, price: "50010", size: "1.5"},
			{typ: Market, size: "1.5"},
		} {
			b := newSTPBook(t)
			b.fixture()
			before := b.state()
			o.id, o.user, o.group, o.side, o.mode = "s1", stpUserS, stpGroupA, Buy, cancelTaker
			logs := b.place(o)
			require.Len(t, logs, 1)
			assertReject(t, logs[0], protocol.RejectReasonSelfTradePrevented, "1.5")
			assert.Equal(t, before, b.state())
		}
	})
}

// TestSTP_DepthVersion (AC-20): one call that removes m1, trades and rests moves the depth version by one, and the
// depth feed ends at the book's depth without m1.
func TestSTP_DepthVersion(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, mode STPMode, wantStep uint64) *dlHarness {
		t.Helper()
		h := newDLHarness(t)
		for _, o := range []stpOrder{
			{id: "m1", user: stpUserA, group: stpGroupA, side: Sell, price: "50000", size: "1"},
			{id: "m2", user: stpUserB, group: stpGroupB, side: Sell, price: "50010", size: "1"},
		} {
			o.typ, o.mode = Limit, stpNone
			req := stpBookRequest(h, o)
			h.apply(func(b *OrderBook) (*LogBatch, error) { return b.PlaceOrder(req) })
		}
		before := h.book.SeqID()
		req := stpBookRequest(
			h,
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50010",
				size:  "1.5",
				mode:  mode,
			},
		)
		logs := h.apply(func(b *OrderBook) (*LogBatch, error) { return b.PlaceOrder(req) })
		assert.Equal(t, before+wantStep, h.book.SeqID())
		for _, l := range logs {
			if l.Type != protocol.LogTypeReject {
				assert.Equal(t, before+wantStep, l.SeqID, "every depth log of the call carries the one new version")
			}
		}
		return h
	}

	t.Run("cancel_maker", func(t *testing.T) {
		t.Parallel()
		h := run(t, cancelMaker, 1)
		assertSameDepth(t, h, "the feed ends at the book's depth")
		for _, level := range h.book.GetDepth(10).Asks {
			assert.NotEqual(t, "50000", level.Price, "m1's level is gone")
		}
		bids := h.book.GetDepth(10).Bids
		require.Len(t, bids, 1)
		assert.Equal(t, "0.5", bids[0].Size)
	})
	t.Run("cancel_both", func(t *testing.T) {
		t.Parallel()
		h := run(t, cancelBoth, 1)
		assertSameDepth(t, h, "the feed ends at the book's depth")
	})
	t.Run("cancel_taker moves no depth", func(t *testing.T) {
		t.Parallel()
		h := run(t, cancelTaker, 0)
		assert.False(t, h.changed)
	})
}

// assertSameDepth compares price and size of every level; the aggregated book keeps no order count.
func assertSameDepth(t *testing.T, h *dlHarness, msg string) {
	t.Helper()
	flat := func(items []*protocol.DepthItem) []string {
		out := make([]string, 0, len(items))
		for _, it := range items {
			out = append(out, it.Price+"x"+it.Size)
		}
		return out
	}
	want, got := h.book.GetDepth(10), h.ab.GetDepth(10)
	assert.Equal(t, want.UpdateID, got.UpdateID, msg)
	assert.Equal(t, flat(want.Asks), flat(got.Asks), msg)
	assert.Equal(t, flat(want.Bids), flat(got.Bids), msg)
}

func stpBookRequest(h *dlHarness, o stpOrder) *protocol.PlaceOrderRequest {
	b := &stpBook{t: h.t, ts: h.ts, seq: h.seq}
	req := b.request(o)
	h.seq++
	h.ts++
	req.CommandID, req.Timestamp = fmt.Sprintf("dl-%d", h.seq), h.ts
	return req
}

// TestSTP_Iceberg: a canceled iceberg maker goes whole, hidden size included, and does not reload; an iceberg taker
// reports its whole total.
func TestSTP_Iceberg(t *testing.T) {
	t.Parallel()

	t.Run("maker", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.place(
			stpOrder{
				id:      "ice",
				user:    stpUserA,
				group:   stpGroupA,
				side:    Sell,
				typ:     Limit,
				price:   "50000",
				size:    "5",
				visible: "1",
				mode:    stpNone,
			},
		)
		logs := b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "50000",
				size:  "1",
				mode:  cancelMaker,
			},
		)
		require.Equal(
			t,
			[]protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeOpen},
			types(logs),
			"no reload open",
		)
		assertSTPCancel(t, logs[0], "ice", "5", "1")
		assert.Equal(t, "4", logs[0].MakerOrder.HiddenSize.String())
		assert.Zero(t, b.book.LevelSize(Sell, dec("50000")).Sign())
		_, ok := b.book.Order("ice")
		assert.False(t, ok)
	})

	t.Run("taker", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := b.place(
			stpOrder{
				id:      "s1",
				user:    stpUserS,
				group:   stpGroupA,
				side:    Buy,
				typ:     Limit,
				price:   "50010",
				size:    "5",
				visible: "1",
				mode:    cancelTaker,
			},
		)
		require.Len(t, logs, 1)
		assertReject(t, logs[0], protocol.RejectReasonSelfTradePrevented, "5")
	})
}

// TestSTP_AmendRematch (AC-21): an amend that loses priority matches again with the mode the order stored.
func TestSTP_AmendRematch(t *testing.T) {
	t.Parallel()

	amendTo := func(b *stpBook, id, price string) []OrderBookLog {
		b.seq++
		b.ts++
		batch, err := b.book.AmendOrder(&protocol.AmendOrderRequest{
			BaseCommand: protocol.BaseCommand{
				CommandID: fmt.Sprintf("amend-%d", b.seq),
				MarketID:  "BTC-USDT",
				UserID:    stpUserA,
				Timestamp: b.ts,
			},
			OrderID:  id,
			NewPrice: dec(price),
			StepSize: dec("0.001"),
		})
		require.NoError(b.t, err)
		out := make([]OrderBookLog, 0, len(batch.Logs))
		for _, l := range batch.Logs {
			out = append(out, *l)
		}
		return out
	}
	setup := func(t *testing.T, mode STPMode) *stpBook {
		t.Helper()
		b := newSTPBook(t)
		b.place(
			stpOrder{
				id:    "a-ask",
				user:  stpUserA,
				group: stpGroupA,
				side:  Sell,
				typ:   Limit,
				price: "50100",
				size:  "1",
				mode:  stpNone,
			},
		)
		b.place(
			stpOrder{
				id:    "a-bid",
				user:  stpUserA,
				group: stpGroupA,
				side:  Buy,
				typ:   Limit,
				price: "49900",
				size:  "1",
				mode:  mode,
			},
		)
		return b
	}

	t.Run("cancel_taker ends the order and keeps the other", func(t *testing.T) {
		t.Parallel()
		b := setup(t, cancelTaker)
		logs := amendTo(b, "a-bid", "50100")
		require.Equal(t, []protocol.LogType{protocol.LogTypeAmend, protocol.LogTypeReject}, types(logs))
		assertReject(t, logs[1], protocol.RejectReasonSelfTradePrevented, "1")
		_, ok := b.book.Order("a-bid")
		assert.False(t, ok)
		_, ok = b.book.Order("a-ask")
		assert.True(t, ok)
	})
	t.Run("cancel_maker cancels the other and rests", func(t *testing.T) {
		t.Parallel()
		b := setup(t, cancelMaker)
		logs := amendTo(b, "a-bid", "50100")
		require.Equal(
			t,
			[]protocol.LogType{protocol.LogTypeAmend, protocol.LogTypeCancel, protocol.LogTypeOpen},
			types(logs),
		)
		assertSTPCancel(t, logs[1], "a-ask", "1", "1")
		_, ok := b.book.Order("a-bid")
		assert.True(t, ok)
	})
	t.Run("none trades", func(t *testing.T) {
		t.Parallel()
		b := setup(t, stpNone)
		logs := amendTo(b, "a-bid", "50100")
		require.Equal(t, []protocol.LogType{protocol.LogTypeAmend, protocol.LogTypeMatch}, types(logs))
	})
	t.Run("an amend that keeps priority does not match", func(t *testing.T) {
		t.Parallel()
		b := setup(t, cancelTaker)
		batch, err := b.book.AmendOrder(&protocol.AmendOrderRequest{
			BaseCommand: protocol.BaseCommand{
				CommandID: "shrink",
				MarketID:  "BTC-USDT",
				UserID:    stpUserA,
				Timestamp: b.ts + 1,
			},
			OrderID:  "a-bid",
			NewSize:  dec("0.5"),
			StepSize: dec("0.001"),
		})
		require.NoError(t, err)
		require.Len(t, batch.Logs, 1)
		assert.Equal(t, protocol.LogTypeAmend, batch.Logs[0].Type)
	})
}

// TestSTP_UserCancelCarriesReasonUser: a cancel the owner asks for is a Cancel log with reason user and no MakerOrder,
// which is how a consumer tells it from a cancel the book made to prevent a self trade.
func TestSTP_UserCancelCarriesReasonUser(t *testing.T) {
	t.Parallel()

	b := newSTPBook(t)
	b.fixture()
	b.ts++
	res, err := b.book.CancelOrder(&protocol.CancelOrderRequest{
		BaseCommand: protocol.BaseCommand{
			CommandID: "user-cancel",
			MarketID:  "BTC-USDT",
			UserID:    stpUserA,
			Timestamp: b.ts,
		},
		OrderID: "m1",
	})
	require.NoError(t, err)
	require.Len(t, res.Batch.Logs, 1)
	l := res.Batch.Logs[0]
	assert.Equal(t, protocol.LogTypeCancel, l.Type)
	assert.Equal(t, protocol.CancelReasonUser, l.CancelReason)
	assert.Equal(t, Order{}, l.MakerOrder, "a user cancel names no maker")
}
