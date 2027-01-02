package reconciliation

import (
	"errors"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func allocationMoney(t *testing.T, amount int64, code string) money.Money {
	t.Helper()
	currency, err := money.ParseCurrency(code)
	if err != nil {
		t.Fatal(err)
	}
	value, err := money.New(amount, currency)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func allocationLines(t *testing.T, amounts, quantities []int64) []LineAllocationInput {
	t.Helper()
	lines := make([]LineAllocationInput, len(amounts))
	for i := range amounts {
		lines[i] = LineAllocationInput{
			LineID: string(rune('A' + i)), Amount: allocationMoney(t, amounts[i], "USD"), Quantity: quantities[i],
		}
	}
	return lines
}

func allocationValues(t *testing.T, lines []LineAllocationInput, amount int64, policy AllocationPolicy) []int64 {
	t.Helper()
	result, err := AllocateHeaderAdjustment(lines, allocationMoney(t, amount, "USD"), policy)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]int64, len(result.Allocations))
	for i, allocation := range result.Allocations {
		if allocation.LineID != string(rune('A'+i)) || allocation.Amount.Currency().Code() != "USD" {
			t.Fatalf("unexpected allocation: %+v", allocation)
		}
		values[i] = allocation.Amount.Amount()
	}
	return values
}

func TestHeaderAllocationStrategies(t *testing.T) {
	lines := allocationLines(t, []int64{10, 20, 30}, []int64{3, 2, 1})
	for _, tc := range []struct {
		strategy AllocationStrategy
		want     []int64
	}{
		{AllocateByAmount, []int64{2, 4, 6}},
		{AllocateByQuantity, []int64{6, 4, 2}},
		{AllocateEqually, []int64{4, 4, 4}},
	} {
		t.Run(string(tc.strategy), func(t *testing.T) {
			got := allocationValues(t, lines, 12, AllocationPolicy{Strategy: tc.strategy})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHeaderAllocationRemaindersAndPermutation(t *testing.T) {
	lines := allocationLines(t, []int64{1, 1, 1}, []int64{1, 1, 1})
	for _, strategy := range []AllocationStrategy{AllocateByAmount, AllocateByQuantity, AllocateEqually} {
		policy := AllocationPolicy{Strategy: strategy}
		want := []int64{2, 2, 1}
		for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
			permuted := []LineAllocationInput{lines[order[0]], lines[order[1]], lines[order[2]]}
			if got := allocationValues(t, permuted, 5, policy); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s order %v: got %v, want %v", strategy, order, got, want)
			}
			if !reflect.DeepEqual(permuted, []LineAllocationInput{lines[order[0]], lines[order[1]], lines[order[2]]}) {
				t.Fatal("input mutated")
			}
		}
	}
}

func TestHeaderAllocationCapped(t *testing.T) {
	lines := allocationLines(t, []int64{1, 100, 100}, []int64{10, 1, 1})
	policy := AllocationPolicy{Strategy: AllocateByQuantity, CapAtLineAmount: true}
	if got := allocationValues(t, lines, 50, policy); !reflect.DeepEqual(got, []int64{1, 25, 24}) {
		t.Fatalf("redistribution: %v", got)
	}
	if got := allocationValues(t, lines, 201, policy); !reflect.DeepEqual(got, []int64{1, 100, 100}) {
		t.Fatalf("full capacity: %v", got)
	}
	_, err := AllocateHeaderAdjustment(lines, allocationMoney(t, 202, "USD"), policy)
	if !errors.Is(err, ErrAdjustmentExceedsEligibleTotal) {
		t.Fatalf("expected capacity error, got %v", err)
	}
	// A zero-weight line is ineligible even if it has a positive amount.
	lines[2].Quantity = 0
	_, err = AllocateHeaderAdjustment(lines, allocationMoney(t, 102, "USD"), policy)
	if !errors.Is(err, ErrAdjustmentExceedsEligibleTotal) {
		t.Fatalf("expected eligible capacity error, got %v", err)
	}
}

func TestHeaderAllocationValidation(t *testing.T) {
	usd := allocationMoney(t, 1, "USD")
	eur := allocationMoney(t, 1, "EUR")
	neg := allocationMoney(t, -1, "USD")
	valid := LineAllocationInput{LineID: "A", Amount: usd, Quantity: 1}
	policy := AllocationPolicy{Strategy: AllocateByAmount}
	for _, tc := range []struct {
		name       string
		lines      []LineAllocationInput
		adjustment money.Money
		policy     AllocationPolicy
		want       error
	}{
		{"empty", nil, usd, policy, ErrInvalidInput},
		{"duplicate", []LineAllocationInput{valid, valid}, usd, policy, ErrDuplicateLine},
		{"blank ID", []LineAllocationInput{{LineID: " ", Amount: usd}}, usd, policy, ErrInvalidInput},
		{"currency mismatch", []LineAllocationInput{{LineID: "A", Amount: eur}}, usd, policy, ErrCurrencyMismatch},
		{"invalid currency", []LineAllocationInput{{LineID: "A"}}, usd, policy, ErrInvalidCurrency},
		{"invalid adjustment currency", []LineAllocationInput{valid}, money.Money{}, policy, ErrInvalidCurrency},
		{"negative line", []LineAllocationInput{{LineID: "A", Amount: neg}}, usd, policy, ErrNegativeValue},
		{"negative quantity", []LineAllocationInput{{LineID: "A", Amount: usd, Quantity: -1}}, usd, policy, ErrNegativeValue},
		{"negative adjustment", []LineAllocationInput{valid}, neg, policy, ErrNegativeValue},
		{"unknown strategy", []LineAllocationInput{valid}, usd, AllocationPolicy{}, ErrInvalidInput},
		{"no weight", allocationLines(t, []int64{0, 0}, []int64{1, 1}), usd, policy, ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AllocateHeaderAdjustment(tc.lines, tc.adjustment, tc.policy)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestHeaderAllocationZeroAndLargeValues(t *testing.T) {
	zeros := allocationLines(t, []int64{0, 0, 5}, []int64{0, 1, 2})
	if got := allocationValues(t, zeros, 0, AllocationPolicy{Strategy: AllocateByAmount}); !reflect.DeepEqual(got, []int64{0, 0, 0}) {
		t.Fatal(got)
	}
	if got := allocationValues(t, zeros, 5, AllocationPolicy{Strategy: AllocateByAmount, CapAtLineAmount: true}); !reflect.DeepEqual(got, []int64{0, 0, 5}) {
		t.Fatal(got)
	}
	large := allocationLines(t, []int64{math.MaxInt64, math.MaxInt64}, []int64{math.MaxInt64, math.MaxInt64})
	for _, strategy := range []AllocationStrategy{AllocateByAmount, AllocateByQuantity, AllocateEqually} {
		for _, cap := range []bool{false, true} {
			got := allocationValues(t, large, math.MaxInt64, AllocationPolicy{Strategy: strategy, CapAtLineAmount: cap})
			if !reflect.DeepEqual(got, []int64{math.MaxInt64/2 + 1, math.MaxInt64 / 2}) {
				t.Fatalf("%s cap %v: %v", strategy, cap, got)
			}
		}
	}
}

func TestHeaderAllocationInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(207))
	for range 250 {
		amounts, quantities := make([]int64, 5), make([]int64, 5)
		var total int64
		for i := range amounts {
			amounts[i], quantities[i] = rng.Int63n(100), rng.Int63n(10)
			total += amounts[i]
		}
		lines := allocationLines(t, amounts, quantities)
		for _, strategy := range []AllocationStrategy{AllocateByAmount, AllocateByQuantity, AllocateEqually} {
			for _, cap := range []bool{false, true} {
				var eligible int64
				for i := range amounts {
					if strategy != AllocateByQuantity || quantities[i] > 0 {
						eligible += amounts[i]
					}
				}
				limit := total
				if cap {
					limit = eligible
				}
				if strategy == AllocateByQuantity && slices.Equal(quantities, make([]int64, len(quantities))) {
					continue
				}
				amount := rng.Int63n(limit + 1)
				policy := AllocationPolicy{Strategy: strategy, CapAtLineAmount: cap}
				got := allocationValues(t, lines, amount, policy)
				var sum int64
				for i, value := range got {
					sum += value
					if value < 0 || (cap && value > amounts[i]) || (strategy == AllocateByQuantity && quantities[i] == 0 && value != 0) {
						t.Fatalf("invalid allocation %v for %v", got, lines)
					}
				}
				if sum != amount {
					t.Fatalf("sum %d != %d", sum, amount)
				}
				shuffled := slices.Clone(lines)
				rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
				if other := allocationValues(t, shuffled, amount, policy); !reflect.DeepEqual(got, other) {
					t.Fatalf("permutation changed allocation: %v vs %v", got, other)
				}
			}
		}
	}
}
