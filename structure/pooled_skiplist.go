package structure

import (
	"errors"
	"math/rand"

	"github.com/quagmt/udecimal"
)

// PooledSkiplist implements a fixed-level skiplist with arena-based memory management.
// This provides O(log N) operations with zero allocations on the hot path.
//
// Design:
// - All nodes have fixed MaxLevel pointers (wastes some memory but enables pooling)
// - Node arena is pre-allocated with automatic expansion when exhausted
// - Uses random level generation for probabilistic balancing

const (
	// SkiplistMaxLevel is the maximum height of the skiplist.
	SkiplistMaxLevel = 16 // Maximum level height
	// SkiplistP is the 1/P probability of level increase.
	SkiplistP = 4 // 1/P probability of level increase
	// DefaultGrowthFactor is the default expansion factor for the arena.
	DefaultGrowthFactor = 2 // Default expansion factor
)

// ErrMaxCapacityReached is returned when the skiplist arena is full and cannot grow.
var ErrMaxCapacityReached = errors.New("skiplist: max capacity reached")

// SkiplistNode represents a node in the pooled skiplist.
type SkiplistNode struct {
	Forward [SkiplistMaxLevel]int32 // Forward pointers (fixed size for pooling)
	Price   udecimal.Decimal        // Key
	Level   int32                   // Actual level of this node (1 to MaxLevel)
	// Value is what the caller keeps with this price (InsertValue), handed back by
	// MinValue and SkiplistIterator.Value so a caller needs no second lookup by
	// price. Nil for a price inserted with Insert, and cleared when the node is
	// freed so the arena keeps nothing alive.
	Value any
}

// SkiplistOptions configures the pooled skiplist behavior.
type SkiplistOptions struct {
	// MaxCapacity sets the maximum number of nodes allowed.
	// If 0 (default), there is no limit and the skiplist will grow indefinitely.
	MaxCapacity int32

	// OnGrow is called when the skiplist expands.
	// Can be used for logging or metrics.
	OnGrow func(oldCap, newCap int32)

	// Descending sets the sort order to descending (highest first).
	// Default is ascending (lowest first).
	Descending bool
}

// PooledSkiplist is an arena-backed skiplist for price levels.
type PooledSkiplist struct {
	nodes       []SkiplistNode     // Pre-allocated node arena
	head        int32              // Head sentinel node index
	freeHead    int32              // Head of free list
	count       int32              // Number of nodes in list
	level       int32              // Current max level in use
	rng         *rand.Rand         // Random number generator
	maxCapacity int32              // Max capacity (0 = unlimited)
	onGrow      func(int32, int32) // Callback on grow
	descending  bool               // Sort order: true = descending
}

// NewPooledSkiplist creates a new pooled skiplist with pre-allocated capacity.
// Default sort order is ascending (lowest first).
func NewPooledSkiplist(capacity int32, seed int64) *PooledSkiplist {
	return NewPooledSkiplistWithOptions(capacity, seed, SkiplistOptions{})
}

// NewPooledSkiplistWithOptions creates a new pooled skiplist with custom options.
func NewPooledSkiplistWithOptions(
	capacity int32,
	seed int64,
	opts SkiplistOptions,
) *PooledSkiplist {
	// +1 for head sentinel
	totalCap := capacity + 1
	sl := &PooledSkiplist{
		nodes:    make([]SkiplistNode, totalCap),
		freeHead: 1, // 0 is reserved for head
		count:    0,
		level:    1,
		rng: rand.New( //nolint:gosec // G404: math/rand is acceptable for skiplist level generation
			rand.NewSource(seed),
		),
		maxCapacity: opts.MaxCapacity,
		onGrow:      opts.OnGrow,
		descending:  opts.Descending,
	}

	// Initialize head sentinel at index 0
	sl.head = 0
	sl.nodes[0].Level = SkiplistMaxLevel
	for i := range SkiplistMaxLevel {
		sl.nodes[0].Forward[i] = NullIndex
	}

	// Initialize free list (starting from index 1)
	for i := int32(1); i < totalCap-1; i++ {
		sl.nodes[i].Forward[0] = i + 1
	}
	sl.nodes[totalCap-1].Forward[0] = NullIndex

	return sl
}

// Insert inserts a price into the skiplist.
// Returns true if inserted, false if already exists.
// Returns error if max capacity is reached.
func (sl *PooledSkiplist) Insert(price udecimal.Decimal) (bool, error) {
	return sl.InsertValue(price, nil)
}

// InsertValue inserts a price with the value kept for it. It returns false, and
// leaves the stored value as it was, when the price already exists. It returns an
// error if max capacity is reached.
func (sl *PooledSkiplist) InsertValue(price udecimal.Decimal, value any) (bool, error) {
	var update [SkiplistMaxLevel]int32
	x := sl.head

	// Find position and track update path.
	// currentLevel is clamped to SkiplistMaxLevel so that i is always a valid
	// index into update [SkiplistMaxLevel]int32. gosec cannot track this
	// invariant across functions, so accesses inside the loop are safe.
	currentLevel := min(sl.level, int32(SkiplistMaxLevel))
	for i := currentLevel - 1; i >= 0; i-- {
		for sl.nodes[x].Forward[i] != NullIndex &&
			sl.less(sl.nodes[sl.nodes[x].Forward[i]].Price, price) {
			x = sl.nodes[x].Forward[i]
		}
		update[i] = x
	}

	x = sl.nodes[x].Forward[0]

	// Check if already exists
	if x != NullIndex && sl.nodes[x].Price.Equal(price) {
		return false, nil
	}

	// Generate random level.
	// randomLevel() guarantees newLevel <= SkiplistMaxLevel == len(update),
	// so all index accesses below are in-bounds. gosec cannot verify this
	// cross-function invariant, hence the suppression annotations.
	newLevel := sl.randomLevel() // <= SkiplistMaxLevel by construction
	if newLevel > sl.level {
		for i := sl.level; i < newLevel; i++ {
			update[i] = sl.head
		}
		sl.level = newLevel
	}

	// Allocate new node (may trigger grow)
	newNode, err := sl.alloc()
	if err != nil {
		return false, err
	}
	sl.nodes[newNode].Price = price
	sl.nodes[newNode].Level = newLevel
	sl.nodes[newNode].Value = value

	for i := range newLevel {
		sl.nodes[newNode].Forward[i] = sl.nodes[update[i]].Forward[i]
		sl.nodes[update[i]].Forward[i] = newNode
	}

	sl.count++
	return true, nil
}

// MustInsert is like Insert but panics on error.
// Use only when you're certain capacity won't be exceeded.
func (sl *PooledSkiplist) MustInsert(price udecimal.Decimal) bool {
	inserted, err := sl.Insert(price)
	if err != nil {
		panic(err)
	}
	return inserted
}

// MustInsertValue is like InsertValue but panics on error.
// Use only when you're certain capacity won't be exceeded.
func (sl *PooledSkiplist) MustInsertValue(price udecimal.Decimal, value any) bool {
	inserted, err := sl.InsertValue(price, value)
	if err != nil {
		panic(err)
	}
	return inserted
}

// Contains checks if a price exists in the skiplist.
func (sl *PooledSkiplist) Contains(price udecimal.Decimal) bool {
	x := sl.head

	for i := sl.level - 1; i >= 0; i-- {
		for sl.nodes[x].Forward[i] != NullIndex &&
			sl.less(sl.nodes[sl.nodes[x].Forward[i]].Price, price) {
			x = sl.nodes[x].Forward[i]
		}
	}

	x = sl.nodes[x].Forward[0]
	return x != NullIndex && sl.nodes[x].Price.Equal(price)
}

// Delete removes a price from the skiplist.
// Returns true if deleted, false if not found.
func (sl *PooledSkiplist) Delete(price udecimal.Decimal) bool {
	var update [SkiplistMaxLevel]int32
	x := sl.head

	// Find position and track update path.
	// currentLevel is clamped to SkiplistMaxLevel so that i is always a valid
	// index into update [SkiplistMaxLevel]int32.
	currentLevel := min(sl.level, int32(SkiplistMaxLevel))
	for i := currentLevel - 1; i >= 0; i-- {
		for sl.nodes[x].Forward[i] != NullIndex &&
			sl.less(sl.nodes[sl.nodes[x].Forward[i]].Price, price) {
			x = sl.nodes[x].Forward[i]
		}
		update[i] = x
	}

	x = sl.nodes[x].Forward[0]

	// Check if found
	if x == NullIndex || !sl.nodes[x].Price.Equal(price) {
		return false
	}

	// Update forward pointers.
	// sl.level is always <= SkiplistMaxLevel == len(update) by invariant;
	// gosec cannot verify this cross-function, so accesses are annotated.
	delLevel := min(sl.level, int32(SkiplistMaxLevel))
	for i := range delLevel {
		if sl.nodes[update[i]].Forward[i] != x {
			break
		}
		sl.nodes[update[i]].Forward[i] = sl.nodes[x].Forward[i]
	}

	// Free the node
	sl.free(x)

	// Update list level
	for sl.level > 1 && sl.nodes[sl.head].Forward[sl.level-1] == NullIndex {
		sl.level--
	}

	sl.count--
	return true
}

// Min returns the minimum price in the skiplist.
func (sl *PooledSkiplist) Min() (udecimal.Decimal, bool) {
	x := sl.nodes[sl.head].Forward[0]
	if x == NullIndex {
		return udecimal.Zero, false
	}
	return sl.nodes[x].Price, true
}

// MinValue returns the minimum price and the value kept for it.
func (sl *PooledSkiplist) MinValue() (udecimal.Decimal, any, bool) {
	x := sl.nodes[sl.head].Forward[0]
	if x == NullIndex {
		return udecimal.Zero, nil, false
	}
	return sl.nodes[x].Price, sl.nodes[x].Value, true
}

// DeleteMin removes and returns the minimum price.
func (sl *PooledSkiplist) DeleteMin() (udecimal.Decimal, bool) {
	x := sl.nodes[sl.head].Forward[0]
	if x == NullIndex {
		return udecimal.Zero, false
	}

	price := sl.nodes[x].Price

	// Update forward pointers from head
	for i := range sl.level {
		if sl.nodes[sl.head].Forward[i] != x {
			break
		}
		sl.nodes[sl.head].Forward[i] = sl.nodes[x].Forward[i]
	}

	// Free the node
	sl.free(x)

	// Update list level
	for sl.level > 1 && sl.nodes[sl.head].Forward[sl.level-1] == NullIndex {
		sl.level--
	}

	sl.count--
	return price, true
}

// Count returns the number of nodes.
func (sl *PooledSkiplist) Count() int32 {
	return sl.count
}

// Capacity returns the current capacity of the arena.
func (sl *PooledSkiplist) Capacity() int32 {
	return int32(len(sl.nodes)) - 1 //nolint:gosec // G115: safe conversion, capacity is bounded
}

// InOrderSlice returns all prices in sorted order.
func (sl *PooledSkiplist) InOrderSlice() []udecimal.Decimal {
	result := make([]udecimal.Decimal, 0, sl.count)
	x := sl.nodes[sl.head].Forward[0]
	for x != NullIndex {
		result = append(result, sl.nodes[x].Price)
		x = sl.nodes[x].Forward[0]
	}
	return result
}

// SkiplistIterator provides ordered traversal over the skiplist.
// Usage:
//
//	iter := sl.Iterator()
//	for iter.Valid() {
//	    price := iter.Price()
//	    // ...
//	    iter.Next()
//	}
type SkiplistIterator struct {
	sl      *PooledSkiplist
	current int32
}

// Iterator returns an iterator positioned at the first (minimum) element.
func (sl *PooledSkiplist) Iterator() *SkiplistIterator {
	return &SkiplistIterator{
		sl:      sl,
		current: sl.nodes[sl.head].Forward[0],
	}
}

// less returns true if a should come before b in the skiplist.
// For ascending order: a < b means a comes first
// For descending order: a > b means a comes first.
func (sl *PooledSkiplist) less(a, b udecimal.Decimal) bool {
	if sl.descending {
		return a.GreaterThan(b)
	}
	return a.LessThan(b)
}

// grow expands the arena capacity.
// Returns error if max capacity would be exceeded.
func (sl *PooledSkiplist) grow() error {
	oldCap := int32(len(sl.nodes)) //nolint:gosec // G115: safe conversion, capacity is bounded
	newCap := oldCap * DefaultGrowthFactor

	// Check max capacity limit
	if sl.maxCapacity > 0 && newCap > sl.maxCapacity {
		// Try to grow up to max capacity
		if oldCap >= sl.maxCapacity {
			return ErrMaxCapacityReached
		}
		newCap = sl.maxCapacity
	}

	// Notify callback
	if sl.onGrow != nil {
		sl.onGrow(oldCap, newCap)
	}

	// Create new slice and copy old data
	newNodes := make([]SkiplistNode, newCap)
	copy(newNodes, sl.nodes)

	// Initialize new nodes as free list
	for i := oldCap; i < newCap-1; i++ {
		newNodes[i].Forward[0] = i + 1
	}
	// Connect end of new free list to existing free list (if any)
	newNodes[newCap-1].Forward[0] = sl.freeHead
	sl.freeHead = oldCap // New free list head is first new node

	sl.nodes = newNodes
	return nil
}

// alloc allocates a node from the free list, growing if necessary.
func (sl *PooledSkiplist) alloc() (int32, error) {
	if sl.freeHead == NullIndex {
		if err := sl.grow(); err != nil {
			return NullIndex, err
		}
	}
	idx := sl.freeHead
	sl.freeHead = sl.nodes[idx].Forward[0]

	// Reset forward pointers
	for i := range SkiplistMaxLevel {
		sl.nodes[idx].Forward[i] = NullIndex
	}
	return idx, nil
}

// free returns a node to the free list.
func (sl *PooledSkiplist) free(idx int32) {
	sl.nodes[idx].Value = nil
	sl.nodes[idx].Forward[0] = sl.freeHead
	sl.freeHead = idx
}

// randomLevel generates a random level for a new node.
func (sl *PooledSkiplist) randomLevel() int32 {
	level := int32(1)
	for level < SkiplistMaxLevel && sl.rng.Intn(SkiplistP) == 0 {
		level++
	}
	return level
}

// Valid returns true if the iterator points to a valid element.
func (it *SkiplistIterator) Valid() bool {
	return it.current != NullIndex
}

// Next advances the iterator to the next element.
func (it *SkiplistIterator) Next() {
	if it.current != NullIndex {
		it.current = it.sl.nodes[it.current].Forward[0]
	}
}

// Price returns the price at the current iterator position.
// Only valid when Valid() returns true.
func (it *SkiplistIterator) Price() udecimal.Decimal {
	return it.sl.nodes[it.current].Price
}

// Value returns the value kept for the price at the current iterator position.
// Only valid when Valid() returns true.
func (it *SkiplistIterator) Value() any {
	return it.sl.nodes[it.current].Value
}
