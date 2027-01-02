package settlement

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// ErrInvalidNetting indicates legs that cannot be netted bilaterally. Amount
// overflow is reported as money.ErrOverflow instead.
var ErrInvalidNetting = errors.New("settlement: invalid netting legs")

// NettingDirection states who pays the net amount of one currency.
type NettingDirection string

const (
	DirectionAPaysB  NettingDirection = "a_pays_b"
	DirectionBPaysA  NettingDirection = "b_pays_a"
	DirectionZeroNet NettingDirection = "zero_net"
)

// NettingLeg is one gross obligation of PayerOrgID to BeneficiaryOrgID, such as
// an approved invoice. A credit memo is a leg in the opposite direction.
type NettingLeg struct {
	ID               string      `json:"id"`
	PayerOrgID       string      `json:"payer_org_id"`
	BeneficiaryOrgID string      `json:"beneficiary_org_id"`
	Amount           money.Money `json:"amount"` // strictly positive
}

// CurrencyNetting is the netted position of the two organizations in one currency.
type CurrencyNetting struct {
	Currency  string           `json:"currency"`
	GrossAToB money.Money      `json:"gross_a_to_b"`
	GrossBToA money.Money      `json:"gross_b_to_a"`
	NetAmount money.Money      `json:"net_amount"` // never negative
	Direction NettingDirection `json:"direction"`
	LegIDs    []string         `json:"leg_ids"` // sorted
}

// NettingResult is the outcome of a bilateral netting run. OrgA is the
// organization ID that sorts first, so the result does not depend on the order
// of the input legs.
type NettingResult struct {
	OrgA       string            `json:"org_a"`
	OrgB       string            `json:"org_b"`
	Currencies []CurrencyNetting `json:"currencies"` // sorted by currency code
}

// ComputeBilateralNetting nets legs between exactly two organizations, one
// currency at a time. It never converts or combines currencies, and it keeps
// both gross totals and every contributing leg ID next to each net amount.
//
// IDs are trimmed of surrounding whitespace. The input slice is not modified.
func ComputeBilateralNetting(legs []NettingLeg) (NettingResult, error) {
	if len(legs) == 0 {
		return NettingResult{}, fmt.Errorf("%w: at least one leg is required", ErrInvalidNetting)
	}

	normalized := make([]NettingLeg, len(legs))
	seenIDs := make(map[string]bool, len(legs))
	orgs := make(map[string]bool, 2)
	for i, leg := range legs {
		leg.ID = strings.TrimSpace(leg.ID)
		leg.PayerOrgID = strings.TrimSpace(leg.PayerOrgID)
		leg.BeneficiaryOrgID = strings.TrimSpace(leg.BeneficiaryOrgID)
		switch {
		case leg.ID == "":
			return NettingResult{}, fmt.Errorf("%w: leg %d has no ID", ErrInvalidNetting, i)
		case seenIDs[leg.ID]:
			return NettingResult{}, fmt.Errorf("%w: duplicate leg ID %q", ErrInvalidNetting, leg.ID)
		case leg.PayerOrgID == "" || leg.BeneficiaryOrgID == "":
			return NettingResult{}, fmt.Errorf("%w: leg %q needs a payer and a beneficiary", ErrInvalidNetting, leg.ID)
		case leg.PayerOrgID == leg.BeneficiaryOrgID:
			return NettingResult{}, fmt.Errorf("%w: leg %q pays its own organization", ErrInvalidNetting, leg.ID)
		case !leg.Amount.Currency().IsValid():
			return NettingResult{}, fmt.Errorf("%w: leg %q: %w", ErrInvalidNetting, leg.ID, money.ErrInvalidCurrency)
		case leg.Amount.Amount() <= 0:
			return NettingResult{}, fmt.Errorf("%w: leg %q amount must be positive", ErrInvalidNetting, leg.ID)
		}
		seenIDs[leg.ID] = true
		orgs[leg.PayerOrgID] = true
		orgs[leg.BeneficiaryOrgID] = true
		normalized[i] = leg
	}
	if len(orgs) != 2 {
		return NettingResult{}, fmt.Errorf("%w: legs name %d organizations, want exactly 2", ErrInvalidNetting, len(orgs))
	}
	parties := slices.Sorted(maps.Keys(orgs))
	result := NettingResult{OrgA: parties[0], OrgB: parties[1]}

	buckets := make(map[string]*CurrencyNetting)
	for _, leg := range normalized {
		code := leg.Amount.Currency().Code()
		bucket := buckets[code]
		if bucket == nil {
			zero, err := money.New(0, leg.Amount.Currency())
			if err != nil {
				return NettingResult{}, fmt.Errorf("net %s: %w", code, err)
			}
			bucket = &CurrencyNetting{Currency: code, GrossAToB: zero, GrossBToA: zero}
			buckets[code] = bucket
		}
		gross := &bucket.GrossAToB
		if leg.PayerOrgID == result.OrgB {
			gross = &bucket.GrossBToA
		}
		sum, err := gross.Add(leg.Amount)
		if err != nil {
			return NettingResult{}, fmt.Errorf("gross %s total: %w", code, err)
		}
		*gross = sum
		bucket.LegIDs = append(bucket.LegIDs, leg.ID)
	}

	for _, code := range slices.Sorted(maps.Keys(buckets)) {
		bucket := buckets[code]
		// Both gross totals are non-negative, so neither step can overflow.
		difference, err := bucket.GrossAToB.Sub(bucket.GrossBToA)
		if err != nil {
			return NettingResult{}, fmt.Errorf("net %s: %w", code, err)
		}
		if bucket.NetAmount, err = difference.Abs(); err != nil {
			return NettingResult{}, fmt.Errorf("net %s: %w", code, err)
		}
		switch {
		case difference.IsZero():
			bucket.Direction = DirectionZeroNet
		case difference.IsNegative():
			bucket.Direction = DirectionBPaysA
		default:
			bucket.Direction = DirectionAPaysB
		}
		slices.Sort(bucket.LegIDs)
		result.Currencies = append(result.Currencies, *bucket)
	}
	return result, nil
}
