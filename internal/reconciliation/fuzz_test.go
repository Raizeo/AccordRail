package reconciliation

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// The seeds and testdata/fuzz run in every `go test`; docs/development/testing.md
// explains how to fuzz.

// FuzzReconcileAmounts explores quantities and amounts in otherwise valid input.
func FuzzReconcileAmounts(f *testing.F) {
	const maximum = math.MaxInt64
	add := func(contracted, delivered, accepted, invoiced, agreedPrice, price, subtotal, tax, total int64) {
		f.Add(contracted, delivered, accepted, invoiced, agreedPrice, price, subtotal, tax, total, false)
		f.Add(contracted, delivered, accepted, invoiced, agreedPrice, price, subtotal, tax, total, true)
	}
	add(0, 0, 0, 0, 0, 0, 0, 0, 0)
	add(10_000, 10_000, 10_000, 10_000, 250, 250, 2_500_000, 250_000, 2_750_000)
	add(10_000, 9_800, 9_750, 9_750, 250, 250, 2_437_500, 0, 2_437_500)
	add(10_000, 9_800, 9_750, 10_000, 250, 260, 2_600_001, 1, 2_600_000)
	add(1, 2, 3, 4, 5, 6, 7, 8, 9)
	add(maximum, maximum, 1, 1, maximum, maximum, maximum, 0, maximum)
	add(maximum, 0, maximum, maximum, 1, 1, maximum, 1, maximum)
	add(1, 1, 2, 1, maximum, 1, 1, 0, 1)
	add(1, 1, 1, maximum, 1, 2, 1, 0, 1)
	add(1, 1, 3_037_000_500, 3_037_000_500, 3_037_000_500, 3_037_000_500, 1, 0, 1)
	add(-1, 1, 1, 1, 1, 1, 1, 0, 1)
	add(1, 1, 1, 1, 1, 1, 1, math.MinInt64, 1)

	f.Fuzz(func(t *testing.T, contracted, delivered, accepted, invoiced, agreedPrice, price, subtotal, tax, total int64, foreign bool) {
		in := exactMatch()
		in.ContractedQuantity, in.DeliveredQuantity = contracted, delivered
		in.AcceptedQuantity, in.InvoicedQuantity = accepted, invoiced
		in.ContractUnitPrice, in.InvoicedUnitPrice = usd(agreedPrice), usd(price)
		in.InvoicedSubtotal, in.InvoicedTax, in.InvoicedTotal = usd(subtotal), usd(tax), usd(total)
		if foreign {
			in.ContractUnitPrice = mustMoney(agreedPrice, "EUR")
		}

		run, err := Reconcile(in)
		if want := amountError(in); want != nil {
			requireRejected(t, run, err, want)
			return
		}
		if err != nil {
			t.Fatalf("Reconcile(%+v): %v", in, err)
		}
		checkRun(t, in, run)
		checkEquivalentInput(t, in, run)
	})
}

// FuzzReconcileInput explores the text, currency and time fields.
func FuzzReconcileInput(f *testing.F) {
	now := evaluatedAt.Unix()
	f.Add("txn-1", "agreement-1-v2", "inv-1", "components", RuleSetV1, "USD", "USD", now, int64(0), 0)
	f.Add("txn-1", "agreement-1-v2", "", "components", RuleSetV1, "EUR", "USD", now, int64(999_999_999), 0)
	f.Add("取引-1", "契約-१", "счёт", "個 <&> \u2028", RuleSetV1, "JPY", "JPY", now, int64(1), 0)
	f.Add(" ", "", "", "\u3000\t", "v2", "", "usd", int64(0), int64(0), 19_800)
	f.Add("txn-1", "a", "", "u", RuleSetV1, "ＵＳＤ", "US$", int64(-62_135_596_800), int64(0), 0)
	f.Add("txn-1", "a", "", "u", RuleSetV1, "USD", "USD", int64(253_402_300_799), int64(999_999_999), 0) // last instant of year 9999
	f.Add("txn-1", "a", "", "u", RuleSetV1, "USD", "USD", int64(253_402_300_800), int64(0), 0)           // year 10000
	f.Add("txn-1", "a", "", "u", RuleSetV1, "USD", "USD", int64(-62_167_219_201), int64(0), 0)           // before year 0
	f.Add("txn\x00", "a\"b", "", "u\\", RuleSetV1, "USD", "USDD", now, int64(-1), 1)

	f.Fuzz(func(t *testing.T, transaction, agreement, invoiceID, unit, ruleSet, agreed, invoiced string, seconds, nanoseconds int64, offset int) {
		in := exactMatch()
		in.TransactionID, in.AgreementVersionID, in.InvoiceID = transaction, agreement, invoiceID
		in.Unit, in.RuleSetVersion = unit, ruleSet
		in.DeliveredQuantity = 9_999 // so that an explanation names the unit
		in.ContractUnitPrice = withCurrency(in.ContractUnitPrice, agreed)
		for _, amount := range []*money.Money{&in.InvoicedUnitPrice, &in.InvoicedSubtotal, &in.InvoicedTax, &in.InvoicedTotal} {
			*amount = withCurrency(*amount, invoiced)
		}
		in.EvaluatedAt = time.Unix(seconds, nanoseconds).In(time.FixedZone("fuzz", offset))

		run, err := Reconcile(in)
		if want := textError(in); want != nil {
			requireRejected(t, run, err, want)
			return
		}
		if err != nil {
			t.Fatalf("Reconcile(%+v): %v", in, err)
		}
		checkRun(t, in, run)
	})
}

// textError is the error that the text, currency and time fields call for, or nil.
func textError(in ReconciliationInput) error {
	if in.RuleSetVersion != RuleSetV1 {
		return ErrUnknownRuleSet
	}
	for _, required := range []string{in.TransactionID, in.AgreementVersionID, in.Unit} {
		if strings.TrimSpace(required) == "" {
			return ErrInvalidInput
		}
	}
	for _, text := range []string{in.TransactionID, in.AgreementVersionID, in.InvoiceID, in.Unit} {
		if !utf8.ValidString(text) {
			return ErrInvalidInput
		}
	}
	_, offset := in.EvaluatedAt.Zone()
	if _, err := in.EvaluatedAt.MarshalJSON(); err != nil || offset != 0 || in.EvaluatedAt.IsZero() {
		return ErrInvalidInput
	}
	if in.ContractUnitPrice == (money.Money{}) || in.InvoicedSubtotal == (money.Money{}) {
		return ErrInvalidCurrency
	}
	return nil
}

// amountError is the error that the quantities and amounts call for, or nil.
// Everything is calculated with big integers, which cannot overflow.
func amountError(in ReconciliationInput) error {
	for _, value := range []int64{
		in.ContractedQuantity, in.DeliveredQuantity, in.AcceptedQuantity, in.InvoicedQuantity,
		in.ContractUnitPrice.Amount(), in.InvoicedUnitPrice.Amount(),
		in.InvoicedSubtotal.Amount(), in.InvoicedTax.Amount(), in.InvoicedTotal.Amount(),
	} {
		if value < 0 {
			return ErrNegativeValue
		}
	}
	lines, accepted, sum := exactAmounts(in)
	sameCurrency := in.ContractUnitPrice.Currency() == in.InvoicedSubtotal.Currency()
	if !lines.IsInt64() || !sum.IsInt64() || sameCurrency && !accepted.IsInt64() {
		return ErrOverflow
	}
	return nil
}

// exactAmounts returns the value of the invoiced lines, the value of the accepted
// quantity at the agreed price, and the invoice subtotal plus tax.
func exactAmounts(in ReconciliationInput) (lines, accepted, sum *big.Int) {
	product := func(quantity int64, price money.Money) *big.Int {
		return new(big.Int).Mul(big.NewInt(quantity), big.NewInt(price.Amount()))
	}
	return product(in.InvoicedQuantity, in.InvoicedUnitPrice),
		product(in.AcceptedQuantity, in.ContractUnitPrice),
		new(big.Int).Add(big.NewInt(in.InvoicedSubtotal.Amount()), big.NewInt(in.InvoicedTax.Amount()))
}

// expectedFindings states rule set v1 as in docs/architecture/domain-model.md.
func expectedFindings(in ReconciliationInput) []finding {
	var found []finding
	compare := func(below, above Category, expected *big.Int, value int64) {
		actual := big.NewInt(value)
		category := below
		switch actual.Cmp(expected) {
		case 0:
			return
		case 1:
			category = above
		}
		found = append(found, finding{category, expected.String(), actual.String(), new(big.Int).Sub(actual, expected).String()})
	}

	sameCurrency := in.ContractUnitPrice.Currency() == in.InvoicedSubtotal.Currency()
	if !sameCurrency {
		found = append(found, finding{CategoryCurrencyMismatch, in.ContractUnitPrice.Currency().Code(), in.InvoicedSubtotal.Currency().Code(), ""})
	}
	lines, accepted, sum := exactAmounts(in)
	compare(CategoryDeliveryShortfall, CategoryDeliveryExcess, big.NewInt(in.ContractedQuantity), in.DeliveredQuantity)
	compare(CategoryAcceptanceShortfall, CategoryAcceptanceExceedsDelivered, big.NewInt(in.DeliveredQuantity), in.AcceptedQuantity)
	compare(CategoryInvoiceQuantityBelowAccepted, CategoryInvoiceQuantityExceedsAccepted, big.NewInt(in.AcceptedQuantity), in.InvoicedQuantity)
	if sameCurrency {
		compare(CategoryUnitPriceMismatch, CategoryUnitPriceMismatch, big.NewInt(in.ContractUnitPrice.Amount()), in.InvoicedUnitPrice.Amount())
	}
	compare(CategoryInvoiceSubtotalMismatch, CategoryInvoiceSubtotalMismatch, lines, in.InvoicedSubtotal.Amount())
	if sameCurrency {
		compare(CategoryInvoiceAmountMismatch, CategoryInvoiceAmountMismatch, accepted, in.InvoicedSubtotal.Amount())
	}
	compare(CategoryInvoiceTotalMismatch, CategoryInvoiceTotalMismatch, sum, in.InvoicedTotal.Amount())
	return found
}

func expectedStatus(found []finding) Status {
	status := StatusMatched
	for _, f := range found {
		switch f.category {
		case CategoryDeliveryShortfall, CategoryAcceptanceShortfall:
			status = StatusPartiallyReconciled
		default:
			return StatusDiscrepancyDetected
		}
	}
	return status
}

func checkRun(t *testing.T, in ReconciliationInput, run ReconciliationRun) {
	t.Helper()
	var got []finding
	for _, d := range run.Discrepancies {
		got = append(got, finding{d.Category, d.Expected, d.Actual, d.Difference})
		if d.Explanation == "" || d.UnitOrCurrency == "" {
			t.Fatalf("%s lacks an explanation or a unit: %+v", d.Category, d)
		}
	}
	want := expectedFindings(in)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discrepancies of %+v\n got: %v\nwant: %v", in, got, want)
	}
	if status := expectedStatus(want); run.Status != status {
		t.Fatalf("status = %q, want %q for %v", run.Status, status, want)
	}

	if !run.Input.EvaluatedAt.Equal(in.EvaluatedAt) {
		t.Fatalf("recorded time %v, want %v", run.Input.EvaluatedAt, in.EvaluatedAt)
	}
	recorded := run.Input
	recorded.EvaluatedAt = in.EvaluatedAt
	if recorded != in {
		t.Fatalf("recorded input %+v, want %+v", run.Input, in)
	}

	// A run is reproducible from its recorded input, also after it was stored.
	encoded := encodeRun(t, run)
	var stored struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatalf("decode %s: %v", encoded, err)
	}
	replayed, err := Replay(stored.Input)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed.Input != run.Input {
		t.Fatalf("replayed input %+v, want %+v", replayed.Input, run.Input)
	}
	if again := encodeRun(t, replayed); !bytes.Equal(again, encoded) {
		t.Fatalf("replay differs:\n%s\n%s", encoded, again)
	}
}

// checkEquivalentInput spells the same input differently: amounts go through
// decimals with leading zeros, and the instant has another zero-offset zone.
func checkEquivalentInput(t *testing.T, in ReconciliationInput, run ReconciliationRun) {
	t.Helper()
	for _, amount := range []*money.Money{
		&in.ContractUnitPrice, &in.InvoicedUnitPrice, &in.InvoicedSubtotal, &in.InvoicedTax, &in.InvoicedTotal,
	} {
		parsed, err := money.ParseDecimal("00"+amount.String(), amount.Currency())
		if err != nil {
			t.Fatal(err)
		}
		*amount = parsed
	}
	in.EvaluatedAt = in.EvaluatedAt.In(time.FixedZone("GMT", 0))
	equivalent, err := Reconcile(in)
	if err != nil {
		t.Fatalf("equivalent input: %v", err)
	}
	if got, want := encodeRun(t, equivalent), encodeRun(t, run); !bytes.Equal(got, want) {
		t.Fatalf("equivalent input gives another run:\n%s\n%s", got, want)
	}
}

func encodeRun(t *testing.T, run ReconciliationRun) []byte {
	t.Helper()
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("encode %+v: %v", run, err)
	}
	return data
}

func requireRejected(t *testing.T, run ReconciliationRun, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
	if !reflect.DeepEqual(run, ReconciliationRun{}) {
		t.Fatalf("a rejected input returned a run: %+v", run)
	}
}

// withCurrency is the same number of minor units in another currency. An
// unsupported code gives the zero value, the only invalid Money there can be.
func withCurrency(amount money.Money, code string) money.Money {
	currency, err := money.ParseCurrency(code)
	if err != nil {
		return money.Money{}
	}
	return mustMoney(amount.Amount(), currency.Code())
}
