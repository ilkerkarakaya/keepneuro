package telemetry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestPruneOrphanStatesDryRunApplyAndSafetyGuards(t *testing.T) {
	stateBase := testutil.TempDir(t)
	projectsDir := filepath.Join(stateBase, "projects")
	if err := os.MkdirAll(projectsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Live active project -> MUST be preserved.
	liveRepo := testutil.TempDir(t)
	canonLive, err := workspace.ResolveRoot(liveRepo)
	if err != nil {
		t.Fatal(err)
	}
	liveSD, err := workspace.StateDir(canonLive, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteTrust(liveSD, canonLive); err != nil {
		t.Fatal(err)
	}

	// 2. Deleted project root -> MUST be detected as missing_root orphan and removed on --apply.
	deadRepo := filepath.Join(testutil.TempDir(t), "deleted-repo")
	if err := os.MkdirAll(deadRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDead, err := workspace.ResolveRoot(deadRepo)
	if err != nil {
		t.Fatal(err)
	}
	deadSD, err := workspace.StateDir(canonDead, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteTrust(deadSD, canonDead); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadSD, "index.sqlite3"), []byte("dummy-index-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(deadRepo); err != nil {
		t.Fatal(err)
	}

	// 3. Empty orphan hash folder (e.g. old memory.lock leak) -> MUST be detected as empty_orphan.
	emptyID := "000000000000eeee"
	emptySD := filepath.Join(projectsDir, emptyID)
	if err := os.MkdirAll(emptySD, 0o700); err != nil {
		t.Fatal(err)
	}

	// 4. Protected state dir with active fresh lock -> MUST be skipped.
	lockedID := "00000000000010cc"
	lockedSD := filepath.Join(projectsDir, lockedID)
	if err := os.MkdirAll(lockedSD, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockedSD, "memory.lock"), []byte("pid=99999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. Protected state dir with worktree revocation -> MUST be skipped even if root deleted.
	revRepo := filepath.Join(testutil.TempDir(t), "revoked-wt")
	if err := os.MkdirAll(revRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	canonRev, err := workspace.ResolveRoot(revRepo)
	if err != nil {
		t.Fatal(err)
	}
	revSD, err := workspace.StateDir(canonRev, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteWorktreeRevoked(revSD, canonRev); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(revRepo); err != nil {
		t.Fatal(err)
	}

	// 6. Protected state dir with ingest recovery journal -> MUST be skipped.
	txID := "0000000000007777"
	txSD := filepath.Join(projectsDir, txID)
	if err := os.MkdirAll(txSD, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(txSD, "ingest-tx.json"), []byte(`{"schema_version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 7. Old stale lock (>15m) inside otherwise empty orphan -> eligible as empty_orphan.
	staleLockID := "00000000000057a1"
	staleLockSD := filepath.Join(projectsDir, staleLockID)
	if err := os.MkdirAll(staleLockSD, 0o700); err != nil {
		t.Fatal(err)
	}
	staleLockFile := filepath.Join(staleLockSD, "memory.lock")
	if err := os.WriteFile(staleLockFile, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-20 * time.Minute)
	if err := os.Chtimes(staleLockFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Dry-run MUST NOT delete anything.
	dryRep, err := PruneOrphanStates(stateBase, false)
	if err != nil {
		t.Fatalf("PruneOrphanStates dry-run: %v", err)
	}
	if dryRep.ActiveProjects != 1 {
		t.Fatalf("dry-run ActiveProjects=%d, want 1", dryRep.ActiveProjects)
	}
	if len(dryRep.Candidates) != 3 {
		t.Fatalf("dry-run candidates=%d (%+v), want 3 (deadSD, emptySD, staleLockSD)", len(dryRep.Candidates), dryRep.Candidates)
	}
	if dryRep.RemovedCount != 0 || dryRep.ReclaimedBytes != 0 {
		t.Fatalf("dry-run must not delete anything: removed=%d reclaimed=%d", dryRep.RemovedCount, dryRep.ReclaimedBytes)
	}
	if _, err := os.Stat(deadSD); err != nil {
		t.Fatalf("dry-run deleted deadSD unexpectedly: %v", err)
	}

	// Apply MUST remove only the 3 verified orphans and preserve live + all 3 protected dirs.
	appRep, err := PruneOrphanStates(stateBase, true)
	if err != nil {
		t.Fatalf("PruneOrphanStates apply: %v", err)
	}
	if appRep.RemovedCount != 3 {
		t.Fatalf("apply RemovedCount=%d, want 3 (rep=%+v)", appRep.RemovedCount, appRep)
	}
	if appRep.ReclaimedBytes == 0 {
		t.Fatalf("expected non-zero ReclaimedBytes after deleting deadSD with index.sqlite3")
	}
	for _, gone := range []string{deadSD, emptySD, staleLockSD} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected orphan %q to be deleted, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{liveSD, lockedSD, revSD, txSD} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected protected/live dir %q to remain intact, stat err=%v", kept, err)
		}
	}
}
