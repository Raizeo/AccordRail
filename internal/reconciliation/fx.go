package reconciliation

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// ErrInvalidFXRate is returned when an FX rate is missing, zero, negative,
// malformed, or has invalid currencies.
var ErrInvalidFXRate = errors.New("reconciliation: invalid FX rate")

// FXRate represents a strictly positive contractual exchange rate quoting
// units of Quote per 1 unit of Base as an exact rational Numerator/Denominator.
// Zero binary floating-point arithmetic is used.
type FXRate struct {
	Base        money.Currency `json:"base"`
	Quote       money.Currency `json:"quote"`
	Numerator   *big.Int       `json:"numerator"`
	Denominator *big.Int       `json:"denominator"`
	EffectiveAt time.Time      `json:"effective_at"`
	Source      string         `json:"source,omitempty"`
}

// FXConversion captures an exact cross-currency conversion, the immutable rate
// snapshot applied, and the exact rational rounding remainder discarded.
type FXConversion struct {
	Original          money.Money  `json:"original"`
	Converted         money.Money  `json:"converted"`
	RateSnapshot      FXRate       `json:"rate_snapshot"`
	RoundingMode      RoundingMode `json:"rounding_mode"`
	RoundingRemainder *big.Rat     `json:"rounding_remainder"`
}

// NewFXRate constructs a validated FXRate using defensive copies of numerator
// and denominator and normalizing EffectiveAt to UTC.
func NewFXRate(
	base, quote money.Currency,
	numerator, denominator *big.Int,
	effectiveAt time.Time,
	source string,
) (FXRate, error) {
	rate := FXRate{
		Base:        base,
		Quote:       quote,
		Numerator:   cloneBigInt(numerator),
		Denominator: cloneBigInt(denominator),
		EffectiveAt: normalizeUTC(effectiveAt),
		Source:      strings.TrimSpace(source),
	}
	if err := rate.validate(); err != nil {
		return FXRate{}, err
	}
	// Canonicalize to lowest terms for deterministic snapshots.
	reduced := new(big.Rat).SetFrac(rate.Numerator, rate.Denominator)
	rate.Numerator = cloneBigInt(reduced.Num())
	rate.Denominator = cloneBigInt(reduced.Denom())
	return rate, nil
}

// ParseFXRate parses a strict positive base-10 decimal FX rate (units of Quote
// per 1 unit of Base). It rejects whitespace, leading signs, scientific
// notation, empty integer/fractional parts, and zero rates.
func ParseFXRate(
	base, quote money.Currency,
	rawDecimal string,
	effectiveAt time.Time,
	source string,
) (FXRate, error) {
	if rawDecimal == "" {
		return FXRate{}, fmt.Errorf("%w: empty decimal rate", ErrInvalidFXRate)
	}
	whole, fraction, hasDot := strings.Cut(rawDecimal, ".")
	if whole == "" || !allDigitsASCII(whole) {
		return FXRate{}, fmt.Errorf("%w: malformed decimal rate %q", ErrInvalidFXRate, rawDecimal)
	}
	if hasDot && (fraction == "" || !allDigitsASCII(fraction)) {
		return FXRate{}, fmt.Errorf("%w: malformed decimal rate %q", ErrInvalidFXRate, rawDecimal)
	}

	digits := whole + fraction
	num, ok := new(big.Int).SetString(digits, 10)
	if !ok || num.Sign() <= 0 {
		return FXRate{}, fmt.Errorf("%w: rate must be strictly positive, got %q", ErrInvalidFXRate, rawDecimal)
	}
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fraction))), nil)
	return NewFXRate(base, quote, num, den, effectiveAt, source)
}

// Rat returns a fresh *big.Rat copy representing Numerator / Denominator.
func (r FXRate) Rat() (*big.Rat, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	return new(big.Rat).SetFrac(r.Numerator, r.Denominator), nil
}

// Snapshot returns a defensive copy of r with cloned big.Int values and a UTC
// EffectiveAt timestamp.
func (r FXRate) Snapshot() FXRate {
	return FXRate{
		Base:        r.Base,
		Quote:       r.Quote,
		Numerator:   cloneBigInt(r.Numerator),
		Denominator: cloneBigInt(r.Denominator),
		EffectiveAt: normalizeUTC(r.EffectiveAt),
		Source:      strings.TrimSpace(r.Source),
	}
}

func (r FXRate) validate() error {
	if !r.Base.IsValid() {
		return fmt.Errorf("%w: base currency", ErrInvalidCurrency)
	}
	if !r.Quote.IsValid() {
		return fmt.Errorf("%w: quote currency", ErrInvalidCurrency)
	}
	if r.Numerator == nil || r.Denominator == nil {
		return fmt.Errorf("%w: numerator and denominator are required", ErrInvalidFXRate)
	}
	if r.Numerator.Sign() <= 0 || r.Denominator.Sign() <= 0 {
		return fmt.Errorf("%w: rate must be strictly positive", ErrInvalidFXRate)
	}
	return nil
}

// ConvertWithRate converts amount from rate.Base to rate.Quote using exact
// math/big.Rat arithmetic, accounting for ISO 4217 minor-unit exponent
// differences and applying the requested RoundingMode.
//
// Formula (in minor units):
//
//	exactQuoteMinor = amount.Amount() * (rate.Numerator / rate.Denominator) * 10^(quoteExp - baseExp)
func ConvertWithRate(amount money.Money, rate FXRate, mode RoundingMode) (FXConversion, error) {
	if !amount.Currency().IsValid() {
		return FXConversion{}, fmt.Errorf("%w: amount currency", ErrInvalidCurrency)
	}
	if err := rate.validate(); err != nil {
		return FXConversion{}, err
	}
	if amount.Currency() != rate.Base {
		return FXConversion{}, fmt.Errorf(
			"%w: amount is %s but rate base is %s",
			ErrCurrencyMismatch,
			amount.Currency().Code(),
			rate.Base.Code(),
		)
	}
	if !validRoundingMode(mode) {
		return FXConversion{}, fmt.Errorf("%w: %q", ErrInvalidRoundingMode, mode)
	}

	baseExp, err := rate.Base.Exponent()
	if err != nil {
		return FXConversion{}, err
	}
	quoteExp, err := rate.Quote.Exponent()
	if err != nil {
		return FXConversion{}, err
	}

	exact := new(big.Rat).SetFrac(
		new(big.Int).Mul(big.NewInt(amount.Amount()), rate.Numerator),
		rate.Denominator,
	)
	expDiff := quoteExp - baseExp
	if expDiff > 0 {
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(expDiff)), nil)
		exact.Mul(exact, new(big.Rat).SetInt(scale))
	} else if expDiff < 0 {
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-expDiff)), nil)
		exact.Quo(exact, new(big.Rat).SetInt(scale))
	}

	convertedMinor, err := RoundRat(exact, mode)
	if err != nil {
		return FXConversion{}, err
	}
	converted, err := money.New(convertedMinor, rate.Quote)
	if err != nil {
		return FXConversion{}, err
	}
	remainder := new(big.Rat).Sub(exact, new(big.Rat).SetInt64(convertedMinor))

	return FXConversion{
		Original:          amount,
		Converted:         converted,
		RateSnapshot:      rate.Snapshot(),
		RoundingMode:      mode,
		RoundingRemainder: remainder,
	}, nil
}

func cloneBigInt(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

func normalizeUTC(ts time.Time) time.Time {
	if ts.IsZero() {
		return time.Time{}
	}
	return ts.UTC().Round(0)
}

func allDigitsASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
