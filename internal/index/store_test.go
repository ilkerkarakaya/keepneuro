package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestOpenSchemaAndVaultBinding(t *testing.T) {
	rootDir := testutil.TempDir(t)
	otherDir := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)

	canonRoot, err := workspace.ResolveRoot(rootDir)
	if err != nil {
		t.Fatalf("ResolveRoot(rootDir): %v", err)
	}
	otherRoot, err := workspace.ResolveRoot(otherDir)
	if err != nil {
		t.Fatalf("ResolveRoot(otherDir): %v", err)
	}
	stateDir, err := workspace.StateDir(canonRoot, stateBase)
	if err != nil {
		t.Fatalf("StateDir: %v", err)
	}

	st, err := Open(stateDir, canonRoot)
	if err != nil {
		t.Fatalf("Open initial failed: %v", err)
	}
	if st.DB() == nil {
		t.Fatal("Store.DB() returned nil")
	}
	if st.CanonicalRoot() != filepath.Clean(canonRoot) {
		t.Fatalf("CanonicalRoot() = %q, want %q", st.CanonicalRoot(), filepath.Clean(canonRoot))
	}

	// Verify PRAGMAs: WAL, busy_timeout=20, foreign_keys=1, synchronous=1 (NORMAL).
	var mode string
	if err := st.DB().QueryRow(`PRAGMA journal_mode;`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var busy, fk, syncMode int
	if err := st.DB().QueryRow(`PRAGMA busy_timeout;`).Scan(&busy); err != nil || busy != 20 {
		t.Fatalf("busy_timeout = %d (err=%v), want 20", busy, err)
	}
	if err := st.DB().QueryRow(`PRAGMA foreign_keys;`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d (err=%v), want 1", fk, err)
	}
	if err := st.DB().QueryRow(`PRAGMA synchronous;`).Scan(&syncMode); err != nil || syncMode != 1 {
		t.Fatalf("synchronous = %d (err=%v), want 1 (NORMAL)", syncMode, err)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(stateDir, "index.sqlite3"))
		if err != nil {
			t.Fatalf("stat db: %v", err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("db perm = %o, want 0600", perm)
		}
	}

	stats, err := st.Stats(context.Background())
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Files != 0 || stats.Passages != 0 || stats.Symbols != 0 || stats.Claims != 0 || stats.ExtractPages != 0 || stats.DerivedFiles != 0 {
		t.Fatalf("unexpected non-zero initial stats: %+v", stats)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open with same root (case-varied on Windows/macOS).
	sameRoot := canonRoot
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		sameRoot = strings.ToUpper(canonRoot)
	}
	st2, err := Open(stateDir, sameRoot)
	if err != nil {
		t.Fatalf("re-open with same root failed: %v", err)
	}
	_ = st2.Close()

	// Opening with a different project_root must fail closed with ErrVaultMismatch.
	st3, err := Open(stateDir, otherRoot)
	if !errors.Is(err, ErrVaultMismatch) {
		if st3 != nil {
			_ = st3.Close()
		}
		t.Fatalf("Open with mismatched root error = %v, want ErrVaultMismatch", err)
	}
}

func TestOpenReadOnlyFastPathAndContracts(t *testing.T) {
	rootDir := testutil.TempDir(t)
	otherDir := testutil.TempDir(t)
	missingState := testutil.TempDir(t)
	canonRoot, err := workspace.ResolveRoot(rootDir)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	otherRoot, err := workspace.ResolveRoot(otherDir)
	if err != nil {
		t.Fatalf("ResolveRoot other: %v", err)
	}

	// Missing DB must return os.ErrNotExist immediately without creating index.sqlite3.
	if st, err := OpenReadOnly(missingState, canonRoot); !errors.Is(err, os.ErrNotExist) {
		if st != nil {
			_ = st.Close()
		}
		t.Fatalf("OpenReadOnly missing DB err = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(missingState, "index.sqlite3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly must not create missing DB file, stat err=%v", err)
	}

	// Create valid DB via Open, close, then verify OpenReadOnly succeeds and enforces read-only + vault binding.
	rw, err := Open(missingState, canonRoot)
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	_ = rw.Close()

	ro, err := OpenReadOnly(missingState, canonRoot)
	if err != nil {
		t.Fatalf("OpenReadOnly existing DB: %v", err)
	}
	defer ro.Close()

	if _, err := ro.Stats(context.Background()); err != nil {
		t.Fatalf("OpenReadOnly Stats: %v", err)
	}
	if _, err := ro.DB().Exec(`INSERT INTO metadata(key, value) VALUES ('ro_test', 'fail')`); err == nil {
		t.Fatal("expected write on OpenReadOnly store to fail")
	}

	if bad, err := OpenReadOnly(missingState, otherRoot); !errors.Is(err, ErrVaultMismatch) {
		if bad != nil {
			_ = bad.Close()
		}
		t.Fatalf("OpenReadOnly mismatch err = %v, want ErrVaultMismatch", err)
	}
}

func TestOpenTurkishVaultBinding(t *testing.T) {
	stateDir := testutil.TempDir(t)
	base := testutil.TempDir(t)
	trUpper := filepath.Join(base, "\u0130stanbul")     // İstanbul
	trLowerDot := filepath.Join(base, "i\u0307stanbul") // i̇stanbul (matches ProjectID on Windows/macOS)
	asciiUpper := filepath.Join(base, "Istanbul")       // ASCII I (must NOT match İ)

	st, err := Open(stateDir, trUpper)
	if err != nil {
		t.Fatalf("Open(trUpper): %v", err)
	}
	_ = st.Close()

	// ASCII Istanbul must always mismatch Turkish İstanbul.
	if stBad, err := Open(stateDir, asciiUpper); !errors.Is(err, ErrVaultMismatch) {
		if stBad != nil {
			_ = stBad.Close()
		}
		t.Fatalf("Open(asciiUpper) err = %v, want ErrVaultMismatch", err)
	}

	// Consistency with workspace.ProjectID / workspace.SameCanonicalRoot for İ vs i\u0307.
	stFold, err := Open(stateDir, trLowerDot)
	if workspace.IsPathCaseInsensitive(base) {
		if err != nil {
			t.Fatalf("Open(trLowerDot) on %s failed: %v", runtime.GOOS, err)
		}
		_ = stFold.Close()
	} else {
		if !errors.Is(err, ErrVaultMismatch) {
			if stFold != nil {
				_ = stFold.Close()
			}
			t.Fatalf("Open(trLowerDot) on %s err = %v, want ErrVaultMismatch", runtime.GOOS, err)
		}
	}
}

func TestSpawnBackgroundSyncValidationAndCmd(t *testing.T) {
	if err := SpawnBackgroundSync("", "/tmp/proj"); err == nil {
		t.Fatal("expected error for empty binaryPath")
	}
	if err := SpawnBackgroundSync("/usr/bin/kn", ""); err == nil {
		t.Fatal("expected error for empty projectRoot")
	}
	if err := SpawnBackgroundSync("/usr/bin/kn\x00bad", "/tmp/proj"); err == nil {
		t.Fatal("expected error for null byte in binaryPath")
	}
	if err := SpawnBackgroundSync("/usr/bin/kn", "/tmp/proj\x00bad"); err == nil {
		t.Fatal("expected error for null byte in projectRoot")
	}

	cmd, err := buildBackgroundSyncCmd("/fake/kn", "/fake/project")
	if err != nil {
		t.Fatalf("buildBackgroundSyncCmd: %v", err)
	}
	wantArgs := []string{"/fake/kn", "sync", "--bg", "--root", "/fake/project"}
	if len(cmd.Args) != len(wantArgs) {
		t.Fatalf("cmd.Args = %v, want %v", cmd.Args, wantArgs)
	}
	for i := range wantArgs {
		if cmd.Args[i] != wantArgs[i] {
			t.Fatalf("cmd.Args[%d] = %q, want %q", i, cmd.Args[i], wantArgs[i])
		}
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		t.Fatal("expected detached nil stdio streams")
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("expected platform SysProcAttr to be configured")
	}
}

func TestStoreRefusesNewerSchemaWithoutDroppingFTS(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	st, err := Open(stateDir, root)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE metadata SET value = '9.9' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	if st2, err := Open(stateDir, root); !errors.Is(err, ErrSchemaTooNew) {
		if st2 != nil {
			_ = st2.Close()
		}
		t.Fatalf("expected ErrSchemaTooNew when opening future schema 9.9, got st=%v err=%v", st2, err)
	}

	// Verify passages_fts was NOT dropped and schema_version was NOT downgraded.
	raw, err := OpenSQLiteReadOnly(filepath.Join(stateDir, "index.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var ver string
	if err := raw.QueryRow(`SELECT value FROM metadata WHERE key = 'schema_version'`).Scan(&ver); err != nil || ver != "9.9" {
		t.Fatalf("schema_version mutated on downgrade attempt: ver=%q err=%v", ver, err)
	}
	var tbl string
	if err := raw.QueryRow(`SELECT name FROM sqlite_master WHERE name = 'passages_fts'`).Scan(&tbl); err != nil || tbl != "passages_fts" {
		t.Fatalf("passages_fts was destructively dropped! err=%v", err)
	}
}

func TestStoreQuarantinesCorruptIndexAndRebuilds(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	dbPath := filepath.Join(stateDir, "index.sqlite3")
	if err := os.WriteFile(dbPath, []byte("not a valid sqlite database header garbage bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(stateDir, root)
	if err != nil {
		t.Fatalf("Open should quarantine corrupt index.sqlite3 and rebuild, got: %v", err)
	}
	defer st.Close()
	entries, _ := os.ReadDir(stateDir)
	foundCorrupt := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "index.sqlite3.corrupt-") {
			foundCorrupt = true
		}
	}
	if !foundCorrupt {
		t.Fatalf("expected quarantined index.sqlite3.corrupt-* file in %s", stateDir)
	}
	var flag string
	if err := st.DB().QueryRow(`SELECT value FROM metadata WHERE key = 'needs_full_reindex'`).Scan(&flag); err != nil || flag != "1" {
		t.Fatalf("expected needs_full_reindex=1 after rebuild, got flag=%q err=%v", flag, err)
	}
}

func TestSyncPathsAcceptsInRootAbsolutePath(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	wikiDir := filepath.Join(root, "brain", "wiki")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absWiki := filepath.Join(wikiDir, "guide.md")
	if err := os.WriteFile(absWiki, []byte("# Guide\n\nIngestSyncMarker42 verified.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	stats, err := st.SyncPaths(context.Background(), root, []string{absWiki})
	if err != nil {
		t.Fatalf("SyncPaths(absWiki): %v", err)
	}
	if stats.Indexed != 1 || stats.Errors != 0 {
		t.Fatalf("expected 1 indexed / 0 errors for in-root absolute path, got %+v", stats)
	}
}

// A test program that starts itself as a background sync runs all of its tests
// again, and every copy starts more of them.
func TestBackgroundSyncNeverMultiplies(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A program that cannot start shows whether a start was attempted.
	missing := exe + "-missing"
	if err := SpawnBackgroundSync(missing, testutil.TempDir(t)); err != nil {
		t.Fatalf("a test program tried to start a background sync: %v", err)
	}
	cmd, err := buildBackgroundSyncCmd(exe, testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Env, backgroundEnv+"=1") {
		t.Fatal("a background sync could start another one")
	}
}
