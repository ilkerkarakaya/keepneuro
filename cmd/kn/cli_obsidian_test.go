package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCLIObsidianAndInitArchiveHint(t *testing.T) {
	base := testutil.TempDir(t)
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

func TestCLIStatusVersionAndInstallStatus(t *testing.T) {
	home := testutil.TempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "localdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "localdata"))
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(home, "state"))

	repo := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// 1) Read-only `kn install --status` works before any install and returns JSON cleanly.
	code := run([]string{"install", "--status", "--platform", "claude,codex"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn install --status failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "kn "+appVersion()) || !strings.Contains(out.String(), "claude") || !strings.Contains(out.String(), "skill=missing") {
		t.Fatalf("unexpected install --status output:\n%s", out.String())
	}

	// 2) Install skills for claude, then verify `--status` reports skill=up-to-date.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"install", "--platform", "claude", "--skills-only"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn install --skills-only failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"install", "--status", "--platform", "claude"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "skill=up-to-date") {
		t.Fatalf("expected skill=up-to-date after install (%d, err=%s):\n%s", code, errBuf.String(), out.String())
	}

	// 3) Conflicting flags with --status must fail with exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"install", "--status", "--uninstall"}, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for --status --uninstall, got %d", code)
	}

	// 4) Initialize repo and verify `kn status` prints version banner + healthy=true.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"status", "--root", repo}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn status failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "kn "+appVersion()) || !strings.Contains(out.String(), "healthy=true") {
		t.Fatalf("expected version banner + healthy=true in kn status:\n%s", out.String())
	}
}
