package reconciliation_test

import (
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
	"github.com/Raizeo/AccordRail/internal/reconciliation"
)

func fxMoney(t *testing.T, amount int64, code string) money.Money {
	t.Helper()
	cur, err := money.ParseCurrency(code)
	if err != nil {
		t.Fatalf("ParseCurrency(%q): %v", code, err)
	}
	m, err := money.New(amount, cur)
	if err != nil {
		t.Fatalf("money.New(%d, %q): %v", amount, code, err)
	}
	return m
}

func fxCurrency(t *testing.T, code string) money.Currency {
	t.Helper()
	cur, err := money.ParseCurrency(code)
	if err != nil {
		t.Fatalf("ParseCurrency(%q): %v", code, err)
	}
	return cur
}

func TestConvertWithRate_ExponentDifferences(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	ts := time.Date(2027, 1, 2, 12, 0, 0, 0, ist)

	tests := []struct {
		name    string
		base    string
		quote   string
		amount  int64
		rate    string
		wantAmt int64
		wantRem string
	}{
		{
			name:    "USD(2) to EUR(2) exact",
			base:    "USD",
			quote:   "EUR",
			amount:  10000, // 100.00 USD
			rate:    "0.925",
			wantAmt: 9250, // 92.50 EUR
			wantRem: "0",
		},
		{
			name:    "USD(2) to JPY(0) exponent shrink",
			base:    "USD",
			quote:   "JPY",
			amount:  1050, // 10.50 USD
			rate:    "150",
			wantAmt: 1575, // 1575 JPY
			wantRem: "0",
		},
		{
			name:    "JPY(0) to KWD(3) exponent grow",
			base:    "JPY",
			quote:   "KWD",
			amount:  1000, // 1000 JPY
			rate:    "0.00205",
			wantAmt: 2050, // 2.050 KWD
			wantRem: "0",
		},
		{
			name:    "KWD(3) to USD(2) exact remainder",
			base:    "KWD",
			quote:   "USD",
			amount:  1001, // 1.001 KWD
			rate:    "3.25",
			wantAmt: 325, // 3.25325 USD -> 325 cents
			wantRem: "13/40",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rate, err := reconciliation.ParseFXRate(fxCurrency(t, tc.base), fxCurrency(t, tc.quote), tc.rate, ts, "  ecb  ")
			if err != nil {
				t.Fatalf("ParseFXRate: %v", err)
			}
			if rate.EffectiveAt.Location() != time.UTC || rate.Source != "ecb" {
				t.Fatalf("unexpected rate normalization: %+v", rate)
			}

			conv, err := reconciliation.ConvertWithRate(fxMoney(t, tc.amount, tc.base), rate, reconciliation.RoundingHalfEven)
			if err != nil {
				t.Fatalf("ConvertWithRate: %v", err)
			}
			if conv.Converted.Amount() != tc.wantAmt || conv.Converted.Currency().Code() != tc.quote {
				t.Fatalf("converted = %d %s, want %d %s", conv.Converted.Amount(), conv.Converted.Currency().Code(), tc.wantAmt, tc.quote)
			}
			if conv.RoundingRemainder.RatString() != tc.wantRem {
				t.Fatalf("remainder = %s, want %s", conv.RoundingRemainder.RatString(), tc.wantRem)
			}
		})
	}
}

func TestConvertWithRate_RoundingModesHalfWayTies(t *testing.T) {
	ts := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	rate, err := reconciliation.ParseFXRate(fxCurrency(t, "USD"), fxCurrency(t, "EUR"), "0.5", ts, "contract")
	if err != nil {
		t.Fatalf("ParseFXRate: %v", err)
	}

	// Exact halves: 101 * 0.5 = 50.5, 103 * 0.5 = 51.5, and negative mirrors.
	cases := []struct {
		name    string
		amount  int64
		mode    reconciliation.RoundingMode
		wantAmt int64
		wantRem string
	}{
		{"+50.5 half_even", 101, reconciliation.RoundingHalfEven, 50, "1/2"},
		{"+51.5 half_even", 103, reconciliation.RoundingHalfEven, 52, "-1/2"},
		{"-50.5 half_even", -101, reconciliation.RoundingHalfEven, -50, "-1/2"},
		{"-51.5 half_even", -103, reconciliation.RoundingHalfEven, -52, "1/2"},
		{"+50.5 half_up", 101, reconciliation.RoundingHalfUp, 51, "-1/2"},
		{"-50.5 half_up", -101, reconciliation.RoundingHalfUp, -51, "1/2"},
		{"+50.5 half_down", 101, reconciliation.RoundingHalfDown, 50, "1/2"},
		{"-50.5 half_down", -101, reconciliation.RoundingHalfDown, -50, "-1/2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv, err := reconciliation.ConvertWithRate(fxMoney(t, tc.amount, "USD"), rate, tc.mode)
			if err != nil {
				t.Fatalf("ConvertWithRate: %v", err)
			}
			if conv.Converted.Amount() != tc.wantAmt {
				t.Fatalf("got %d, want %d", conv.Converted.Amount(), tc.wantAmt)
			}
			if conv.RoundingRemainder.RatString() != tc.wantRem {
				t.Fatalf("remainder = %s, want %s", conv.RoundingRemainder.RatString(), tc.wantRem)
			}
		})
	}
}

func TestFXRate_ValidationErrorsOverflowAndImmutability(t *testing.T) {
	ts := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	usd := fxCurrency(t, "USD")
	eur := fxCurrency(t, "EUR")

	badDecimals := []string{"", "0", "0.00", "-1.25", "+1.25", "1.25 ", " 1.25", "1e2", "1.", ".5", "abc"}
	for _, raw := range badDecimals {
		if _, err := reconciliation.ParseFXRate(usd, eur, raw, ts, "src"); !errors.Is(err, reconciliation.ErrInvalidFXRate) {
			t.Fatalf("ParseFXRate(%q): expected ErrInvalidFXRate, got %v", raw, err)
		}
	}

	if _, err := reconciliation.NewFXRate(usd, eur, big.NewInt(1), big.NewInt(0), ts, "src"); !errors.Is(err, reconciliation.ErrInvalidFXRate) {
		t.Fatalf("expected ErrInvalidFXRate for zero denominator, got %v", err)
	}
	if _, err := reconciliation.NewFXRate(money.Currency{}, eur, big.NewInt(1), big.NewInt(1), ts, "src"); !errors.Is(err, reconciliation.ErrInvalidCurrency) {
		t.Fatalf("expected ErrInvalidCurrency for base currency, got %v", err)
	}

	// Mutating caller big.Int after NewFXRate / Snapshot does not affect stored rate.
	num := big.NewInt(2)
	den := big.NewInt(4)
	rate, err := reconciliation.NewFXRate(usd, eur, num, den, ts, "src")
	if err != nil {
		t.Fatalf("NewFXRate: %v", err)
	}
	num.SetInt64(999)
	den.SetInt64(1)
	if rate.Numerator.Int64() != 1 || rate.Denominator.Int64() != 2 {
		t.Fatalf("rate not canonicalized/isolated: %s/%s", rate.Numerator, rate.Denominator)
	}

	// Currency mismatch and invalid rounding mode.
	if _, err := reconciliation.ConvertWithRate(fxMoney(t, 100, "EUR"), rate, reconciliation.RoundingHalfEven); !errors.Is(err, reconciliation.ErrCurrencyMismatch) {
		t.Fatalf("expected ErrCurrencyMismatch, got %v", err)
	}
	if _, err := reconciliation.ConvertWithRate(fxMoney(t, 100, "USD"), rate, reconciliation.RoundingMode("bogus")); !errors.Is(err, reconciliation.ErrInvalidRoundingMode) {
		t.Fatalf("expected ErrInvalidRoundingMode, got %v", err)
	}

	// Overflow on output int64.
	hugeRate, err := reconciliation.ParseFXRate(usd, eur, "100", ts, "src")
	if err != nil {
		t.Fatalf("ParseFXRate huge: %v", err)
	}
	if _, err := reconciliation.ConvertWithRate(fxMoney(t, math.MaxInt64, "USD"), hugeRate, reconciliation.RoundingHalfEven); !errors.Is(err, reconciliation.ErrOverflow) {
		t.Fatalf("expected ErrOverflow, got %v", err)
	}
}
