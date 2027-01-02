package money

import (
	"errors"
	"math"
	"math/big"
	"testing"
)

func mustMoney(t *testing.T, amount int64, currency Currency) Money {
	t.Helper()
	m, err := New(amount, currency)
	if err != nil {
		t.Fatalf("New(%d, %v) error = %v", amount, currency, err)
	}
	return m
}

func amountsOf(parts []Money) []int64 {
	amounts := make([]int64, len(parts))
	for i, part := range parts {
		amounts[i] = part.Amount()
	}
	return amounts
}

func sumAmounts(parts []Money) *big.Int {
	sum := new(big.Int)
	for _, part := range parts {
		sum.Add(sum, big.NewInt(part.Amount()))
	}
	return sum
}

func TestAllocateEqual(t *testing.T) {
	usd := mustCurrency(t, "USD")
	tests := []struct {
		name   string
		amount int64
		n      int
		want   []int64
	}{
		{name: "100 split 3 ways", amount: 100, n: 3, want: []int64{34, 33, 33}},
		{name: "negative 100 split 3 ways keeps sign", amount: -100, n: 3, want: []int64{-34, -33, -33}},
		{name: "zero split", amount: 0, n: 3, want: []int64{0, 0, 0}},
		{name: "single part", amount: 5, n: 1, want: []int64{5}},
		{name: "remainder to earliest indices", amount: 101, n: 2, want: []int64{51, 50}},
		{name: "negative remainder to earliest indices", amount: -101, n: 2, want: []int64{-51, -50}},
		{name: "max int64 single part", amount: math.MaxInt64, n: 1, want: []int64{math.MaxInt64}},
		{name: "min int64 single part", amount: math.MinInt64, n: 1, want: []int64{math.MinInt64}},
		{
			name:   "min int64 split 2 ways",
			amount: math.MinInt64,
			n:      2,
			want:   []int64{-4611686018427387904, -4611686018427387904},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := mustMoney(t, tc.amount, usd).AllocateEqual(tc.n)
			if err != nil {
				t.Fatalf("AllocateEqual(%d) error = %v", tc.n, err)
			}
			got := amountsOf(parts)
			if len(got) != len(tc.want) {
				t.Fatalf("AllocateEqual(%d) = %v, want %v", tc.n, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("part %d = %d, want %d (all: %v)", i, got[i], tc.want[i], got)
				}
				if parts[i].Currency() != usd {
					t.Errorf("part %d currency = %v, want %v", i, parts[i].Currency(), usd)
				}
			}
			if sumAmounts(parts).Cmp(big.NewInt(tc.amount)) != 0 {
				t.Errorf("parts %v do not sum to %d", got, tc.amount)
			}
		})
	}
}

func TestAllocateEqualErrors(t *testing.T) {
	usd := mustCurrency(t, "USD")
	m := mustMoney(t, 100, usd)

	for _, n := range []int{0, -1, -100} {
		if _, err := m.AllocateEqual(n); !errors.Is(err, ErrInvalidAllocationCount) {
			t.Errorf("AllocateEqual(%d) error = %v, want ErrInvalidAllocationCount", n, err)
		}
	}

	if _, err := (Money{}).AllocateEqual(3); !errors.Is(err, ErrInvalidCurrency) {
		t.Errorf("zero Money AllocateEqual error = %v, want ErrInvalidCurrency", err)
	}
}

func TestAllocateRatios(t *testing.T) {
	usd := mustCurrency(t, "USD")
	tests := []struct {
		name    string
		amount  int64
		weights []int64
		want    []int64
	}{
		{name: "equal weights tie goes to lowest index", amount: 100, weights: []int64{1, 1, 1}, want: []int64{34, 33, 33}},
		{name: "exact shares", amount: 100, weights: []int64{2, 1, 1}, want: []int64{50, 25, 25}},
		{name: "101 split evenly", amount: 101, weights: []int64{1, 1}, want: []int64{51, 50}},
		{name: "negative amount keeps sign", amount: -100, weights: []int64{1, 1, 1}, want: []int64{-34, -33, -33}},
		{name: "zero amount", amount: 0, weights: []int64{3, 1}, want: []int64{0, 0}},
		{name: "zero weight gets nothing", amount: 100, weights: []int64{1, 0, 1}, want: []int64{50, 0, 50}},
		{name: "largest remainder wins the leftover unit", amount: 100, weights: []int64{1, 2, 3}, want: []int64{17, 33, 50}},
		{name: "five across three equal weights", amount: 5, weights: []int64{1, 1, 1}, want: []int64{2, 2, 1}},
		{
			name:    "max int64 without intermediate overflow",
			amount:  math.MaxInt64,
			weights: []int64{math.MaxInt64, math.MaxInt64},
			want:    []int64{4611686018427387904, 4611686018427387903},
		},
		{
			name:    "min int64 split evenly",
			amount:  math.MinInt64,
			weights: []int64{1, 1},
			want:    []int64{-4611686018427387904, -4611686018427387904},
		},
		{name: "min int64 single part", amount: math.MinInt64, weights: []int64{7}, want: []int64{math.MinInt64}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := mustMoney(t, tc.amount, usd).AllocateRatios(tc.weights)
			if err != nil {
				t.Fatalf("AllocateRatios(%v) error = %v", tc.weights, err)
			}
			got := amountsOf(parts)
			if len(got) != len(tc.want) {
				t.Fatalf("AllocateRatios(%v) = %v, want %v", tc.weights, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("part %d = %d, want %d (all: %v)", i, got[i], tc.want[i], got)
				}
			}
			if sumAmounts(parts).Cmp(big.NewInt(tc.amount)) != 0 {
				t.Errorf("parts %v do not sum to %d", got, tc.amount)
			}
		})
	}
}

func TestAllocateRatiosErrors(t *testing.T) {
	usd := mustCurrency(t, "USD")
	m := mustMoney(t, 100, usd)

	cases := []struct {
		name    string
		weights []int64
	}{
		{name: "empty", weights: nil},
		{name: "empty slice", weights: []int64{}},
		{name: "negative weight", weights: []int64{1, -1}},
		{name: "all zero", weights: []int64{0, 0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.AllocateRatios(tc.weights); !errors.Is(err, ErrInvalidWeights) {
				t.Errorf("AllocateRatios(%v) error = %v, want ErrInvalidWeights", tc.weights, err)
			}
		})
	}

	if _, err := (Money{}).AllocateRatios([]int64{1, 1}); !errors.Is(err, ErrInvalidCurrency) {
		t.Errorf("zero Money AllocateRatios error = %v, want ErrInvalidCurrency", err)
	}
}

func TestAllocateRatiosSumConservation(t *testing.T) {
	usd := mustCurrency(t, "USD")
	amounts := []int64{0, 1, -1, 99, -99, 123456789, -123456789, math.MaxInt64, math.MinInt64}
	weightSets := [][]int64{{1, 2, 3}, {7, 7, 7, 7}, {0, 5, 0, 5}, {1}, {13, 0, 29, 1, 1}}

	for _, amount := range amounts {
		for _, weights := range weightSets {
			parts, err := mustMoney(t, amount, usd).AllocateRatios(weights)
			if err != nil {
				t.Fatalf("AllocateRatios(amount=%d, weights=%v) error = %v", amount, weights, err)
			}
			if sumAmounts(parts).Cmp(big.NewInt(amount)) != 0 {
				t.Errorf("amount %d weights %v: parts %v do not sum to amount", amount, weights, amountsOf(parts))
			}
		}
	}
}
