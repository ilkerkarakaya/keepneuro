package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestOpenReadOnlyRejectsSchemaTooNew(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	st, err := Open(stateDir, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO metadata(key, value) VALUES ('schema_version', '9.9') ON CONFLICT(key) DO UPDATE SET value = '9.9'`); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	if _, err := OpenReadOnly(stateDir, root); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("expected OpenReadOnly ErrSchemaTooNew for schema 9.9, got %v", err)
	}
}

func TestSyncPathsInvalidatesWhenGitInfoExcludeChanges(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	gitInfo := filepath.Join(root, ".git", "info")
	if err := os.MkdirAll(gitInfo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "keep.md"), []byte("# Keep\n\nAlphaToken.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.md"), []byte("# Secret\n\nLocalOnlyToken.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := Open(stateDir, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := st.Sync(ctx, root, false); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	var cnt int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = 'secret.md'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("expected secret.md initially indexed, cnt=%d err=%v", cnt, err)
	}

	// Add secret.md to .git/info/exclude and call SyncPaths on an unrelated file;
	// git_exclude_sig change must trigger full sync and prune secret.md.
	if err := os.WriteFile(filepath.Join(gitInfo, "exclude"), []byte("secret.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SyncPaths(ctx, root, []string{"keep.md"}); err != nil {
		t.Fatalf("SyncPaths after .git/info/exclude update: %v", err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = 'secret.md'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("expected secret.md pruned after .git/info/exclude change, cnt=%d err=%v", cnt, err)
	}
}
