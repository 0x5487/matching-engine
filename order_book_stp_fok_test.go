package match

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// TestSTP_FOK_CancelMaker (AC-7): the taker is filled whole or not at all, counting what is left after the canceled
// orders. A refusal leaves the book as it was.
func TestSTP_FOK_CancelMaker(t *testing.T) {
	t.Parallel()

	fok := func(b *stpBook, price, size string, mode STPMode) []OrderBookLog {
		return b.place(
			stpOrder{
				id:    "s1",
				user:  stpUserS,
				group: stpGroupA,
				side:  Buy,
				typ:   FOK,
				price: price,
				size:  size,
				mode:  mode,
			},
		)
	}

	t.Run("fills past the canceled order", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.fixture()
		logs := fok(b, "50010", "1", cancelMaker)
		require.Equal(t, []protocol.LogType{protocol.LogTypeCancel, protocol.LogTypeMatch}, types(logs))
		assertSTPCancel(t, logs[0], "m1", "1", "1")
		assert.Equal(t, "m2", logs[1].MakerOrder.ID)
	})

	t.Run("short once the canceled order is left out", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		b.rest("m2", stpUserB, stpGroupB, Sell, "50010", "0.5")
		before := b.state()
		seq := b.book.SeqID()
		logs := fok(b, "50010", "1", cancelMaker)
		require.Len(t, logs, 1)
		assertReject(t, logs[0], protocol.RejectReasonInsufficientSize, "1")
		assert.Equal(t, before, b.state(), "m1 is still there and nothing moved")
		assert.Equal(t, seq, b.book.SeqID())
	})

	t.Run("refusals the totals already decide keep their reasons", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			rest        bool
			price, size string
			reason      protocol.RejectReason
		}{
			{"empty book", false, "50010", "1", protocol.RejectReasonNoLiquidity},
			{"price out of reach", true, "49000", "1", protocol.RejectReasonPriceMismatch},
			{"not enough even with m1", true, "50010", "3", protocol.RejectReasonInsufficientSize},
		} {
			b := newSTPBook(t)
			if tc.rest {
				b.fixture()
			}
			before := b.state()
			logs := fok(b, tc.price, tc.size, cancelMaker)
			require.Len(t, logs, 1, tc.name)
			assert.Equal(t, tc.reason, logs[0].RejectReason, tc.name)
			assert.Equal(t, before, b.state(), tc.name)
		}
	})

	t.Run("iceberg hidden size counts for others and not for the canceled order", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			size string
			fill bool
		}{{"5", true}, {"6", false}} {
			b := newSTPBook(t)
			b.place(
				stpOrder{
					id:      "mine",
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
			b.place(
				stpOrder{
					id:      "theirs",
					user:    stpUserB,
					group:   stpGroupB,
					side:    Sell,
					typ:     Limit,
					price:   "50010",
					size:    "5",
					visible: "1",
					mode:    stpNone,
				},
			)
			before := b.state()
			logs := fok(b, "50010", tc.size, cancelMaker)
			if tc.fill {
				assert.Empty(t, logsOf(logs, protocol.LogTypeReject), tc.size)
				assert.Len(t, logsOf(logs, protocol.LogTypeCancel), 1)
				assert.Equal(t, "5", sumMatches(logs).String())
				continue
			}
			require.Len(t, logs, 1)
			assert.Equal(t, protocol.RejectReasonInsufficientSize, logs[0].RejectReason)
			assert.Equal(t, before, b.state())
		}
	})

	t.Run("mixed level: the iceberg ahead of the canceled order still counts whole", func(t *testing.T) {
		t.Parallel()
		b := newSTPBook(t)
		b.place(
			stpOrder{
				id:      "theirs",
				user:    stpUserB,
				group:   stpGroupB,
				side:    Sell,
				typ:     Limit,
				price:   "50000",
				size:    "5",
				visible: "1",
				mode:    stpNone,
			},
		)
		b.rest("mine", stpUserA, stpGroupA, Sell, "50000", "1")
		logs := fok(b, "50000", "3", cancelMaker)
		assert.Empty(t, logsOf(logs, protocol.LogTypeReject))
		assert.Len(t, logsOf(logs, protocol.LogTypeCancel), 1)
		assert.Equal(t, "3", sumMatches(logs).String())
	})
}

// TestSTP_FOK_CancelTaker (AC-8): the taker is stopped at the first order of its own, so only what lies before that
// order can fill it. An iceberg at that order's price counts its visible size alone, because its reload queues behind
// it; an iceberg at an earlier price is eaten whole.
func TestSTP_FOK_CancelTaker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		rest  func(b *stpBook)
		price string
		size  string
		fill  bool
	}{
		{"own order first", func(b *stpBook) { b.fixture() }, "50010", "0.5", false},
		{"own order first, even though others follow", func(b *stpBook) { b.fixture() }, "50010", "2", false},
		{"own order behind enough", func(b *stpBook) {
			b.rest("m0", stpUserB, stpGroupB, Sell, "49990", "1")
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "50010", "1", true},
		{"own order behind, not enough", func(b *stpBook) {
			b.rest("m0", stpUserB, stpGroupB, Sell, "49990", "1")
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "50010", "1.5", false},
		{"same level, ahead of the own order, iceberg counts visible only", func(b *stpBook) {
			b.place(stpOrder{id: "ice", user: stpUserB, group: stpGroupB, side: Sell, typ: Limit, price: "50000", size: "5", visible: "1", mode: stpNone})
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "50010", "3", false},
		{"same level, ahead of the own order, visible is enough", func(b *stpBook) {
			b.place(stpOrder{id: "ice", user: stpUserB, group: stpGroupB, side: Sell, typ: Limit, price: "50000", size: "5", visible: "1", mode: stpNone})
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "50010", "1", true},
		{"earlier level iceberg counts whole", func(b *stpBook) {
			b.place(stpOrder{id: "ice", user: stpUserB, group: stpGroupB, side: Sell, typ: Limit, price: "49990", size: "5", visible: "1", mode: stpNone})
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "50010", "3", true},
		{"level without an own order counts its iceberg whole", func(b *stpBook) {
			b.place(stpOrder{id: "ice", user: stpUserB, group: stpGroupB, side: Sell, typ: Limit, price: "50000", size: "5", visible: "1", mode: stpNone})
			b.rest("m1", stpUserA, stpGroupA, Sell, "50010", "1")
		}, "50010", "5", true},
		{"own order beyond the limit price is not reached", func(b *stpBook) {
			b.rest("m0", stpUserB, stpGroupB, Sell, "49990", "1")
			b.rest("m1", stpUserA, stpGroupA, Sell, "50000", "1")
		}, "49990", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newSTPBook(t)
			tc.rest(b)
			before := b.state()
			logs := b.place(
				stpOrder{
					id:    "s1",
					user:  stpUserS,
					group: stpGroupA,
					side:  Buy,
					typ:   FOK,
					price: tc.price,
					size:  tc.size,
					mode:  cancelTaker,
				},
			)
			if tc.fill {
				assert.Empty(t, logsOf(logs, protocol.LogTypeReject))
				assert.Empty(t, logsOf(logs, protocol.LogTypeCancel), "cancel_taker never cancels a maker")
				assert.Equal(t, dec(tc.size).String(), sumMatches(logs).String())
				return
			}
			require.Len(t, logs, 1)
			assertReject(t, logs[0], protocol.RejectReasonInsufficientSize, tc.size)
			assert.Equal(t, before, b.state(), "refused whole: the book is as it was")
		})
	}
}

// TestSTP_FOK_NeverPartial: over random books with icebergs and orders of the taker's own group, a FOK either fills
// whole without meeting an order of its group or is refused and leaves the book byte for byte as it was. The same
// taker as an IOC on a copy of the book is the oracle for which of the two it must be.
func TestSTP_FOK_NeverPartial(t *testing.T) {
	t.Parallel()

	for _, seed := range []uint64{1, 2} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			state := seed*2862933555777941757 + 3037000493
			next := func(n uint64) uint64 {
				state = state*6364136223846793005 + 1442695040888963407
				return (state >> 33) % n
			}
			users := []struct{ user, group uint64 }{{stpUserA, stpGroupA}, {stpUserS, stpGroupA}, {stpUserB, stpGroupB}}
			for i := range 400 {
				b := newSTPBook(t)
				for n := range next(7) + 1 {
					u := users[next(3)]
					o := stpOrder{
						id:    fmt.Sprintf("r%d", n),
						user:  u.user,
						group: u.group,
						side:  Sell,
						typ:   Limit,
						price: strconv.FormatUint(
							49990+10*next(3),
							10,
						),
						size: fmt.Sprintf("%.1f", 0.5+0.5*float64(next(6))),
						mode: stpNone,
					}
					if next(3) == 0 && dec(o.size).GreaterThan(dec("0.5")) {
						o.visible = "0.5"
					}
					b.place(o)
				}
				mode := []STPMode{cancelMaker, cancelTaker, stpNone}[next(3)]
				size := fmt.Sprintf("%.1f", 0.5+0.5*float64(next(12)))
				fokOrder := stpOrder{
					id:    "s1",
					user:  stpUserS,
					group: stpGroupA,
					side:  Buy,
					typ:   FOK,
					price: "50010",
					size:  size,
					mode:  mode,
				}

				oracle := &stpBook{
					t:    t,
					book: NewOrderBook("BTC-USDT", WithPublisher(NewDiscardPublishLog())),
					ts:   b.ts,
					seq:  b.seq,
				}
				require.NoError(t, oracle.book.Restore(b.book.Snapshot()))
				iocOrder := fokOrder
				iocOrder.typ = IOC
				wantFill := sumMatches(oracle.place(iocOrder)).Equal(dec(size))

				before, err := json.Marshal(b.book.Snapshot())
				require.NoError(t, err)
				seq := b.book.SeqID()
				logs := b.place(fokOrder)
				filled := sumMatches(logs)
				if filled.IsZero() && len(logsOf(logs, protocol.LogTypeReject)) == 1 {
					require.False(
						t,
						wantFill,
						"case %d: refused although an IOC fills whole (mode %d size %s)",
						i,
						mode,
						size,
					)
					after, err := json.Marshal(b.book.Snapshot())
					require.NoError(t, err)
					require.JSONEq(t, string(before), string(after), "case %d: a refusal moved the book", i)
					require.Equal(t, seq, b.book.SeqID())
					continue
				}
				require.True(
					t,
					wantFill,
					"case %d: filled %s of %s against the oracle (mode %d)",
					i,
					filled,
					size,
					mode,
				)
				require.Equal(t, dec(size).String(), filled.String(), "case %d", i)
				require.Empty(t, logsOf(logs, protocol.LogTypeReject), "case %d", i)
				if mode != stpNone {
					for _, l := range logsOf(logs, protocol.LogTypeMatch) {
						require.NotEqual(t, stpGroupA, l.MakerOrder.STPGroup, "case %d: traded with its own group", i)
					}
				}
			}
		})
	}
}

func sumMatches(logs []OrderBookLog) udecimal.Decimal {
	total := udecimal.Zero
	for _, l := range logsOf(logs, protocol.LogTypeMatch) {
		total = total.Add(l.MatchSize)
	}
	return total
}
