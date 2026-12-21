package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
)

func TestCLIObsidianAndInitArchiveHint(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
	if err := os.MkdirAll(filepath.Join(repo, "99_Onceki_Surumler_Arsivi"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "99_Onceki_Surumler_Arsivi", "old.md"), []byte("# Old\n\nBudget is 20M.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n\nBudget is 19M.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "99_Onceki_Surumler_Arsivi/") || !strings.Contains(out.String(), "kn ignore --archives") {
		t.Fatalf("expected archive hint in kn init output, got:\n%s", out.String())
	}

	// Verify one-command `kn ignore --archives` appends rule and re-syncs cleanly.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"ignore", "--archives", "--root", repo}, strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "/99_Onceki_Surumler_Arsivi/") {
		t.Fatalf("kn ignore --archives failed (%d): out=%s err=%s", code, out.String(), errBuf.String())
	}

	// Add a wiki note and run `kn obsidian --json` and human `kn obsidian`.
	if err := os.WriteFile(filepath.Join(repo, ".brain", "wiki", "overview.md"), []byte("---\ntitle: Overview\n---\n# Overview\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"obsidian", "--root", repo, "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn obsidian --json failed (%d): %s", code, errBuf.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid kn obsidian JSON: %v\n%s", err, out.String())
	}
	if parsed["wiki_pages"] != float64(1) {
		t.Fatalf("expected wiki_pages=1, got %v", parsed["wiki_pages"])
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"obsidian", "--root", repo}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn obsidian failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Open folder as vault") || !strings.Contains(out.String(), "Ctrl+G") {
		t.Fatalf("expected Obsidian vault hint in output, got:\n%s", out.String())
	}
}

func TestSummarizeAndOrderCheckFindingsHighlightsArchiveSkewAndRootDocs(t *testing.T) {
	var findings []consistency.Finding
	for i := 0; i < 10; i++ {
		findings = append(findings, consistency.Finding{
			Rule:      "numeric_unit",
			Severity:  "error",
			Message:   "archive drift",
			EvidenceA: consistency.EvidenceRef{Path: "99_Onceki_Surumler_Arsivi/v1.md", LineStart: i + 1},
			EvidenceB: consistency.EvidenceRef{Path: "docs/live.md", LineStart: 2},
		})
	}
	findings = append(findings, consistency.Finding{
		Rule:      "numeric_unit",
		Severity:  "error",
		Message:   "root AGENTS drift",
		EvidenceA: consistency.EvidenceRef{Path: "AGENTS.md", LineStart: 12},
		EvidenceB: consistency.EvidenceRef{Path: ".brain/wiki/finance.md", LineStart: 4},
	})

	ordered, tips := summarizeAndOrderCheckFindings(findings, ".brain")
	if len(tips) == 0 || !strings.Contains(tips[0], "'/99_Onceki_Surumler_Arsivi/'") || !strings.Contains(tips[0], ".brain/.brain-ignore") {
		t.Fatalf("expected root-anchored archive concentration tip, got %v", tips)
	}
	if len(ordered) != len(findings) {
		t.Fatalf("expected all %d findings preserved, got %d", len(findings), len(ordered))
	}
	if ordered[0].EvidenceA.Path != "AGENTS.md" {
		t.Fatalf("expected active root AGENTS.md finding prioritized first, got %+v", ordered[0])
	}
}
