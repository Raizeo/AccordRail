package reconciliation

import (
	"errors"
	"math"
	"testing"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func TestWithinAmountToleranceZeroPolicyIsExactOnly(t *testing.T) {
	expected := mustMoney(10000, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(10000, "USD"), TolerancePolicy{})
	if err != nil || !within {
		t.Fatalf("exact amount: within=%v err=%v, want true, nil", within, err)
	}

	within, err = WithinAmountTolerance(expected, mustMoney(10001, "USD"), TolerancePolicy{})
	if err != nil || within {
		t.Fatalf("off by one: within=%v err=%v, want false, nil", within, err)
	}
}

func TestWithinAmountToleranceMinorCapBoundaries(t *testing.T) {
	policy := TolerancePolicy{MaxAmountMinor: 2}
	expected := mustMoney(10000, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(10002, "USD"), policy)
	if err != nil || !within {
		t.Fatalf("diff == cap: within=%v err=%v, want true, nil", within, err)
	}

	within, err = WithinAmountTolerance(expected, mustMoney(10003, "USD"), policy)
	if err != nil || within {
		t.Fatalf("diff == cap+1: within=%v err=%v, want false, nil", within, err)
	}
}

func TestWithinAmountToleranceBPSAllowance(t *testing.T) {
	// 5 bps of 10000 minor units is exactly 5 minor units.
	policy := TolerancePolicy{MaxAmountBPS: 5}
	expected := mustMoney(10000, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(10005, "USD"), policy)
	if err != nil || !within {
		t.Fatalf("diff == bps allowance: within=%v err=%v, want true, nil", within, err)
	}

	within, err = WithinAmountTolerance(expected, mustMoney(10006, "USD"), policy)
	if err != nil || within {
		t.Fatalf("diff == bps allowance+1: within=%v err=%v, want false, nil", within, err)
	}
}

func TestWithinAmountToleranceBPSFloors(t *testing.T) {
	// floor(999 * 5 / 10000) == 0, so even a 1-unit drift is blocking.
	policy := TolerancePolicy{MaxAmountBPS: 5}
	expected := mustMoney(999, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(1000, "USD"), policy)
	if err != nil || within {
		t.Fatalf("floored bps allowance 0, diff 1: within=%v err=%v, want false, nil", within, err)
	}
}

func TestWithinAmountToleranceUsesMoreGenerousOfMinorAndBPS(t *testing.T) {
	// Minor cap 2, bps allowance 5: the documented semantics allow 5.
	policy := TolerancePolicy{MaxAmountMinor: 2, MaxAmountBPS: 5}
	expected := mustMoney(10000, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(10005, "USD"), policy)
	if err != nil || !within {
		t.Fatalf("diff within bps allowance: within=%v err=%v, want true, nil", within, err)
	}

	within, err = WithinAmountTolerance(expected, mustMoney(10006, "USD"), policy)
	if err != nil || within {
		t.Fatalf("diff beyond both allowances: within=%v err=%v, want false, nil", within, err)
	}
}

func TestWithinAmountToleranceNegativeAmountsUseExpectedMagnitude(t *testing.T) {
	policy := TolerancePolicy{MaxAmountBPS: 5}
	expected := mustMoney(-10000, "USD")

	within, err := WithinAmountTolerance(expected, mustMoney(-10005, "USD"), policy)
	if err != nil || !within {
		t.Fatalf("negative amount at allowance: within=%v err=%v, want true, nil", within, err)
	}
}

func TestWithinAmountToleranceCurrencyMismatch(t *testing.T) {
	_, err := WithinAmountTolerance(
		mustMoney(100, "USD"),
		mustMoney(100, "EUR"),
		TolerancePolicy{MaxAmountMinor: 5},
	)
	if !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("currency mismatch error = %v, want money.ErrCurrencyMismatch", err)
	}
}

func TestWithinAmountToleranceExtremesDoNotOverflow(t *testing.T) {
	policy := TolerancePolicy{MaxAmountMinor: math.MaxInt64}

	within, err := WithinAmountTolerance(
		mustMoney(math.MaxInt64, "USD"),
		mustMoney(math.MinInt64, "USD"),
		policy,
	)
	if err != nil {
		t.Fatalf("extremes error = %v, want nil", err)
	}
	if within {
		t.Fatal("MaxInt64 vs MinInt64 diff exceeds any int64 cap, want false")
	}

	within, err = WithinAmountTolerance(
		mustMoney(math.MinInt64, "USD"),
		mustMoney(math.MinInt64, "USD"),
		TolerancePolicy{},
	)
	if err != nil || !within {
		t.Fatalf("identical MinInt64: within=%v err=%v, want true, nil", within, err)
	}
}

func TestTolerancePolicyValidation(t *testing.T) {
	usd := mustMoney(100, "USD")
	invalid := []TolerancePolicy{
		{MaxAmountMinor: -1},
		{MaxAmountBPS: -1},
		{MaxAmountBPS: 10001},
		{MaxQuantity: -1},
	}

	for _, policy := range invalid {
		if _, err := WithinAmountTolerance(usd, usd, policy); !errors.Is(err, ErrInvalidTolerancePolicy) {
			t.Errorf("WithinAmountTolerance policy %+v error = %v, want ErrInvalidTolerancePolicy", policy, err)
		}
		if _, err := WithinQuantityTolerance(1, 1, policy); !errors.Is(err, ErrInvalidTolerancePolicy) {
			t.Errorf("WithinQuantityTolerance policy %+v error = %v, want ErrInvalidTolerancePolicy", policy, err)
		}
	}
}

func TestWithinQuantityTolerance(t *testing.T) {
	tests := []struct {
		name     string
		expected int64
		actual   int64
		policy   TolerancePolicy
		want     bool
	}{
		{name: "zero policy exact", expected: 5, actual: 5, policy: TolerancePolicy{}, want: true},
		{name: "zero policy off by one", expected: 5, actual: 6, policy: TolerancePolicy{}, want: false},
		{name: "diff at cap", expected: 100, actual: 102, policy: TolerancePolicy{MaxQuantity: 2}, want: true},
		{name: "diff above cap", expected: 100, actual: 103, policy: TolerancePolicy{MaxQuantity: 2}, want: false},
		{name: "negative direction at cap", expected: 100, actual: 98, policy: TolerancePolicy{MaxQuantity: 2}, want: true},
		{
			name:     "MinInt64 to -1 diff equals MaxInt64 cap",
			expected: math.MinInt64,
			actual:   -1,
			policy:   TolerancePolicy{MaxQuantity: math.MaxInt64},
			want:     true,
		},
		{
			name:     "full int64 range exceeds any int64 cap",
			expected: math.MaxInt64,
			actual:   math.MinInt64,
			policy:   TolerancePolicy{MaxQuantity: math.MaxInt64},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			within, err := WithinQuantityTolerance(tc.expected, tc.actual, tc.policy)
			if err != nil {
				t.Fatalf("WithinQuantityTolerance error = %v", err)
			}
			if within != tc.want {
				t.Errorf("WithinQuantityTolerance(%d, %d) = %v, want %v", tc.expected, tc.actual, within, tc.want)
			}
		})
	}
}
