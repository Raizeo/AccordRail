package reconciliation

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The match graph explains lineage: which deliveries and acceptances back each
// invoice line. It links only what the records themselves reference and never
// allocates quantities by guesswork, for example first-in first-out.

// MatchDelivery is one delivery note line, made against a contract line.
type MatchDelivery struct {
	ID       string `json:"id"`
	LineID   string `json:"line_id"`
	Unit     string `json:"unit"`
	Quantity int64  `json:"quantity"`
}

// MatchAcceptance is one acceptance receipt line for a delivery. Its contract
// line is the delivery's.
type MatchAcceptance struct {
	ID         string `json:"id"`
	DeliveryID string `json:"delivery_id"`
	Unit       string `json:"unit"`
	Quantity   int64  `json:"quantity"`
}

// MatchInvoiceLine is one billed line and the acceptances it says it bills.
type MatchInvoiceLine struct {
	ID            string   `json:"id"` // unique across all invoices
	InvoiceID     string   `json:"invoice_id"`
	LineID        string   `json:"line_id"`
	Unit          string   `json:"unit"`
	Quantity      int64    `json:"quantity"`
	AcceptanceIDs []string `json:"acceptance_ids,omitempty"`
}

// MatchGraphInput holds the records to link. From each contract line only the
// ID, unit and contracted quantity are used; the graph compares no prices.
type MatchGraphInput struct {
	Lines        []LineTerm         `json:"lines"`
	Deliveries   []MatchDelivery    `json:"deliveries,omitempty"`
	Acceptances  []MatchAcceptance  `json:"acceptances,omitempty"`
	InvoiceLines []MatchInvoiceLine `json:"invoice_lines,omitempty"`
}

// MatchNodeType names the kind of record a node stands for.
type MatchNodeType string

const (
	NodeContractLine MatchNodeType = "contract_line"
	NodeDelivery     MatchNodeType = "delivery"
	NodeAcceptance   MatchNodeType = "acceptance"
	NodeInvoiceLine  MatchNodeType = "invoice_line"
)

// nodeOrder is the order of node types along the chain.
var nodeOrder = map[MatchNodeType]int{
	NodeContractLine: 0,
	NodeDelivery:     1,
	NodeAcceptance:   2,
	NodeInvoiceLine:  3,
}

// MatchNode is one record. A node is identified by its type and ID.
type MatchNode struct {
	Type      MatchNodeType `json:"type"`
	ID        string        `json:"id"`
	LineID    string        `json:"line_id,omitempty"` // empty if it cannot be known
	InvoiceID string        `json:"invoice_id,omitempty"`
	Unit      string        `json:"unit"`
	Quantity  int64         `json:"quantity"`
}

// MatchEdge points from a record to the record that follows it in the chain
// contract_line, delivery, acceptance, invoice_line.
type MatchEdge struct {
	FromType MatchNodeType `json:"from_type"`
	FromID   string        `json:"from_id"`
	ToType   MatchNodeType `json:"to_type"`
	ToID     string        `json:"to_id"`
}

// MatchIssueKind says why a record or one of its references was not linked.
type MatchIssueKind string

const (
	// IssueUnknownReference means the referenced record is not in the input.
	IssueUnknownReference MatchIssueKind = "unknown_reference"
	// IssueMissingReference means the record references nothing.
	IssueMissingReference MatchIssueKind = "missing_reference"
	// IssueUnitMismatch means the unit differs from the contract line's or
	// the referenced record's, so the quantities were not combined.
	IssueUnitMismatch MatchIssueKind = "unit_mismatch"
	// IssueLineMismatch means an invoice line references an acceptance of a
	// different contract line.
	IssueLineMismatch MatchIssueKind = "line_mismatch"
)

// MatchIssue is one record, or one reference, that could not be linked.
type MatchIssue struct {
	Kind     MatchIssueKind `json:"kind"`
	NodeType MatchNodeType  `json:"node_type"`
	NodeID   string         `json:"node_id"`
	RefID    string         `json:"ref_id,omitempty"`
}

// LineBalance totals one contract line in its unit. A record counts only if its
// unit matches the line. Deliveries need a known line, acceptances a link to
// such a delivery, and invoice lines a known line, whether backed or not.
type LineBalance struct {
	LineID              string `json:"line_id"`
	Unit                string `json:"unit"`
	Contracted          int64  `json:"contracted"`
	Delivered           int64  `json:"delivered"`
	Accepted            int64  `json:"accepted"`
	Invoiced            int64  `json:"invoiced"`
	UnacceptedDelivered int64  `json:"unaccepted_delivered"` // delivered beyond accepted
	UninvoicedAccepted  int64  `json:"uninvoiced_accepted"`  // accepted beyond invoiced
	OverInvoiced        int64  `json:"over_invoiced"`        // invoiced beyond accepted
}

// MatchGraph is the result of BuildMatchGraph. Every input record has a node.
// A record is an orphan when no unbroken chain of edges leads to it from a
// contract line. All slices are sorted and never nil, so its JSON encoding does
// not depend on the order of the input.
type MatchGraph struct {
	Nodes              []MatchNode   `json:"nodes"`
	Edges              []MatchEdge   `json:"edges"`
	Lines              []LineBalance `json:"lines"`
	OrphanDeliveries   []string      `json:"orphan_deliveries"`
	OrphanAcceptances  []string      `json:"orphan_acceptances"`
	OrphanInvoiceLines []string      `json:"orphan_invoice_lines"`
	Issues             []MatchIssue  `json:"issues"`
}

// BuildMatchGraph links contract lines, deliveries, acceptances and invoice
// lines. Records that cannot be linked are kept and reported, not rejected.
// It returns an error for a blank or duplicate ID, a blank unit, a repeated
// acceptance reference, a negative quantity or an overflowing total. IDs and
// units are compared exactly.
func BuildMatchGraph(in MatchGraphInput) (MatchGraph, error) {
	if err := validateMatchGraph(in); err != nil {
		return MatchGraph{}, err
	}

	g := MatchGraph{
		Nodes:              []MatchNode{},
		Edges:              []MatchEdge{},
		Lines:              []LineBalance{},
		OrphanDeliveries:   []string{},
		OrphanAcceptances:  []string{},
		OrphanInvoiceLines: []string{},
		Issues:             []MatchIssue{},
	}
	link := func(fromType MatchNodeType, fromID string, toType MatchNodeType, toID string) {
		g.Edges = append(g.Edges, MatchEdge{FromType: fromType, FromID: fromID, ToType: toType, ToID: toID})
	}
	report := func(kind MatchIssueKind, nodeType MatchNodeType, nodeID, refID string) {
		g.Issues = append(g.Issues, MatchIssue{Kind: kind, NodeType: nodeType, NodeID: nodeID, RefID: refID})
	}
	count := func(total *int64, quantity int64, lineID string) error {
		sum, err := add(*total, quantity)
		if err != nil {
			return fmt.Errorf("total for line %q: %w", lineID, err)
		}
		*total = sum
		return nil
	}

	balances := make(map[string]*LineBalance, len(in.Lines))
	for _, l := range in.Lines {
		balances[l.LineID] = &LineBalance{LineID: l.LineID, Unit: l.Unit, Contracted: l.ContractedQuantity}
		g.Nodes = append(g.Nodes, MatchNode{
			Type: NodeContractLine, ID: l.LineID, LineID: l.LineID, Unit: l.Unit, Quantity: l.ContractedQuantity,
		})
	}

	deliveries := make(map[string]MatchDelivery, len(in.Deliveries))
	backedDelivery := make(map[string]bool, len(in.Deliveries))
	for _, d := range in.Deliveries {
		deliveries[d.ID] = d
		g.Nodes = append(g.Nodes, MatchNode{
			Type: NodeDelivery, ID: d.ID, LineID: d.LineID, Unit: d.Unit, Quantity: d.Quantity,
		})
		switch b := balances[d.LineID]; {
		case b == nil:
			report(IssueUnknownReference, NodeDelivery, d.ID, d.LineID)
		case d.Unit != b.Unit:
			report(IssueUnitMismatch, NodeDelivery, d.ID, d.LineID)
		default:
			link(NodeContractLine, d.LineID, NodeDelivery, d.ID)
			backedDelivery[d.ID] = true
			if err := count(&b.Delivered, d.Quantity, d.LineID); err != nil {
				return MatchGraph{}, err
			}
		}
	}

	acceptances := make(map[string]MatchNode, len(in.Acceptances))
	backedAcceptance := make(map[string]bool, len(in.Acceptances))
	for _, a := range in.Acceptances {
		node := MatchNode{Type: NodeAcceptance, ID: a.ID, Unit: a.Unit, Quantity: a.Quantity}
		d, known := deliveries[a.DeliveryID]
		node.LineID = d.LineID
		switch {
		case a.DeliveryID == "":
			report(IssueMissingReference, NodeAcceptance, a.ID, "")
		case !known:
			report(IssueUnknownReference, NodeAcceptance, a.ID, a.DeliveryID)
		case a.Unit != d.Unit:
			report(IssueUnitMismatch, NodeAcceptance, a.ID, a.DeliveryID)
		default:
			link(NodeDelivery, a.DeliveryID, NodeAcceptance, a.ID)
			if backedDelivery[d.ID] {
				backedAcceptance[a.ID] = true
				if err := count(&balances[d.LineID].Accepted, a.Quantity, d.LineID); err != nil {
					return MatchGraph{}, err
				}
			}
		}
		acceptances[a.ID] = node
		g.Nodes = append(g.Nodes, node)
	}

	for _, il := range in.InvoiceLines {
		g.Nodes = append(g.Nodes, MatchNode{
			Type: NodeInvoiceLine, ID: il.ID, LineID: il.LineID, InvoiceID: il.InvoiceID, Unit: il.Unit, Quantity: il.Quantity,
		})
		switch b := balances[il.LineID]; {
		case b == nil:
			report(IssueUnknownReference, NodeInvoiceLine, il.ID, il.LineID)
		case il.Unit != b.Unit:
			report(IssueUnitMismatch, NodeInvoiceLine, il.ID, il.LineID)
		default:
			if err := count(&b.Invoiced, il.Quantity, il.LineID); err != nil {
				return MatchGraph{}, err
			}
		}

		if len(il.AcceptanceIDs) == 0 {
			report(IssueMissingReference, NodeInvoiceLine, il.ID, "")
		}
		backed := false
		for _, id := range il.AcceptanceIDs {
			a, known := acceptances[id]
			switch {
			case !known:
				report(IssueUnknownReference, NodeInvoiceLine, il.ID, id)
			// An acceptance with no known line is already reported as such.
			case a.LineID != "" && a.LineID != il.LineID:
				report(IssueLineMismatch, NodeInvoiceLine, il.ID, id)
			case a.Unit != il.Unit:
				report(IssueUnitMismatch, NodeInvoiceLine, il.ID, id)
			default:
				link(NodeAcceptance, id, NodeInvoiceLine, il.ID)
				backed = backed || backedAcceptance[id]
			}
		}
		if !backed {
			g.OrphanInvoiceLines = append(g.OrphanInvoiceLines, il.ID)
		}
	}

	for _, d := range in.Deliveries {
		if !backedDelivery[d.ID] {
			g.OrphanDeliveries = append(g.OrphanDeliveries, d.ID)
		}
	}
	for _, a := range in.Acceptances {
		if !backedAcceptance[a.ID] {
			g.OrphanAcceptances = append(g.OrphanAcceptances, a.ID)
		}
	}

	for _, id := range slices.Sorted(maps.Keys(balances)) {
		b := *balances[id]
		// All totals are non-negative, so these differences cannot overflow.
		b.UnacceptedDelivered = max(b.Delivered-b.Accepted, 0)
		b.UninvoicedAccepted = max(b.Accepted-b.Invoiced, 0)
		b.OverInvoiced = max(b.Invoiced-b.Accepted, 0)
		g.Lines = append(g.Lines, b)
	}

	slices.SortFunc(g.Nodes, func(a, b MatchNode) int {
		return cmp.Or(cmp.Compare(nodeOrder[a.Type], nodeOrder[b.Type]), strings.Compare(a.ID, b.ID))
	})
	slices.SortFunc(g.Edges, func(a, b MatchEdge) int {
		return cmp.Or(
			cmp.Compare(nodeOrder[a.FromType], nodeOrder[b.FromType]),
			strings.Compare(a.FromID, b.FromID),
			strings.Compare(a.ToID, b.ToID),
		)
	})
	slices.SortFunc(g.Issues, func(a, b MatchIssue) int {
		return cmp.Or(
			cmp.Compare(nodeOrder[a.NodeType], nodeOrder[b.NodeType]),
			strings.Compare(a.NodeID, b.NodeID),
			strings.Compare(a.RefID, b.RefID),
			cmp.Compare(a.Kind, b.Kind),
		)
	})
	slices.Sort(g.OrphanDeliveries)
	slices.Sort(g.OrphanAcceptances)
	slices.Sort(g.OrphanInvoiceLines)
	return g, nil
}

func validateMatchGraph(in MatchGraphInput) error {
	// check validates the fields every record has.
	check := func(seen map[string]bool, duplicate error, nodeType MatchNodeType, id, unit string, quantity int64) error {
		switch {
		case strings.TrimSpace(id) == "":
			return fmt.Errorf("%w: %s ID is required", ErrInvalidInput, nodeType)
		case seen[id]:
			return fmt.Errorf("%w: %s %q", duplicate, nodeType, id)
		case strings.TrimSpace(unit) == "":
			return fmt.Errorf("%w: unit is required for %s %q", ErrInvalidInput, nodeType, id)
		case quantity < 0:
			return fmt.Errorf("%w: quantity for %s %q", ErrNegativeValue, nodeType, id)
		}
		seen[id] = true
		return nil
	}

	seen := make(map[string]bool)
	for _, l := range in.Lines {
		if err := check(seen, ErrDuplicateLine, NodeContractLine, l.LineID, l.Unit, l.ContractedQuantity); err != nil {
			return err
		}
	}
	seen = make(map[string]bool)
	for _, d := range in.Deliveries {
		if err := check(seen, ErrDuplicateDocument, NodeDelivery, d.ID, d.Unit, d.Quantity); err != nil {
			return err
		}
	}
	seen = make(map[string]bool)
	for _, a := range in.Acceptances {
		if err := check(seen, ErrDuplicateDocument, NodeAcceptance, a.ID, a.Unit, a.Quantity); err != nil {
			return err
		}
	}
	seen = make(map[string]bool)
	for _, il := range in.InvoiceLines {
		if err := check(seen, ErrDuplicateLine, NodeInvoiceLine, il.ID, il.Unit, il.Quantity); err != nil {
			return err
		}
		refs := make(map[string]bool, len(il.AcceptanceIDs))
		for _, id := range il.AcceptanceIDs {
			if strings.TrimSpace(id) == "" || refs[id] {
				return fmt.Errorf("%w: invoice_line %q has a blank or repeated acceptance ID", ErrInvalidInput, il.ID)
			}
			refs[id] = true
		}
	}
	return nil
}
