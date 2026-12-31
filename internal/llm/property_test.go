package llm_test

import (
	"testing"

	"github.com/tzone85/nexus-dispatch/internal/llm"
)

// TestProperty_ErrorClassification_DisjointInvariants verifies C34 and C35:
//  1. IsFatalAPIError and IsCapacityError are strictly disjoint across all
//     status codes (400..599) and adversarial messages containing capacity words.
//  2. HTTP 404 is NEVER classified as a capacity error, regardless of message.
//  3. HTTP 429, 503, 529 and QuotaError(429) are ALWAYS capacity errors.
//  4. All predicates return false for nil.
func TestProperty_ErrorClassification_DisjointInvariants(t *testing.T) {
	if llm.IsFatalAPIError(nil) || llm.IsCapacityError(nil) || llm.IsQuotaError(nil) || llm.IsInsufficientBalance(nil) {
		t.Fatal("predicates must return false for nil")
	}

	messages := []string{
		"",
		"normal error",
		"rate limit exceeded",
		"server overloaded, please retry shortly",
		"credit balance exhausted due to rate limit",
		"model 'overloaded' not found",
		"billing issue: too many requests",
		"out of memory",
	}

	for status := 400; status <= 599; status++ {
		for _, msg := range messages {
			err := &llm.APIError{StatusCode: status, Message: msg}
			fatal := llm.IsFatalAPIError(err)
			capErr := llm.IsCapacityError(err)
			if fatal && capErr {
				t.Fatalf("status=%d msg=%q: both IsFatalAPIError and IsCapacityError are true", status, msg)
			}
			if status == 404 && capErr {
				t.Fatalf("status=404 msg=%q: IsCapacityError must be false for 404", msg)
			}
			if (status == 429 || status == 503 || status == 529) && !capErr {
				t.Fatalf("status=%d msg=%q: IsCapacityError must be true", status, msg)
			}
		}
	}

	// QuotaError(429) must be recognized as a capacity error (C35).
	qe := &llm.QuotaError{StatusCode: 429, Message: "free tier exhausted"}
	if !llm.IsCapacityError(qe) {
		t.Fatalf("IsCapacityError(%v) = false, want true", qe)
	}
}
