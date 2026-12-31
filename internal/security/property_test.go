package security

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestProperty_Severity_TotalOrderAndRoundTrip verifies that Severity forms a
// strict total order and round-trips through String() / ParseSeverity().
func TestProperty_Severity_TotalOrderAndRoundTrip(t *testing.T) {
	ordered := []Severity{SeverityInfo, SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical}
	for i := range ordered {
		if got := ParseSeverity(ordered[i].String()); got != ordered[i] {
			t.Fatalf("ParseSeverity(%q) = %v, want %v", ordered[i].String(), got, ordered[i])
		}
		for j := i + 1; j < len(ordered); j++ {
			if !(ordered[i] < ordered[j]) {
				t.Fatalf("total order violated: %v not < %v", ordered[i], ordered[j])
			}
		}
	}
}

// TestProperty_KnowledgeBase_AddImmutabilityAndIdempotence verifies C30:
//  1. Add never mutates the receiver (including nested Languages slices).
//  2. Empty or duplicate rule IDs do not bump Version or grow Rules.
//  3. Distinct non-empty IDs bump Version by 1 and satisfy Covers(id) / Covers(cwe).
func TestProperty_KnowledgeBase_AddImmutabilityAndIdempotence(t *testing.T) {
	kb := BaselineKnowledgeBase()
	origVer := kb.Version
	origLen := len(kb.Rules)

	// Empty ID is a no-op.
	emptyNext := kb.Add(VulnRule{ID: "", Title: "empty"})
	if emptyNext.Version != origVer || len(emptyNext.Rules) != origLen {
		t.Fatalf("Add(empty ID) mutated version/len: got (%d,%d), want (%d,%d)",
			emptyNext.Version, len(emptyNext.Rules), origVer, origLen)
	}

	// Add a new rule with a Languages slice; mutating next must not affect kb.
	r := VulnRule{
		ID:        "CUSTOM-PROP-01",
		CWE:       "CWE-999",
		Title:     "Property rule",
		Languages: []string{"go", "python"},
	}
	kb2 := kb.Add(r)
	if kb.Version != origVer || len(kb.Rules) != origLen {
		t.Fatal("Add mutated receiver")
	}
	if kb2.Version != origVer+1 || !kb2.Covers("CUSTOM-PROP-01") || !kb2.Covers("CWE-999") {
		t.Fatalf("Add did not record rule/version properly: v=%d coversID=%v coversCWE=%v",
			kb2.Version, kb2.Covers("CUSTOM-PROP-01"), kb2.Covers("CWE-999"))
	}

	// Mutating caller's slice or returned KB's Languages slice must not leak.
	r.Languages[0] = "MUTATED"
	kb3 := kb2.Add(VulnRule{ID: "CUSTOM-PROP-02", Languages: []string{"rust"}})
	kb3.Rules[len(kb3.Rules)-2].Languages[0] = "LEAKED"
	for _, rule := range kb2.Rules {
		if rule.ID == "CUSTOM-PROP-01" && rule.Languages[0] != "go" {
			t.Fatalf("shallow copy leak: kb2 rule Languages[0] = %q, want \"go\"", rule.Languages[0])
		}
	}

	// Duplicate Add is idempotent.
	kbDup := kb2.Add(VulnRule{ID: "CUSTOM-PROP-01"})
	if kbDup.Version != kb2.Version || len(kbDup.Rules) != len(kb2.Rules) {
		t.Fatalf("duplicate Add bumped version/len: got (%d,%d), want (%d,%d)",
			kbDup.Version, len(kbDup.Rules), kb2.Version, len(kb2.Rules))
	}
}

// TestProperty_Scanners_ExtractJSONArrayAndRelPath verifies C29 and C32.
func TestProperty_Scanners_ExtractJSONArrayAndRelPath(t *testing.T) {
	// C29: bracketed log lines and ANSI escapes before JSON array must parse cleanly.
	prefixes := []string{
		"",
		"[INFO] scanning repo\n",
		"\x1b[90m[INF]\x1b[0m starting [stage 1]\n",
		"[2026-06-01] [WARN] something\n",
	}
	payload := `[{"Description":"AWS Key","File":"a.go","StartLine":10,"RuleID":"aws-key"}]`
	for i, pfx := range prefixes {
		findings, err := parseGitleaks([]byte(pfx+payload+"\n"), "/repo")
		if err != nil {
			t.Fatalf("prefix %d (%q): parseGitleaks failed: %v", i, pfx, err)
		}
		if len(findings) != 1 || findings[0].RuleID != "aws-key" {
			t.Fatalf("prefix %d: unexpected findings: %+v", i, findings)
		}
	}

	// C32: files inside repoDir whose name starts with ".." must still be repo-relative.
	repoDir := filepath.Join("/tmp", "myrepo")
	inside := filepath.Join(repoDir, "..hidden.go")
	if got := relPath(repoDir, inside); got != "..hidden.go" {
		t.Fatalf("relPath(%q, %q) = %q, want %q", repoDir, inside, got, "..hidden.go")
	}
	outside := filepath.Join("/tmp", "other", "file.go")
	if got := relPath(repoDir, outside); got != outside {
		t.Fatalf("relPath(%q, %q) = %q, want %q", repoDir, outside, got, fmt.Sprint(outside))
	}
}
