package reconciliation

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// ErrInvalidTolerancePolicy is returned when a TolerancePolicy carries a
// negative bound or a basis-point bound above 10000 (100%).
var ErrInvalidTolerancePolicy = errors.New("invalid tolerance policy")

// TolerancePolicy is an explicit, fail-closed allowance for how far an
// actual value may drift from the expected value before the difference is
// blocking. The zero policy allows no drift at all: only exact equality is
// within tolerance. A bound of zero for an individual field means that
// dimension grants no allowance.
//
// Tolerance only classifies a difference as within-band or blocking; it
// never erases the original discrepancy from the recorded findings.
type TolerancePolicy struct {
	// MaxAmountMinor is the largest allowed absolute difference in minor
	// units (for example cents).
	MaxAmountMinor int64
	// MaxAmountBPS is the largest allowed amount difference in basis
	// points of the expected amount's magnitude (0..10000, where 10000
	// means 100%). The allowance is floor(|expected| * MaxAmountBPS /
	// 10000) minor units, computed with exact integer arithmetic.
	MaxAmountBPS int64
	// MaxQuantity is the largest allowed absolute quantity difference.
	MaxQuantity int64
}

// validate reports whether every bound is in range.
func (p TolerancePolicy) validate() error {
	switch {
	case p.MaxAmountMinor < 0:
		return fmt.Errorf("%w: MaxAmountMinor %d is negative", ErrInvalidTolerancePolicy, p.MaxAmountMinor)
	case p.MaxAmountBPS < 0:
		return fmt.Errorf("%w: MaxAmountBPS %d is negative", ErrInvalidTolerancePolicy, p.MaxAmountBPS)
	case p.MaxAmountBPS > 10000:
		return fmt.Errorf("%w: MaxAmountBPS %d exceeds 10000", ErrInvalidTolerancePolicy, p.MaxAmountBPS)
	case p.MaxQuantity < 0:
		return fmt.Errorf("%w: MaxQuantity %d is negative", ErrInvalidTolerancePolicy, p.MaxQuantity)
	}
	return nil
}

// WithinAmountTolerance reports whether |actual-expected| is within the
// policy's amount allowance. The allowance is the more generous of the
// minor-unit cap and the basis-point allowance (strictest-wins is not
// used: a buyer who approved either bound approved that bound) —
// allowed = max(MaxAmountMinor, floor(|expected| * MaxAmountBPS / 10000)).
// The zero policy therefore allows exact equality only.
//
// Mismatched currencies return ErrCurrencyMismatch; an invalid currency
// on either side returns money.ErrInvalidCurrency.
func WithinAmountTolerance(expected, actual money.Money, p TolerancePolicy) (bool, error) {
	if err := p.validate(); err != nil {
		return false, err
	}
	if expected.Currency() != actual.Currency() {
		return false, fmt.Errorf("%w: %s and %s", ErrCurrencyMismatch, expected.Currency().Code(), actual.Currency().Code())
	}
	if !expected.Currency().IsValid() {
		return false, money.ErrInvalidCurrency
	}

	diff := new(big.Int).Sub(big.NewInt(expected.Amount()), big.NewInt(actual.Amount()))
	diff.Abs(diff)

	allowed := big.NewInt(p.MaxAmountMinor)
	if p.MaxAmountBPS > 0 {
		bpsAllowance := new(big.Int).Mul(
			new(big.Int).Abs(big.NewInt(expected.Amount())),
			big.NewInt(p.MaxAmountBPS),
		)
		bpsAllowance.Quo(bpsAllowance, big.NewInt(10000))
		if bpsAllowance.Cmp(allowed) > 0 {
			allowed = bpsAllowance
		}
	}

	return diff.Cmp(allowed) <= 0, nil
}

// WithinQuantityTolerance reports whether |actual-expected| is at most
// MaxQuantity. The difference is computed in uint64 so int64 extremes
// (math.MinInt64 against math.MaxInt64) cannot overflow. The zero policy
// allows exact equality only.
func WithinQuantityTolerance(expected, actual int64, p TolerancePolicy) (bool, error) {
	if err := p.validate(); err != nil {
		return false, err
	}
	return absDiffUint64(expected, actual) <= uint64(p.MaxQuantity), nil
}

// absDiffUint64 returns |a-b| computed in uint64 arithmetic, which is
// exact for every int64 pair (the largest possible difference,
// MaxInt64-MinInt64 = 2^64-1, fits in a uint64).
func absDiffUint64(a, b int64) uint64 {
	if a >= b {
		return uint64(a) - uint64(b)
	}
	return uint64(b) - uint64(a)
}
