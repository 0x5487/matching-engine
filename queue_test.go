package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queueTestOrder builds an order the way entry does: with its canonical price key.
func queueTestOrder(t *testing.T, id string, price, size int64) *Order {
	t.Helper()
	order := &Order{
		ID:    id,
		Price: udecimal.MustFromInt64(price, 0),
		Size:  udecimal.MustFromInt64(size, 0),
	}
	key, ok := priceKeyOf(order.Price)
	require.True(t, ok)
	order.key, order.keySet = key, true
	return order
}

func TestBuyerQueue(t *testing.T) {
	q := newBuyerQueue()

	q.insertOrder(queueTestOrder(t, "101", 10, 10))

	q.insertOrder(queueTestOrder(t, "201", 20, 10))

	q.insertOrder(queueTestOrder(t, "301", 30, 10))

	q.insertOrder(queueTestOrder(t, "202", 20, 100))

	assert.Equal(t, int64(4), q.orderCount())

	depths := q.depth(25)
	assert.Len(t, depths, 3)
	assert.Equal(t, "30", depths[0].Price) // depth 1
	assert.Equal(t, "110", depths[1].Size) // depth 2

	ord := q.popHeadOrder()
	assert.Equal(t, "301", ord.ID)
	assert.Equal(t, "30", ord.Price.String())
	assert.Equal(t, "10", ord.Size.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "201", ord.ID)
	assert.Equal(t, "20", ord.Price.String())
	assert.Equal(t, "10", ord.Size.String())
	ord.Size = udecimal.MustFromInt64(2, 0)
	q.pushFront(ord)

	ord = q.popHeadOrder()
	assert.Equal(t, "201", ord.ID)
	assert.Equal(t, "20", ord.Price.String())
	assert.Equal(t, "2", ord.Size.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "202", ord.ID)
	assert.Equal(t, "20", ord.Price.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "101", ord.ID)
	assert.Equal(t, "10", ord.Price.String())

	assert.Equal(t, int64(0), q.orderCount())
}

func TestSellerQueue(t *testing.T) {
	q := newSellerQueue()

	q.insertOrder(queueTestOrder(t, "101", 10, 10))

	q.insertOrder(queueTestOrder(t, "201", 20, 10))

	q.insertOrder(queueTestOrder(t, "301", 30, 10))

	q.insertOrder(queueTestOrder(t, "202", 20, 100))

	assert.Equal(t, int64(4), q.orderCount())
	depths := q.depth(25)
	assert.Len(t, depths, 3)
	assert.Equal(t, "10", depths[0].Price) // depth 1
	assert.Equal(t, "110", depths[1].Size) // depth 2

	ord := q.popHeadOrder()
	assert.Equal(t, "101", ord.ID)
	assert.Equal(t, "10", ord.Price.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "201", ord.ID)
	assert.Equal(t, "20", ord.Price.String())
	assert.Equal(t, "10", ord.Size.String())
	ord.Size = udecimal.MustFromInt64(2, 0)
	q.pushFront(ord)

	ord = q.popHeadOrder()
	assert.Equal(t, "201", ord.ID)
	assert.Equal(t, "20", ord.Price.String())
	assert.Equal(t, "2", ord.Size.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "202", ord.ID)
	assert.Equal(t, "20", ord.Price.String())

	ord = q.popHeadOrder()
	assert.Equal(t, "301", ord.ID)
	assert.Equal(t, "30", ord.Price.String())

	assert.Equal(t, int64(0), q.orderCount())
}
