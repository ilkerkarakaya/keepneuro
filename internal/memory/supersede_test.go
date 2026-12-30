package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestSupersedeExactPreservesBodyAndRejectsInvalid(t *testing.T) {
	root := testutil.TempDir(t)

	origBody := "Line one.\n  Indented line two.\n\n- Bullet verbatim."
	oldPath, err := WriteRecord(root, schema.MemoryRecordV2{
		ID:    "dec-old",
		Kind:  "decision",
		Title: "Old SQLite mode",
	}, origBody)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteRecord(root, schema.MemoryRecordV2{
		ID:    "dec-new",
		Kind:  "decision",
		Title: "New SQLite WAL mode",
	}, "Use WAL with busy timeout."); err != nil {
		t.Fatal(err)
	}

	// Reject empty, self, and missing IDs
	if err := SupersedeExact(root, "", "dec-new"); err == nil {
		t.Fatal("expected error for empty oldID")
	}
	if err := SupersedeExact(root, "dec-old", "dec-old"); err == nil {
		t.Fatal("expected error for self-supersede")
	}
	if err := SupersedeExact(root, "dec-missing", "dec-new"); err == nil {
		t.Fatal("expected error for missing oldID")
	}
	if err := SupersedeExact(root, "dec-old", "dec-missing"); err == nil {
		t.Fatal("expected error for missing newID")
	}

	// Valid supersede
	if err := SupersedeExact(root, "dec-old", "dec-new"); err != nil {
		t.Fatalf("SupersedeExact failed: %v", err)
	}

	recs, err := LoadRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	var oldRec StoredRecord
	for _, r := range recs {
		if r.Record.ID == "dec-old" {
			oldRec = r
		}
	}
	if oldRec.Record.Status != "superseded" || oldRec.Record.SupersededBy != "dec-new" {
		t.Fatalf("unexpected superseded frontmatter: %+v", oldRec.Record)
	}
	if strings.TrimSpace(oldRec.Body) != origBody {
		t.Fatalf("body was not preserved verbatim:\ngot:  %q\nwant: %q", oldRec.Body, origBody)
	}
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(oldPath)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), origBody) {
		t.Fatalf("raw file missing verbatim body:\n%s", string(raw))
	}

	// Reject cycle: dec-new cannot now be superseded by dec-old
	if err := SupersedeExact(root, "dec-new", "dec-old"); err == nil {
		t.Fatal("expected cycle rejection when superseding dec-new by dec-old")
	}

	// Reject transitive cycle: dec-old -> dec-new -> dec-v3 -> dec-old
	if _, err := WriteRecord(root, schema.MemoryRecordV2{ID: "dec-v3", Kind: "decision", Title: "Third decision"}, "v3"); err != nil {
		t.Fatal(err)
	}
	if err := SupersedeExact(root, "dec-new", "dec-v3"); err != nil {
		t.Fatalf("SupersedeExact dec-new->dec-v3 failed: %v", err)
	}
	if err := SupersedeExact(root, "dec-v3", "dec-old"); err == nil {
		t.Fatal("expected transitive cycle rejection dec-v3 -> dec-old")
	}
}

func TestSupersedeExactRulePreservesBulletBodyVerbatim(t *testing.T) {
	root := testutil.TempDir(t)
	if _, err := AppendRule(root, "Old rule text in this repo.", "project", "manual", "r-old-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := AppendRule(root, "New rule text in this repo.", "project", "manual", "r-new-key"); err != nil {
		t.Fatal(err)
	}
	recs, err := LoadRecords(root)
	if err != nil || len(recs) != 2 {
		t.Fatalf("expected 2 rules, got %d err=%v", len(recs), err)
	}
	oldID, newID := recs[0].Record.ID, recs[1].Record.ID

	// Manually annotate the old rule's bullet body in rules.md before superseding.
	rulesAbs := filepath.Join(root, ".brain", "memory", "rules.md")
	raw, err := os.ReadFile(rulesAbs)
	if err != nil {
		t.Fatal(err)
	}
	customBullet := "- [project] Old rule text in this repo.  <!-- manual note -->\n  continued verbatim line"
	patched := strings.Replace(string(raw), "- [project] Old rule text in this repo.", customBullet, 1)
	if err := os.WriteFile(rulesAbs, []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SupersedeExact(root, oldID, newID); err != nil {
		t.Fatalf("SupersedeExact on rule failed: %v", err)
	}
	afterRaw, err := os.ReadFile(rulesAbs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterRaw), customBullet) {
		t.Fatalf("rule bullet body was not preserved verbatim:\n%s", string(afterRaw))
	}
	recsAfter, err := LoadRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recsAfter {
		if r.Record.ID == oldID {
			if r.Record.Status != "superseded" || r.Record.SupersededBy != newID {
				t.Fatalf("rule metadata not updated: %+v", r.Record)
			}
		}
	}
}

func TestFindSimilarWarningsReadOnly(t *testing.T) {
	root := testutil.TempDir(t)

	p1, err := WriteRecord(root, schema.MemoryRecordV2{
		ID:    "dec-a",
		Kind:  "decision",
		Title: "Configure sqlite wal mode busy timeout",
	}, "Enable sqlite wal mode with busy timeout for concurrent readers.")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := WriteRecord(root, schema.MemoryRecordV2{
		ID:    "dec-b",
		Kind:  "decision",
		Title: "Configure sqlite wal mode busy timeout settings",
	}, "Enable sqlite wal mode with busy timeout for concurrent readers.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteRecord(root, schema.MemoryRecordV2{
		ID:    "dec-c",
		Kind:  "decision",
		Title: "Frontend typography palette guide",
	}, "Choose crisp geometric sans fonts and high contrast colors."); err != nil {
		t.Fatal(err)
	}

	beforeA, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(p1)))
	beforeB, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(p2)))

	warnings, err := FindSimilarWarnings(root, 0.65)
	if err != nil {
		t.Fatalf("FindSimilarWarnings failed: %v", err)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected 1 similarity warning, got %+v", warnings)
	}
	if warnings[0].Similarity < 0.65 {
		t.Fatalf("expected similarity >= 0.65, got %f", warnings[0].Similarity)
	}

	// Verify strictly read-only (no auto-supersede, files identical)
	afterA, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(p1)))
	afterB, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(p2)))
	if string(beforeA) != string(afterA) || string(beforeB) != string(afterB) {
		t.Fatal("FindSimilarWarnings modified files on disk!")
	}
}
