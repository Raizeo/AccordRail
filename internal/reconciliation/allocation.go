package reconciliation

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// AllocationStrategy determines the weight of each line.
type AllocationStrategy string

const (
	AllocateByAmount   AllocationStrategy = "proportional_by_amount"
	AllocateByQuantity AllocationStrategy = "proportional_by_quantity"
	AllocateEqually    AllocationStrategy = "equal"
)

// LineAllocationInput describes a line before applying a header adjustment.
// Amount is also the maximum credit when CapAtLineAmount is enabled.
type LineAllocationInput struct {
	LineID   string
	Amount   money.Money
	Quantity int64
}

// AllocationPolicy selects the weighting and optional credit floor.
type AllocationPolicy struct {
	Strategy        AllocationStrategy
	CapAtLineAmount bool
}

// LineAllocation is the non-negative adjustment magnitude for one line.
type LineAllocation struct {
	LineID string
	Amount money.Money
}

// AllocationResult lists allocations in ascending LineID order.
type AllocationResult struct {
	Allocations []LineAllocation
}

// ErrAdjustmentExceedsEligibleTotal indicates that a capped adjustment cannot
// be distributed without exceeding the amounts of eligible lines.
var ErrAdjustmentExceedsEligibleTotal = errors.New("adjustment exceeds eligible line total")

// AllocateHeaderAdjustment distributes a non-negative adjustment magnitude in
// minor units. It uses largest remainders, breaking ties by ascending LineID.
// Zero-weight lines receive nothing. With the cap enabled, only positive-weight
// lines are eligible and no allocation exceeds its line amount. A positive
// uncapped adjustment requires at least one positive weight.
func AllocateHeaderAdjustment(lines []LineAllocationInput, adjustment money.Money, policy AllocationPolicy) (AllocationResult, error) {
	if len(lines) == 0 {
		return AllocationResult{}, fmt.Errorf("%w: at least one line is required", ErrInvalidInput)
	}
	currency := adjustment.Currency()
	if !currency.IsValid() {
		return AllocationResult{}, ErrInvalidCurrency
	}
	if adjustment.Amount() < 0 {
		return AllocationResult{}, fmt.Errorf("%w: adjustment", ErrNegativeValue)
	}
	switch policy.Strategy {
	case AllocateByAmount, AllocateByQuantity, AllocateEqually:
	default:
		return AllocationResult{}, fmt.Errorf("%w: unknown allocation strategy %q", ErrInvalidInput, policy.Strategy)
	}

	type entry struct {
		id        string
		weight    int64
		capacity  int64
		allocated int64
		remainder *big.Int
	}
	entries := make([]entry, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line.LineID) == "" {
			return AllocationResult{}, fmt.Errorf("%w: line ID is required", ErrInvalidInput)
		}
		if _, ok := seen[line.LineID]; ok {
			return AllocationResult{}, fmt.Errorf("%w: %q", ErrDuplicateLine, line.LineID)
		}
		seen[line.LineID] = struct{}{}
		if !line.Amount.Currency().IsValid() {
			return AllocationResult{}, fmt.Errorf("%w: line %q", ErrInvalidCurrency, line.LineID)
		}
		if line.Amount.Currency() != currency {
			return AllocationResult{}, fmt.Errorf("%w: line %q", ErrCurrencyMismatch, line.LineID)
		}
		if line.Amount.Amount() < 0 || line.Quantity < 0 {
			return AllocationResult{}, fmt.Errorf("%w: line %q", ErrNegativeValue, line.LineID)
		}
		weight := int64(1)
		switch policy.Strategy {
		case AllocateByAmount:
			weight = line.Amount.Amount()
		case AllocateByQuantity:
			weight = line.Quantity
		}
		entries = append(entries, entry{id: line.LineID, weight: weight, capacity: line.Amount.Amount()})
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.id, b.id) })

	remaining := adjustment.Amount()
	for remaining > 0 {
		totalWeight := new(big.Int)
		totalCapacity := new(big.Int)
		active := make([]int, 0, len(entries))
		for i := range entries {
			e := &entries[i]
			if e.weight == 0 || (policy.CapAtLineAmount && e.allocated == e.capacity) {
				continue
			}
			active = append(active, i)
			totalWeight.Add(totalWeight, big.NewInt(e.weight))
			totalCapacity.Add(totalCapacity, big.NewInt(e.capacity-e.allocated))
		}
		if policy.CapAtLineAmount && totalCapacity.Cmp(big.NewInt(remaining)) < 0 {
			return AllocationResult{}, ErrAdjustmentExceedsEligibleTotal
		}
		if len(active) == 0 {
			return AllocationResult{}, fmt.Errorf("%w: no positive allocation weights", ErrInvalidInput)
		}

		// Saturate every line whose exact proportional share reaches its cap.
		// Recompute weights after removing those lines before rounding.
		if policy.CapAtLineAmount {
			var saturated []int
			for _, i := range active {
				e := &entries[i]
				share := new(big.Int).Mul(big.NewInt(remaining), big.NewInt(e.weight))
				limit := new(big.Int).Mul(big.NewInt(e.capacity-e.allocated), totalWeight)
				if share.Cmp(limit) >= 0 {
					saturated = append(saturated, i)
				}
			}
			if len(saturated) > 0 {
				for _, i := range saturated {
					e := &entries[i]
					remaining -= e.capacity - e.allocated
					e.allocated = e.capacity
				}
				continue
			}
		}

		// Each quotient fits int64 because it is at most remaining.
		left := remaining
		for _, i := range active {
			e := &entries[i]
			numerator := new(big.Int).Mul(big.NewInt(remaining), big.NewInt(e.weight))
			quotient, remainder := new(big.Int), new(big.Int)
			quotient.QuoRem(numerator, totalWeight, remainder)
			e.allocated += quotient.Int64()
			e.remainder = remainder
			left -= quotient.Int64()
		}
		slices.SortFunc(active, func(i, j int) int {
			if cmp := entries[j].remainder.Cmp(entries[i].remainder); cmp != 0 {
				return cmp
			}
			return strings.Compare(entries[i].id, entries[j].id)
		})
		for _, i := range active {
			if left == 0 {
				break
			}
			entries[i].allocated++
			left--
		}
		remaining = 0
	}

	result := AllocationResult{Allocations: make([]LineAllocation, 0, len(entries))}
	for _, e := range entries {
		amount, err := money.New(e.allocated, currency)
		if err != nil {
			return AllocationResult{}, fmt.Errorf("create allocation: %w", err)
		}
		result.Allocations = append(result.Allocations, LineAllocation{LineID: e.id, Amount: amount})
	}
	return result, nil
}
