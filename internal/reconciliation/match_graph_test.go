package reconciliation

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"
)

// canonicalMatchInput is the example in docs/product/product-brief.md section 4:
// 10,000 contracted, 9,800 delivered, 9,750 accepted and 10,000 invoiced, here
// with partial deliveries and a split invoice.
func canonicalMatchInput() MatchGraphInput {
	return MatchGraphInput{
		Lines: []LineTerm{{LineID: "L1", Unit: "pcs", ContractedQuantity: 10000}},
		Deliveries: []MatchDelivery{
			{ID: "D1", LineID: "L1", Unit: "pcs", Quantity: 6000},
			{ID: "D2", LineID: "L1", Unit: "pcs", Quantity: 3800},
		},
		Acceptances: []MatchAcceptance{
			{ID: "A1", DeliveryID: "D1", Unit: "pcs", Quantity: 6000},
			{ID: "A2", DeliveryID: "D2", Unit: "pcs", Quantity: 3750},
		},
		InvoiceLines: []MatchInvoiceLine{
			{ID: "IL1", InvoiceID: "INV1", LineID: "L1", Unit: "pcs", Quantity: 6000, AcceptanceIDs: []string{"A1"}},
			{ID: "IL2", InvoiceID: "INV2", LineID: "L1", Unit: "pcs", Quantity: 4000, AcceptanceIDs: []string{"A2"}},
		},
	}
}

func TestBuildMatchGraphCanonicalScenario(t *testing.T) {
	g, err := BuildMatchGraph(canonicalMatchInput())
	if err != nil {
		t.Fatal(err)
	}
	want := LineBalance{
		LineID: "L1", Unit: "pcs", Contracted: 10000, Delivered: 9800, Accepted: 9750, Invoiced: 10000,
		UnacceptedDelivered: 50, OverInvoiced: 250,
	}
	if len(g.Lines) != 1 || g.Lines[0] != want {
		t.Fatalf("lines = %+v, want %+v", g.Lines, want)
	}
	wantEdges := []MatchEdge{
		{NodeContractLine, "L1", NodeDelivery, "D1"},
		{NodeContractLine, "L1", NodeDelivery, "D2"},
		{NodeDelivery, "D1", NodeAcceptance, "A1"},
		{NodeDelivery, "D2", NodeAcceptance, "A2"},
		{NodeAcceptance, "A1", NodeInvoiceLine, "IL1"},
		{NodeAcceptance, "A2", NodeInvoiceLine, "IL2"},
	}
	if !slices.Equal(g.Edges, wantEdges) {
		t.Errorf("edges = %+v", g.Edges)
	}
	if len(g.Nodes) != 7 || len(g.Issues) != 0 ||
		len(g.OrphanDeliveries)+len(g.OrphanAcceptances)+len(g.OrphanInvoiceLines) != 0 {
		t.Errorf("graph = %+v", g)
	}
}

func TestBuildMatchGraphKeepsAndClassifiesUnlinkedRecords(t *testing.T) {
	g, err := BuildMatchGraph(MatchGraphInput{
		Lines: []LineTerm{
			{LineID: "L1", Unit: "pcs", ContractedQuantity: 10},
			{LineID: "L2", Unit: "kg", ContractedQuantity: 5},
		},
		Deliveries: []MatchDelivery{
			{ID: "D1", LineID: "L1", Unit: "pcs", Quantity: 10},
			{ID: "D-unknown-line", LineID: "L9", Unit: "pcs", Quantity: 1},
			{ID: "D-unit", LineID: "L1", Unit: "box", Quantity: 1},
		},
		Acceptances: []MatchAcceptance{
			{ID: "A1", DeliveryID: "D1", Unit: "pcs", Quantity: 8},
			{ID: "A-chain", DeliveryID: "D-unknown-line", Unit: "pcs", Quantity: 1},
			{ID: "A-unit", DeliveryID: "D1", Unit: "box", Quantity: 1},
			{ID: "A-noref", Unit: "pcs", Quantity: 1},
			{ID: "A-unknown", DeliveryID: "D9", Unit: "pcs", Quantity: 1},
		},
		InvoiceLines: []MatchInvoiceLine{
			{ID: "IL-ok", InvoiceID: "I", LineID: "L1", Unit: "pcs", Quantity: 3, AcceptanceIDs: []string{"A1", "A9"}},
			{ID: "IL-noref", InvoiceID: "I", LineID: "L1", Unit: "pcs", Quantity: 2},
			{ID: "IL-line", InvoiceID: "I", LineID: "L2", Unit: "kg", Quantity: 1, AcceptanceIDs: []string{"A1"}},
			{ID: "IL-unit", InvoiceID: "I", LineID: "L1", Unit: "box", Quantity: 1, AcceptanceIDs: []string{"A1"}},
			{ID: "IL-chain", InvoiceID: "I", LineID: "L1", Unit: "pcs", Quantity: 1, AcceptanceIDs: []string{"A-noref"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 2+3+5+5 {
		t.Errorf("nodes = %d, want every record", len(g.Nodes))
	}
	for name, got := range map[string]struct{ got, want []string }{
		"deliveries":    {g.OrphanDeliveries, []string{"D-unit", "D-unknown-line"}},
		"acceptances":   {g.OrphanAcceptances, []string{"A-chain", "A-noref", "A-unit", "A-unknown"}},
		"invoice lines": {g.OrphanInvoiceLines, []string{"IL-chain", "IL-line", "IL-noref", "IL-unit"}},
	} {
		if !slices.Equal(got.got, got.want) {
			t.Errorf("orphan %s = %v, want %v", name, got.got, got.want)
		}
	}
	wantIssues := []MatchIssue{
		{IssueUnitMismatch, NodeDelivery, "D-unit", "L1"},
		{IssueUnknownReference, NodeDelivery, "D-unknown-line", "L9"},
		{IssueMissingReference, NodeAcceptance, "A-noref", ""},
		{IssueUnitMismatch, NodeAcceptance, "A-unit", "D1"},
		{IssueUnknownReference, NodeAcceptance, "A-unknown", "D9"},
		{IssueLineMismatch, NodeInvoiceLine, "IL-line", "A1"},
		{IssueMissingReference, NodeInvoiceLine, "IL-noref", ""},
		{IssueUnknownReference, NodeInvoiceLine, "IL-ok", "A9"},
		{IssueUnitMismatch, NodeInvoiceLine, "IL-unit", "A1"},
		{IssueUnitMismatch, NodeInvoiceLine, "IL-unit", "L1"},
	}
	if !slices.Equal(g.Issues, wantIssues) {
		t.Errorf("issues = %+v", g.Issues)
	}
	// Mismatched and unbacked quantities: 10 delivered and 8 accepted on L1;
	// IL-ok, IL-noref and IL-chain are billed against it, IL-unit is not summed.
	l1 := LineBalance{LineID: "L1", Unit: "pcs", Contracted: 10, Delivered: 10, Accepted: 8, Invoiced: 6,
		UnacceptedDelivered: 2, UninvoicedAccepted: 2}
	l2 := LineBalance{LineID: "L2", Unit: "kg", Contracted: 5, Invoiced: 1, OverInvoiced: 1}
	if !slices.Equal(g.Lines, []LineBalance{l1, l2}) {
		t.Errorf("lines = %+v", g.Lines)
	}
}

func TestBuildMatchGraphJSONIgnoresInputOrder(t *testing.T) {
	encode := func(in MatchGraphInput) string {
		t.Helper()
		g, err := BuildMatchGraph(in)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(g)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	input := func() MatchGraphInput {
		in := canonicalMatchInput()
		in.Lines = append(in.Lines, LineTerm{LineID: "L0", Unit: "kg", ContractedQuantity: 1})
		in.Deliveries = append(in.Deliveries, MatchDelivery{ID: "D0", LineID: "L9", Unit: "kg", Quantity: 1})
		in.Acceptances = append(in.Acceptances, MatchAcceptance{ID: "A0", Unit: "kg", Quantity: 1})
		in.InvoiceLines = append(in.InvoiceLines,
			MatchInvoiceLine{ID: "IL0", InvoiceID: "I", LineID: "L1", Unit: "pcs", Quantity: 1,
				AcceptanceIDs: []string{"A2", "A1", "A7", "A6"}})
		return in
	}
	want := encode(input())
	reversed := input()
	slices.Reverse(reversed.Lines)
	slices.Reverse(reversed.Deliveries)
	slices.Reverse(reversed.Acceptances)
	slices.Reverse(reversed.InvoiceLines)
	slices.Reverse(reversed.InvoiceLines[0].AcceptanceIDs)
	if got := encode(reversed); got != want {
		t.Fatalf("JSON depends on input order:\n%s\n%s", got, want)
	}
}

func TestBuildMatchGraphEmptyAndZero(t *testing.T) {
	g, err := BuildMatchGraph(MatchGraphInput{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"nodes":[],"edges":[],"lines":[],"orphan_deliveries":[],"orphan_acceptances":[],"orphan_invoice_lines":[],"issues":[]}`
	if string(data) != want {
		t.Errorf("empty graph = %s", data)
	}

	g, err = BuildMatchGraph(MatchGraphInput{
		Lines:      []LineTerm{{LineID: "L1", Unit: "pcs"}},
		Deliveries: []MatchDelivery{{ID: "D1", LineID: "L1", Unit: "pcs"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Edges) != 1 || g.Lines[0] != (LineBalance{LineID: "L1", Unit: "pcs"}) {
		t.Errorf("zero quantities = %+v", g)
	}
}

func TestBuildMatchGraphErrors(t *testing.T) {
	cases := map[string]struct {
		change func(*MatchGraphInput)
		want   error
	}{
		"duplicate line": {func(in *MatchGraphInput) { in.Lines = append(in.Lines, in.Lines[0]) }, ErrDuplicateLine},
		"duplicate delivery": {func(in *MatchGraphInput) { in.Deliveries = append(in.Deliveries, in.Deliveries[0]) },
			ErrDuplicateDocument},
		"duplicate acceptance": {func(in *MatchGraphInput) { in.Acceptances = append(in.Acceptances, in.Acceptances[0]) },
			ErrDuplicateDocument},
		"duplicate invoice line": {func(in *MatchGraphInput) { in.InvoiceLines = append(in.InvoiceLines, in.InvoiceLines[0]) },
			ErrDuplicateLine},
		"blank ID":   {func(in *MatchGraphInput) { in.Deliveries[0].ID = " " }, ErrInvalidInput},
		"blank unit": {func(in *MatchGraphInput) { in.Acceptances[0].Unit = "" }, ErrInvalidInput},
		"repeated reference": {func(in *MatchGraphInput) { in.InvoiceLines[0].AcceptanceIDs = []string{"A1", "A1"} },
			ErrInvalidInput},
		"negative":           {func(in *MatchGraphInput) { in.InvoiceLines[0].Quantity = -1 }, ErrNegativeValue},
		"delivered overflow": {func(in *MatchGraphInput) { in.Deliveries[0].Quantity = math.MaxInt64 }, ErrOverflow},
		"accepted overflow":  {func(in *MatchGraphInput) { in.Acceptances[0].Quantity = math.MaxInt64 }, ErrOverflow},
		"invoiced overflow":  {func(in *MatchGraphInput) { in.InvoiceLines[0].Quantity = math.MaxInt64 }, ErrOverflow},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := canonicalMatchInput()
			tc.change(&in)
			if _, err := BuildMatchGraph(in); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}
