package engine_test

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tzone85/nexus-dispatch/internal/config"
	"github.com/tzone85/nexus-dispatch/internal/engine"
	"github.com/tzone85/nexus-dispatch/internal/metrics"
	"github.com/tzone85/nexus-dispatch/internal/state"
)

// TestProperty_CalculateLLMCost_DeterministicNonNegativeLinear verifies C20/C21:
//   - Deterministic across repeated calls even with multiple configured model rates.
//   - Non-negative for all token counts (including negative inputs).
//   - Zero in subscription mode.
//   - Linear in non-negative token counts.
func TestProperty_CalculateLLMCost_DeterministicNonNegativeLinear(t *testing.T) {
	rng := rand.New(rand.NewSource(4242))
	billing := config.BillingConfig{
		Currency: "USD",
		LLMCosts: config.LLMCostConfig{
			Mode: "per_token",
			Rates: map[string]config.TokenRate{
				"claude-sonnet": {InputPer1K: 0.003, OutputPer1K: 0.015},
				"gemma4":        {InputPer1K: 0.0, OutputPer1K: 0.0},
				"gpt-4o":        {InputPer1K: 0.005, OutputPer1K: 0.015},
				"alpha-model":   {InputPer1K: 0.002, OutputPer1K: 0.008},
			},
		},
	}

	for trial := 0; trial < 100; trial++ {
		inTok := rng.Intn(100000) - 5000 // includes negative inputs
		outTok := rng.Intn(100000) - 5000

		first := engine.CalculateLLMCost(billing, inTok, outTok)
		if first < 0 {
			t.Fatalf("trial %d: negative cost %v for (%d,%d)", trial, first, inTok, outTok)
		}
		for rep := 0; rep < 15; rep++ {
			if again := engine.CalculateLLMCost(billing, inTok, outTok); again != first {
				t.Fatalf("trial %d: CalculateLLMCost is non-deterministic: %v != %v", trial, again, first)
			}
		}

		if inTok >= 0 && outTok >= 0 {
			doubled := engine.CalculateLLMCost(billing, inTok*2, outTok*2)
			if math.Abs(doubled-2*first) > 1e-9 {
				t.Fatalf("trial %d: linearity violated: cost(2x)=%v != 2*cost(x)=%v", trial, doubled, 2*first)
			}
		}
	}

	sub := billing
	sub.LLMCosts.Mode = "subscription"
	if got := engine.CalculateLLMCost(sub, 100000, 100000); got != 0 {
		t.Fatalf("subscription mode cost = %v, want 0", got)
	}
}

// TestProperty_BudgetGuard_IsolationMonotonicityAndFailClosed verifies:
//  1. Metrics recorded for reqB never affect Check(reqA).SpentUSD.
//  2. Appending additional metrics for reqA monotonically increases SpentUSD
//     (and works with incremental offset tailing).
//  3. Unreadable metrics path sets Undetermined=true (fail closed).
func TestProperty_BudgetGuard_IsolationMonotonicityAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	metricsPath := filepath.Join(dir, "metrics.jsonl")
	rec := metrics.NewRecorder(metricsPath)

	billing := config.BillingConfig{
		BudgetUSD:     10.0,
		BudgetWarnPct: 80,
		LLMCosts: config.LLMCostConfig{
			Mode: "per_token",
			Rates: map[string]config.TokenRate{
				"m1": {InputPer1K: 1.0, OutputPer1K: 2.0},
			},
		},
	}
	guard := engine.NewBudgetGuard(billing, metricsPath)

	prevA := 0.0
	for i := 0; i < 20; i++ {
		// Record spend for reqB — must NOT affect reqA.
		if err := rec.Record(metrics.MetricEntry{
			Timestamp: time.Now().UTC(),
			ReqID:     "req-B",
			Model:     "m1",
			TokensIn:  500,
			TokensOut: 500,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		rec = metrics.NewRecorder(metricsPath)

		afterB := guard.Check("req-A")
		if afterB.Undetermined {
			t.Fatalf("step %d: unexpected Undetermined=true", i)
		}
		if math.Abs(afterB.SpentUSD-prevA) > 1e-9 {
			t.Fatalf("step %d: req-B spend leaked into req-A: got %v, want %v", i, afterB.SpentUSD, prevA)
		}

		// Record spend for reqA — must strictly increase reqA spend.
		if err := rec.Record(metrics.MetricEntry{
			Timestamp: time.Now().UTC(),
			ReqID:     "req-A",
			Model:     "m1",
			TokensIn:  200,
			TokensOut: 100,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		rec = metrics.NewRecorder(metricsPath)

		afterA := guard.Check("req-A")
		if afterA.SpentUSD <= prevA {
			t.Fatalf("step %d: req-A spend did not increase: %v <= %v", i, afterA.SpentUSD, prevA)
		}
		prevA = afterA.SpentUSD
	}
	_ = rec.Close()

	// Fail closed when metrics path is a directory (unreadable as file).
	dirPath := filepath.Join(t.TempDir(), "metrics_dir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	badGuard := engine.NewBudgetGuard(billing, dirPath)
	if st := badGuard.Check("req-A"); !st.Undetermined {
		t.Fatalf("expected Undetermined=true on unreadable metrics path, got %+v", st)
	}
}

// TestProperty_ValidateSplit_RejectsInvalidSplits verifies C23 & C10.
func TestProperty_ValidateSplit_RejectsInvalidSplits(t *testing.T) {
	em := engine.NewEscalationMachine(nil, config.RoutingConfig{})

	// < 2 children must be rejected.
	if err := em.ValidateSplit(0, nil, 5); err == nil {
		t.Fatal("ValidateSplit(0 children) succeeded, want error")
	}
	if err := em.ValidateSplit(0, []engine.SplitChild{{ID: "s-1-a", Suffix: "a", Complexity: 1}}, 5); err == nil {
		t.Fatal("ValidateSplit(1 child) succeeded, want error")
	}

	// "." and ".." child IDs must be rejected.
	for _, badID := range []string{".", "..", "s..1", "-rf"} {
		children := []engine.SplitChild{
			{ID: badID, Suffix: "a", Complexity: 1},
			{ID: "s-1-b", Suffix: "b", Complexity: 1},
		}
		if err := em.ValidateSplit(0, children, 5); err == nil {
			t.Fatalf("ValidateSplit accepted invalid child ID %q", badID)
		}
	}
}

// TestProperty_BuildTimeline_ChronologicalAndBounded verifies C28: regardless
// of input event ordering, BuildTimeline emits Entries in non-decreasing time
// order, with Merged <= Total and every story Duration >= 0.
func TestProperty_BuildTimeline_ChronologicalAndBounded(t *testing.T) {
	rng := rand.New(rand.NewSource(777))
	req := state.Requirement{ID: "r-1", Title: "Req"}
	stories := []state.Story{
		{ID: "s-1", ReqID: "r-1", Title: "One", Status: "merged"},
		{ID: "s-2", ReqID: "r-1", Title: "Two", Status: "in_progress"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	for trial := 0; trial < 50; trial++ {
		events := make([]state.Event, 20)
		for i := range events {
			sid := "s-1"
			if i%2 == 1 {
				sid = "s-2"
			}
			et := state.EventStoryStarted
			if i%3 == 0 {
				et = state.EventStoryMerged
			}
			e := state.NewEvent(et, "ag-1", sid, nil)
			e.Timestamp = base.Add(time.Duration(rng.Intn(1000)) * time.Second)
			events[i] = e
		}

		tl := engine.BuildTimeline(req, stories, events)
		if tl.Merged > tl.Total {
			t.Fatalf("trial %d: Merged(%d) > Total(%d)", trial, tl.Merged, tl.Total)
		}
		for i := 1; i < len(tl.Entries); i++ {
			if tl.Entries[i].Time.Before(tl.Entries[i-1].Time) {
				t.Fatalf("trial %d: Entries not chronologically sorted at %d: %v < %v",
					trial, i, tl.Entries[i].Time, tl.Entries[i-1].Time)
			}
		}
		for _, st := range tl.Stories {
			if st.Duration < 0 {
				t.Fatalf("trial %d: negative duration %v for %s", trial, st.Duration, st.ID)
			}
		}
	}
	_ = fmt.Sprintf("checked %d trials", 50)
}
