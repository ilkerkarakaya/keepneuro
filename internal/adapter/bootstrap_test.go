package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestInitBootstrapOptInExtractsHighSignalGitCommitsIdempotently(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "cache.go"), []byte("package pkg\nconst TTL = 60\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "deleted.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "chore: initial scaffold")

	// Noise commit -> must NOT be bootstrapped.
	if err := os.WriteFile(filepath.Join(root, "pkg", "cache.go"), []byte("package pkg\nconst TTL = 61\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "style: tweak cache ttl comment")

	// High-signal commit touching a file that is later deleted -> must be skipped (stale evidence).
	if err := os.WriteFile(filepath.Join(root, "pkg", "deleted.go"), []byte("package pkg\n// hotfix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "hotfix: fix race in deleted helper")
	if err := os.Remove(filepath.Join(root, "pkg", "deleted.go")); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "chore: remove obsolete helper")

	// High-signal revert commit on existing file -> MUST be bootstrapped with real SHA-256 evidence!
	if err := os.WriteFile(filepath.Join(root, "pkg", "cache.go"), []byte("package pkg\nconst TTL = 30\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "revert: restore 30s cache TTL after stale session outage")

	// High-signal breaking change on existing file -> MUST be bootstrapped as decision!
	if err := os.WriteFile(filepath.Join(root, "pkg", "cache.go"), []byte("package pkg\nconst TTL = 30\nconst StrictMode = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "feat!: enforce StrictMode on cache entries")

	// 1. Default Init (BootstrapGit=false) MUST NOT create any memory records.
	repDefault, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("default Init: %v", err)
	}
	if len(repDefault.BootstrappedRecords) != 0 {
		t.Fatalf("default Init must not bootstrap records, got %+v", repDefault.BootstrappedRecords)
	}
	recsBefore, _ := memory.LoadRecords(root)
	if len(recsBefore) != 0 {
		t.Fatalf("expected 0 memory records before --bootstrap, got %d", len(recsBefore))
	}

	// 2. Opt-in Init with BootstrapGit=true MUST create the 2 valid high-signal records with pinned SHA-256 hashes.
	repBoot, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, BootstrapGit: true})
	if err != nil {
		t.Fatalf("bootstrap Init: %v", err)
	}
	if len(repBoot.BootstrappedRecords) != 2 {
		t.Fatalf("expected 2 bootstrapped records (revert + feat!), got %d: %+v", len(repBoot.BootstrappedRecords), repBoot.BootstrappedRecords)
	}
	recsAfter, err := memory.LoadRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsAfter) != 2 {
		t.Fatalf("expected 2 records in brain/memory, got %d", len(recsAfter))
	}
	for _, r := range recsAfter {
		if len(r.Record.EvidenceHashes) == 0 || r.Record.EvidenceHashes["pkg/cache.go"] == "" {
			t.Fatalf("bootstrapped record %s missing pinned SHA-256 evidence_hashes: %+v", r.Record.ID, r.Record.EvidenceHashes)
		}
		if !strings.HasPrefix(r.Record.ID, "sol-git-") && !strings.HasPrefix(r.Record.ID, "dec-git-") {
			t.Fatalf("unexpected bootstrapped ID format: %s", r.Record.ID)
		}
	}

	// 3. Re-running Init with BootstrapGit=true MUST be idempotent (0 duplicates).
	repAgain, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, BootstrapGit: true})
	if err != nil {
		t.Fatalf("second bootstrap Init: %v", err)
	}
	if len(repAgain.BootstrappedRecords) != 0 {
		t.Fatalf("re-running bootstrap must be idempotent, got %+v", repAgain.BootstrappedRecords)
	}
}
