package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestIgnoreMatcherGitInfoExcludeAndBalancedBlocks(t *testing.T) {
	root := testutil.TempDir(t)
	gitInfoDir := filepath.Join(root, ".git", "info")
	if err := os.MkdirAll(gitInfoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "brain", "memory"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Balanced KeepNeuro --local block must be skipped (so brain/ stays indexed),
	// while user rules in .git/info/exclude are honored at gitignore(5) precedence
	// (root .gitignore negation can override .git/info/exclude).
	excludeContent := "" +
		"# user local secret rule\n" +
		"local-secret.md\n" +
		"*.tmpdoc\n" +
		"# BEGIN keepneuro-v2:abc123\n" +
		"brain/\n" +
		"# END keepneuro-v2:abc123\n"
	if err := os.WriteFile(filepath.Join(gitInfoDir, "exclude"), []byte(excludeContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("!keep.tmpdoc\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"NewIgnoreMatcher", "NewIgnoreMatcherForPaths"} {
		t.Run(name, func(t *testing.T) {
			var (
				m   *IgnoreMatcher
				err error
			)
			if name == "NewIgnoreMatcher" {
				m, err = NewIgnoreMatcher(root)
			} else {
				m, err = NewIgnoreMatcherForPaths(root, []string{"local-secret.md", "keep.tmpdoc", "drop.tmpdoc", "brain/memory/a.md"})
			}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if !m.Match("local-secret.md", false) {
				t.Fatalf("expected .git/info/exclude rule to ignore local-secret.md")
			}
			if !m.Match("drop.tmpdoc", false) {
				t.Fatalf("expected .git/info/exclude *.tmpdoc to ignore drop.tmpdoc")
			}
			if m.Match("keep.tmpdoc", false) {
				t.Fatalf("expected root .gitignore !keep.tmpdoc to override .git/info/exclude *.tmpdoc")
			}
			if m.Match("brain/memory/a.md", false) {
				t.Fatalf("balanced KeepNeuro --local block must not self-ignore brain/")
			}
		})
	}

	// Unclosed/malformed # BEGIN keepneuro-v2 marker MUST NOT suppress subsequent user rules (fail-closed).
	unclosed := "# BEGIN keepneuro-v2:spoofed\nsecret-after-unclosed.md\n"
	if err := os.WriteFile(filepath.Join(gitInfoDir, "exclude"), []byte(unclosed), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher with unclosed marker: %v", err)
	}
	if !m.Match("secret-after-unclosed.md", false) {
		t.Fatalf("unclosed # BEGIN keepneuro-v2 must fail closed and keep subsequent exclude rules active")
	}
}

func TestIgnoreMatcherFailClosedMalformedGlobAndNestedSubtree(t *testing.T) {
	t.Run("root_malformed_glob_fails_closed", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("[z-a].txt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIgnoreMatcher(root); err == nil {
			t.Fatalf("expected malformed root .gitignore glob to fail closed")
		}
	})

	t.Run("nested_malformed_glob_excludes_subtree_even_with_later_negation", func(t *testing.T) {
		root := testutil.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "sub", ".gitignore"), []byte("[z-a].secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "brain", ".brain-ignore"), []byte("!sub/leak.txt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := NewIgnoreMatcher(root)
		if err != nil {
			t.Fatalf("NewIgnoreMatcher should keep working while excluding bad subtree: %v", err)
		}
		if !m.Match("sub/leak.txt", false) {
			t.Fatalf("expected failed nested .gitignore subtree to remain ignored despite later negation")
		}
	})
}

func TestLockTouchPreventsStaleReclaimAndCrossHostSkipsPIDCheck(t *testing.T) {
	t.Run("touch_keeps_live_lock_fresh_past_created_at", func(t *testing.T) {
		lockPath := filepath.Join(testutil.TempDir(t), "touch.lock")
		fl, err := acquireManagedLockWithAge(lockPath, time.Second, 80*time.Millisecond)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer fl.Release()

		time.Sleep(50 * time.Millisecond)
		if !fl.Touch() {
			t.Fatalf("expected Touch() to succeed while lock is owned")
		}
		time.Sleep(50 * time.Millisecond)
		// Total elapsed > 80ms since CreatedAt, but < 80ms since Touch().
		if isLockStale(lockPath, 80*time.Millisecond) {
			t.Fatalf("lock refreshed by Touch() must not be considered stale")
		}
	})

	t.Run("different_host_skips_dead_pid_fast_reclaim", func(t *testing.T) {
		lockPath := filepath.Join(testutil.TempDir(t), "crosshost.lock")
		created := time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339Nano)
		payload := `{"pid":4194303,"host":"other-container-host-xyz","token":"remote","created_at":"` + created + `"}`
		if err := os.WriteFile(lockPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if isLockStale(lockPath, 10*time.Minute) {
			t.Fatalf("cross-host lock must not be reclaimed early via local PID check")
		}
	})
}

func TestScanGitExcludeBlocksRejectsNestedUnclosedBegin(t *testing.T) {
	root := testutil.TempDir(t)
	gitInfoDir := filepath.Join(root, ".git", "info")
	if err := os.MkdirAll(gitInfoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// An unclosed outer # BEGIN followed by a real user secret rule and THEN a valid # BEGIN ... # END
	// block must NOT swallow the intervening user rule, while still stripping the valid KeepNeuro block.
	content := "" +
		"# BEGIN keepneuro-v2:unclosed\n" +
		"secret-between-markers.txt\n" +
		"# BEGIN keepneuro-v2:valid123\n" +
		"brain/\n" +
		"# END keepneuro-v2:valid123\n"
	if err := os.WriteFile(filepath.Join(gitInfoDir, "exclude"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewIgnoreMatcher(root)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher: %v", err)
	}
	if !m.Match("secret-between-markers.txt", false) {
		t.Fatalf("unclosed outer # BEGIN swallowed intervening user exclude rule")
	}
	if m.Match("brain/memory/a.md", false) {
		t.Fatalf("valid inner KeepNeuro --local block should still be stripped so brain/ stays indexed")
	}
	// Also verify FindGitExcludeBlock matches ONLY the valid inner block and never spans across the unclosed outer marker.
	start, end, ok := FindGitExcludeBlock(content, "valid123")
	if !ok {
		t.Fatal("expected FindGitExcludeBlock to find valid123")
	}
	matched := content[start:end]
	if matched != "# BEGIN keepneuro-v2:valid123\nbrain/\n# END keepneuro-v2:valid123" {
		t.Fatalf("FindGitExcludeBlock matched unexpected span: %q", matched)
	}
}

func TestWriteFileAtomicInRootCreateOnlyAndPreHash(t *testing.T) {
	dir := testutil.TempDir(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := WriteFileAtomicInRoot(root, dir, "sub/cfg.json", []byte(`{"v":1}`), 0o644, true, ""); err != nil {
		t.Fatalf("initial createOnly write: %v", err)
	}
	// Concurrent createOnly MUST fail with os.ErrExist without clobbering existing content.
	if err := WriteFileAtomicInRoot(root, dir, "sub/cfg.json", []byte(`{"v":2}`), 0o644, true, ""); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on second createOnly write, got: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "sub", "cfg.json"))
	if string(got) != `{"v":1}` {
		t.Fatalf("createOnly clobbered existing file: %q", string(got))
	}

	// Wrong expectedPreHash MUST fail without clobbering.
	if err := WriteFileAtomicInRoot(root, dir, "sub/cfg.json", []byte(`{"v":3}`), 0o644, false, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
		t.Fatal("expected mismatching expectedPreHash to fail")
	}
	got2, _ := os.ReadFile(filepath.Join(dir, "sub", "cfg.json"))
	if string(got2) != `{"v":1}` {
		t.Fatalf("mismatched expectedPreHash clobbered file: %q", string(got2))
	}

	// Matching expectedPreHash succeeds atomically.
	sum := sha256.Sum256([]byte(`{"v":1}`))
	if err := WriteFileAtomicInRoot(root, dir, "sub/cfg.json", []byte(`{"v":4}`), 0o644, false, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("matching expectedPreHash update failed: %v", err)
	}
	got3, _ := os.ReadFile(filepath.Join(dir, "sub", "cfg.json"))
	if string(got3) != `{"v":4}` {
		t.Fatalf("expected updated content, got: %q", string(got3))
	}
}

func TestWriteTrustClearsRevocationBeforeTrust(t *testing.T) {
	base := testutil.TempDir(t)
	stateDir := filepath.Join(base, "state")
	repo := filepath.Join(base, "wt-child")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	canon, err := ResolveRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteWorktreeRevoked(stateDir, canon); err != nil {
		t.Fatalf("WriteWorktreeRevoked: %v", err)
	}
	if !IsWorktreeRevoked(stateDir, canon) {
		t.Fatal("expected worktree to be revoked before WriteTrustWithToken")
	}
	if err := WriteTrustWithToken(stateDir, canon, "v243-tok"); err != nil {
		t.Fatalf("WriteTrustWithToken: %v", err)
	}
	if IsWorktreeRevoked(stateDir, canon) {
		t.Fatal("expected WriteTrustWithToken to clear worktree revocation")
	}
	if !TrustMatchesToken(stateDir, canon, "v243-tok") {
		t.Fatal("expected TrustMatchesToken to succeed immediately after WriteTrustWithToken")
	}
}

func TestDarwinCaseSensitiveProjectIDNoCollisionWithLegacyLowercase(t *testing.T) {
	upper := "/private/tmp/Repo"
	lower := "/private/tmp/repo"
	idUpper := projectIDCaseSensitiveDarwin(upper)
	idLower := projectIDCaseSensitiveDarwin(lower)
	legacy := projectIDForOS(upper, "darwin")
	if idUpper == idLower {
		t.Fatalf("case-sensitive darwin IDs collided: %s == %s", idUpper, idLower)
	}
	if idUpper == legacy || idLower == legacy {
		t.Fatalf("domain-separated darwin ID collided with v2.4.2 legacy ID: upper=%s lower=%s legacy=%s", idUpper, idLower, legacy)
	}
}

func TestWriteFileAtomicInRootCheckedRejectsIgnoredTarget(t *testing.T) {
	dir := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("secret/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	matcher, err := NewIgnoreMatcherForRoot(root, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomicInRootChecked(root, dir, "secret/blocked.md", []byte("nope"), 0o644, true, "", matcher); !errors.Is(err, ErrIgnoredPath) {
		t.Fatalf("expected ErrIgnoredPath for ignored target, got: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "secret", "blocked.md")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("ignored target must not be written, stat err=%v", serr)
	}
}

func TestIgnoreMatcherHonorsSeparateGitDirInfoExclude(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "worktree-sep")
	sepGit := filepath.Join(base, "separate-git-dir")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", "--separate-git-dir="+sepGit, repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --separate-git-dir: %v\n%s", err, string(out))
	}
	if err := os.MkdirAll(filepath.Join(sepGit, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sepGit, "info", "exclude"), []byte("private-sep.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canon, err := ResolveRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewIgnoreMatcher(canon)
	if err != nil {
		t.Fatalf("NewIgnoreMatcher with --separate-git-dir: %v", err)
	}
	if !m.Match("private-sep.md", false) {
		t.Fatal("expected NewIgnoreMatcher to honor info/exclude inside --separate-git-dir")
	}
}
