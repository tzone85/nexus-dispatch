package graph_test

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/tzone85/nexus-dispatch/internal/graph"
)

// TestProperty_DAG_TopoWavesExportInvariants checks all structural invariants
// across 200 randomly generated acyclic graphs (including duplicate edges and
// edges referencing nodes before explicit AddNode):
//  1. TopologicalSort contains every node exactly once and respects every edge.
//  2. Waves partitions all nodes into disjoint non-empty slices where every
//     dependency appears in a strictly earlier wave.
//  3. Export is 100% deterministic across repeated calls and has no duplicate edges.
//  4. Mutating DependenciesOf never mutates the DAG.
func TestProperty_DAG_TopoWavesExportInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(1337))

	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.Intn(25)
		g := graph.New()
		ids := make([]string, n)
		for i := 0; i < n; i++ {
			ids[i] = fmt.Sprintf("n-%02d", i)
			if rng.Intn(4) != 0 {
				g.AddNode(ids[i])
			}
		}

		// Add random forward-only edges (i -> j where i > j guarantees acyclicity),
		// intentionally including occasional duplicate edges.
		for i := 1; i < n; i++ {
			for j := 0; j < i; j++ {
				if rng.Float64() < 0.25 {
					g.AddEdge(ids[i], ids[j])
					if rng.Intn(5) == 0 {
						g.AddEdge(ids[i], ids[j]) // duplicate edge
					}
				}
			}
		}
		// Ensure all nodes exist if we want exact count check.
		for _, id := range ids {
			g.AddNode(id)
		}

		order, err := g.TopologicalSort()
		if err != nil {
			t.Fatalf("trial %d: acyclic DAG returned error: %v", trial, err)
		}
		if len(order) != g.NodeCount() {
			t.Fatalf("trial %d: topo len=%d, want %d", trial, len(order), g.NodeCount())
		}

		pos := make(map[string]int, len(order))
		for idx, id := range order {
			if _, dup := pos[id]; dup {
				t.Fatalf("trial %d: duplicate node %q in topo order", trial, id)
			}
			pos[id] = idx
		}
		for _, id := range ids {
			for _, dep := range g.DependenciesOf(id) {
				if pos[dep] >= pos[id] {
					t.Fatalf("trial %d: edge %s->%s violated in topo order (%d >= %d)", trial, id, dep, pos[dep], pos[id])
				}
			}
		}

		waves, err := g.Waves()
		if err != nil {
			t.Fatalf("trial %d: Waves error: %v", trial, err)
		}
		waveOf := make(map[string]int, n)
		for wIdx, wave := range waves {
			if len(wave) == 0 {
				t.Fatalf("trial %d: empty wave %d", trial, wIdx)
			}
			for _, id := range wave {
				if _, dup := waveOf[id]; dup {
					t.Fatalf("trial %d: node %q in multiple waves", trial, id)
				}
				waveOf[id] = wIdx
			}
		}
		if len(waveOf) != g.NodeCount() {
			t.Fatalf("trial %d: waves covered %d nodes, want %d", trial, len(waveOf), g.NodeCount())
		}
		for _, id := range ids {
			for _, dep := range g.DependenciesOf(id) {
				if waveOf[dep] >= waveOf[id] {
					t.Fatalf("trial %d: edge %s->%s violated in waves (%d >= %d)", trial, id, dep, waveOf[dep], waveOf[id])
				}
			}
		}

		// Export determinism + no duplicate edges.
		exp1 := g.Export()
		exp2 := g.Export()
		if !reflect.DeepEqual(exp1, exp2) {
			t.Fatalf("trial %d: Export is non-deterministic", trial)
		}
		seenEdges := make(map[graph.EdgeExport]bool, len(exp1.Edges))
		for _, e := range exp1.Edges {
			if seenEdges[e] {
				t.Fatalf("trial %d: duplicate edge %+v in Export", trial, e)
			}
			seenEdges[e] = true
		}

		// Defensive copy invariant on DependenciesOf.
		for _, id := range ids {
			deps := g.DependenciesOf(id)
			if len(deps) > 0 {
				orig := deps[0]
				deps[0] = "MUTATED"
				if g.DependenciesOf(id)[0] != orig {
					t.Fatalf("trial %d: mutating DependenciesOf(%q) corrupted DAG", trial, id)
				}
				break
			}
		}
	}
}

// TestProperty_DAG_CycleAlwaysRejected verifies that introducing any cycle
// into a DAG is always caught by both TopologicalSort and Waves.
func TestProperty_DAG_CycleAlwaysRejected(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 50; trial++ {
		n := 2 + rng.Intn(10)
		g := graph.New()
		for i := 0; i < n; i++ {
			next := (i + 1) % n
			g.AddEdge(fmt.Sprintf("n-%d", i), fmt.Sprintf("n-%d", next))
		}
		if _, err := g.TopologicalSort(); err == nil {
			t.Fatalf("trial %d: cycle of len %d not detected by TopologicalSort", trial, n)
		}
		if _, err := g.Waves(); err == nil {
			t.Fatalf("trial %d: cycle of len %d not detected by Waves", trial, n)
		}
	}
}
