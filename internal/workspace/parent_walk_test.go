package workspace

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestFindTrustedAncestorFromSubdir(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(fakeHome, "work", "my-project")
	deep := filepath.Join(repo, "apps", "api", "internal", "handler")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	restoreHome := SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	canonRepo, err := ResolveRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := StateDir(canonRepo, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTrust(sd, canonRepo); err != nil {
		t.Fatal(err)
	}

	gotRoot, gotState, ok := FindTrustedAncestor(deep, stateBase)
	if !ok {
		t.Fatalf("expected FindTrustedAncestor to locate %q from %q", canonRepo, deep)
	}
	if !SameCanonicalRoot(gotRoot, canonRepo) {
		t.Fatalf("root mismatch: got %q want %q", gotRoot, canonRepo)
	}
	if !SameCanonicalRoot(gotState, sd) {
		t.Fatalf("stateDir mismatch: got %q want %q", gotState, sd)
	}
}

func TestFindTrustedAncestorStopsAtUntrustedGitAndBrainBoundaries(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	outer := filepath.Join(fakeHome, "workspace")
	childGit := filepath.Join(outer, "untrusted-child-repo")
	childGitSub := filepath.Join(childGit, "src", "pkg")
	childBrain := filepath.Join(outer, "untrusted-non-git")
	childBrainSub := filepath.Join(childBrain, "docs")

	for _, d := range []string{filepath.Join(childGit, ".git"), childGitSub, filepath.Join(childBrain, "brain"), childBrainSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	restoreHome := SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	canonOuter, err := ResolveRoot(outer)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := StateDir(canonOuter, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTrust(sd, canonOuter); err != nil {
		t.Fatal(err)
	}

	if got, _, ok := FindTrustedAncestor(childGitSub, stateBase); ok {
		t.Fatalf("untrusted child .git repo must not inherit parent trust (got %q)", got)
	}
	if got, _, ok := FindTrustedAncestor(childBrainSub, stateBase); ok {
		t.Fatalf("untrusted child brain/ dir must not inherit parent trust (got %q)", got)
	}
}

func TestFindTrustedAncestorUninitializedZeroStateCreated(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state-fresh")
	deep := filepath.Join(fakeHome, "a", "b", "c", "d", "e")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	restoreHome := SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	if _, _, ok := FindTrustedAncestor(deep, stateBase); ok {
		t.Fatal("expected false for uninitialized directory")
	}
	if _, err := os.Stat(stateBase); !os.IsNotExist(err) {
		t.Fatalf("FindTrustedAncestor must never create stateBase, got err=%v", err)
	}
}

func TestWorktreeRevokeBlocksInheritedTrustAndWriteTrustClears(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := filepath.Join(base, "state")
	mainRepo := filepath.Join(base, "main-repo")
	wtRepo := filepath.Join(base, "wt-repo")
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	canonMain, _ := ResolveRoot(mainRepo)
	canonWT, _ := ResolveRoot(wtRepo)
	if err := os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(canonWT, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mainSD, err := StateDir(canonMain, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTrust(mainSD, canonMain); err != nil {
		t.Fatal(err)
	}
	wtSD, err := StateDirPath(canonWT, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if !IsTrusted(wtSD, canonWT) {
		t.Fatal("expected linked worktree to inherit main repo trust")
	}
	if err := os.MkdirAll(wtSD, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteWorktreeRevoked(wtSD, canonWT); err != nil {
		t.Fatal(err)
	}
	if IsTrusted(wtSD, canonWT) {
		t.Fatal("revoked linked worktree must not inherit main repo trust")
	}
	if err := WriteTrust(wtSD, canonWT); err != nil {
		t.Fatal(err)
	}
	if !IsTrusted(wtSD, canonWT) {
		t.Fatal("explicit WriteTrust must clear revocation and re-trust worktree")
	}
}

func TestResolveVerifiedGitCommonDirRejectsNonDotGitBacklink(t *testing.T) {
	base := testutil.TempDir(t)
	mainRepo := filepath.Join(base, "main-repo")
	wtRepo := filepath.Join(base, "wt-repo")
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	canonWT, _ := ResolveRoot(wtRepo)
	_ = os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644)
	// Forged backlink points to a non-.git filename inside canonWT.
	_ = os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(canonWT, "not-git")+"\n"), 0o644)

	if _, _, _, ok := ResolveVerifiedGitCommonDir(canonWT); ok {
		t.Fatal("expected ResolveVerifiedGitCommonDir to reject non-.git backlink")
	}
}

func TestWriteTrustFailurePreservesWorktreeRevocation(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := filepath.Join(base, "state")
	mainRepo := filepath.Join(base, "main-repo")
	wtRepo := filepath.Join(base, "wt-repo")
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	canonMain, _ := ResolveRoot(mainRepo)
	canonWT, _ := ResolveRoot(wtRepo)
	_ = os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(canonWT, ".git")+"\n"), 0o644)

	mainSD, err := StateDir(canonMain, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTrust(mainSD, canonMain); err != nil {
		t.Fatal(err)
	}
	wtSD, err := StateDir(canonWT, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteWorktreeRevoked(wtSD, canonWT); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted/failed WriteTrust before atomic rename commits.
	origWriteSync := atomicWriteAndSyncFn
	atomicWriteAndSyncFn = func(f *os.File, data []byte) error {
		return os.ErrPermission
	}
	err = WriteTrust(wtSD, canonWT)
	atomicWriteAndSyncFn = origWriteSync
	if err == nil {
		t.Fatal("expected WriteTrust to fail on injected write/sync failure")
	}
	if !IsWorktreeRevoked(wtSD, canonWT) {
		t.Fatal("failed/interrupted WriteTrust must preserve revoked trust.json atomically")
	}
	if IsTrusted(wtSD, canonWT) {
		t.Fatal("revoked worktree must remain untrusted after failed/interrupted WriteTrust")
	}
	// Corrupt/malformed trust.json in a worktree MUST fail closed and block main-repo inheritance.
	if err := WriteFileAtomic(filepath.Join(wtSD, "trust.json"), []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !IsWorktreeRevoked(wtSD, canonWT) || IsTrusted(wtSD, canonWT) {
		t.Fatal("malformed trust.json must fail closed and block inherited main-repo trust")
	}
	// Legacy pre-v2.4.3 revoked.json without trust.json must also block inherited trust.
	_ = os.Remove(filepath.Join(wtSD, "trust.json"))
	if err := WriteFileAtomic(filepath.Join(wtSD, worktreeRevokedFile), []byte(`{"schema_version":2,"project_root":`+strconv.Quote(canonWT)+`,"project_id":"`+ProjectID(canonWT)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !IsWorktreeRevoked(wtSD, canonWT) || IsTrusted(wtSD, canonWT) {
		t.Fatal("legacy revoked.json without trust.json must block inherited main-repo trust")
	}
	// Single atomic WriteTrustWithToken must supersede legacy revoked.json and trust cleanly.
	if err := WriteTrustWithToken(wtSD, canonWT, "tok-atomic"); err != nil {
		t.Fatalf("WriteTrustWithToken: %v", err)
	}
	if IsWorktreeRevoked(wtSD, canonWT) || !TrustMatchesToken(wtSD, canonWT, "tok-atomic") {
		t.Fatal("WriteTrustWithToken must atomically transition revoked worktree to trusted")
	}
}
