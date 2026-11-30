package match

import (
	"testing"

	"github.com/quagmt/udecimal"
	"github.com/stretchr/testify/require"
)

// TestPriceKeyIsTheSameForEqualValues: the map key of a price depends only on its
// value. Trailing zeros do not change it.
func TestPriceKeyIsTheSameForEqualValues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a, b string
		same bool
	}{
		{"trailing zeros after a point", "100", "100.00", true},
		{"more trailing zeros", "0.5", "0.500000", true},
		{"one digit apart", "100", "100.1", false},
		{"same digits, different scale", "0.1", "0.01", false},
		{"zero written two ways", "0", "0.00", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, ok := priceKeyOf(udecimal.MustParse(tc.a))
			require.True(t, ok)
			b, ok := priceKeyOf(udecimal.MustParse(tc.b))
			require.True(t, ok)
			if tc.same {
				require.Equal(t, a, b, "%s and %s are one price", tc.a, tc.b)
			} else {
				require.NotEqual(t, a, b, "%s and %s are different prices", tc.a, tc.b)
			}
		})
	}
}

// TestPriceKeyRefusesBeyond128Bits: a coefficient udecimal keeps in a big.Int has
// no exact key in the priceKey struct, so it is refused rather than keyed by text.
func TestPriceKeyRefusesBeyond128Bits(t *testing.T) {
	t.Parallel()

	for _, price := range []string{
		"1000000000000000000000000000000000000000000001", // 46 digits
		"1000000000000000000000000000000000000000000001.000000",
		"1000000000000000000000000000000.0000000000000000000", // wide, canonical value fits, written form does not
	} {
		t.Run(price, func(t *testing.T) {
			t.Parallel()
			_, ok := priceKeyOf(udecimal.MustParse(price))
			require.False(t, ok, "%s has no 128-bit key", price)
		})
	}
}

// TestPriceKeyAllocatesNothingWithinRange: a price the book holds in 128 bits gets
// its key without allocating, since every order and every log goes through it.
func TestPriceKeyAllocatesNothingWithinRange(t *testing.T) {
	price := udecimal.MustParse("100.2500")
	var sink priceKey
	allocs := testing.AllocsPerRun(1000, func() {
		sink, _ = priceKeyOf(price)
	})
	require.Zero(t, allocs)
	want, ok := priceKeyOf(udecimal.MustParse("100.25"))
	require.True(t, ok)
	require.Equal(t, want, sink)
}
