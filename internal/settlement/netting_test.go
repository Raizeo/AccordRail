package settlement

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/Raizeo/AccordRail/internal/platform/money"
)

func nettingLeg(t *testing.T, id, payer, beneficiary string, amount int64, code string) NettingLeg {
	t.Helper()
	currency, err := money.ParseCurrency(code)
	if err != nil {
		t.Fatal(err)
	}
	m, err := money.New(amount, currency)
	if err != nil {
		t.Fatal(err)
	}
	return NettingLeg{ID: id, PayerOrgID: payer, BeneficiaryOrgID: beneficiary, Amount: m}
}

func TestComputeBilateralNetting(t *testing.T) {
	legs := []NettingLeg{
		nettingLeg(t, "inv-3", "org-b", "org-a", 400, "USD"),
		nettingLeg(t, "inv-1", "org-a", "org-b", 1000, "USD"),
		nettingLeg(t, "inv-2", "org-a", "org-b", 500, "USD"),
		nettingLeg(t, "eur-2", "org-b", "org-a", 900, "EUR"),
		nettingLeg(t, "eur-1", "org-a", "org-b", 200, "EUR"),
		nettingLeg(t, "inr-1", "org-a", "org-b", 750, "INR"),
		nettingLeg(t, "inr-2", "org-b", "org-a", 750, "INR"),
	}
	got, err := ComputeBilateralNetting(legs)
	if err != nil {
		t.Fatal(err)
	}
	if got.OrgA != "org-a" || got.OrgB != "org-b" {
		t.Fatalf("parties = %q, %q", got.OrgA, got.OrgB)
	}
	want := []struct {
		currency       string
		aToB, bToA     int64
		net            int64
		direction      NettingDirection
		contributingID []string
	}{
		{"EUR", 200, 900, 700, DirectionBPaysA, []string{"eur-1", "eur-2"}},
		{"INR", 750, 750, 0, DirectionZeroNet, []string{"inr-1", "inr-2"}},
		{"USD", 1500, 400, 1100, DirectionAPaysB, []string{"inv-1", "inv-2", "inv-3"}},
	}
	if len(got.Currencies) != len(want) {
		t.Fatalf("currencies = %d, want %d", len(got.Currencies), len(want))
	}
	for i, w := range want {
		c := got.Currencies[i]
		if c.Currency != w.currency || c.GrossAToB.Amount() != w.aToB || c.GrossBToA.Amount() != w.bToA ||
			c.NetAmount.Amount() != w.net || c.Direction != w.direction || !slices.Equal(c.LegIDs, w.contributingID) {
			t.Errorf("currency %d = %+v, want %+v", i, c, w)
		}
		if c.NetAmount.Currency().Code() != w.currency {
			t.Errorf("net currency = %s, want %s", c.NetAmount.Currency().Code(), w.currency)
		}
	}
}

func TestComputeBilateralNettingIsPermutationInvariant(t *testing.T) {
	legs := []NettingLeg{
		nettingLeg(t, "1", "org-b", "org-a", 40, "USD"),
		nettingLeg(t, "2", "org-a", "org-b", 100, "USD"),
		nettingLeg(t, "3", "org-b", "org-a", 7, "JPY"),
		nettingLeg(t, "4", "org-a", "org-b", 5, "EUR"),
	}
	original := slices.Clone(legs)
	var want []byte
	var permute func(k int)
	permute = func(k int) {
		if k == len(legs) {
			result, err := ComputeBilateralNetting(legs)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if want == nil {
				want = got
			} else if string(got) != string(want) {
				t.Fatalf("result depends on input order:\n%s\n%s", got, want)
			}
			return
		}
		for i := k; i < len(legs); i++ {
			legs[k], legs[i] = legs[i], legs[k]
			permute(k + 1)
			legs[k], legs[i] = legs[i], legs[k]
		}
	}
	permute(0)
	if !slices.Equal(legs, original) {
		t.Fatal("input legs were modified")
	}
}

func TestComputeBilateralNettingRejects(t *testing.T) {
	valid := nettingLeg(t, "1", "org-a", "org-b", 10, "USD")
	cases := map[string]struct {
		legs []NettingLeg
		want error
	}{
		"empty":     {nil, ErrInvalidNetting},
		"blank ID":  {[]NettingLeg{nettingLeg(t, " ", "org-a", "org-b", 1, "USD")}, ErrInvalidNetting},
		"blank org": {[]NettingLeg{nettingLeg(t, "1", "org-a", " ", 1, "USD")}, ErrInvalidNetting},
		"duplicate ID": {[]NettingLeg{valid, nettingLeg(t, " 1 ", "org-b", "org-a", 1, "EUR")},
			ErrInvalidNetting},
		"self leg":         {[]NettingLeg{valid, nettingLeg(t, "2", "org-a", "org-a", 1, "USD")}, ErrInvalidNetting},
		"third party":      {[]NettingLeg{valid, nettingLeg(t, "2", "org-a", "org-c", 1, "USD")}, ErrInvalidNetting},
		"zero amount":      {[]NettingLeg{nettingLeg(t, "1", "org-a", "org-b", 0, "USD")}, ErrInvalidNetting},
		"negative amount":  {[]NettingLeg{nettingLeg(t, "1", "org-a", "org-b", -1, "USD")}, ErrInvalidNetting},
		"missing currency": {[]NettingLeg{{ID: "1", PayerOrgID: "org-a", BeneficiaryOrgID: "org-b"}}, money.ErrInvalidCurrency},
		"overflow": {[]NettingLeg{
			nettingLeg(t, "1", "org-a", "org-b", math.MaxInt64, "USD"),
			nettingLeg(t, "2", "org-a", "org-b", 1, "USD"),
		}, money.ErrOverflow},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ComputeBilateralNetting(tc.legs); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestComputeBilateralNettingAtMaxInt64(t *testing.T) {
	got, err := ComputeBilateralNetting([]NettingLeg{
		nettingLeg(t, "1", "org-a", "org-b", 1, "USD"),
		nettingLeg(t, "2", "org-b", "org-a", math.MaxInt64, "USD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := got.Currencies[0]
	if c.NetAmount.Amount() != math.MaxInt64-1 || c.Direction != DirectionBPaysA {
		t.Fatalf("got %+v", c)
	}
}
