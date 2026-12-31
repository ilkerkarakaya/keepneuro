package adapter

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// A worktree removed with 2.5 has its marker in the external state directory.
// Moving the main repository to project mode must not trust it again.
func TestLegacyWorktreeRevocationSurvivesProjectMode(t *testing.T) {
	_, stateBase := isolateMachineStateBase(t)
	ctx := context.Background()
	parent := testutil.TempDir(t)
	mainRepo, wt, other := filepath.Join(parent, "main"), filepath.Join(parent, "wt"), filepath.Join(parent, "other")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "init", "-q")
	seedV260Repo(t, mainRepo)
	runGit(t, mainRepo, "add", ".")
	runGit(t, mainRepo, "commit", "-q", "-m", "initial")
	runGit(t, mainRepo, "worktree", "add", "-q", "-b", "a", wt)
	runGit(t, mainRepo, "worktree", "add", "-q", "-b", "b", other)
	if _, err := Init(ctx, mainRepo, InitOpts{Harnesses: []string{"none"}}); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.ResolveRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(stateBase, "projects", workspace.ProjectID(root), "revoked.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	// An unreadable marker counts as a revocation.
	if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, ".brain", ".local")
	if _, _, ok := workspace.ResolveHookProject(root, "", ""); ok || workspace.IsTrusted(local, root) {
		t.Fatal("the revoked worktree inherited trust")
	}
	_, _ = SyncWorkspace(ctx, root, false, nil)
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("sync set up the revoked worktree: %v", err)
	}
	if o, err := workspace.ResolveRoot(other); err != nil {
		t.Fatal(err)
	} else if _, _, ok := workspace.ResolveHookProject(o, "", ""); !ok {
		t.Fatal("another worktree lost its inherited trust")
	}
	// An explicit init is a new decision by the user.
	if _, err := Init(ctx, root, InitOpts{Harnesses: []string{"none"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := workspace.ResolveHookProject(root, "", ""); !ok || !workspace.IsTrusted(local, root) {
		t.Fatal("explicit init did not restore trust")
	}
}

func TestCodexHooksAreRemovedAfterCodexHomeChanges(t *testing.T) {
	home, state := testutil.TempDir(t), testutil.TempDir(t)
	codexHome := filepath.Join(home, "first")
	defer SetGlobalPathsForTest(
		func() (string, error) { return home, nil },
		func() (string, error) { return state, nil },
		func(k string) string {
			if k == "CODEX_HOME" {
				return codexHome
			}
			return ""
		},
	)()
	bin := filepath.Join(home, "kn.exe")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := InstallGlobalHooks([]string{"codex"}, bin); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(codexHome, "hooks.json")
	codexHome = filepath.Join(home, "second")
	if _, err := DeinitGlobalHooks(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("hooks left behind: %v", err)
	}
}

// Windows can take longer than the whole hook deadline to create a process.
// The hook must stay alive until the background sync has started.
func TestStopWaitsForASlowBackgroundStart(t *testing.T) {
	root, _, _ := setupTestProject(t, true)
	hookWatchdog = HookWatchdog
	var started atomic.Bool
	spawnBgSync = func(string, string) error {
		time.Sleep(2 * HookWatchdog)
		started.Store(true)
		return nil
	}
	in := `{"session_id":"s","hook_event_name":"Stop","cwd":` + mustJSON(t, root) + `}`
	if err := HandleHook(context.Background(), "claude", "Stop", root, strings.NewReader(in), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !started.Load() {
		t.Fatal("the hook returned before the background sync had started")
	}
}
