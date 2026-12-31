package sanitize_test

import (
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tzone85/nexus-dispatch/internal/sanitize"
)

// TestProperty_ValidIdentifier_AlwaysStrictlyInsideRoot verifies the security
// invariant from C10: any string accepted by ValidIdentifier must produce a
// SafeJoin result strictly inside root (never equal to root, never escaping,
// never starting with '-' or containing "..").
func TestProperty_ValidIdentifier_AlwaysStrictlyInsideRoot(t *testing.T) {
	// Explicit regression counterexamples (C10 & C11).
	for _, bad := range []string{"", ".", "..", "a..b", "../x", "a/b", "-rf", "--delete", "foo\x00bar"} {
		if sanitize.ValidIdentifier(bad) {
			t.Fatalf("ValidIdentifier(%q) = true, want false", bad)
		}
	}
	// Root "/" edge case (C11).
	if got, err := sanitize.SafeJoin("/", "foo/bar"); err != nil || got != "/foo/bar" {
		t.Fatalf("SafeJoin(\"/\", \"foo/bar\") = (%q, %v), want (\"/foo/bar\", nil)", got, err)
	}

	rng := rand.New(rand.NewSource(2026))
	alphabet := "abcXYZ019_.-/\\ \t\x00"
	root := filepath.Join("/tmp", "worktrees")

	for i := 0; i < 1000; i++ {
		l := rng.Intn(16)
		b := make([]byte, l)
		for j := range b {
			b[j] = alphabet[rng.Intn(len(alphabet))]
		}
		candidate := string(b)
		if !sanitize.ValidIdentifier(candidate) {
			continue
		}
		if strings.HasPrefix(candidate, "-") || strings.Contains(candidate, "..") {
			t.Fatalf("ValidIdentifier(%q) violated flag/dotdot invariant", candidate)
		}
		joined, err := sanitize.SafeJoin(root, candidate)
		if err != nil {
			t.Fatalf("SafeJoin(%q, %q) failed for valid identifier: %v", root, candidate, err)
		}
		if joined == filepath.Clean(root) {
			t.Fatalf("SafeJoin(%q, %q) resolved to root itself!", root, candidate)
		}
		if !strings.HasPrefix(joined, filepath.Clean(root)+string(filepath.Separator)) {
			t.Fatalf("SafeJoin(%q, %q) = %q escaped root", root, candidate, joined)
		}
	}
}

// TestProperty_Content_ValidUTF8BoundedIdempotent verifies that Content always
// returns valid UTF-8, respects MaxContentLen, and is idempotent.
func TestProperty_Content_ValidUTF8BoundedIdempotent(t *testing.T) {
	rng := rand.New(rand.NewSource(31415))
	chunks := []string{
		"hello ", "世界", "🚀", "café", "<b>tag</b>", "\n\t  ", "résumé", "a",
	}
	for trial := 0; trial < 200; trial++ {
		var sb strings.Builder
		n := rng.Intn(900)
		for j := 0; j < n; j++ {
			sb.WriteString(chunks[rng.Intn(len(chunks))])
		}
		out := sanitize.Content(sb.String())
		if !utf8.ValidString(out) {
			t.Fatalf("trial %d: Content returned invalid UTF-8 (len=%d)", trial, len(out))
		}
		if len(out) > sanitize.MaxContentLen {
			t.Fatalf("trial %d: Content len=%d > MaxContentLen=%d", trial, len(out), sanitize.MaxContentLen)
		}
		if again := sanitize.Content(out); again != out {
			t.Fatalf("trial %d: Content is not idempotent", trial)
		}
	}
}
