package workspace

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestResolveRoot(t *testing.T) {
	base := testutil.TempDir(t)

	// Unicode + Turkish İ/ı + spaces
	unicodeDir := filepath.Join(base, "İstanbul Işık Projesi")
	if err := os.MkdirAll(unicodeDir, 0o755); err != nil {
		t.Fatalf("mkdir unicode dir: %v", err)
	}

	got, err := ResolveRoot(unicodeDir)
	if err != nil {
		t.Fatalf("ResolveRoot(unicodeDir) error: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("expected absolute path, got %q", got)
	}
	if !strings.HasSuffix(got, "İstanbul Işık Projesi") {
		t.Fatalf("expected Turkish directory suffix preserved, got %q", got)
	}

	// Non-existent path fails
	if _, err := ResolveRoot(filepath.Join(base, "does-not-exist")); err == nil {
		t.Fatal("expected error for non-existent path")
	}

	// Regular file fails
	filePath := filepath.Join(base, "file.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := ResolveRoot(filePath); err == nil {
		t.Fatal("expected error for regular file")
	}

	// Empty string fails
	if _, err := ResolveRoot("   "); err == nil {
		t.Fatal("expected error for blank path")
	}

	// Symlink or Windows directory junction resolves to canonical target
	linkPath := filepath.Join(base, "link-to-unicode")
	linkOK := os.Symlink(unicodeDir, linkPath) == nil
	if !linkOK && runtime.GOOS == "windows" {
		linkOK = exec.Command("cmd", "/c", "mklink", "/J", linkPath, unicodeDir).Run() == nil
	}
	if linkOK {
		resolvedLink, err := ResolveRoot(linkPath)
		if err != nil {
			t.Fatalf("ResolveRoot(link) error: %v", err)
		}
		if resolvedLink != got {
			t.Fatalf("link resolved to %q, want %q", resolvedLink, got)
		}
	}
}

func TestProjectID(t *testing.T) {
	hex16 := regexp.MustCompile(`^[0-9a-f]{16}$`)

	tests := []struct {
		name      string
		goos      string
		a         string
		b         string
		wantEqual bool
	}{
		{
			name:      "windows case and slash insensitive",
			goos:      "windows",
			a:         `C:\Users\Dev\KeepNeuro`,
			b:         `c:/users/dev/keepneuro/`,
			wantEqual: true,
		},
		{
			name:      "darwin case insensitive",
			goos:      "darwin",
			a:         "/Users/Dev/KeepNeuro",
			b:         "/users/dev/keepneuro/",
			wantEqual: true,
		},
		{
			name:      "linux case sensitive",
			goos:      "linux",
			a:         "/home/Dev/KeepNeuro",
			b:         "/home/dev/keepneuro",
			wantEqual: false,
		},
		{
			name:      "turkish I-dot and dotless-i distinct on windows",
			goos:      "windows",
			a:         `C:\Projeler\İstanbul`,
			b:         `C:\Projeler\ışık`,
			wantEqual: false,
		},
		{
			name:      "turkish U+0130 Istanbul vs ASCII Istanbul distinct on windows",
			goos:      "windows",
			a:         `C:\Projeler\İstanbul`,
			b:         `C:\Projeler\Istanbul`,
			wantEqual: false,
		},
		{
			name:      "turkish U+0130 Istanbul vs ASCII Istanbul distinct on darwin",
			goos:      "darwin",
			a:         "/Users/Dev/İstanbul",
			b:         "/Users/Dev/Istanbul",
			wantEqual: false,
		},
		{
			name:      "darwin NFC and NFD Istanbul hash identically",
			goos:      "darwin",
			a:         "/Users/Dev/İstanbul",
			b:         "/Users/Dev/I\u0307stanbul",
			wantEqual: true,
		},
		{
			name:      "darwin NFC and NFD Umit hash identically",
			goos:      "darwin",
			a:         "/Users/Dev/Ümit",
			b:         "/Users/Dev/U\u0308mit",
			wantEqual: true,
		},
		{
			name:      "windows UNC prefix preserved distinctly from root path",
			goos:      "windows",
			a:         `\\Server\Share\Proj\`,
			b:         `/Server/Share/Proj`,
			wantEqual: false,
		},
		{
			name:      "windows UNC case insensitive match",
			goos:      "windows",
			a:         `\\Server\Share\Proj\`,
			b:         `//server/share/proj`,
			wantEqual: true,
		},
		{
			name:      "turkish deterministic with mixed ASCII case",
			goos:      "windows",
			a:         `C:\Projeler\İstanbul\ışık`,
			b:         `c:/projeler/İstanbul/ışık`,
			wantEqual: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idA := projectIDForOS(tc.a, tc.goos)
			idB := projectIDForOS(tc.b, tc.goos)
			if !hex16.MatchString(idA) {
				t.Fatalf("idA %q is not 16 lowercase hex chars", idA)
			}
			if !hex16.MatchString(idB) {
				t.Fatalf("idB %q is not 16 lowercase hex chars", idB)
			}
			if (idA == idB) != tc.wantEqual {
				t.Fatalf("projectIDForOS(%q)=%q vs (%q)=%q: equal=%v, want %v", tc.a, idA, tc.b, idB, idA == idB, tc.wantEqual)
			}
		})
	}

	// ProjectID uses runtime.GOOS deterministically
	p := filepath.Join(testutil.TempDir(t), "İstanbul", "ışık")
	id1 := ProjectID(p)
	id2 := ProjectID(p)
	if id1 != id2 || !hex16.MatchString(id1) {
		t.Fatalf("ProjectID non-deterministic or invalid: %q vs %q", id1, id2)
	}
}

func TestStateDir(t *testing.T) {
	root := testutil.TempDir(t)
	canonRoot, err := ResolveRoot(root)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}

	// Override outside repo succeeds and creates projects/<id>
	override := testutil.TempDir(t)
	sd, err := StateDir(canonRoot, override)
	if err != nil {
		t.Fatalf("StateDir(override) error: %v", err)
	}
	wantSuffix := filepath.Join("projects", ProjectID(canonRoot))
	if !strings.HasSuffix(sd, wantSuffix) {
		t.Fatalf("StateDir %q missing suffix %q", sd, wantSuffix)
	}
	fi, err := os.Stat(sd)
	if err != nil || !fi.IsDir() {
		t.Fatalf("StateDir did not create directory %q: %v", sd, err)
	}

	// Refuses override anywhere inside <root> (including repo root and <root>/brain)
	brainDir := filepath.Join(canonRoot, "brain")
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatalf("mkdir brain: %v", err)
	}
	badOverrides := []string{
		canonRoot,
		filepath.Join(canonRoot, ".keepneuro-state"),
		brainDir,
		filepath.Join(brainDir, "state"),
		filepath.Join(canonRoot, "sub", "..", "brain", "nested"),
	}
	for _, bad := range badOverrides {
		if got, err := StateDir(canonRoot, bad); err == nil {
			t.Fatalf("StateDir(%q) should fail when inside project root, got %q", bad, got)
		}
	}

	// Refuses override symlink/junction resolving inside <root>/brain
	linkToBrain := filepath.Join(testutil.TempDir(t), "brain-link")
	linkOK := os.Symlink(brainDir, linkToBrain) == nil
	if !linkOK && runtime.GOOS == "windows" {
		linkOK = exec.Command("cmd", "/c", "mklink", "/J", linkToBrain, brainDir).Run() == nil
	}
	if linkOK {
		if got, err := StateDir(canonRoot, linkToBrain); err == nil {
			t.Fatalf("StateDir(linkToBrain=%q) should fail when resolving inside brain/, got %q", linkToBrain, got)
		}
	}

	// Default OS state base dir mapping
	baseWin, err := defaultStateBaseDir("windows",
		func(k string) string {
			if k == "LOCALAPPDATA" {
				return `C:\Users\Test\AppData\Local`
			}
			return ""
		},
		func() (string, error) { return `C:\Users\Test`, nil },
		func() (string, error) { return `C:\Users\Test\AppData\Local`, nil },
	)
	if err != nil || !strings.Contains(strings.ToLower(baseWin), "keepneuro") {
		t.Fatalf("windows base dir unexpected: %q, err=%v", baseWin, err)
	}

	baseMac, err := defaultStateBaseDir("darwin",
		func(string) string { return "" },
		func() (string, error) { return "/Users/test", nil },
		func() (string, error) { return "/Users/test/Library/Caches", nil },
	)
	if err != nil || !strings.Contains(filepath.ToSlash(baseMac), "Library/Application Support/keepneuro") {
		t.Fatalf("darwin base dir unexpected: %q, err=%v", baseMac, err)
	}

	baseLinuxXDG, err := defaultStateBaseDir("linux",
		func(k string) string {
			if k == "XDG_DATA_HOME" {
				return "/custom/xdg"
			}
			return ""
		},
		func() (string, error) { return "/home/test", nil },
		func() (string, error) { return "/home/test/.cache", nil },
	)
	if err != nil || filepath.ToSlash(baseLinuxXDG) != "/custom/xdg/keepneuro" {
		t.Fatalf("linux XDG base dir unexpected: %q, err=%v", baseLinuxXDG, err)
	}

	baseLinuxDefault, err := defaultStateBaseDir("linux",
		func(string) string { return "" },
		func() (string, error) { return "/home/test", nil },
		func() (string, error) { return "/home/test/.cache", nil },
	)
	if err != nil || filepath.ToSlash(baseLinuxDefault) != "/home/test/.local/share/keepneuro" {
		t.Fatalf("linux default base dir unexpected: %q, err=%v", baseLinuxDefault, err)
	}
}

func TestTrust(t *testing.T) {
	root := testutil.TempDir(t)
	canonRoot, err := ResolveRoot(root)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	otherRoot, err := ResolveRoot(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("ResolveRoot other: %v", err)
	}
	stateDir := testutil.TempDir(t)

	// Untrusted by default
	if IsTrusted(stateDir, canonRoot) {
		t.Fatal("expected IsTrusted=false before WriteTrust")
	}

	if err := WriteTrust(stateDir, canonRoot); err != nil {
		t.Fatalf("WriteTrust: %v", err)
	}

	if !IsTrusted(stateDir, canonRoot) {
		t.Fatal("expected IsTrusted=true after WriteTrust")
	}

	// Case variation on Windows/macOS still matches
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if !IsTrusted(stateDir, strings.ToUpper(canonRoot)) {
			t.Fatal("expected OS-aware case match on trust check")
		}
	}

	// Mismatched root must be untrusted
	if IsTrusted(stateDir, otherRoot) {
		t.Fatal("expected IsTrusted=false for mismatched canonicalRoot")
	}

	// Verify trust.json schema contents
	raw, err := os.ReadFile(filepath.Join(stateDir, "trust.json"))
	if err != nil {
		t.Fatalf("read trust.json: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal trust.json: %v", err)
	}
	if payload["schema_version"] != float64(2) {
		t.Fatalf("schema_version=%v, want 2", payload["schema_version"])
	}
	if payload["project_id"] != ProjectID(canonRoot) {
		t.Fatalf("project_id=%v, want %s", payload["project_id"], ProjectID(canonRoot))
	}

	// Corrupt trust.json fails closed
	if err := os.WriteFile(filepath.Join(stateDir, "trust.json"), []byte("{bad json"), 0o600); err != nil {
		t.Fatalf("write corrupt trust.json: %v", err)
	}
	if IsTrusted(stateDir, canonRoot) {
		t.Fatal("expected IsTrusted=false on corrupt trust.json")
	}
}

func TestGitWorktreeTrustBidirectionalAndRejectsSpoof(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	mainRepo := filepath.Join(base, "main-repo")
	wtDir := filepath.Join(base, "wt-feature")
	spoofDir := filepath.Join(base, "spoof-repo")
	wtMetaDir := filepath.Join(mainRepo, ".git", "worktrees", "wt-feature")
	for _, d := range []string{mainRepo, wtDir, spoofDir, wtMetaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	canonMain, err := ResolveRoot(mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	canonWT, err := ResolveRoot(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	canonSpoof, err := ResolveRoot(spoofDir)
	if err != nil {
		t.Fatal(err)
	}

	// Wire legitimate bidirectional git worktree links.
	if err := os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtMetaDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMetaDir, "gitdir"), []byte(filepath.Join(canonWT, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMetaDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Spoofed repo points its .git at the same trusted worktree metadata, but gitdir does NOT point back to spoof!
	if err := os.WriteFile(filepath.Join(canonSpoof, ".git"), []byte("gitdir: "+wtMetaDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mainState, err := StateDir(canonMain, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	wtState, err := StateDir(canonWT, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	spoofState, err := StateDir(canonSpoof, stateBase)
	if err != nil {
		t.Fatal(err)
	}

	// Before trusting mainRepo, worktree is untrusted.
	if IsTrusted(wtState, canonWT) {
		t.Fatal("expected worktree untrusted before mainRepo is trusted")
	}

	// Trust mainRepo -> legitimate bidirectional worktree inherits trust, spoofed repo stays untrusted.
	if err := WriteTrust(mainState, canonMain); err != nil {
		t.Fatal(err)
	}
	if !IsTrusted(wtState, canonWT) {
		t.Fatal("expected legitimate bidirectional git worktree to inherit main repo trust")
	}
	if IsTrusted(spoofState, canonSpoof) {
		t.Fatal("expected spoofed .git worktree pointer to be REJECTED")
	}

	// Attacker-controlled fake worktree metadata dir outside mainRepo/.git/worktrees/ must ALSO be REJECTED!
	evilRepo := filepath.Join(base, "evil-repo")
	evilMeta := filepath.Join(evilRepo, "fake-wt-meta")
	if err := os.MkdirAll(evilMeta, 0o755); err != nil {
		t.Fatal(err)
	}
	canonEvil, err := ResolveRoot(evilRepo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonEvil, ".git"), []byte("gitdir: "+evilMeta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilMeta, "gitdir"), []byte(filepath.Join(canonEvil, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilMeta, "commondir"), []byte(filepath.Join(canonMain, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	evilState, err := StateDir(canonEvil, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if IsTrusted(evilState, canonEvil) {
		t.Fatal("expected attacker-owned fake worktree metadata outside .git/worktrees/ to be REJECTED")
	}
}
