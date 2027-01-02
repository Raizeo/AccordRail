package agreement

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

var (
	ErrInvalidExecutionFact       = errors.New("invalid execution fact")
	ErrDuplicateExecutionFactID   = errors.New("duplicate execution fact ID")
	ErrComplianceQuantityOverflow = errors.New("compliance quantity overflow")
)

// DuplicateExecutionFactError identifies a duplicate observation. The entire
// evaluation fails rather than counting a retried delivery twice.
type DuplicateExecutionFactError struct {
	FactID string
}

func (e *DuplicateExecutionFactError) Error() string {
	return fmt.Sprintf("%s: %q", ErrDuplicateExecutionFactID, e.FactID)
}

func (e *DuplicateExecutionFactError) Unwrap() error { return ErrDuplicateExecutionFactID }

// ExecutionFact describes one observed delivery against an immutable agreement
// line. A line may have multiple distinct facts for partial deliveries.
// PaymentDays records an observed payment term, but is not evaluated by the
// delivery, price and quantity policy in this evaluator.
type ExecutionFact struct {
	ID                string
	LineID            string
	DeliveredAt       time.Time
	DeliveredQuantity int64
	UnitPrice         money.Money
	PaymentDays       int64
}

// ComplianceKind identifies a finding without relying on free-text messages.
type ComplianceKind string

const (
	ComplianceCompliant               ComplianceKind = "compliant"
	ComplianceUnknownLineItem         ComplianceKind = "unknown_line_item"
	ComplianceCurrencyMismatch        ComplianceKind = "currency_mismatch"
	CompliancePriceDrift              ComplianceKind = "price_drift"
	ComplianceLateDelivery            ComplianceKind = "late_delivery"
	ComplianceQuantityExceedsContract ComplianceKind = "quantity_exceeds_contract"
	ComplianceQuantityBelowContract   ComplianceKind = "quantity_below_contract"
)

// ComplianceFinding records the observed evidence for a specific violation.
// FactID identifies delivery/price findings. Quantity and compliant findings
// apply to the whole observed line and leave FactID empty. Amounts are exact
// minor units; PriceDeltaMinorUnits is only set for same-currency price drift.
type ComplianceFinding struct {
	LineID string
	Kind   ComplianceKind
	FactID string

	ContractQuantity  int64
	DeliveredQuantity int64

	ContractCurrency        string
	ObservedCurrency        string
	ContractPriceMinorUnits int64
	ObservedPriceMinorUnits int64
	PriceDeltaMinorUnits    int64

	DeliveryDeadline time.Time
	DeliveredAt      time.Time
}

// ComplianceReport describes only supplied observations, not unobserved
// obligations or the full lifecycle of an agreement.
type ComplianceReport struct {
	VersionNumber int64
	Findings      []ComplianceFinding
}

// EvaluateCompliance compares execution facts against the given agreement
// version without mutating it or the input. Quantity is summed per observed
// line before comparison, so split deliveries do not produce false shortfalls.
// Unobserved lines are not evaluated. Dates compare instants (not wall-clock
// representations), and a missing contract deadline disables the date check.
func EvaluateCompliance(v AgreementVersion, facts []ExecutionFact) (ComplianceReport, error) {
	terms := v.Terms()
	items := terms.LineItems()
	if v.VersionNumber() < 1 || v.EffectiveAt().IsZero() || !terms.Currency().IsValid() || len(items) == 0 {
		return ComplianceReport{}, ErrInvalidVersion
	}

	// Sort a copy so identical inputs in any order give identical findings and
	// deterministic validation errors, without changing the caller's slice.
	ordered := append([]ExecutionFact(nil), facts...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	for i, f := range ordered {
		if strings.TrimSpace(f.ID) == "" {
			return ComplianceReport{}, fmt.Errorf("%w: fact ID is required", ErrInvalidExecutionFact)
		}
		if i > 0 && f.ID == ordered[i-1].ID {
			return ComplianceReport{}, &DuplicateExecutionFactError{FactID: f.ID}
		}
	}

	lineByID := make(map[string]LineItem, len(items))
	for _, item := range items {
		lineByID[item.LineID()] = item
	}

	report := ComplianceReport{VersionNumber: v.VersionNumber(), Findings: make([]ComplianceFinding, 0)}
	totals := make(map[string]int64)
	hasViolation := make(map[string]bool)
	for _, f := range ordered {
		if strings.TrimSpace(f.LineID) == "" || f.DeliveredQuantity < 0 || f.PaymentDays < 0 ||
			!f.UnitPrice.Currency().IsValid() || f.UnitPrice.IsNegative() {
			return ComplianceReport{}, fmt.Errorf("%w: fact %q has invalid line, quantity, payment days or price", ErrInvalidExecutionFact, f.ID)
		}

		// IDs must match exactly: do not trim or fall back to a description.
		item, found := lineByID[f.LineID]
		if !found {
			report.Findings = append(report.Findings, ComplianceFinding{
				LineID: f.LineID, FactID: f.ID, Kind: ComplianceUnknownLineItem,
			})
			continue
		}

		if f.DeliveredQuantity > math.MaxInt64-totals[f.LineID] {
			return ComplianceReport{}, fmt.Errorf("%w: line %q", ErrComplianceQuantityOverflow, f.LineID)
		}
		totals[f.LineID] += f.DeliveredQuantity

		contractPrice := item.UnitPrice()
		observedPrice := f.UnitPrice
		priceFinding := ComplianceFinding{
			LineID: f.LineID, FactID: f.ID,
			ContractCurrency: contractPrice.Currency().Code(), ObservedCurrency: observedPrice.Currency().Code(),
			ContractPriceMinorUnits: contractPrice.Amount(), ObservedPriceMinorUnits: observedPrice.Amount(),
		}
		if contractPrice.Currency() != observedPrice.Currency() {
			priceFinding.Kind = ComplianceCurrencyMismatch
			report.Findings = append(report.Findings, priceFinding)
			hasViolation[f.LineID] = true
		} else {
			delta, err := observedPrice.Sub(contractPrice)
			if err != nil {
				return ComplianceReport{}, fmt.Errorf("fact %q price delta: %w", f.ID, err)
			}
			if !delta.IsZero() {
				priceFinding.Kind = CompliancePriceDrift
				priceFinding.PriceDeltaMinorUnits = delta.Amount()
				report.Findings = append(report.Findings, priceFinding)
				hasViolation[f.LineID] = true
			}
		}

		if deadline := item.DeliveryDeadline(); !deadline.IsZero() {
			if f.DeliveredAt.IsZero() {
				return ComplianceReport{}, fmt.Errorf("%w: fact %q requires a delivery time", ErrInvalidExecutionFact, f.ID)
			}
			if f.DeliveredAt.After(deadline) {
				report.Findings = append(report.Findings, ComplianceFinding{
					LineID: f.LineID, FactID: f.ID, Kind: ComplianceLateDelivery,
					DeliveryDeadline: deadline.UTC(), DeliveredAt: f.DeliveredAt.UTC(),
				})
				hasViolation[f.LineID] = true
			}
		}
	}

	for lineID, quantity := range totals {
		contract := lineByID[lineID].Quantity()
		finding := ComplianceFinding{LineID: lineID, ContractQuantity: contract, DeliveredQuantity: quantity}
		switch {
		case quantity > contract:
			finding.Kind = ComplianceQuantityExceedsContract
		case quantity < contract:
			finding.Kind = ComplianceQuantityBelowContract
		case !hasViolation[lineID]:
			finding.Kind = ComplianceCompliant
		default:
			continue
		}
		report.Findings = append(report.Findings, finding)
	}

	sort.Slice(report.Findings, func(i, j int) bool {
		a, b := report.Findings[i], report.Findings[j]
		if a.LineID != b.LineID {
			return a.LineID < b.LineID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.FactID < b.FactID
	})
	return report, nil
}
