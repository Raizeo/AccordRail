package obligation

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func testMilestone(id string, status MilestoneStatus) Milestone {
	return Milestone{id: id, status: status}
}

func TestValidateDependencyGraphEmpty(t *testing.T) {
	order, err := ValidateDependencyGraph(nil, nil)
	if err != nil {
		t.Fatalf("ValidateDependencyGraph(nil, nil) error = %v", err)
	}
	if len(order) != 0 {
		t.Fatalf("order = %v, want empty", order)
	}
}

func TestValidateDependencyGraphDiamondAndLexicographicOrder(t *testing.T) {
	milestones := []Milestone{
		testMilestone("d", MilestonePending),
		testMilestone("c", MilestonePending),
		testMilestone("b", MilestonePending),
		testMilestone("a", MilestonePending),
	}
	edges := []MilestoneEdge{
		{FromMilestoneID: "a", ToMilestoneID: "c"},
		{FromMilestoneID: "a", ToMilestoneID: "b"},
		{FromMilestoneID: "c", ToMilestoneID: "d"},
		{FromMilestoneID: "b", ToMilestoneID: "d"},
	}

	order, err := ValidateDependencyGraph(milestones, edges)
	if err != nil {
		t.Fatalf("ValidateDependencyGraph() error = %v", err)
	}
	want := []string{"a", "b", "c", "d"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestValidateDependencyGraphDisconnectedComponents(t *testing.T) {
	milestones := []Milestone{
		testMilestone("m-4", MilestonePending),
		testMilestone("m-2", MilestonePending),
		testMilestone("m-1", MilestonePending),
		testMilestone("m-3", MilestonePending),
	}
	edges := []MilestoneEdge{
		{FromMilestoneID: "m-2", ToMilestoneID: "m-4"},
		{FromMilestoneID: "m-1", ToMilestoneID: "m-3"},
	}

	order, err := ValidateDependencyGraph(milestones, edges)
	if err != nil {
		t.Fatalf("ValidateDependencyGraph() error = %v", err)
	}
	want := []string{"m-1", "m-2", "m-3", "m-4"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestValidateDependencyGraphErrors(t *testing.T) {
	base := []Milestone{
		testMilestone("a", MilestonePending),
		testMilestone("b", MilestonePending),
		testMilestone("c", MilestonePending),
	}

	cases := []struct {
		name        string
		milestones  []Milestone
		edges       []MilestoneEdge
		wantErr     error
		wantContain string
	}{
		{
			name:        "self loop",
			milestones:  base,
			edges:       []MilestoneEdge{{FromMilestoneID: "a", ToMilestoneID: "a"}},
			wantErr:     ErrMilestoneCycle,
			wantContain: "a -> a",
		},
		{
			name:       "two node cycle",
			milestones: base,
			edges: []MilestoneEdge{
				{FromMilestoneID: "a", ToMilestoneID: "b"},
				{FromMilestoneID: "b", ToMilestoneID: "a"},
			},
			wantErr:     ErrMilestoneCycle,
			wantContain: "a -> b -> a",
		},
		{
			name:       "three node cycle",
			milestones: base,
			edges: []MilestoneEdge{
				{FromMilestoneID: "a", ToMilestoneID: "b"},
				{FromMilestoneID: "b", ToMilestoneID: "c"},
				{FromMilestoneID: "c", ToMilestoneID: "a"},
			},
			wantErr:     ErrMilestoneCycle,
			wantContain: "a -> b -> c -> a",
		},
		{
			name:       "unknown from node",
			milestones: base,
			edges:      []MilestoneEdge{{FromMilestoneID: "missing", ToMilestoneID: "a"}},
			wantErr:    ErrUnknownMilestoneID,
		},
		{
			name:       "unknown to node",
			milestones: base,
			edges:      []MilestoneEdge{{FromMilestoneID: "a", ToMilestoneID: "missing"}},
			wantErr:    ErrUnknownMilestoneID,
		},
		{
			name:       "duplicate edge",
			milestones: base,
			edges: []MilestoneEdge{
				{FromMilestoneID: "a", ToMilestoneID: "b"},
				{FromMilestoneID: "a", ToMilestoneID: "b"},
			},
			wantErr: ErrDuplicateMilestoneEdge,
		},
		{
			name:       "empty edge endpoint",
			milestones: base,
			edges:      []MilestoneEdge{{FromMilestoneID: " ", ToMilestoneID: "b"}},
			wantErr:    ErrInvalidMilestoneEdge,
		},
		{
			name: "duplicate milestone ID",
			milestones: []Milestone{
				testMilestone("dup", MilestonePending),
				testMilestone("dup", MilestonePending),
			},
			wantErr: ErrDuplicateMilestoneID,
		},
		{
			name:       "empty milestone ID",
			milestones: []Milestone{testMilestone(" ", MilestonePending)},
			wantErr:    ErrInvalidMilestone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateDependencyGraph(tc.milestones, tc.edges)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantContain != "" && !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantContain)
			}
		})
	}
}

func TestReadyMilestonesProgression(t *testing.T) {
	edges := []MilestoneEdge{
		{FromMilestoneID: "freight", ToMilestoneID: "inspect"},
		{FromMilestoneID: "cert", ToMilestoneID: "inspect"},
		{FromMilestoneID: "inspect", ToMilestoneID: "payout"},
	}

	step1 := []Milestone{
		testMilestone("payout", MilestonePending),
		testMilestone("inspect", MilestonePending),
		testMilestone("freight", MilestonePending),
		testMilestone("cert", MilestonePending),
	}
	got, err := ReadyMilestones(step1, edges)
	if err != nil {
		t.Fatalf("step1 error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{"cert", "freight"}) {
		t.Fatalf("step1 ready = %v, want [cert freight]", got)
	}

	// Only one prerequisite completed -> inspect remains blocked.
	step2 := []Milestone{
		testMilestone("payout", MilestonePending),
		testMilestone("inspect", MilestonePending),
		testMilestone("freight", MilestoneCompleted),
		testMilestone("cert", MilestonePending),
	}
	got, err = ReadyMilestones(step2, edges)
	if err != nil {
		t.Fatalf("step2 error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{"cert"}) {
		t.Fatalf("step2 ready = %v, want [cert]", got)
	}

	// Cancelled prerequisite does not satisfy completion.
	stepCancelled := []Milestone{
		testMilestone("payout", MilestonePending),
		testMilestone("inspect", MilestonePending),
		testMilestone("freight", MilestoneCompleted),
		testMilestone("cert", MilestoneCancelled),
	}
	got, err = ReadyMilestones(stepCancelled, edges)
	if err != nil {
		t.Fatalf("stepCancelled error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("stepCancelled ready = %v, want empty", got)
	}

	// Both prerequisites completed -> inspect becomes ready.
	step3 := []Milestone{
		testMilestone("payout", MilestonePending),
		testMilestone("inspect", MilestonePending),
		testMilestone("freight", MilestoneCompleted),
		testMilestone("cert", MilestoneCompleted),
	}
	got, err = ReadyMilestones(step3, edges)
	if err != nil {
		t.Fatalf("step3 error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{"inspect"}) {
		t.Fatalf("step3 ready = %v, want [inspect]", got)
	}
}

func TestBlockedDownstreamPropagation(t *testing.T) {
	edges := []MilestoneEdge{
		{FromMilestoneID: "a", ToMilestoneID: "c"},
		{FromMilestoneID: "a", ToMilestoneID: "b"},
		{FromMilestoneID: "b", ToMilestoneID: "d"},
		{FromMilestoneID: "c", ToMilestoneID: "d"},
		{FromMilestoneID: "d", ToMilestoneID: "e"},
		{FromMilestoneID: "x", ToMilestoneID: "y"},
	}

	blocked, err := BlockedDownstream("a", edges)
	if err != nil {
		t.Fatalf("BlockedDownstream(a) error = %v", err)
	}
	want := []string{"b", "c", "d", "e"}
	if !reflect.DeepEqual(blocked, want) {
		t.Fatalf("blocked = %v, want %v", blocked, want)
	}

	leaf, err := BlockedDownstream("e", edges)
	if err != nil {
		t.Fatalf("BlockedDownstream(e) error = %v", err)
	}
	if len(leaf) != 0 {
		t.Fatalf("leaf blocked = %v, want empty", leaf)
	}

	if _, err := BlockedDownstream(" ", edges); !errors.Is(err, ErrInvalidMilestone) {
		t.Fatalf("empty root error = %v, want %v", err, ErrInvalidMilestone)
	}
}

func TestValidateDependencyGraphDeepChain5000(t *testing.T) {
	const n = 5000
	milestones := make([]Milestone, n)
	edges := make([]MilestoneEdge, 0, n)
	for i := 0; i < n; i++ {
		milestones[i] = testMilestone(fmt.Sprintf("m-%04d", i), MilestonePending)
		if i > 0 {
			edges = append(edges, MilestoneEdge{
				FromMilestoneID: fmt.Sprintf("m-%04d", i-1),
				ToMilestoneID:   fmt.Sprintf("m-%04d", i),
			})
		}
	}

	order, err := ValidateDependencyGraph(milestones, edges)
	if err != nil {
		t.Fatalf("deep chain error = %v", err)
	}
	if len(order) != n || order[0] != "m-0000" || order[n-1] != "m-4999" {
		t.Fatalf("unexpected deep chain order: len=%d first=%q last=%q", len(order), order[0], order[len(order)-1])
	}

	// Closing the 5,000-node chain into a cycle must be caught iteratively.
	cyclicEdges := append(edges, MilestoneEdge{
		FromMilestoneID: "m-4999",
		ToMilestoneID:   "m-0000",
	})
	_, err = ValidateDependencyGraph(milestones, cyclicEdges)
	if !errors.Is(err, ErrMilestoneCycle) {
		t.Fatalf("deep cycle error = %v, want %v", err, ErrMilestoneCycle)
	}
}

func TestValidateDependencyGraphConcurrentCalls(t *testing.T) {
	milestones := []Milestone{
		testMilestone("a", MilestonePending),
		testMilestone("b", MilestonePending),
		testMilestone("c", MilestonePending),
	}
	edges := []MilestoneEdge{
		{FromMilestoneID: "a", ToMilestoneID: "b"},
		{FromMilestoneID: "b", ToMilestoneID: "c"},
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			order, err := ValidateDependencyGraph(milestones, edges)
			if err != nil || !reflect.DeepEqual(order, []string{"a", "b", "c"}) {
				t.Errorf("concurrent result = (%v, %v), want ([a b c], nil)", order, err)
			}
		}()
	}
	wg.Wait()
}
