package money

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"regexp"
	"strings"
	"testing"
)

// These targets compare the package with math/big, which cannot overflow. Their
// seeds and testdata/fuzz run in every `go test`; docs/development/testing.md
// explains how to fuzz.

var decimalSeeds = []string{
	"", "0", "-0", "0.00", "1", "-1", "1.5", "1.50", "01.5", "1.005", "-0.01", "0.001",
	"92233720368547758.07", "92233720368547758.08", "-92233720368547758.08", "-92233720368547758.09",
	"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809",
	"18446744073709551616", "99999999999999999999999999999999", strings.Repeat("0", 100) + "1",
	"-", ".", "-.", "1.", ".5", "1.2.3", "--1", "+1", " 1", "1 ", "1\n", "1,000", "1e3", "0x10", "NaN", "Inf",
	"١٢٣", "１.５", "−1", "1\x00", "\xff", "1.\xff",
}

func FuzzParseCurrency(f *testing.F) {
	for _, code := range []string{"USD", "JPY", "KWD", "", "usd", "US", "USDD", " USD", "XXX", "ＵＳＤ", "US\x00", "\xff\xff\xff"} {
		f.Add(code)
	}
	f.Fuzz(func(t *testing.T, code string) {
		currency, err := ParseCurrency(code)
		if err != nil {
			if !errors.Is(err, ErrInvalidCurrency) || currency != (Currency{}) {
				t.Fatalf("ParseCurrency(%q) = %+v, %v; want a zero value and ErrInvalidCurrency", code, currency, err)
			}
			return
		}
		exponent, err := currency.Exponent()
		if err != nil || exponent < 0 || exponent > 3 || !currency.IsValid() || currency.Code() != code {
			t.Fatalf("ParseCurrency(%q) = %+v with exponent %d, %v", code, currency, exponent, err)
		}
	})
}

func FuzzParseDecimal(f *testing.F) {
	for _, raw := range decimalSeeds {
		for _, code := range []string{"USD", "JPY", "KWD"} {
			f.Add(raw, code)
		}
	}
	f.Fuzz(func(t *testing.T, raw, code string) {
		currency := anyCurrency(t, code)
		got, err := ParseDecimal(raw, currency)

		want, wellFormed := minorUnits(raw, int(currency.exponent))
		switch {
		case !wellFormed:
			requireError(t, got, err, ErrInvalidDecimal)
			return
		case !want.IsInt64():
			requireError(t, got, err, ErrOverflow)
			return
		case err != nil || got.Amount() != want.Int64() || got.Currency() != currency:
			t.Fatalf("ParseDecimal(%q, %s) = %+v, %v; want %s minor units", raw, currency.Code(), got, err, want)
		}

		// The formatted value and other spellings of it are the same amount.
		spellings := []string{got.String()}
		sign, digits := "", raw
		if strings.HasPrefix(raw, "-") {
			sign, digits = "-", raw[1:]
		}
		spellings = append(spellings, sign+"00"+digits)
		if _, fraction, hasPoint := strings.Cut(raw, "."); hasPoint && len(fraction) < int(currency.exponent) {
			spellings = append(spellings, raw+"0")
		}
		for _, spelling := range spellings {
			if again, err := ParseDecimal(spelling, currency); err != nil || again != got {
				t.Fatalf("ParseDecimal(%q) = %+v, %v; want %+v as for %q", spelling, again, err, got, raw)
			}
		}
	})
}

func FuzzArithmetic(f *testing.F) {
	boundaries := []int64{0, 1, -1, 2, 3_037_000_499, 3_037_000_500, math.MaxInt64, math.MaxInt64 - 1, math.MinInt64, math.MinInt64 + 1}
	for _, a := range boundaries {
		for _, b := range boundaries {
			f.Add(a, b, "USD", "USD")
		}
	}
	f.Add(int64(1), int64(1), "USD", "EUR")
	f.Add(int64(math.MaxInt64), int64(1), "JPY", "KWD")

	f.Fuzz(func(t *testing.T, a, b int64, codeA, codeB string) {
		x, y := mustNew(t, a, anyCurrency(t, codeA)), mustNew(t, b, anyCurrency(t, codeB))
		bigA, bigB := big.NewInt(a), big.NewInt(b)
		exact := func(name string, got Money, err error, want *big.Int) {
			t.Helper()
			if !want.IsInt64() {
				requireError(t, got, err, ErrOverflow)
				return
			}
			if err != nil || got.Amount() != want.Int64() || got.Currency() != x.Currency() {
				t.Fatalf("%s of %d and %d = %+v, %v; want %s", name, a, b, got, err, want)
			}
		}

		product, err := x.MulInt64(b)
		exact("MulInt64", product, err, new(big.Int).Mul(bigA, bigB))
		negated, err := x.Neg()
		exact("Neg", negated, err, new(big.Int).Neg(bigA))
		magnitude, err := x.Abs()
		exact("Abs", magnitude, err, new(big.Int).Abs(bigA))
		if x.IsZero() != (bigA.Sign() == 0) || x.IsNegative() != (bigA.Sign() < 0) {
			t.Fatalf("IsZero() = %t and IsNegative() = %t for %d", x.IsZero(), x.IsNegative(), a)
		}

		sum, sumErr := x.Add(y)
		difference, differenceErr := x.Sub(y)
		order, orderErr := x.Cmp(y)
		if x.Currency() != y.Currency() {
			requireError(t, sum, sumErr, ErrCurrencyMismatch)
			requireError(t, difference, differenceErr, ErrCurrencyMismatch)
			if !errors.Is(orderErr, ErrCurrencyMismatch) || order != 0 {
				t.Fatalf("Cmp across currencies = %d, %v", order, orderErr)
			}
			return
		}
		exact("Add", sum, sumErr, new(big.Int).Add(bigA, bigB))
		exact("Sub", difference, differenceErr, new(big.Int).Sub(bigA, bigB))
		if orderErr != nil || order != bigA.Cmp(bigB) {
			t.Fatalf("Cmp of %d and %d = %d, %v", a, b, order, orderErr)
		}
	})
}

func FuzzMoneyJSON(f *testing.F) {
	for _, data := range []string{
		`{"amount":"1.50","currency":"USD"}`, `{"amount":"-0","currency":"JPY"}`, `{"currency":"KWD","amount":"1"}`,
		`{"amount":"92233720368547758.07","currency":"USD"}`, `{"amount":"92233720368547758.08","currency":"USD"}`,
		`{"amount":1.5,"currency":"USD"}`, `{"amount":null,"currency":"USD"}`, `{"amount":"1"}`,
		`{"amount":"1","currency":"USD","note":"x"}`, `{"amount":"1","currency":"USD"}{}`, `{"amount":"１","currency":"USD"}`,
		`{"amount":"\u0031","currency":"USD"}`, `null`, `[]`, `""`, ``, `{`, "\xff", strings.Repeat("[", 1000),
	} {
		f.Add([]byte(data))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		before := mustNew(t, 42, mustCurrency(t, "USD"))
		value := before
		// Called directly, because json.Unmarshal filters out malformed JSON first.
		if err := value.UnmarshalJSON(data); err != nil {
			if value != before {
				t.Fatalf("UnmarshalJSON(%q) failed with %v but changed the value to %+v", data, err, value)
			}
			return
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("Marshal(%+v): %v", value, err)
		}
		var decoded Money
		if err := json.Unmarshal(encoded, &decoded); err != nil || decoded != value {
			t.Fatalf("%s decodes to %+v, %v; want %+v", encoded, decoded, err, value)
		}
		if again, err := json.Marshal(decoded); err != nil || !bytes.Equal(again, encoded) {
			t.Fatalf("encoding is not stable: %s, then %s (%v)", encoded, again, err)
		}
	})
}

var decimalPattern = regexp.MustCompile(`\A-?[0-9]+(\.[0-9]+)?\z`)

// minorUnits is the exact value of raw, and whether raw is an allowed decimal
// for a currency with this exponent.
func minorUnits(raw string, exponent int) (*big.Int, bool) {
	if !decimalPattern.MatchString(raw) {
		return nil, false
	}
	whole, fraction, _ := strings.Cut(raw, ".")
	if len(fraction) > exponent {
		return nil, false
	}
	return new(big.Int).SetString(whole+fraction+strings.Repeat("0", exponent-len(fraction)), 10)
}

// anyCurrency is the currency with this code, or else one picked by its length,
// so that the fuzzer does not have to guess codes.
func anyCurrency(t *testing.T, code string) Currency {
	t.Helper()
	if currency, err := ParseCurrency(code); err == nil {
		return currency
	}
	return mustCurrency(t, []string{"USD", "JPY", "KWD"}[len(code)%3])
}

func mustNew(t *testing.T, amount int64, currency Currency) Money {
	t.Helper()
	value, err := New(amount, currency)
	if err != nil {
		t.Fatalf("New(%d, %s): %v", amount, currency.Code(), err)
	}
	return value
}

// requireError also checks that no usable amount comes with the error.
func requireError(t *testing.T, got Money, err, want error) {
	t.Helper()
	if !errors.Is(err, want) || got != (Money{}) {
		t.Fatalf("got %+v, %v; want a zero value and %v", got, err, want)
	}
}
