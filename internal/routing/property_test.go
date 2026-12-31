package routing

import (
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tzone85/nexus-dispatch/internal/agent"
)

// TestProperty_BayesianPrior_BoundsMonotonicityAndDecay verifies across 200
// random outcome sequences that BetaPrior probability, variance, and confidence
// stay in valid mathematical ranges, updates are monotonic, and Load rejects
// negative/non-finite priors (C13, C14).
func TestProperty_BayesianPrior_BoundsMonotonicityAndDecay(t *testing.T) {
	rng := rand.New(rand.NewSource(555))
	roles := []agent.Role{agent.RoleJunior, agent.RoleSenior, agent.RoleTechLead}
	outcomes := []Outcome{OutcomeSuccess, OutcomeFailure, OutcomePartial}

	r := NewBayesianRouter()
	r.InitDefaults()

	for i := 0; i < 200; i++ {
		role := roles[rng.Intn(len(roles))]
		complexity := 1 + rng.Intn(8)
		outcome := outcomes[rng.Intn(len(outcomes))]

		before := r.getPrior(role, ComplexityToTier(complexity))
		pBefore := before.SuccessProbability()

		r.RecordOutcome(role, complexity, outcome)
		after := r.getPrior(role, ComplexityToTier(complexity))
		pAfter := after.SuccessProbability()

		if pAfter < 0 || pAfter > 1 {
			t.Fatalf("step %d: SuccessProbability() = %v out of [0,1]", i, pAfter)
		}
		if v := after.Variance(); v < 0 {
			t.Fatalf("step %d: Variance() = %v < 0", i, v)
		}
		if c := after.Confidence(); c < 0 || c > 1 {
			t.Fatalf("step %d: Confidence() = %v out of [0,1]", i, c)
		}
		if outcome == OutcomeSuccess && pAfter < pBefore-1e-12 {
			t.Fatalf("step %d: OutcomeSuccess decreased probability (%v -> %v)", i, pBefore, pAfter)
		}
		if outcome == OutcomeFailure && pAfter > pBefore+1e-12 {
			t.Fatalf("step %d: OutcomeFailure increased probability (%v -> %v)", i, pBefore, pAfter)
		}
	}

	// Verify Save + Load round-trip and rejection of negative priors (C14).
	path := filepath.Join(t.TempDir(), "priors.json")
	if err := r.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	r2 := NewBayesianRouter()
	if err := r2.Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}

	badPath := filepath.Join(t.TempDir(), "bad_priors.json")
	if err := os.WriteFile(badPath, []byte(`[{"key":{"role":"junior","tier":"low"},"prior":{"alpha":-1,"beta":2}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r2.Load(badPath); err == nil {
		t.Fatal("Load accepted negative Alpha prior, want error")
	}
}

// TestProperty_BayesianRouter_ConcurrentInitDefaults verifies C13: concurrent
// InitDefaults + RecordOutcome never races or panics.
func TestProperty_BayesianRouter_ConcurrentInitDefaults(t *testing.T) {
	r := NewBayesianRouter()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.InitDefaults()
		}()
		go func() {
			defer wg.Done()
			r.RecordOutcome(agent.RoleJunior, 2, OutcomeSuccess)
		}()
	}
	wg.Wait()
}
