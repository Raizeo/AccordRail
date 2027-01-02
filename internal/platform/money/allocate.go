package money

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
)

var (
	// ErrInvalidAllocationCount is returned when an equal allocation is
	// requested into fewer than one part.
	ErrInvalidAllocationCount = errors.New("allocation count must be at least 1")
	// ErrInvalidWeights is returned when allocation weights are empty,
	// negative, or all zero.
	ErrInvalidWeights = errors.New("invalid allocation weights")
)

// AllocateEqual splits m into n parts whose amounts sum exactly to m.
// The remainder (fewer than n minor units) is distributed one unit at a
// time to the earliest parts, preserving the sign of m for negative
// amounts: USD -100 split 3 ways yields [-34 -33 -33].
func (m Money) AllocateEqual(n int) ([]Money, error) {
	if !m.currency.IsValid() {
		return nil, ErrInvalidCurrency
	}
	if n <= 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidAllocationCount, n)
	}

	magnitude := uint64(m.amount)
	if m.amount < 0 {
		// |math.MinInt64| does not fit in an int64; compute it in uint64.
		magnitude = uint64(-(m.amount + 1)) + 1
	}

	count := uint64(n)
	base := magnitude / count
	remainder := magnitude % count

	parts := make([]Money, n)
	for i := 0; i < n; i++ {
		part := base
		if uint64(i) < remainder {
			part++
		}
		parts[i] = moneyFromMagnitude(part, m.amount < 0, m.currency)
	}
	return parts, nil
}

// AllocateRatios splits m across weights using exact rational arithmetic
// (math/big only, never floats). Shares are floored and the leftover minor
// units go to the largest remainders, ties broken by lowest index, so the
// parts always sum exactly to m. Negative amounts allocate by magnitude
// and keep their sign. Weights must be non-empty, non-negative, and not
// all zero.
func (m Money) AllocateRatios(weights []int64) ([]Money, error) {
	if !m.currency.IsValid() {
		return nil, ErrInvalidCurrency
	}
	if len(weights) == 0 {
		return nil, fmt.Errorf("%w: weights must not be empty", ErrInvalidWeights)
	}

	total := new(big.Int)
	for _, weight := range weights {
		if weight < 0 {
			return nil, fmt.Errorf("%w: weight %d is negative", ErrInvalidWeights, weight)
		}
		total.Add(total, big.NewInt(weight))
	}
	if total.Sign() == 0 {
		return nil, fmt.Errorf("%w: weights must not all be zero", ErrInvalidWeights)
	}

	// Allocate the magnitude so MinInt64 and negative amounts behave
	// symmetrically, then reapply the sign to every part.
	magnitude := new(big.Int).Abs(big.NewInt(m.amount))
	negative := m.amount < 0

	shares := make([]*big.Int, len(weights))
	remainders := make([]*big.Int, len(weights))
	allocated := new(big.Int)
	for i, weight := range weights {
		numerator := new(big.Int).Mul(magnitude, big.NewInt(weight))
		share, remainder := new(big.Int).QuoRem(numerator, total, new(big.Int))
		shares[i] = share
		remainders[i] = remainder
		allocated.Add(allocated, share)
	}

	// leftover is smaller than the number of parts: every remainder is
	// < total, and the remainders sum to leftover*total.
	leftover := new(big.Int).Sub(magnitude, allocated).Int64()
	order := make([]int, len(weights))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		if cmp := remainders[order[a]].Cmp(remainders[order[b]]); cmp != 0 {
			return cmp > 0
		}
		return order[a] < order[b]
	})
	one := big.NewInt(1)
	for k := int64(0); k < leftover; k++ {
		shares[order[k]].Add(shares[order[k]], one)
	}

	parts := make([]Money, len(weights))
	for i, share := range shares {
		signed := new(big.Int).Set(share)
		if negative {
			signed.Neg(signed)
		}
		if !signed.IsInt64() {
			return nil, ErrOverflow
		}
		parts[i] = Money{amount: signed.Int64(), currency: m.currency}
	}
	return parts, nil
}

// moneyFromMagnitude builds a Money of the given magnitude and sign.
// Callers guarantee the signed result fits in an int64: magnitudes come
// from splitting an existing Money amount.
func moneyFromMagnitude(magnitude uint64, negative bool, currency Currency) Money {
	if !negative {
		return Money{amount: int64(magnitude), currency: currency}
	}
	if magnitude == uint64(math.MaxInt64)+1 {
		return Money{amount: math.MinInt64, currency: currency}
	}
	return Money{amount: -int64(magnitude), currency: currency}
}
