package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestSupersedePreservesMetadata(t *testing.T) {
	root := testutil.TempDir(t)
	rel, err := WriteRecord(root, schema.MemoryRecordV2{ID: "old", Kind: "decision", Title: "Old"}, "payload")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = WriteRecord(root, schema.MemoryRecordV2{ID: "new", Kind: "decision", Title: "New"}, "new body"); err != nil {
		t.Fatal(err)
	}
	const extra = "# human annotation\r\nteam: sky\r\nweight: 5\r\nnote: |\r\n  status: active\r\n  keep this\r\n"
	raw := "\xef\xbb\xbf---\r\nid: old\r\nkind: decision\r\n" + extra + "status: active # public\r\n---\r\n\r\npayload\r\n"
	path := filepath.Join(root, rel)
	if err = os.WriteFile(path, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	if err = SupersedeExact(root, "old", "new"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.HasPrefix(got, "\xef\xbb\xbf---\r\nid: old\r\nkind: decision\r\n"+extra) || !strings.Contains(got, "# public\r\n") || !strings.HasSuffix(got, "---\r\n\r\npayload\r\n") || strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
		t.Errorf("lost user bytes: %q", got)
	}
	rec, _, err := parseFrontmatterRecord(data)
	if err != nil || rec.Status != "superseded" || rec.SupersededBy != "new" {
		t.Fatalf("supersede failed %+v %v", rec, err)
	}
}

func TestRuleIntentTRAndEN(t *testing.T) {
	for _, prompt := range []string{"In this repo we must fix the login bug today.", "In this project always using global state is a bad idea.", "Bu projede asla demiyorum ama testleri sonra yazalim.", "For this project, never mind the failing lint job.", "In this repo always run gofmt before commit.", "Rule: In this repo always run tests?", "Rule: In this repo always run tests. In this repo never run tests."} {
		if got := ExtractRuleCandidate(prompt); got != "" {
			t.Errorf("implicit rule: %q", got)
		}
	}
	for _, prompt := range []string{"Kural: Bu projede asla global mutable state ekleme.", "Rule: In this repo always run gofmt before commit."} {
		if got := ExtractRuleCandidate(prompt); got == "" {
			t.Errorf("explicit rule rejected: %q", prompt)
		}
	}
}
