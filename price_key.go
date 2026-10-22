package match

import (
	"math/bits"

	"github.com/quagmt/udecimal"
)

// priceKey is the map key of a price level. Two prices that are equal in value have
// equal keys whatever their written form: 100, 100.0 and 100.000 share one key,
// because trailing zeros are removed from the coefficient before the key is formed.
// The key is exact, not rounded, and needs no market precision.
//
// Prices stored on orders and logs keep the caller's written form; only the key is
// canonical. Ordering in the skiplists and the treemaps already compares by value,
// so the key is needed only where a map is keyed by price.
//
// The key holds only the trimmed 128-bit coefficient, its scale and its sign. A
// price whose coefficient udecimal keeps in a big.Int has no such key, so entry
// refuses it rather than carrying a string here.
type priceKey struct {
	hi   uint64
	lo   uint64
	prec uint8
	neg  bool
}

// priceKeyOf returns the canonical key of p. The second result is false when the
// coefficient needs more than 128 bits; the book refuses such a price at entry.
func priceKeyOf(p udecimal.Decimal) (priceKey, bool) {
	neg, hi, lo, prec, ok := p.ToHiLo()
	if !ok {
		return priceKey{}, false
	}
	return trimmedKey(neg, hi, lo, prec), true
}

// decimalBase is the radix of the coefficient's trailing zeros.
const decimalBase = 10

// trimmedKey removes trailing zeros from the 128-bit coefficient hi:lo, scaled by
// 10^-prec, one digit at a time while the scale is positive.
func trimmedKey(neg bool, hi, lo uint64, prec uint8) priceKey {
	for prec > 0 {
		qHi, r := bits.Div64(0, hi, decimalBase)
		qLo, rem := bits.Div64(r, lo, decimalBase)
		if rem != 0 {
			break
		}
		hi, lo = qHi, qLo
		prec--
	}
	return priceKey{hi: hi, lo: lo, prec: prec, neg: neg}
}
