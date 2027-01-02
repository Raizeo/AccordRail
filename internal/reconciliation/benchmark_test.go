package reconciliation

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func BenchmarkReconcileV1(b *testing.B) {
	usd, _ := money.ParseCurrency("USD")
	price, _ := money.New(2500, usd)
	subtotal, _ := money.New(250000, usd)
	tax, _ := money.New(25000, usd)
	total, _ := money.New(275000, usd)

	in := ReconciliationInput{
		TransactionID:      "tx-bench-v1",
		AgreementVersionID: "agr-v1",
		InvoiceID:          "inv-bench-1",
		RuleSetVersion:     RuleSetV1,
		EvaluatedAt:        time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
		Unit:               "unit",
		ContractedQuantity: 100,
		ContractUnitPrice:  price,
		DeliveredQuantity:  100,
		AcceptedQuantity:   100,
		InvoicedQuantity:   100,
		InvoicedUnitPrice:  price,
		InvoicedSubtotal:   subtotal,
		InvoicedTax:        tax,
		InvoicedTotal:      total,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Reconcile(in); err != nil {
			b.Fatalf("Reconcile() error = %v", err)
		}
	}
}

func benchmarkMultiLineInput(lineCount int) MultiLineInput {
	lines := make([]LineTerm, lineCount)
	deliveries := make([]DeliveryRecord, lineCount)
	acceptances := make([]AcceptanceRecord, lineCount)
	invLines := make([]InvoiceLine, lineCount)

	var subtotal int64
	for i := 0; i < lineCount; i++ {
		lineID := fmt.Sprintf("line-%04d", i)
		lines[i] = LineTerm{
			LineID:             lineID,
			Unit:               "unit",
			ContractedQuantity: 10,
			ContractUnitPrice:  Money{MinorUnits: 1500, Currency: "USD"},
		}
		deliveries[i] = DeliveryRecord{
			DocumentID: fmt.Sprintf("del-%04d", i),
			LineID:     lineID,
			Unit:       "unit",
			Quantity:   10,
		}
		acceptances[i] = AcceptanceRecord{
			DocumentID: fmt.Sprintf("acc-%04d", i),
			LineID:     lineID,
			Unit:       "unit",
			Quantity:   10,
		}
		invLines[i] = InvoiceLine{
			LineID:    lineID,
			Unit:      "unit",
			Quantity:  10,
			UnitPrice: Money{MinorUnits: 1500, Currency: "USD"},
		}
		subtotal += 15000
	}
	tax := subtotal / 10
	return MultiLineInput{
		TransactionID:      "tx-bench-v2",
		AgreementVersionID: "agr-v2",
		RuleSetVersion:     RuleSetV2,
		EvaluatedAt:        time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
		Lines:              lines,
		Deliveries:         deliveries,
		Acceptances:        acceptances,
		Invoices: []InvoiceDocument{
			{
				DocumentID: "inv-bench-1",
				Lines:      invLines,
				Subtotal:   Money{MinorUnits: subtotal, Currency: "USD"},
				Tax:        Money{MinorUnits: tax, Currency: "USD"},
				Total:      Money{MinorUnits: subtotal + tax, Currency: "USD"},
			},
		},
	}
}

func BenchmarkReconcileMultiLine(b *testing.B) {
	for _, lineCount := range []int{10, 100, 500} {
		b.Run(fmt.Sprintf("lines=%d", lineCount), func(b *testing.B) {
			in := benchmarkMultiLineInput(lineCount)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ReconcileMultiLine(in); err != nil {
					b.Fatalf("ReconcileMultiLine() error = %v", err)
				}
			}
		})
	}
}

func BenchmarkReconcileAdjustments(b *testing.B) {
	usd, _ := money.ParseCurrency("USD")
	subtotal, _ := money.New(100000, usd)
	discountAmt, _ := money.New(5000, usd)
	taxAmt, _ := money.New(17100, usd)
	creditAmt, _ := money.New(2000, usd)
	debitAmt, _ := money.New(500, usd)
	netPayable, _ := money.New(110600, usd)

	taxRate, _ := BasisPoints(1800)
	discRate, _ := BasisPoints(500)

	in := AdjustmentInput{
		InvoiceID:       "inv-adj-1",
		KnownInvoiceIDs: []string{"inv-adj-1"},
		EvaluatedAt:     time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
		Subtotal:        subtotal,
		Tax:             taxAmt,
		DiscountAmount:  discountAmt,
		NetPayable:      netPayable,
		TaxRule: &TaxRule{
			Rate:         taxRate,
			RoundingMode: RoundingHalfEven,
		},
		Discount: &Discount{
			Kind:         DiscountRate,
			Order:        DiscountBeforeTax,
			Rate:         discRate,
			RoundingMode: RoundingHalfEven,
		},
		Adjustments: []Adjustment{
			{ID: "adj-1", Kind: AdjustmentCreditMemo, InvoiceID: "inv-adj-1", ReasonCode: "damaged", Amount: creditAmt},
			{ID: "adj-2", Kind: AdjustmentDebitMemo, InvoiceID: "inv-adj-1", ReasonCode: "freight", Amount: debitAmt},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ReconcileAdjustments(in); err != nil {
			b.Fatalf("ReconcileAdjustments() error = %v", err)
		}
	}
}

func BenchmarkRegistryReplay(b *testing.B) {
	usd, _ := money.ParseCurrency("USD")
	price, _ := money.New(2500, usd)
	subtotal, _ := money.New(250000, usd)
	tax, _ := money.New(25000, usd)
	total, _ := money.New(275000, usd)

	in := ReconciliationInput{
		TransactionID:      "tx-bench-replay",
		AgreementVersionID: "agr-v1",
		InvoiceID:          "inv-bench-1",
		RuleSetVersion:     RuleSetV1,
		EvaluatedAt:        time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
		Unit:               "unit",
		ContractedQuantity: 100,
		ContractUnitPrice:  price,
		DeliveredQuantity:  100,
		AcceptedQuantity:   100,
		InvoicedQuantity:   100,
		InvoicedUnitPrice:  price,
		InvoicedSubtotal:   subtotal,
		InvoicedTax:        tax,
		InvoicedTotal:      total,
	}
	payload, err := json.Marshal(in)
	if err != nil {
		b.Fatalf("json.Marshal() error = %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := released.Replay(payload); err != nil {
			b.Fatalf("Replay() error = %v", err)
		}
	}
}
