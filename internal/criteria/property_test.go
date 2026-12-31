package criteria_test

import (
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tzone85/nexus-dispatch/internal/criteria"
)

// TestProperty_Format_PreservesTokensAndMatchesMarkdown verifies C15/C16:
//   - Decimals, negative numbers, CLI flags, pointers, and parenthesized
//     abbreviations are never corrupted.
//   - FormatMarkdown produces exactly len(Format) bulleted lines.
func TestProperty_Format_PreservesTokensAndMatchesMarkdown(t *testing.T) {
	preserved := []struct {
		input string
		want  []string
	}{
		{"3.14 is returned", []string{"3.14 is returned"}},
		{"0.5s timeout enforced", []string{"0.5s timeout enforced"}},
		{"-v flag enables verbose output", []string{"-v flag enables verbose output"}},
		{"-1 returned on error", []string{"-1 returned on error"}},
		{"*User pointer is non-nil", []string{"*User pointer is non-nil"}},
		{"Supports formats (e.g. JSON and YAML).", []string{"Supports formats (e.g. JSON and YAML)."}},
		{"- Item one\n- Item two", []string{"Item one", "Item two"}},
		{"1. First\n2) Second", []string{"First", "Second"}},
	}
	for _, tc := range preserved {
		got := criteria.Format(tc.input)
		if len(got) != len(tc.want) {
			t.Fatalf("Format(%q) = %#v, want %#v", tc.input, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("Format(%q)[%d] = %q, want %q", tc.input, i, got[i], tc.want[i])
			}
		}
	}

	rng := rand.New(rand.NewSource(88))
	words := []string{"alpha", "beta", "3.14", "-v", "*Ptr", "(e.g.", "JSON)", "WorldState.copy()", "done."}
	for trial := 0; trial < 200; trial++ {
		var sb strings.Builder
		for j := 0; j < 1+rng.Intn(12); j++ {
			if j > 0 {
				if rng.Intn(4) == 0 {
					sb.WriteByte('\n')
				} else {
					sb.WriteByte(' ')
				}
			}
			sb.WriteString(words[rng.Intn(len(words))])
		}
		raw := sb.String()
		items := criteria.Format(raw)
		md := criteria.FormatMarkdown(raw)
		if len(items) == 0 {
			if md != "" {
				t.Fatalf("trial %d: FormatMarkdown non-empty when Format is empty", trial)
			}
			continue
		}
		lines := strings.Split(md, "\n")
		if len(lines) != len(items) {
			t.Fatalf("trial %d: FormatMarkdown lines=%d != len(Format)=%d", trial, len(lines), len(items))
		}
		for i, line := range lines {
			if line != "- "+items[i] {
				t.Fatalf("trial %d: line %d = %q, want %q", trial, i, line, "- "+items[i])
			}
		}
	}
}

// TestProperty_IsCommandAllowed_RejectsMetacharsAndSuffixConfusion verifies C17.
func TestProperty_IsCommandAllowed_RejectsMetacharsAndSuffixConfusion(t *testing.T) {
	metachars := []string{";", "&", "|", "`", "$", "<", ">", "\n", "\r", "\x00", "\\"}
	baseCmds := []string{"go test ./...", "pytest", "make test", "git diff"}

	for _, cmd := range baseCmds {
		if !criteria.IsCommandAllowed(cmd) {
			t.Fatalf("expected valid command %q to be allowed", cmd)
		}
		for _, mc := range metachars {
			injected := cmd + " " + mc + " id"
			if criteria.IsCommandAllowed(injected) {
				t.Fatalf("IsCommandAllowed(%q) = true, must reject metachar %q", injected, mc)
			}
		}
	}

	for _, spoof := range []string{"pytest_evil", "go build-malicious", "go testx", "git diff-evil", "cargo test2"} {
		if criteria.IsCommandAllowed(spoof) {
			t.Fatalf("IsCommandAllowed(%q) = true, must enforce word boundary", spoof)
		}
	}
}

// TestProperty_FileCriteria_RejectSymlinkEscape verifies C18: symlinks inside
// workDir pointing outside workDir must fail closed for file_exists and file_contains.
func TestProperty_FileCriteria_RejectSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	linkPath := filepath.Join(workDir, "escape.txt")
	if err := os.Symlink(secretFile, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	for _, c := range []criteria.Criterion{
		{Type: criteria.TypeFileExists, Target: "escape.txt"},
		{Type: criteria.TypeFileContains, Target: "escape.txt", Expected: "TOP_SECRET"},
	} {
		res := criteria.Evaluate(context.Background(), workDir, c)
		if res.Passed {
			t.Fatalf("criterion %s passed on symlink escaping workDir: %+v", c.Type, res)
		}
	}
}
