package retrieval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Files are verified in parallel. Nested ignore rules, edits and deletions made
// after indexing must still win on every run, whichever file is opened first.
func TestParallelVerificationKeepsFailClosedRules(t *testing.T) {
	root, _, st := setupRetrievalFixture(t)
	ctx := context.Background()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		write(fmt.Sprintf("zr/d%d/note.md", i), fmt.Sprintf("# Zirconium %d\n\nZirconium evictor segment policy number %d.\n", i, i))
	}
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	search := func() map[string]bool {
		t.Helper()
		r, err := Search(ctx, st, SearchOpts{Query: "zirconium evictor segment policy", MaxHits: 8, VerifyFreshness: true})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, h := range r.Hits {
			if !h.Verified {
				t.Errorf("unverified hit %s", h.Path)
			}
			if strings.HasPrefix(h.Path, "zr/") {
				got[h.Path] = true
			}
		}
		return got
	}
	if got := search(); len(got) != 6 {
		t.Fatalf("want all six notes, got %v", got)
	}
	write("zr/d1/.gitignore", "note.md\n")
	write("zr/.gitignore", "d4/\n")
	if err := os.Remove(filepath.Join(root, "zr", "d2", "note.md")); err != nil {
		t.Fatal(err)
	}
	for range 25 {
		got := search()
		if len(got) != 3 || got["zr/d1/note.md"] || got["zr/d2/note.md"] || got["zr/d4/note.md"] {
			t.Fatalf("ignored or deleted note returned: %v", got)
		}
	}
}
