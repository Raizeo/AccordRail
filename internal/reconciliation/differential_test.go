package reconciliation

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func mustMoneyV1(t *testing.T, amount int64, code string) money.Money {
	t.Helper()
	cur, err := money.ParseCurrency(code)
	if err != nil {
		t.Fatalf("ParseCurrency(%q) error = %v", code, err)
	}
	m, err := money.New(amount, cur)
	if err != nil {
		t.Fatalf("money.New(%d, %q) error = %v", amount, code, err)
	}
	return m
}

func TestDifferentialV1VsSingleLineMultiLine(t *testing.T) {
	evaluatedAt := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	type scenario struct {
		name              string
		contractCurrency  string
		invoiceCurrency   string
		unit              string
		contractQty       int64
		contractUnitPrice int64
		deliveredQty      int64
		acceptedQty       int64
		invoicedQty       int64
		invoicedUnitPrice int64
		invoicedSubtotal  int64
		invoicedTax       int64
		invoicedTotal     int64
		// v1 compares InvoicedSubtotal against AcceptedQuantity*ContractUnitPrice,
		// whereas v2 (ReconcileMultiLine) compares the sum of invoice line amounts
		// against AcceptedQuantity*ContractUnitPrice. When InvoicedSubtotal !=
		// InvoicedQuantity*InvoicedUnitPrice while line amount == accepted value,
		// v1 emits CategoryInvoiceAmountMismatch in addition to
		// CategoryInvoiceSubtotalMismatch, whereas v2 emits only
		// CategoryInvoiceSubtotalMismatch.
		expectSubtotalAmountDivergence bool
	}

	scenarios := []scenario{
		{
			name:              "exact_match",
			contractCurrency:  "USD",
			invoiceCurrency:   "USD",
			unit:              "unit",
			contractQty:       100,
			contractUnitPrice: 2500,
			deliveredQty:      100,
			acceptedQty:       100,
			invoicedQty:       100,
			invoicedUnitPrice: 2500,
			invoicedSubtotal:  250000,
			invoicedTax:       25000,
			invoicedTotal:     275000,
		},
		{
			name:              "short_delivery_partially_reconciled",
			contractCurrency:  "USD",
			invoiceCurrency:   "USD",
			unit:              "kg",
			contractQty:       100,
			contractUnitPrice: 1500,
			deliveredQty:      60,
			acceptedQty:       60,
			invoicedQty:       60,
			invoicedUnitPrice: 1500,
			invoicedSubtotal:  90000,
			invoicedTax:       9000,
			invoicedTotal:     99000,
		},
		{
			name:              "excess_delivery",
			contractCurrency:  "EUR",
			invoiceCurrency:   "EUR",
			unit:              "box",
			contractQty:       50,
			contractUnitPrice: 4000,
			deliveredQty:      65,
			acceptedQty:       50,
			invoicedQty:       50,
			invoicedUnitPrice: 4000,
			invoicedSubtotal:  200000,
			invoicedTax:       0,
			invoicedTotal:     200000,
		},
		{
			name:              "acceptance_shortfall",
			contractCurrency:  "GBP",
			invoiceCurrency:   "GBP",
			unit:              "unit",
			contractQty:       40,
			contractUnitPrice: 1000,
			deliveredQty:      40,
			acceptedQty:       32,
			invoicedQty:       32,
			invoicedUnitPrice: 1000,
			invoicedSubtotal:  32000,
			invoicedTax:       6400,
			invoicedTotal:     38400,
		},
		{
			name:              "over_invoice_quantity_and_amount",
			contractCurrency:  "USD",
			invoiceCurrency:   "USD",
			unit:              "unit",
			contractQty:       20,
			contractUnitPrice: 500,
			deliveredQty:      20,
			acceptedQty:       15,
			invoicedQty:       20,
			invoicedUnitPrice: 500,
			invoicedSubtotal:  10000,
			invoicedTax:       1000,
			invoicedTotal:     11000,
		},
		{
			name:              "unit_price_mismatch",
			contractCurrency:  "USD",
			invoiceCurrency:   "USD",
			unit:              "unit",
			contractQty:       10,
			contractUnitPrice: 1200,
			deliveredQty:      10,
			acceptedQty:       10,
			invoicedQty:       10,
			invoicedUnitPrice: 1350,
			invoicedSubtotal:  13500,
			invoicedTax:       0,
			invoicedTotal:     13500,
		},
		{
			name:                           "subtotal_and_total_mismatch",
			contractCurrency:               "USD",
			invoiceCurrency:                "USD",
			unit:                           "unit",
			contractQty:                    10,
			contractUnitPrice:              1000,
			deliveredQty:                   10,
			acceptedQty:                    10,
			invoicedQty:                    10,
			invoicedUnitPrice:              1000,
			invoicedSubtotal:               10500, // != 10*1000
			invoicedTax:                    1000,
			invoicedTotal:                  12000, // != 10500+1000
			expectSubtotalAmountDivergence: true,
		},
		{
			name:              "currency_mismatch",
			contractCurrency:  "USD",
			invoiceCurrency:   "EUR",
			unit:              "unit",
			contractQty:       10,
			contractUnitPrice: 1000,
			deliveredQty:      10,
			acceptedQty:       10,
			invoicedQty:       10,
			invoicedUnitPrice: 1000,
			invoicedSubtotal:  10000,
			invoicedTax:       2000,
			invoicedTotal:     12000,
		},
	}

	// Add deterministic pseudo-random variations over quantities and prices.
	rng := rand.New(rand.NewSource(20260615))
	for i := 0; i < 20; i++ {
		cQty := int64(rng.Intn(50) + 1)
		cPrice := int64(rng.Intn(5000) + 100)
		dQty := int64(rng.Intn(60))
		aQty := int64(rng.Intn(60))
		iQty := int64(rng.Intn(60))
		iPrice := cPrice
		if rng.Intn(3) == 0 {
			iPrice = int64(rng.Intn(5000) + 100)
		}
		sub := iQty * iPrice
		tax := sub / 10
		tot := sub + tax
		if rng.Intn(4) == 0 {
			tot += 50
		}
		scenarios = append(scenarios, scenario{
			name:              fmt.Sprintf("fuzz_%02d", i),
			contractCurrency:  "USD",
			invoiceCurrency:   "USD",
			unit:              "unit",
			contractQty:       cQty,
			contractUnitPrice: cPrice,
			deliveredQty:      dQty,
			acceptedQty:       aQty,
			invoicedQty:       iQty,
			invoicedUnitPrice: iPrice,
			invoicedSubtotal:  sub,
			invoicedTax:       tax,
			invoicedTotal:     tot,
		})
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			v1In := ReconciliationInput{
				TransactionID:      "tx-" + sc.name,
				AgreementVersionID: "agr-v1",
				InvoiceID:          "inv-1",
				RuleSetVersion:     RuleSetV1,
				EvaluatedAt:        evaluatedAt,
				Unit:               sc.unit,
				ContractedQuantity: sc.contractQty,
				ContractUnitPrice:  mustMoneyV1(t, sc.contractUnitPrice, sc.contractCurrency),
				DeliveredQuantity:  sc.deliveredQty,
				AcceptedQuantity:   sc.acceptedQty,
				InvoicedQuantity:   sc.invoicedQty,
				InvoicedUnitPrice:  mustMoneyV1(t, sc.invoicedUnitPrice, sc.invoiceCurrency),
				InvoicedSubtotal:   mustMoneyV1(t, sc.invoicedSubtotal, sc.invoiceCurrency),
				InvoicedTax:        mustMoneyV1(t, sc.invoicedTax, sc.invoiceCurrency),
				InvoicedTotal:      mustMoneyV1(t, sc.invoicedTotal, sc.invoiceCurrency),
			}

			v1Run, err := Reconcile(v1In)
			if err != nil {
				t.Fatalf("Reconcile(v1) error = %v", err)
			}

			v2In := MultiLineInput{
				TransactionID:      "tx-" + sc.name,
				AgreementVersionID: "agr-v1",
				RuleSetVersion:     RuleSetV2,
				EvaluatedAt:        evaluatedAt,
				Lines: []LineTerm{
					{
						LineID:             "line-1",
						Unit:               sc.unit,
						ContractedQuantity: sc.contractQty,
						ContractUnitPrice:  Money{MinorUnits: sc.contractUnitPrice, Currency: sc.contractCurrency},
					},
				},
				Deliveries: []DeliveryRecord{
					{DocumentID: "del-1", LineID: "line-1", Unit: sc.unit, Quantity: sc.deliveredQty},
				},
				Acceptances: []AcceptanceRecord{
					{DocumentID: "acc-1", LineID: "line-1", Unit: sc.unit, Quantity: sc.acceptedQty},
				},
				Invoices: []InvoiceDocument{
					{
						DocumentID: "inv-1",
						Lines: []InvoiceLine{
							{
								LineID:    "line-1",
								Unit:      sc.unit,
								Quantity:  sc.invoicedQty,
								UnitPrice: Money{MinorUnits: sc.invoicedUnitPrice, Currency: sc.invoiceCurrency},
							},
						},
						Subtotal: Money{MinorUnits: sc.invoicedSubtotal, Currency: sc.invoiceCurrency},
						Tax:      Money{MinorUnits: sc.invoicedTax, Currency: sc.invoiceCurrency},
						Total:    Money{MinorUnits: sc.invoicedTotal, Currency: sc.invoiceCurrency},
					},
				},
			}

			v2Run, err := ReconcileMultiLine(v2In)
			if err != nil {
				t.Fatalf("ReconcileMultiLine(v2) error = %v", err)
			}

			if v1Run.Status != v2Run.Status {
				t.Fatalf("status mismatch: v1=%s, v2=%s", v1Run.Status, v2Run.Status)
			}

			v1ByCat := indexDiscrepanciesByCategory(v1Run.Discrepancies)
			v2ByCat := indexDiscrepanciesByCategory(v2Run.Discrepancies)

			if sc.expectSubtotalAmountDivergence {
				// Documented divergence: v1 compares InvoicedSubtotal against acceptedValue,
				// while v2 compares the sum of invoice line amounts against acceptedValue.
				if _, ok := v1ByCat[CategoryInvoiceAmountMismatch]; !ok {
					t.Fatalf("expected v1 to emit %s on subtotal mismatch", CategoryInvoiceAmountMismatch)
				}
				if _, ok := v2ByCat[CategoryInvoiceAmountMismatch]; ok {
					t.Fatalf("expected v2 not to emit %s when line amount equals accepted value", CategoryInvoiceAmountMismatch)
				}
				delete(v1ByCat, CategoryInvoiceAmountMismatch)
			}

			if len(v1ByCat) != len(v2ByCat) {
				t.Fatalf("discrepancy count mismatch: v1=%d (%v), v2=%d (%v)",
					len(v1ByCat), v1Run.Discrepancies, len(v2ByCat), v2Run.Discrepancies)
			}
			for cat, d1 := range v1ByCat {
				d2, ok := v2ByCat[cat]
				if !ok {
					t.Fatalf("category %s present in v1 but missing in v2", cat)
				}
				if d1.Expected != d2.Expected || d1.Actual != d2.Actual || d1.Difference != d2.Difference || d1.UnitOrCurrency != d2.UnitOrCurrency {
					t.Fatalf("discrepancy %s mismatch:\n  v1=%+v\n  v2=%+v", cat, d1, d2)
				}
			}
		})
	}
}

func indexDiscrepanciesByCategory(ds []Discrepancy) map[Category]Discrepancy {
	out := make(map[Category]Discrepancy, len(ds))
	for _, d := range ds {
		out[d.Category] = d
	}
	return out
}

func TestMultiLinePermutationInvariance(t *testing.T) {
	evaluatedAt := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	lines := []LineTerm{
		{LineID: "line-1", Unit: "unit", ContractedQuantity: 100, ContractUnitPrice: Money{MinorUnits: 1000, Currency: "USD"}},
		{LineID: "line-2", Unit: "kg", ContractedQuantity: 50, ContractUnitPrice: Money{MinorUnits: 2500, Currency: "USD"}},
		{LineID: "line-3", Unit: "box", ContractedQuantity: 20, ContractUnitPrice: Money{MinorUnits: 5000, Currency: "USD"}},
	}
	deliveries := []DeliveryRecord{
		{DocumentID: "del-1", LineID: "line-1", Unit: "unit", Quantity: 40},
		{DocumentID: "del-2", LineID: "line-1", Unit: "unit", Quantity: 45},
		{DocumentID: "del-3", LineID: "line-2", Unit: "kg", Quantity: 60},
		{DocumentID: "del-4", LineID: "line-3", Unit: "box", Quantity: 20},
	}
	acceptances := []AcceptanceRecord{
		{DocumentID: "acc-1", LineID: "line-1", Unit: "unit", Quantity: 80},
		{DocumentID: "acc-2", LineID: "line-2", Unit: "kg", Quantity: 50},
		{DocumentID: "acc-3", LineID: "line-3", Unit: "box", Quantity: 18},
	}
	invoices := []InvoiceDocument{
		{
			DocumentID: "inv-1",
			Lines: []InvoiceLine{
				{LineID: "line-1", Unit: "unit", Quantity: 80, UnitPrice: Money{MinorUnits: 1000, Currency: "USD"}},
				{LineID: "line-2", Unit: "kg", Quantity: 50, UnitPrice: Money{MinorUnits: 2600, Currency: "USD"}},
			},
			Subtotal: Money{MinorUnits: 210000, Currency: "USD"},
			Tax:      Money{MinorUnits: 21000, Currency: "USD"},
			Total:    Money{MinorUnits: 231000, Currency: "USD"},
		},
		{
			DocumentID: "inv-2",
			Lines: []InvoiceLine{
				{LineID: "line-3", Unit: "box", Quantity: 20, UnitPrice: Money{MinorUnits: 5000, Currency: "USD"}},
			},
			Subtotal: Money{MinorUnits: 100000, Currency: "USD"},
			Tax:      Money{MinorUnits: 10000, Currency: "USD"},
			Total:    Money{MinorUnits: 110000, Currency: "USD"},
		},
	}

	baseline, err := ReconcileMultiLine(MultiLineInput{
		TransactionID:      "tx-perm",
		AgreementVersionID: "agr-v2",
		RuleSetVersion:     RuleSetV2,
		EvaluatedAt:        evaluatedAt,
		Lines:              lines,
		Deliveries:         deliveries,
		Acceptances:        acceptances,
		Invoices:           invoices,
	})
	if err != nil {
		t.Fatalf("baseline ReconcileMultiLine() error = %v", err)
	}

	rng := rand.New(rand.NewSource(99))
	for iter := 0; iter < 15; iter++ {
		permLines := slices.Clone(lines)
		permDeliveries := slices.Clone(deliveries)
		permAcceptances := slices.Clone(acceptances)
		permInvoices := slices.Clone(invoices)
		for i := range permInvoices {
			permInvoices[i].Lines = slices.Clone(permInvoices[i].Lines)
			rng.Shuffle(len(permInvoices[i].Lines), func(a, b int) {
				permInvoices[i].Lines[a], permInvoices[i].Lines[b] = permInvoices[i].Lines[b], permInvoices[i].Lines[a]
			})
		}
		rng.Shuffle(len(permLines), func(a, b int) { permLines[a], permLines[b] = permLines[b], permLines[a] })
		rng.Shuffle(len(permDeliveries), func(a, b int) { permDeliveries[a], permDeliveries[b] = permDeliveries[b], permDeliveries[a] })
		rng.Shuffle(len(permAcceptances), func(a, b int) { permAcceptances[a], permAcceptances[b] = permAcceptances[b], permAcceptances[a] })
		rng.Shuffle(len(permInvoices), func(a, b int) { permInvoices[a], permInvoices[b] = permInvoices[b], permInvoices[a] })

		got, err := ReconcileMultiLine(MultiLineInput{
			TransactionID:      "tx-perm",
			AgreementVersionID: "agr-v2",
			RuleSetVersion:     RuleSetV2,
			EvaluatedAt:        evaluatedAt,
			Lines:              permLines,
			Deliveries:         permDeliveries,
			Acceptances:        permAcceptances,
			Invoices:           permInvoices,
		})
		if err != nil {
			t.Fatalf("iter %d ReconcileMultiLine() error = %v", iter, err)
		}
		if got.Status != baseline.Status {
			t.Fatalf("iter %d status = %s, want %s", iter, got.Status, baseline.Status)
		}
		if !slices.Equal(got.Discrepancies, baseline.Discrepancies) {
			t.Fatalf("iter %d discrepancies differed from baseline:\n  got=%+v\n  want=%+v", iter, got.Discrepancies, baseline.Discrepancies)
		}
	}
}
