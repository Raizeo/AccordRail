package obligation

import (
	"container/heap"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var (
	// ErrInvalidMilestoneEdge indicates a milestone dependency edge has an empty endpoint.
	ErrInvalidMilestoneEdge = errors.New("obligation: invalid milestone edge")
	// ErrDuplicateMilestoneEdge indicates repeated directed dependency edges.
	ErrDuplicateMilestoneEdge = errors.New("obligation: duplicate milestone edge")
	// ErrUnknownMilestoneID indicates an edge references a milestone absent from the graph.
	ErrUnknownMilestoneID = errors.New("obligation: unknown milestone ID")
	// ErrMilestoneCycle indicates a directed cycle exists in the milestone dependency graph.
	ErrMilestoneCycle = errors.New("obligation: milestone dependency cycle")
)

// MilestoneEdge represents a directed prerequisite dependency where ToMilestoneID
// depends on FromMilestoneID completing first.
type MilestoneEdge struct {
	FromMilestoneID string
	ToMilestoneID   string
}

type minStringHeap []string

func (h minStringHeap) Len() int           { return len(h) }
func (h minStringHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h minStringHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *minStringHeap) Push(x any) {
	*h = append(*h, x.(string))
}

func (h *minStringHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// ValidateDependencyGraph checks that milestones and edges form a valid DAG and
// returns a deterministic topological execution order with lexicographic tie-breaking.
//
// The implementation is strictly iterative (Kahn's algorithm with a min-heap and
// stack-based cycle extraction) so arbitrarily deep chains cannot overflow the stack.
func ValidateDependencyGraph(milestones []Milestone, edges []MilestoneEdge) ([]string, error) {
	if len(milestones) == 0 && len(edges) == 0 {
		return nil, nil
	}

	nodes := make(map[string]struct{}, len(milestones))
	nodeList := make([]string, 0, len(milestones))
	for _, m := range milestones {
		id := strings.TrimSpace(m.id)
		if id == "" {
			return nil, fmt.Errorf("%w: milestone ID is required", ErrInvalidMilestone)
		}
		if _, dup := nodes[id]; dup {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateMilestoneID, id)
		}
		nodes[id] = struct{}{}
		nodeList = append(nodeList, id)
	}
	sort.Strings(nodeList)

	adj := make(map[string][]string, len(nodeList))
	inDegree := make(map[string]int, len(nodeList))
	seenEdges := make(map[MilestoneEdge]struct{}, len(edges))

	for _, edge := range edges {
		from := strings.TrimSpace(edge.FromMilestoneID)
		to := strings.TrimSpace(edge.ToMilestoneID)
		if from == "" || to == "" {
			return nil, fmt.Errorf("%w: from and to milestone IDs are required", ErrInvalidMilestoneEdge)
		}
		if _, ok := nodes[from]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownMilestoneID, from)
		}
		if _, ok := nodes[to]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownMilestoneID, to)
		}
		if from == to {
			return nil, fmt.Errorf("%w: %s -> %s", ErrMilestoneCycle, from, to)
		}
		key := MilestoneEdge{FromMilestoneID: from, ToMilestoneID: to}
		if _, dup := seenEdges[key]; dup {
			return nil, fmt.Errorf("%w: %s -> %s", ErrDuplicateMilestoneEdge, from, to)
		}
		seenEdges[key] = struct{}{}
		adj[from] = append(adj[from], to)
		inDegree[to]++
	}

	for from := range adj {
		sort.Strings(adj[from])
	}

	ready := &minStringHeap{}
	heap.Init(ready)
	for _, id := range nodeList {
		if inDegree[id] == 0 {
			heap.Push(ready, id)
		}
	}

	order := make([]string, 0, len(nodeList))
	for ready.Len() > 0 {
		current := heap.Pop(ready).(string)
		order = append(order, current)
		for _, next := range adj[current] {
			inDegree[next]--
			if inDegree[next] == 0 {
				heap.Push(ready, next)
			}
		}
	}

	if len(order) != len(nodeList) {
		cycle := findMilestoneCycle(nodeList, adj)
		return nil, fmt.Errorf("%w: %s", ErrMilestoneCycle, strings.Join(cycle, " -> "))
	}

	return order, nil
}

// findMilestoneCycle finds one deterministic directed cycle using an explicit stack.
func findMilestoneCycle(nodeList []string, adj map[string][]string) []string {
	const (
		unvisited uint8 = 0
		visiting  uint8 = 1
		visited   uint8 = 2
	)

	type frame struct {
		node string
		idx  int
	}

	color := make(map[string]uint8, len(nodeList))
	pathPos := make(map[string]int, len(nodeList))
	path := make([]string, 0)
	stack := make([]frame, 0)

	for _, start := range nodeList {
		if color[start] != unvisited {
			continue
		}
		color[start] = visiting
		pathPos[start] = len(path)
		path = append(path, start)
		stack = append(stack, frame{node: start, idx: 0})

		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			neighbors := adj[top.node]
			if top.idx >= len(neighbors) {
				color[top.node] = visited
				delete(pathPos, top.node)
				path = path[:len(path)-1]
				stack = stack[:len(stack)-1]
				continue
			}

			next := neighbors[top.idx]
			top.idx++

			switch color[next] {
			case unvisited:
				color[next] = visiting
				pathPos[next] = len(path)
				path = append(path, next)
				stack = append(stack, frame{node: next, idx: 0})
			case visiting:
				pos := pathPos[next]
				cycle := make([]string, len(path)-pos+1)
				copy(cycle, path[pos:])
				cycle[len(cycle)-1] = next
				return cycle
			}
		}
	}

	return nil
}

// ReadyMilestones validates the dependency graph and returns the sorted IDs of
// pending milestones whose prerequisite milestones are all completed.
func ReadyMilestones(milestones []Milestone, edges []MilestoneEdge) ([]string, error) {
	if _, err := ValidateDependencyGraph(milestones, edges); err != nil {
		return nil, err
	}
	if len(milestones) == 0 {
		return nil, nil
	}

	statusByID := make(map[string]MilestoneStatus, len(milestones))
	nodeList := make([]string, 0, len(milestones))
	for _, m := range milestones {
		id := strings.TrimSpace(m.id)
		statusByID[id] = m.status
		nodeList = append(nodeList, id)
	}
	sort.Strings(nodeList)

	prereqs := make(map[string][]string, len(nodeList))
	for _, edge := range edges {
		from := strings.TrimSpace(edge.FromMilestoneID)
		to := strings.TrimSpace(edge.ToMilestoneID)
		prereqs[to] = append(prereqs[to], from)
	}

	var ready []string
	for _, id := range nodeList {
		if statusByID[id] != MilestonePending {
			continue
		}
		allDone := true
		for _, dep := range prereqs[id] {
			if statusByID[dep] != MilestoneCompleted {
				allDone = false
				break
			}
		}
		if allDone {
			ready = append(ready, id)
		}
	}

	return ready, nil
}

// BlockedDownstream returns the sorted IDs of all milestones transitively reachable
// downstream from rootID along directed dependency edges (excluding rootID itself).
func BlockedDownstream(rootID string, edges []MilestoneEdge) ([]string, error) {
	root := strings.TrimSpace(rootID)
	if root == "" {
		return nil, fmt.Errorf("%w: root milestone ID is required", ErrInvalidMilestone)
	}

	adj := make(map[string][]string)
	seenEdges := make(map[MilestoneEdge]struct{}, len(edges))
	for _, edge := range edges {
		from := strings.TrimSpace(edge.FromMilestoneID)
		to := strings.TrimSpace(edge.ToMilestoneID)
		if from == "" || to == "" {
			return nil, fmt.Errorf("%w: from and to milestone IDs are required", ErrInvalidMilestoneEdge)
		}
		if from == to {
			return nil, fmt.Errorf("%w: %s -> %s", ErrMilestoneCycle, from, to)
		}
		key := MilestoneEdge{FromMilestoneID: from, ToMilestoneID: to}
		if _, dup := seenEdges[key]; dup {
			return nil, fmt.Errorf("%w: %s -> %s", ErrDuplicateMilestoneEdge, from, to)
		}
		seenEdges[key] = struct{}{}
		adj[from] = append(adj[from], to)
	}

	visited := map[string]struct{}{root: {}}
	queue := append([]string(nil), adj[root]...)
	var blocked []string

	for head := 0; head < len(queue); head++ {
		node := queue[head]
		if _, seen := visited[node]; seen {
			continue
		}
		visited[node] = struct{}{}
		blocked = append(blocked, node)
		queue = append(queue, adj[node]...)
	}

	sort.Strings(blocked)
	return blocked, nil
}
