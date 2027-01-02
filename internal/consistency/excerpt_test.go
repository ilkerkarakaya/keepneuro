package consistency

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestMatchExcerpt(t *testing.T) {
	for _, tc := range []struct {
		source, excerpt string
		want            error
	}{
		{"Input voltage\n 5  to 60 V", "input voltage 5 to 60 v", nil},
		{"10 \u00b5F at 5 \u2126", "10 \u03bcF at 5 \u03a9", nil},
		{"gain 1\uFFFD2 at 25 C", "12", errExcerptLossy},
		{"gain 1\uFFFD2 at 25 C", "1", errExcerptLossy},
		{"gain 1\uFFFD2 at 25 C", "2 at 25", errExcerptLossy},
		{"gain 1\uFFFD2 at 25 C", "1\uFFFD2", errExcerptLossy},
		{"limit \uFFFD 40 C", "40 C", errExcerptLossy},
		{"rate 10 \uFFFDF", "rate 10", errExcerptLossy},
		{"\uFFFD Input voltage is 5 V", "Input voltage is 5 V", nil},
		{"gain 1\uFFFD2 and gain 12 dB", "12 dB", nil},
		{"supply 12 V", "2 V", errExcerptCut},
		{"supply 12.5 V", "supply 12", errExcerptCut},
		{"range -40 C", "40 C", errExcerptCut},
		{"range 25-40 C", "40 C", nil},
		{"part LM5164 here", "5164", nil},
		{"nothing", "else", errExcerptMissing},
	} {
		if got := matchExcerpt(tc.source, tc.excerpt); !errors.Is(got, tc.want) || (tc.want == nil && got != nil) {
			t.Errorf("matchExcerpt(%q, %q) = %v, want %v", tc.source, tc.excerpt, got, tc.want)
		}
	}
}

func TestIngestWarnsAboutUnsupportedValues(t *testing.T) {
	root := testutil.TempDir(t)
	src := "# Limits\n\n## Absolute Maximum Ratings\nInput voltage 65 V\n\n## Recommended Operating Conditions\nInput voltage 5 to 60 V\n"
	if err := os.WriteFile(filepath.Join(root, "part.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	apply := func(body, excerpt string, line int) []string {
		sha, _, _ := workspace.HashEvidenceBytes("part.md", []byte(src))
		b, _ := json.Marshal(IngestApplyPayload{SchemaVersion: IngestApplyVersion, TargetRelPath: ".brain/wiki/part.md", Title: "Part", Kind: "finding", Body: body,
			Evidence: []schema.EvidenceV2{{Path: "part.md", LineStart: line, LineEnd: line, SHA256: sha, Excerpt: excerpt}}})
		got, err := ApplyIngestBatchLockedDetailed(root, "", b)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(got[0].AbsPath); err != nil {
			t.Fatal(err)
		}
		return got[0].Warnings
	}
	if w := apply("Works up to 60 V.", "Input voltage 5 to 60 V", 7); len(w) != 0 {
		t.Errorf("supported value: %q", w)
	}
	if w := apply("Certified for 9000 V.", "Input voltage 5 to 60 V", 7); len(w) != 1 || !strings.Contains(w[0], "9000 V") {
		t.Errorf("unsupported value: %q", w)
	}
	if w := apply("Works up to 65 V.", "Input voltage 65 V", 4); len(w) != 1 || !strings.Contains(w[0], "Absolute Maximum") {
		t.Errorf("damage limit presented as operating value: %q", w)
	}
	if w := apply("Absolute maximum is 65 V.", "Input voltage 65 V", 4); len(w) != 0 {
		t.Errorf("limit named as such: %q", w)
	}
}

// In a DOCX file the title is another paragraph, and a source can become
// unreadable after a note was written.
func TestLimitsTitleOfStoredSources(t *testing.T) {
	root, state := testutil.TempDir(t), testutil.TempDir(t)
	raw := buildTestDOCXBytes(t, "Absolute Maximum Ratings", "Input voltage 65 V")
	if err := os.WriteFile(filepath.Join(root, "part.docx"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	sha, _, _ := workspace.HashEvidenceBytes("part.docx", raw)
	b, _ := json.Marshal(IngestApplyPayload{SchemaVersion: IngestApplyVersion, TargetRelPath: ".brain/wiki/part.md", Title: "Part", Kind: "finding", Body: "Input voltage is 65 V.",
		Evidence: []schema.EvidenceV2{{Path: "part.docx", LineStart: 2, LineEnd: 2, SHA256: sha, Excerpt: "Input voltage 65 V"}}})
	got, err := ApplyIngestBatchLockedDetailed(root, "", b)
	if err != nil {
		t.Fatal(err)
	}
	if w := got[0].Warnings; len(w) != 1 || !strings.Contains(w[0], "Absolute Maximum") {
		t.Errorf("warnings: %q", w)
	}
	note, err := os.ReadFile(got[0].AbsPath)
	if err != nil {
		t.Fatal(err)
	}
	canon, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	store, err := index.Open(state, canon)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Sync(t.Context(), canon, true); err != nil {
		t.Fatal(err)
	}
	none := func(string, int, int) []string { return nil }
	if v := NoteCitations(t.Context(), store.DB(), none, note).Unsupported("Input voltage is 65 V."); len(v) != 1 {
		t.Errorf("DOCX title not seen: %q", v)
	}
	note = []byte("---\nevidence:\n  - path: part.md\n    line_start: 2\n    line_end: 2\n    excerpt: Input voltage 65 V\n---\n\n")
	for name, lines := range map[string][]string{"operating": {"## Recommended operating conditions", "Input voltage 65 V"}, "unreadable": nil} {
		v := NoteCitations(t.Context(), store.DB(), func(string, int, int) []string { return lines }, note).Unsupported("Input voltage is 65 V.")
		if (len(v) == 0) != (lines != nil) {
			t.Errorf("%s: %q", name, v)
		}
	}
}

func TestCheckComparesStoredExcerptsAgain(t *testing.T) {
	root, state := testutil.TempDir(t), testutil.TempDir(t)
	write := func(rel, text string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := "Gain is 1\uFFFD2 dB.\nSupply is 3.3 V.\n"
	write("src.md", src)
	sha, _, _ := workspace.HashEvidenceBytes("src.md", []byte(src))
	note := func(line, excerpt, body string) string {
		return "---\ntitle: N\nevidence:\n    - path: src.md\n      line_start: " + line + "\n      line_end: " + line + "\n      sha256: " + sha + "\n      excerpt: " + excerpt + "\n---\n\n# N\n\n" + body + "\n"
	}
	write(".brain/wiki/old.md", note("1", "\"2 dB\"", "Gain is fine."))
	write(".brain/wiki/good.md", note("2", "Supply is 3.3 V", "Runs at 3.3 V."))
	write(".brain/wiki/wrong.md", note("2", "Supply is 3.3 V", "Runs at 9000 V."))
	canon, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(state, canon)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), canon, true); err != nil {
		t.Fatal(err)
	}
	rep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatal(err)
	}
	n, text := 0, ""
	for _, f := range rep.Findings {
		if f.Rule == "evidence" {
			n++
			text += f.EvidenceA.Path + ": " + f.Message + "\n"
			if f.Severity != "warning" {
				t.Errorf("evidence findings must not fail a commit: %+v", f)
			}
		}
	}
	if n != 2 || !strings.Contains(text, "unreadable character") || !strings.Contains(text, "9000 V") {
		t.Errorf("findings:\n%s", text)
	}
}
