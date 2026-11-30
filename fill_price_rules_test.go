package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/0x5487/matching-engine/protocol"
)

// A fill has one price rule, whatever the order type:
//
//   - the maker fills at exactly its own resting price;
//   - the taker fills no worse than its limit (a buy at or below it, a sell at
//     or above it) or, for a market order with a protection price, no worse than
//     that bound.
//
// These tables are the worked examples the rules are read from: every expected
// price below is a literal from the book layout, not a value recomputed from the
// engine. They go through the public book API only.

type ruleFillSpec struct {
	price string
	size  string
	maker string
}

type ruleRestSpec struct {
	id      string
	side    Side
	typ     OrderType
	price   string
	size    string
	visible string
}

type ruleCase struct {
	name    string
	rest    []ruleRestSpec
	taker   *protocol.PlaceOrderRequest
	want    []ruleFillSpec
	restsAt string // the taker's remaining total after the walk, when it rests
}

func placeRuleRest(t *testing.T, book *OrderBook, ts int64, r ruleRestSpec) {
	t.Helper()

	typ := r.typ
	if typ == "" {
		typ = Limit
	}
	visible := udecimal.Zero
	if r.visible != "" {
		visible = udecimal.MustParse(r.visible)
	}

	batch, err := book.PlaceOrder(&protocol.PlaceOrderRequest{
		STPMode:  protocol.STPModeNone,
		StepSize: testStepSize,
		BaseCommand: protocol.BaseCommand{
			CommandID: "rest-" + r.id, MarketID: book.MarketID(), UserID: 1, Timestamp: ts,
		},
		OrderID:     r.id,
		OrderType:   typ,
		Side:        r.side,
		Price:       udecimal.MustParse(r.price),
		Size:        udecimal.MustParse(r.size),
		VisibleSize: visible,
	})
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Logs, 1, "a resting order produces exactly its open log")
	require.Equal(t, protocol.LogTypeOpen, batch.Logs[0].Type)
}

func placeRuleTaker(t *testing.T, book *OrderBook, req *protocol.PlaceOrderRequest) *LogBatch {
	t.Helper()

	req.BaseCommand = protocol.BaseCommand{
		CommandID: "taker", MarketID: book.MarketID(), UserID: 2, Timestamp: 100,
	}
	batch, err := book.PlaceOrder(req)
	require.NoError(t, err)
	require.NotNil(t, batch)
	return batch
}

func ruleMatches(batch *LogBatch) []*OrderBookLog {
	matches := make([]*OrderBookLog, 0, len(batch.Logs))
	for _, log := range batch.Logs {
		if log.Type == protocol.LogTypeMatch {
			matches = append(matches, log)
		}
	}
	return matches
}

func requireRuleFills(t *testing.T, matches []*OrderBookLog, want []ruleFillSpec) {
	t.Helper()

	require.Len(t, matches, len(want), "number of fills")
	for i, w := range want {
		assert.Equal(t, w.price, matches[i].Price.String(), "fill %d price", i)
		assert.Equal(t, w.size, matches[i].MatchSize.String(), "fill %d size", i)
		assert.Equal(t, w.maker, matches[i].MakerOrder.ID, "fill %d maker", i)
	}
}

// requireFillsFollowThePriceRule checks the rule itself, independently of the
// literals above: a fill is at its maker's price and inside the taker's bound.
func requireFillsFollowThePriceRule(
	t *testing.T,
	side Side,
	typ OrderType,
	bound udecimal.Decimal,
	matches []*OrderBookLog,
) {
	t.Helper()

	for i, m := range matches {
		assert.True(t, m.Price.Equal(m.MakerOrder.Price),
			"fill %d: price %s is not the maker's price %s", i, m.Price, m.MakerOrder.Price)

		if typ == Market && bound.IsZero() {
			continue // no protection price: the walk has no bound
		}
		if side == Buy {
			assert.True(t, m.Price.LessThanOrEqual(bound),
				"fill %d: buy at %s is above its bound %s", i, m.Price, bound)
		} else {
			assert.True(t, m.Price.GreaterThanOrEqual(bound),
				"fill %d: sell at %s is below its bound %s", i, m.Price, bound)
		}
	}
}

// TestEveryFillFollowsTheOrderPriceRule covers each order type the book
// supports, both sides, several levels, partial fills, post-only and iceberg
// makers, both market sizings, and the protection price.
func TestEveryFillFollowsTheOrderPriceRule(t *testing.T) {
	t.Parallel()

	ladderAsks := []ruleRestSpec{
		{id: "ask-99", side: Sell, price: "99", size: "1"},
		{id: "ask-100", side: Sell, price: "100", size: "1"},
		{id: "ask-101", side: Sell, price: "101", size: "1"},
	}
	ladderBids := []ruleRestSpec{
		{id: "bid-101", side: Buy, price: "101", size: "1"},
		{id: "bid-100", side: Buy, price: "100", size: "1"},
		{id: "bid-99", side: Buy, price: "99", size: "1"},
	}

	tests := []ruleCase{
		{
			name: "limit GTC buy sweeps several levels at their prices",
			rest: ladderAsks,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("101"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
				{price: "101", size: "1", maker: "ask-101"},
			},
		},
		{
			name: "limit GTC sell sweeps several levels at their prices",
			rest: ladderBids,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Sell,
				Price: udecimal.MustParse("99"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
				{price: "99", size: "1", maker: "bid-99"},
			},
		},
		{
			name: "limit GTC buy stops at the first ask above its limit",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-102", side: Sell, price: "102", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want:    []ruleFillSpec{{price: "99", size: "1", maker: "ask-99"}},
			restsAt: "1",
		},
		{
			name: "limit GTC sell stops at the first bid below its limit",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-98", side: Buy, price: "98", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Sell,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want:    []ruleFillSpec{{price: "101", size: "1", maker: "bid-101"}},
			restsAt: "1",
		},
		{
			name: "limit GTC buy exactly at its limit fills",
			rest: []ruleRestSpec{
				{id: "ask-100", side: Sell, price: "100", size: "2"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "100", size: "2", maker: "ask-100"}},
		},
		{
			name: "limit GTC sell exactly at its limit fills",
			rest: []ruleRestSpec{
				{id: "bid-100", side: Buy, price: "100", size: "2"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Sell,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "100", size: "2", maker: "bid-100"}},
		},
		{
			name: "IOC buy fills at the maker prices, not its limit",
			rest: ladderAsks,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: IOC, Side: Buy,
				Price: udecimal.MustParse("101"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
			},
		},
		{
			name: "IOC sell fills at the maker prices, not its limit",
			rest: ladderBids,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: IOC, Side: Sell,
				Price: udecimal.MustParse("99"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
			},
		},
		{
			name: "IOC buy stops at the first ask above its limit",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-102", side: Sell, price: "102", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: IOC, Side: Buy,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "99", size: "1", maker: "ask-99"}},
		},
		{
			name: "IOC sell stops at the first bid below its limit",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-98", side: Buy, price: "98", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: IOC, Side: Sell,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "101", size: "1", maker: "bid-101"}},
		},
		{
			name: "FOK buy sweeps several levels at their prices",
			rest: ladderAsks,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: FOK, Side: Buy,
				Price: udecimal.MustParse("101"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
				{price: "101", size: "1", maker: "ask-101"},
			},
		},
		{
			name: "FOK sell sweeps several levels at their prices",
			rest: ladderBids,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: FOK, Side: Sell,
				Price: udecimal.MustParse("99"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
				{price: "99", size: "1", maker: "bid-99"},
			},
		},
		{
			name: "a post-only buy maker fills at its own price",
			rest: []ruleRestSpec{
				{id: "post-bid", side: Buy, typ: PostOnly, price: "99", size: "2"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Sell,
				Price: udecimal.MustParse("95"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "99", size: "2", maker: "post-bid"}},
		},
		{
			name: "a post-only sell maker fills at its own price",
			rest: []ruleRestSpec{
				{id: "post-ask", side: Sell, typ: PostOnly, price: "101", size: "2"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("105"), Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{{price: "101", size: "2", maker: "post-ask"}},
		},
		{
			name: "an iceberg maker fills every reload at its own price",
			rest: []ruleRestSpec{
				{id: "ice-ask", side: Sell, price: "100", size: "4", visible: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("105"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "100", size: "1", maker: "ice-ask"},
				{price: "100", size: "1", maker: "ice-ask"},
				{price: "100", size: "1", maker: "ice-ask"},
			},
		},
		{
			name: "an iceberg taker fills at the maker prices and rests its remainder",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-100", side: Sell, price: "100", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: Buy,
				Price: udecimal.MustParse("105"), Size: udecimal.MustParse("3"), VisibleSize: udecimal.MustParse("1"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
			},
			restsAt: "1",
		},
		{
			name: "market buy by size stops at its protection price",
			rest: ladderAsks,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Market, Side: Buy,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
			},
		},
		{
			name: "market sell by size stops at its protection price",
			rest: ladderBids,
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Market, Side: Sell,
				Price: udecimal.MustParse("100"), Size: udecimal.MustParse("3"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
			},
		},
		{
			name: "market buy by quote stops at its protection price",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-100", side: Sell, price: "100", size: "1"},
				{id: "ask-101", side: Sell, price: "101", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode: protocol.STPModeNone,
				OrderID: "taker", OrderType: Market, Side: Buy,
				Price: udecimal.MustParse("100"), QuoteSize: udecimal.MustParse("1000"),
				StepSize: udecimal.MustParse("0.1"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
			},
		},
		{
			name: "market sell by quote stops at its protection price",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-100", side: Buy, price: "100", size: "1"},
				{id: "bid-99", side: Buy, price: "99", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode: protocol.STPModeNone,
				OrderID: "taker", OrderType: Market, Side: Sell,
				Price: udecimal.MustParse("100"), QuoteSize: udecimal.MustParse("1000"),
				StepSize: udecimal.MustParse("0.1"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
			},
		},
		{
			name: "market buy by quote fills part of a level at its price",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-100", side: Sell, price: "100", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode: protocol.STPModeNone,
				OrderID: "taker", OrderType: Market, Side: Buy,
				QuoteSize: udecimal.MustParse("150"), StepSize: udecimal.MustParse("0.1"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "0.5", maker: "ask-100"},
			},
		},
		{
			name: "market sell by quote fills part of a level at its price",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-100", side: Buy, price: "100", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode: protocol.STPModeNone,
				OrderID: "taker", OrderType: Market, Side: Sell,
				QuoteSize: udecimal.MustParse("150"), StepSize: udecimal.MustParse("0.1"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "0.4", maker: "bid-100"},
			},
		},
		{
			name: "market buy by size without a protection price takes every level",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-100", side: Sell, price: "100", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Market, Side: Buy, Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
			},
		},
		{
			name: "market sell by size without a protection price takes every level",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-100", side: Buy, price: "100", size: "1"},
			},
			taker: &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Market, Side: Sell, Size: udecimal.MustParse("2"),
			},
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			book := NewOrderBook("PRICE-RULE")
			for i, r := range tt.rest {
				placeRuleRest(t, book, int64(i+1), r)
			}

			batch := placeRuleTaker(t, book, tt.taker)
			matches := ruleMatches(batch)
			requireRuleFills(t, matches, tt.want)
			requireFillsFollowThePriceRule(t, tt.taker.Side, tt.taker.OrderType, tt.taker.Price, matches)

			if tt.restsAt != "" {
				rest, ok := book.Remaining(tt.taker.OrderID)
				require.True(t, ok, "the unfilled remainder rests on the book")
				assert.Equal(t, tt.restsAt, rest.String(), "the taker's rest is its unfilled size at its limit")
			}
		})
	}
}

// TestAnAmendedMakersNewPriceIsThePriceThatCounts: once an amend changes a
// resting order's price, that new price is the maker's price a later taker fills
// at; the old price is gone from the book.
func TestAnAmendedMakersNewPriceIsThePriceThatCounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		rest      ruleRestSpec
		newPrice  string
		takerSide Side
		takerPx   string
		want      string
	}{
		{
			name:      "amended bid",
			rest:      ruleRestSpec{id: "maker", side: Buy, price: "90", size: "1"},
			newPrice:  "99",
			takerSide: Sell,
			takerPx:   "95",
			want:      "99",
		},
		{
			name:      "amended ask",
			rest:      ruleRestSpec{id: "maker", side: Sell, price: "110", size: "1"},
			newPrice:  "101",
			takerSide: Buy,
			takerPx:   "105",
			want:      "101",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			book := NewOrderBook("PRICE-RULE")
			placeRuleRest(t, book, 1, tt.rest)

			amend, err := book.AmendOrder(&protocol.AmendOrderRequest{
				StepSize: testStepSize,
				BaseCommand: protocol.BaseCommand{
					CommandID: "amend", MarketID: book.MarketID(), UserID: 1, Timestamp: 2,
				},
				OrderID:  tt.rest.id,
				NewPrice: udecimal.MustParse(tt.newPrice),
				NewSize:  udecimal.MustParse("1"),
			})
			require.NoError(t, err)
			require.Len(t, amend.Logs, 2, "a price change is an amend log and an open at the new price")
			require.Equal(t, protocol.LogTypeAmend, amend.Logs[0].Type)
			require.Equal(t, protocol.LogTypeOpen, amend.Logs[1].Type)
			assert.Equal(t, tt.want, amend.Logs[0].Price.String(), "the amend log carries the new price")
			assert.Equal(t, tt.rest.price, amend.Logs[0].OldPrice.String(), "and keeps the old one")
			assert.Equal(t, tt.want, amend.Logs[1].Price.String(), "the order rests at the new price")
			assert.Equal(t, "1", amend.Logs[1].Remaining.String())

			batch := placeRuleTaker(t, book, &protocol.PlaceOrderRequest{
				STPMode:  protocol.STPModeNone,
				StepSize: testStepSize,
				OrderID:  "taker", OrderType: Limit, Side: tt.takerSide,
				Price: udecimal.MustParse(tt.takerPx), Size: udecimal.MustParse("1"),
			})
			matches := ruleMatches(batch)
			requireRuleFills(t, matches, []ruleFillSpec{{price: tt.want, size: "1", maker: tt.rest.id}})
			requireFillsFollowThePriceRule(t, tt.takerSide, Limit, udecimal.MustParse(tt.takerPx), matches)
		})
	}
}

// TestAnAmendedTakerFillsAtTheMakerPriceNotItsNewLimit: an amend that crosses
// the book is a taker walk. Its new price is its limit; the fills are at the
// makers' prices, exactly as a new order at that price would fill.
func TestAnAmendedTakerFillsAtTheMakerPriceNotItsNewLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		rest      []ruleRestSpec
		amend     *protocol.AmendOrderRequest
		want      []ruleFillSpec
		takerPx   string
		takerSide Side
	}{
		{
			name: "amended bid sweeps the asks",
			rest: []ruleRestSpec{
				{id: "ask-99", side: Sell, price: "99", size: "1"},
				{id: "ask-100", side: Sell, price: "100", size: "1"},
				{id: "ask-101", side: Sell, price: "101", size: "1"},
				{id: "maker", side: Buy, price: "90", size: "3"},
			},
			amend: &protocol.AmendOrderRequest{
				StepSize: testStepSize,
				OrderID:  "maker", NewPrice: udecimal.MustParse("102"), NewSize: udecimal.MustParse("3"),
			},
			takerPx:   "102",
			takerSide: Buy,
			want: []ruleFillSpec{
				{price: "99", size: "1", maker: "ask-99"},
				{price: "100", size: "1", maker: "ask-100"},
				{price: "101", size: "1", maker: "ask-101"},
			},
		},
		{
			name: "amended ask sweeps the bids",
			rest: []ruleRestSpec{
				{id: "bid-101", side: Buy, price: "101", size: "1"},
				{id: "bid-100", side: Buy, price: "100", size: "1"},
				{id: "bid-99", side: Buy, price: "99", size: "1"},
				{id: "maker", side: Sell, price: "110", size: "3"},
			},
			amend: &protocol.AmendOrderRequest{
				StepSize: testStepSize,
				OrderID:  "maker", NewPrice: udecimal.MustParse("98"), NewSize: udecimal.MustParse("3"),
			},
			takerPx:   "98",
			takerSide: Sell,
			want: []ruleFillSpec{
				{price: "101", size: "1", maker: "bid-101"},
				{price: "100", size: "1", maker: "bid-100"},
				{price: "99", size: "1", maker: "bid-99"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			book := NewOrderBook("PRICE-RULE")
			for i, r := range tt.rest {
				placeRuleRest(t, book, int64(i+1), r)
			}

			tt.amend.BaseCommand = protocol.BaseCommand{
				CommandID: "amend", MarketID: book.MarketID(), UserID: 1, Timestamp: 100,
			}
			batch, err := book.AmendOrder(tt.amend)
			require.NoError(t, err)
			require.NotNil(t, batch)
			require.Len(t, batch.Logs, 1+len(tt.want), "one amend log plus one match per maker")
			require.Equal(t, protocol.LogTypeAmend, batch.Logs[0].Type)

			matches := ruleMatches(batch)
			requireRuleFills(t, matches, tt.want)
			requireFillsFollowThePriceRule(t, tt.takerSide, Limit, udecimal.MustParse(tt.takerPx), matches)
			assert.Equal(t, tt.amend.OrderID, matches[0].OrderID, "the amended order is the taker")
		})
	}
}
