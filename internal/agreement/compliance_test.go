package agreement

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func complianceMoney(t *testing.T, amount int64, code string) money.Money {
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

func complianceVersion(t *testing.T, quantity, price int64, deadline time.Time) AgreementVersion {
	t.Helper()
	lineA, err := NewLineItem("a", "first product", quantity, "unit", complianceMoney(t, price, "USD"), deadline)
	if err != nil {
		t.Fatal(err)
	}
	lineB, err := NewLineItem("b", "second product", 3, "unit", complianceMoney(t, 200, "USD"), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	terms, err := NewTerms("USD", []LineItem{lineB, lineA}, "inspection", 30)
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAgreement("agreement", "buyer", "supplier", VersionInput{
		Terms: terms, EffectiveAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	version, err := a.CurrentVersion()
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func TestEvaluateCompliancePartialDeliveries(t *testing.T) {
	deadline := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	v := complianceVersion(t, 5, 100, deadline)
	facts := []ExecutionFact{
		{ID: "second", LineID: "a", DeliveredQuantity: 2, UnitPrice: complianceMoney(t, 100, "USD"), DeliveredAt: deadline.In(time.FixedZone("other", 19800))},
		{ID: "first", LineID: "a", DeliveredQuantity: 3, UnitPrice: complianceMoney(t, 100, "USD"), DeliveredAt: deadline.Add(-time.Hour)},
		{ID: "b-delivery", LineID: "b", DeliveredQuantity: 3, UnitPrice: complianceMoney(t, 200, "USD")},
	}
	before := slices.Clone(facts)
	got, err := EvaluateCompliance(v, facts)
	if err != nil {
		t.Fatal(err)
	}
	want := ComplianceReport{VersionNumber: 1, Findings: []ComplianceFinding{
		{LineID: "a", Kind: ComplianceCompliant, ContractQuantity: 5, DeliveredQuantity: 5},
		{LineID: "b", Kind: ComplianceCompliant, ContractQuantity: 3, DeliveredQuantity: 3},
	}}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(facts, before) {
		t.Fatalf("got %#v, want %#v; input must remain unchanged", got, want)
	}
}

func TestEvaluateComplianceCanonicalFindings(t *testing.T) {
	deadline := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	v := complianceVersion(t, 5, 100, deadline)
	facts := []ExecutionFact{
		{ID: "late-z", LineID: "a", DeliveredQuantity: 2, UnitPrice: complianceMoney(t, 99, "USD"), DeliveredAt: deadline.Add(time.Nanosecond)},
		{ID: "late-a", LineID: "a", DeliveredQuantity: 4, UnitPrice: complianceMoney(t, 101, "USD"), DeliveredAt: deadline.Add(time.Nanosecond)},
		{ID: "wrong-currency", LineID: "b", DeliveredQuantity: 1, UnitPrice: complianceMoney(t, 1000, "JPY")},
		{ID: "unknown", LineID: " a", DeliveredQuantity: 1, UnitPrice: complianceMoney(t, 100, "USD")},
	}
	want := []ComplianceFinding{
		{LineID: " a", FactID: "unknown", Kind: ComplianceUnknownLineItem},
		{LineID: "a", FactID: "late-a", Kind: ComplianceLateDelivery, DeliveryDeadline: deadline, DeliveredAt: deadline.Add(time.Nanosecond)},
		{LineID: "a", FactID: "late-z", Kind: ComplianceLateDelivery, DeliveryDeadline: deadline, DeliveredAt: deadline.Add(time.Nanosecond)},
		{LineID: "a", FactID: "late-a", Kind: CompliancePriceDrift, ContractCurrency: "USD", ObservedCurrency: "USD", ContractPriceMinorUnits: 100, ObservedPriceMinorUnits: 101, PriceDeltaMinorUnits: 1},
		{LineID: "a", FactID: "late-z", Kind: CompliancePriceDrift, ContractCurrency: "USD", ObservedCurrency: "USD", ContractPriceMinorUnits: 100, ObservedPriceMinorUnits: 99, PriceDeltaMinorUnits: -1},
		{LineID: "a", Kind: ComplianceQuantityExceedsContract, ContractQuantity: 5, DeliveredQuantity: 6},
		{LineID: "b", FactID: "wrong-currency", Kind: ComplianceCurrencyMismatch, ContractCurrency: "USD", ObservedCurrency: "JPY", ContractPriceMinorUnits: 200, ObservedPriceMinorUnits: 1000},
		{LineID: "b", Kind: ComplianceQuantityBelowContract, ContractQuantity: 3, DeliveredQuantity: 1},
	}
	// All permutations must produce precisely the same findings, including ties
	// between two facts with the same line and kind.
	var permutations func(int)
	permutations = func(start int) {
		if start == len(facts) {
			got, err := EvaluateCompliance(v, facts)
			if err != nil || !reflect.DeepEqual(got.Findings, want) {
				t.Fatalf("got %+v, error %v, want %+v", got.Findings, err, want)
			}
			return
		}
		for i := start; i < len(facts); i++ {
			facts[start], facts[i] = facts[i], facts[start]
			permutations(start + 1)
			facts[start], facts[i] = facts[i], facts[start]
		}
	}
	permutations(0)
}

func TestEvaluateComplianceDuplicateAndInvalidFacts(t *testing.T) {
	deadline := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	v := complianceVersion(t, 5, 100, deadline)
	valid := ExecutionFact{ID: "fact", LineID: "a", DeliveredQuantity: 5, UnitPrice: complianceMoney(t, 100, "USD"), DeliveredAt: deadline}
	duplicate := valid
	duplicate.LineID = "b"
	got, err := EvaluateCompliance(v, []ExecutionFact{valid, duplicate})
	var duplicateErr *DuplicateExecutionFactError
	if !errors.Is(err, ErrDuplicateExecutionFactID) || !errors.As(err, &duplicateErr) || duplicateErr.FactID != "fact" || !reflect.DeepEqual(got, ComplianceReport{}) {
		t.Fatalf("expected typed duplicate error and no partial report, got %+v, %v", got, err)
	}

	for _, tc := range []struct {
		name   string
		change func(*ExecutionFact)
	}{
		{"blank ID", func(f *ExecutionFact) { f.ID = " " }},
		{"blank line", func(f *ExecutionFact) { f.LineID = "" }},
		{"negative quantity", func(f *ExecutionFact) { f.DeliveredQuantity = -1 }},
		{"negative price", func(f *ExecutionFact) { f.UnitPrice = complianceMoney(t, -1, "USD") }},
		{"invalid currency", func(f *ExecutionFact) { f.UnitPrice = money.Money{} }},
		{"missing delivery time", func(f *ExecutionFact) { f.DeliveredAt = time.Time{} }},
		{"negative payment days", func(f *ExecutionFact) { f.PaymentDays = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := valid
			tc.change(&f)
			result, err := EvaluateCompliance(v, []ExecutionFact{f})
			if !errors.Is(err, ErrInvalidExecutionFact) || !reflect.DeepEqual(result, ComplianceReport{}) {
				t.Fatalf("expected no report and invalid fact error, got %+v, %v", result, err)
			}
		})
	}
}

func TestEvaluateComplianceQuantityAndPriceExtremes(t *testing.T) {
	v := complianceVersion(t, math.MaxInt64, math.MaxInt64, time.Time{})
	f := ExecutionFact{ID: "one", LineID: "a", DeliveredQuantity: math.MaxInt64, UnitPrice: complianceMoney(t, 0, "USD")}
	got, err := EvaluateCompliance(v, []ExecutionFact{f})
	if err != nil || len(got.Findings) != 1 || got.Findings[0].Kind != CompliancePriceDrift ||
		got.Findings[0].PriceDeltaMinorUnits != -math.MaxInt64 {
		t.Fatalf("exact price delta at bounds: %+v, %v", got, err)
	}
	second := f
	second.ID = "two"
	second.DeliveredQuantity = 1
	got, err = EvaluateCompliance(v, []ExecutionFact{second, f})
	if !errors.Is(err, ErrComplianceQuantityOverflow) || !reflect.DeepEqual(got, ComplianceReport{}) {
		t.Fatalf("expected overflow and no partial report, got %+v, %v", got, err)
	}
}

func TestEvaluateComplianceEmptyAndInvalidVersion(t *testing.T) {
	v := complianceVersion(t, 5, 100, time.Time{})
	got, err := EvaluateCompliance(v, nil)
	if err != nil || got.VersionNumber != 1 || len(got.Findings) != 0 {
		t.Fatalf("unobserved lines must not be treated as compliant or short: %+v, %v", got, err)
	}
	if _, err := EvaluateCompliance(AgreementVersion{}, nil); !errors.Is(err, ErrInvalidVersion) {
		t.Fatalf("invalid version: %v", err)
	}
}
