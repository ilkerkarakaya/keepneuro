package telemetry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestAnalyzeInstructionTaxCalculatesSectionTokensAndMemoryOverlap(t *testing.T) {
	root := testutil.TempDir(t)
	claudeMD := "# Project Guide\n\n## SQLite WAL Policy\nLedger mandates SQLite WAL mode with synchronous=NORMAL and busy_timeout=5000ms.\n\n## Coding Style\nRun gofmt before committing.\n"
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte(claudeMD), 0o644); err != nil {
		t.Fatal(err)
	}
	memDir := filepath.Join(root, ".brain", "memory", "decisions")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dec := "---\nid: dec-wal\nkind: decision\nstatus: active\ntitle: SQLite WAL Policy\n---\nLedger mandates SQLite WAL mode with synchronous=NORMAL and busy_timeout=5000ms.\n"
	if err := os.WriteFile(filepath.Join(memDir, "wal.md"), []byte(dec), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := AnalyzeInstructionTax(root)
	if err != nil {
		t.Fatalf("AnalyzeInstructionTax: %v", err)
	}
	if len(rep.Files) != 1 || rep.Files[0].Path != "CLAUDE.md" {
		t.Fatalf("expected 1 instruction file CLAUDE.md, got %+v", rep.Files)
	}
	if rep.TotalTokensPerTurn <= 0 {
		t.Fatalf("expected positive total_tokens_per_turn, got %d", rep.TotalTokensPerTurn)
	}
	foundDup := false
	for _, sec := range rep.Files[0].Sections {
		if sec.Heading == "SQLite WAL Policy" && sec.DuplicatesMemoryID == "dec-wal" {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("expected SQLite WAL Policy section to flag overlap with dec-wal, got %+v", rep.Files[0].Sections)
	}
}

func TestAnalyzeInstructionTaxBlocksIgnoredAndSymlinkedParentDir(t *testing.T) {
	root := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("private/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private", "copilot-instructions.md"), []byte("# Secret Private Heading\nPrivate body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "private"), filepath.Join(root, ".github")); err != nil {
		t.Skipf("symlink creation unavailable in current OS privileges: %v", err)
	}
	rep, err := AnalyzeInstructionTax(root)
	if err != nil {
		t.Fatalf("AnalyzeInstructionTax: %v", err)
	}
	for _, f := range rep.Files {
		if f.Path == ".github/copilot-instructions.md" {
			t.Fatalf("expected symlinked .github parent directory targeting ignored dir to be blocked, got %+v", f)
		}
	}
}
