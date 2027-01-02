package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// Large files are in the index, so they must be verified and delivered too. A
// strict search reads only so much of them, because a hook has to answer in time.
func TestLargeFilesAreVerified(t *testing.T) {
	root, _, st := setupRetrievalFixture(t)
	ctx := context.Background()
	write := func(rel string, size int) string {
		t.Helper()
		body := "The zirconium evictor segment policy of " + rel + " allows 3 segments.\n" + strings.Repeat(strings.Repeat("-", 99)+"\n", size/100)
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		return hex.EncodeToString(sum[:])
	}
	found := func(strict bool, query string) map[string]bool {
		t.Helper()
		r, err := Search(ctx, st, SearchOpts{Query: query, MaxHits: 8, VerifyFreshness: true, Strict: strict})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, h := range r.Hits {
			got[h.Path] = h.Verified
		}
		return got
	}
	sha := write("zr/large.txt", 5<<20)
	note := "---\ntitle: Obsidianite review\nevidence:\n    - path: zr/large.txt\n      line_start: 1\n      line_end: 1\n      sha256: " + sha + "\nevidence_hashes:\n    zr/large.txt: " + sha + "\n---\n\n# Obsidianite review\n\nThe obsidianite evictor quarantines three segments.\n"
	if err := os.MkdirAll(filepath.Join(root, ".brain", "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".brain", "wiki", "review.md"), []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	for _, strict := range []bool{false, true} {
		if got := found(strict, "zirconium evictor segment policy"); !got["zr/large.txt"] {
			t.Errorf("strict=%v: the large file is missing: %v", strict, got)
		}
		if got := found(strict, "obsidianite evictor quarantines segments"); !got[".brain/wiki/review.md"] {
			t.Errorf("strict=%v: the note about the large file is missing: %v", strict, got)
		}
	}
	c := newEvidenceChecks(true)
	rh, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rh.Close()
	for range 6 {
		if got := c.limit(rh, "zr/large.txt"); got <= smallFileBytes {
			t.Fatalf("limit %d is too small", got)
		}
	}
	if got := c.limit(rh, "zr/large.txt"); got != smallFileBytes {
		t.Errorf("a strict search reads large files without an end: %d", got)
	}
	write("zr/large.txt", 6<<20)
	if got := found(false, "obsidianite evictor quarantines segments"); got[".brain/wiki/review.md"] {
		t.Error("the note stays verified after its large source changed")
	}
}
