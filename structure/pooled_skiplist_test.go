package structure

import (
	"math/rand"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPooledSkiplist_BasicOperations(t *testing.T) {
	sl := NewPooledSkiplist(100, 42)

	// Test empty
	_, ok := sl.Min()
	assert.False(t, ok)

	assert.Equal(t, int32(0), sl.Count())

	// Insert
	inserted, err := sl.Insert(udecimal.MustFromInt64(100, 0))
	require.NoError(t, err)
	assert.True(t, inserted)
	inserted, err = sl.Insert(udecimal.MustFromInt64(50, 0))
	require.NoError(t, err)
	assert.True(t, inserted)
	inserted, err = sl.Insert(udecimal.MustFromInt64(150, 0))
	require.NoError(t, err)
	assert.True(t, inserted)
	assert.Equal(t, int32(3), sl.Count())

	// Duplicate
	inserted, err = sl.Insert(udecimal.MustFromInt64(100, 0))
	require.NoError(t, err)
	assert.False(t, inserted)

	// Contains
	assert.True(t, sl.Contains(udecimal.MustFromInt64(100, 0)))
	assert.True(t, sl.Contains(udecimal.MustFromInt64(50, 0)))
	assert.False(t, sl.Contains(udecimal.MustFromInt64(999, 0)))

	// Min
	minVal, ok := sl.Min()
	assert.True(t, ok)
	assert.True(t, minVal.Equal(udecimal.MustFromInt64(50, 0)))
}

func TestPooledSkiplist_Delete(t *testing.T) {
	sl := NewPooledSkiplist(100, 42)

	values := []int64{50, 25, 75, 10, 30, 60, 80}
	for _, v := range values {
		sl.MustInsert(udecimal.MustFromInt64(v, 0))
	}

	// Delete
	assert.True(t, sl.Delete(udecimal.MustFromInt64(10, 0)))
	assert.Equal(t, int32(6), sl.Count())
	assert.False(t, sl.Contains(udecimal.MustFromInt64(10, 0)))

	// Delete non-existent
	assert.False(t, sl.Delete(udecimal.MustFromInt64(999, 0)))
}

func TestPooledSkiplist_DeleteMin(t *testing.T) {
	sl := NewPooledSkiplist(100, 42)

	values := []int64{50, 25, 75, 10, 30}
	for _, v := range values {
		sl.MustInsert(udecimal.MustFromInt64(v, 0))
	}

	expected := []int64{10, 25, 30, 50, 75}
	for _, exp := range expected {
		minVal, ok := sl.DeleteMin()
		assert.True(t, ok)
		assert.True(t, minVal.Equal(udecimal.MustFromInt64(exp, 0)))
	}

	assert.Equal(t, int32(0), sl.Count())
}

func TestPooledSkiplist_OracleTest(t *testing.T) {
	sl := NewPooledSkiplist(10000, 42)
	oracle := make(map[int64]bool)

	rng := rand.New(rand.NewSource(42)) //nolint:gosec // G404: test code

	for range 10000 {
		price := rng.Int63n(1000)

		if rng.Intn(2) == 0 {
			sl.MustInsert(udecimal.MustFromInt64(price, 0))
			oracle[price] = true
		} else {
			sl.Delete(udecimal.MustFromInt64(price, 0))
			delete(oracle, price)
		}

		assert.Equal(t, int32(len(oracle)), sl.Count()) //nolint:gosec // G115: test code
	}

	// Verify final state
	slSlice := sl.InOrderSlice()
	oracleSlice := make([]int64, 0, len(oracle))
	for k := range oracle {
		oracleSlice = append(oracleSlice, k)
	}
	slices.Sort(oracleSlice)

	assert.Len(t, slSlice, len(oracleSlice))
	for i := range oracleSlice {
		assert.True(t, slSlice[i].Equal(udecimal.MustFromInt64(oracleSlice[i], 0)))
	}
}

func TestPooledSkiplist_DynamicGrow(t *testing.T) {
	var growCount int32

	sl := NewPooledSkiplistWithOptions(10, 42, SkiplistOptions{
		OnGrow: func(oldCap, newCap int32) {
			atomic.AddInt32(&growCount, 1)
			t.Logf("Skiplist grew: %d -> %d", oldCap, newCap)
		},
	})

	// Insert more than initial capacity
	for i := range 100 {
		inserted, err := sl.Insert(udecimal.MustFromInt64(int64(i), 0))
		require.NoError(t, err)
		assert.True(t, inserted)
	}

	assert.Equal(t, int32(100), sl.Count())
	assert.Positive(t, atomic.LoadInt32(&growCount), "Should have grown at least once")
	t.Logf("Final capacity: %d, grow count: %d", sl.Capacity(), growCount)
}

func TestPooledSkiplist_MaxCapacity(t *testing.T) {
	sl := NewPooledSkiplistWithOptions(10, 42, SkiplistOptions{
		MaxCapacity: 20,
	})

	// Insert up to capacity
	for i := range 19 { // 19 because head takes 1 slot
		inserted, err := sl.Insert(udecimal.MustFromInt64(int64(i), 0))
		require.NoError(t, err)
		assert.True(t, inserted)
	}

	// Next insert should fail
	_, err := sl.Insert(udecimal.MustFromInt64(999, 0))
	assert.ErrorIs(t, err, ErrMaxCapacityReached)
}

func TestPooledSkiplist_Iterator(t *testing.T) {
	sl := NewPooledSkiplist(100, 42)

	// Insert in random order
	values := []int64{50, 25, 75, 10, 30, 60, 80, 5, 15}
	for _, v := range values {
		sl.MustInsert(udecimal.MustFromInt64(v, 0))
	}

	// Iterate and verify sorted order
	expected := []int64{5, 10, 15, 25, 30, 50, 60, 75, 80}
	i := 0
	iter := sl.Iterator()
	for iter.Valid() {
		assert.True(t, iter.Price().Equal(udecimal.MustFromInt64(expected[i], 0)),
			"Expected %d at position %d, got %s", expected[i], i, iter.Price().String())
		i++
		iter.Next()
	}
	assert.Equal(t, len(expected), i)

	// Empty skiplist iterator
	sl2 := NewPooledSkiplist(10, 42)
	iter2 := sl2.Iterator()
	assert.False(t, iter2.Valid())
}

func TestPooledSkiplist_Descending(t *testing.T) {
	// Create descending skiplist (highest first, like buy queue)
	sl := NewPooledSkiplistWithOptions(100, 42, SkiplistOptions{Descending: true})

	// Insert in random order
	values := []int64{50, 25, 75, 10, 30, 60, 80, 5, 15}
	for _, v := range values {
		sl.MustInsert(udecimal.MustFromInt64(v, 0))
	}

	// Verify descending order (highest first)
	expected := []int64{80, 75, 60, 50, 30, 25, 15, 10, 5}
	i := 0
	iter := sl.Iterator()
	for iter.Valid() {
		assert.True(t, iter.Price().Equal(udecimal.MustFromInt64(expected[i], 0)),
			"Expected %d at position %d, got %s", expected[i], i, iter.Price().String())
		i++
		iter.Next()
	}
	assert.Equal(t, len(expected), i)

	// Verify Min returns highest price in descending mode
	minVal, ok := sl.Min()
	assert.True(t, ok)
	assert.True(t, minVal.Equal(udecimal.MustFromInt64(80, 0)))

	// Verify Delete works correctly
	assert.True(t, sl.Delete(udecimal.MustFromInt64(80, 0)))
	minVal, _ = sl.Min()
	assert.True(t, minVal.Equal(udecimal.MustFromInt64(75, 0)))

	// Verify Contains works
	assert.True(t, sl.Contains(udecimal.MustFromInt64(50, 0)))
	assert.False(t, sl.Contains(udecimal.MustFromInt64(80, 0))) // deleted
}

// Benchmarks.
func BenchmarkPooledSkiplist_Insert(b *testing.B) {
	prices := make([]udecimal.Decimal, 1000)
	for i := range 1000 {
		prices[i] = udecimal.MustFromInt64(int64(i), 0)
	}

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		sl := NewPooledSkiplist(1100, int64(i))
		for _, p := range prices {
			sl.MustInsert(p)
		}
	}
}

func BenchmarkPooledSkiplist_Delete(b *testing.B) {
	prices := make([]udecimal.Decimal, 1000)
	for i := range 1000 {
		prices[i] = udecimal.MustFromInt64(int64(i), 0)
	}

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		sl := NewPooledSkiplist(1100, int64(i))
		for _, p := range prices {
			sl.MustInsert(p)
		}
		b.StartTimer()

		for j := range 500 {
			sl.Delete(prices[j])
		}
	}
}

func BenchmarkPooledSkiplist_DeleteMin(b *testing.B) {
	prices := make([]udecimal.Decimal, 1000)
	for i := range 1000 {
		prices[i] = udecimal.MustFromInt64(int64(i), 0)
	}

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		sl := NewPooledSkiplist(1100, int64(i))
		for _, p := range prices {
			sl.MustInsert(p)
		}
		b.StartTimer()

		for sl.Count() > 0 {
			sl.DeleteMin()
		}
	}
}

func BenchmarkPooledSkiplist_Search(b *testing.B) {
	sl := NewPooledSkiplist(1100, 42)
	for i := range 1000 {
		sl.MustInsert(udecimal.MustFromInt64(int64(i), 0))
	}

	target := udecimal.MustFromInt64(500, 0)

	b.ReportAllocs()

	for b.Loop() {
		sl.Contains(target)
	}
}

func BenchmarkPooledSkiplist_DynamicGrow(b *testing.B) {
	prices := make([]udecimal.Decimal, 1000)
	for i := range 1000 {
		prices[i] = udecimal.MustFromInt64(int64(i), 0)
	}

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		// Start with small capacity to force growth
		sl := NewPooledSkiplist(100, int64(i))
		for _, p := range prices {
			sl.MustInsert(p)
		}
	}
}

// FuzzPooledSkiplist verifies skiplist invariants under random operations.
func FuzzPooledSkiplist(f *testing.F) {
	// Seed corpus
	f.Add([]byte{0, 1, 2, 3, 4, 5})
	f.Add([]byte{5, 4, 3, 2, 1, 0})
	f.Add([]byte{1, 1, 1, 1, 1})
	f.Add([]byte{0, 0, 0, 1, 1, 1})

	f.Fuzz(func(t *testing.T, data []byte) {
		sl := NewPooledSkiplist(1000, 42)
		oracle := make(map[int64]bool)

		for _, b := range data {
			price := int64(b % 100) // Limit range to increase collisions

			if b%2 == 0 {
				// Insert
				sl.MustInsert(udecimal.MustFromInt64(price, 0))
				oracle[price] = true
			} else {
				// Delete
				sl.Delete(udecimal.MustFromInt64(price, 0))
				delete(oracle, price)
			}
		}

		// Verify count
		if int32(len(oracle)) != sl.Count() { //nolint:gosec // G115: test code
			t.Errorf("Count mismatch: oracle=%d, skiplist=%d", len(oracle), sl.Count())
		}

		// Verify in-order traversal is sorted
		slice := sl.InOrderSlice()
		for i := 1; i < len(slice); i++ {
			if !slice[i-1].LessThan(slice[i]) {
				t.Errorf(
					"Not sorted at index %d: %s >= %s",
					i,
					slice[i-1].String(),
					slice[i].String(),
				)
			}
		}

		// Verify all oracle elements exist in skiplist
		for price := range oracle {
			if !sl.Contains(udecimal.MustFromInt64(price, 0)) {
				t.Errorf("Missing price %d in skiplist", price)
			}
		}

		// Verify Min is correct
		if len(oracle) > 0 {
			minOracle := int64(1<<63 - 1)
			for k := range oracle {
				if k < minOracle {
					minOracle = k
				}
			}
			minVal, ok := sl.Min()
			if !ok {
				t.Errorf("Min() returned false but oracle has %d elements", len(oracle))
			}
			if !minVal.Equal(udecimal.MustFromInt64(minOracle, 0)) {
				t.Errorf("Min mismatch: skiplist=%s, oracle=%d", minVal.String(), minOracle)
			}
		}
	})
}

// TestPooledSkiplist_ValuesFollowTheirPrice: a level's value is stored with its
// price, so the first level and an iterator hand back the value without a second
// lookup. A deleted node forgets its value, and a price inserted again carries
// only the new one.
func TestPooledSkiplist_ValuesFollowTheirPrice(t *testing.T) {
	t.Parallel()

	sl := NewPooledSkiplist(4, 7)
	a, b := new(int), new(int)
	require.True(t, sl.MustInsertValue(udecimal.MustParse("101"), b))
	require.True(t, sl.MustInsertValue(udecimal.MustParse("100"), a))

	price, v, ok := sl.MinValue()
	require.True(t, ok)
	assert.True(t, price.Equal(udecimal.MustParse("100")))
	assert.Same(t, a, v)

	it := sl.Iterator()
	require.True(t, it.Valid())
	assert.Same(t, a, it.Value())
	it.Next()
	require.True(t, it.Valid())
	assert.Same(t, b, it.Value())

	require.True(t, sl.Delete(udecimal.MustParse("100")))
	c := new(int)
	require.True(t, sl.MustInsertValue(udecimal.MustParse("99"), c))
	_, v, ok = sl.MinValue()
	require.True(t, ok)
	assert.Same(t, c, v, "the reused node holds the new level's value, not the deleted one's")

	require.True(t, sl.Delete(udecimal.MustParse("99")))
	require.True(t, sl.Delete(udecimal.MustParse("101")))
	_, v, ok = sl.MinValue()
	assert.False(t, ok)
	assert.Nil(t, v)
	for i := range sl.nodes {
		assert.Nil(t, sl.nodes[i].Value, "a freed node keeps no value alive")
	}
}
