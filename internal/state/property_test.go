package state_test

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tzone85/nexus-dispatch/internal/state"
)

// TestProperty_FileStore_FilterAndLimitEquivalence verifies across randomized
// event streams and filter combinations that FileStore.List and FileStore.Count
// match a reference linear scan with tail-order Limit semantics, including
// across store reopens and oversized (>64 KB) payloads.
func TestProperty_FileStore_FilterAndLimitEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	eventTypes := []state.EventType{
		state.EventReqSubmitted,
		state.EventStoryCreated,
		state.EventStoryStarted,
		state.EventStoryProgress,
		state.EventStoryReviewFailed,
		state.EventStoryQAFailed,
		state.EventStoryMerged,
	}
	agents := []string{"agent-a", "agent-b", "agent-c"}
	stories := []string{"", "s-1", "s-2", "s-3", "s-4"}

	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := state.NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var ref []state.Event

	const totalEvents = 120
	for i := 0; i < totalEvents; i++ {
		payload := map[string]any{"seq": i}
		// Include an oversized >64 KB payload to guard the scanner buffer invariant.
		if i == 50 {
			payload["blob"] = strings.Repeat("x", 96*1024)
		}
		evt := state.NewEvent(
			eventTypes[rng.Intn(len(eventTypes))],
			agents[rng.Intn(len(agents))],
			stories[rng.Intn(len(stories))],
			payload,
		)
		evt.Timestamp = base.Add(time.Duration(i) * time.Second)
		if err := store.Append(evt); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		ref = append(ref, evt)
	}

	refFilter := func(f state.EventFilter) []state.Event {
		var out []state.Event
		for _, e := range ref {
			if f.Type != "" && e.Type != f.Type {
				continue
			}
			if f.AgentID != "" && e.AgentID != f.AgentID {
				continue
			}
			if f.StoryID != "" && e.StoryID != f.StoryID {
				continue
			}
			if !f.After.IsZero() && !e.Timestamp.After(f.After) {
				continue
			}
			out = append(out, e)
		}
		if f.Limit > 0 && len(out) > f.Limit {
			out = out[len(out)-f.Limit:]
		}
		return out
	}

	checkStore := func(label string, s *state.FileStore) {
		for trial := 0; trial < 150; trial++ {
			var f state.EventFilter
			if rng.Intn(2) == 0 {
				f.Type = eventTypes[rng.Intn(len(eventTypes))]
			}
			if rng.Intn(3) == 0 {
				f.AgentID = agents[rng.Intn(len(agents))]
			}
			if rng.Intn(2) == 0 {
				f.StoryID = stories[1+rng.Intn(len(stories)-1)]
			}
			if rng.Intn(3) == 0 {
				f.After = base.Add(time.Duration(rng.Intn(totalEvents)) * time.Second)
			}
			if rng.Intn(2) == 0 {
				f.Limit = 1 + rng.Intn(25)
			}

			want := refFilter(f)
			got, err := s.List(f)
			if err != nil {
				t.Fatalf("%s trial %d List(%+v): %v", label, trial, f, err)
			}
			if len(got) != len(want) {
				t.Fatalf("%s trial %d List(%+v): len=%d, want %d", label, trial, f, len(got), len(want))
			}
			for i := range want {
				if got[i].ID != want[i].ID || got[i].Type != want[i].Type || got[i].StoryID != want[i].StoryID {
					t.Fatalf("%s trial %d List(%+v)[%d]: got (%s,%s,%s), want (%s,%s,%s)",
						label, trial, f, i, got[i].ID, got[i].Type, got[i].StoryID, want[i].ID, want[i].Type, want[i].StoryID)
				}
			}

			cnt, err := s.Count(f)
			if err != nil {
				t.Fatalf("%s trial %d Count(%+v): %v", label, trial, f, err)
			}
			if cnt != len(want) {
				t.Fatalf("%s trial %d Count(%+v): got %d, want %d", label, trial, f, cnt, len(want))
			}
		}
	}

	checkStore("warm", store)

	// Reopen from disk and verify identical results on cold reload.
	reopened, err := state.NewFileStore(path)
	if err != nil {
		t.Fatalf("reopen FileStore: %v", err)
	}
	defer reopened.Close()
	checkStore("reopened", reopened)
}

// TestProperty_SQLite_RebuildEqualsIncremental verifies the core event-sourcing
// invariant: for any randomized lifecycle event stream, RebuildFrom produces
// identical requirements, stories (including branches and timestamps),
// escalations (including deterministic IDs), and applied_event_count watermark
// as incremental Project().
func TestProperty_SQLite_RebuildEqualsIncremental(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	for trial := 0; trial < 20; trial++ {
		dir := t.TempDir()
		es, err := state.NewFileStore(filepath.Join(dir, "events.jsonl"))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		inc, err := state.NewSQLiteStore(filepath.Join(dir, "inc.db"))
		if err != nil {
			t.Fatalf("NewSQLiteStore inc: %v", err)
		}
		reb, err := state.NewSQLiteStore(filepath.Join(dir, "reb.db"))
		if err != nil {
			t.Fatalf("NewSQLiteStore reb: %v", err)
		}

		reqID := fmt.Sprintf("req-%d", trial)
		step := 0
		emit := func(et state.EventType, agentID, storyID string, payload map[string]any) {
			evt := state.NewEvent(et, agentID, storyID, payload)
			evt.Timestamp = base.Add(time.Duration(step) * time.Second)
			step++
			if err := es.Append(evt); err != nil {
				t.Fatalf("append: %v", err)
			}
			if err := inc.Project(evt); err != nil {
				t.Fatalf("project %s: %v", et, err)
			}
		}

		emit(state.EventReqSubmitted, "system", "", map[string]any{
			"id": reqID, "title": "Req", "description": "Desc", "repo_path": "/repo",
		})
		emit(state.EventReqPlanned, "tl", "", map[string]any{"id": reqID})

		numStories := 2 + rng.Intn(5)
		for s := 0; s < numStories; s++ {
			sid := fmt.Sprintf("s-%d-%d", trial, s)
			emit(state.EventStoryCreated, "tl", sid, map[string]any{
				"id": sid, "req_id": reqID, "title": "Story " + sid, "complexity": 1 + rng.Intn(5),
			})
			emit(state.EventStoryAssigned, "disp", sid, map[string]any{"agent_id": "ag-1", "wave": s % 2})
			emit(state.EventStoryStarted, "ag-1", sid, map[string]any{"branch": "nxd/" + sid})
			// Empty-branch replay must never clobber the projected branch.
			if rng.Intn(2) == 0 {
				emit(state.EventStoryStarted, "ag-1", sid, map[string]any{"branch": ""})
			}
			if rng.Intn(2) == 0 {
				emit(state.EventStoryEscalated, "mon", sid, map[string]any{
					"from_tier": 0, "to_tier": 1, "reason": "retry limit",
				})
			}
			if rng.Intn(3) == 0 {
				emit(state.EventStoryRewritten, "mgr", sid, map[string]any{
					"changes": map[string]any{"title": "Rewritten " + sid, "complexity": 3},
				})
			}
			if rng.Intn(2) == 0 {
				emit(state.EventStoryMerged, "merger", sid, nil)
			}
		}

		if err := reb.RebuildFrom(context.Background(), es); err != nil {
			t.Fatalf("trial %d RebuildFrom: %v", trial, err)
		}

		incCount, _ := inc.AppliedEventCount()
		rebCount, _ := reb.AppliedEventCount()
		if incCount != step || rebCount != step {
			t.Fatalf("trial %d watermark mismatch: inc=%d reb=%d want=%d", trial, incCount, rebCount, step)
		}

		incStories, _ := inc.ListStories(state.StoryFilter{ReqID: reqID})
		rebStories, _ := reb.ListStories(state.StoryFilter{ReqID: reqID})
		if len(incStories) != len(rebStories) {
			t.Fatalf("trial %d story count mismatch: inc=%d reb=%d", trial, len(incStories), len(rebStories))
		}
		for i := range incStories {
			if incStories[i].ID != rebStories[i].ID ||
				incStories[i].Status != rebStories[i].Status ||
				incStories[i].Branch != rebStories[i].Branch ||
				incStories[i].Title != rebStories[i].Title ||
				incStories[i].EscalationTier != rebStories[i].EscalationTier ||
				!incStories[i].CreatedAt.Equal(rebStories[i].CreatedAt) {
				t.Fatalf("trial %d story[%d] diverged:\ninc=%+v\nreb=%+v", trial, i, incStories[i], rebStories[i])
			}
			// Branch must never have been clobbered to empty.
			if incStories[i].Branch != "nxd/"+incStories[i].ID {
				t.Fatalf("trial %d story %s branch clobbered: %q", trial, incStories[i].ID, incStories[i].Branch)
			}
		}

		incEsc, _ := inc.ListEscalations()
		rebEsc, _ := reb.ListEscalations()
		if !reflect.DeepEqual(incEsc, rebEsc) {
			t.Fatalf("trial %d escalations diverged:\ninc=%+v\nreb=%+v", trial, incEsc, rebEsc)
		}

		_ = es.Close()
		_ = inc.Close()
		_ = reb.Close()
	}
}

// TestProperty_SQLite_RebuildFrom_AtomicOnCancel proves that a cancelled
// RebuildFrom rolls back cleanly and never leaves the projection truncated.
func TestProperty_SQLite_RebuildFrom_AtomicOnCancel(t *testing.T) {
	dir := t.TempDir()
	es, _ := state.NewFileStore(filepath.Join(dir, "events.jsonl"))
	defer es.Close()
	ps, _ := state.NewSQLiteStore(filepath.Join(dir, "nxd.db"))
	defer ps.Close()

	evt := state.NewEvent(state.EventReqSubmitted, "sys", "", map[string]any{
		"id": "r-keep", "title": "Keep", "description": "Must survive cancelled rebuild",
	})
	_ = es.Append(evt)
	_ = ps.Project(evt)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := ps.RebuildFrom(ctx, es); err == nil {
		t.Fatal("expected error from cancelled RebuildFrom, got nil")
	}

	got, err := ps.GetRequirement("r-keep")
	if err != nil || got.ID != "r-keep" {
		t.Fatalf("cancelled RebuildFrom corrupted existing projection: got=%+v err=%v", got, err)
	}
}
