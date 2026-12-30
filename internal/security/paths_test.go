package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func TestSafeJoin_ValidAndInvalidPaths(t *testing.T) {
	root := testutil.TempDir(t)
	existingDir := filepath.Join(root, "brain", "solved")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(existingDir, "note.md")
	if err := os.WriteFile(existingFile, []byte("# note\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		root    string
		rel     string
		wantErr bool
		wantRel string
	}{
		{name: "existing nested file", root: root, rel: "brain/solved/note.md", wantRel: filepath.Join("brain", "solved", "note.md")},
		{name: "non-existent file in existing dir", root: root, rel: "brain/solved/new-record.md", wantRel: filepath.Join("brain", "solved", "new-record.md")},
		{name: "non-existent nested dirs", root: root, rel: "brain/wiki/sub/deep.md", wantRel: filepath.Join("brain", "wiki", "sub", "deep.md")},
		{name: "clean internal dotdot stays inside", root: root, rel: "brain/solved/../decisions/d1.md", wantRel: filepath.Join("brain", "decisions", "d1.md")},
		{name: "empty root rejected", root: "", rel: "brain/note.md", wantErr: true},
		{name: "null byte in rel rejected", root: root, rel: "brain/note\x00.md", wantErr: true},
		{name: "null byte in root rejected", root: root + "\x00", rel: "brain/note.md", wantErr: true},
		{name: "parent traversal rejected", root: root, rel: "../outside.txt", wantErr: true},
		{name: "nested parent traversal rejected", root: root, rel: "brain/../../outside.txt", wantErr: true},
		{name: "backslash parent traversal rejected", root: root, rel: `brain\..\..\outside.txt`, wantErr: true},
		{name: "unix absolute path rejected", root: root, rel: "/etc/passwd", wantErr: true},
		{name: "windows absolute path rejected", root: root, rel: `C:\Windows\System32\cmd.exe`, wantErr: true},
		{name: "windows drive-relative path rejected", root: root, rel: `C:foo\bar.txt`, wantErr: true},
		{name: "unc path rejected", root: root, rel: `\\server\share\secret.txt`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SafeJoin(tc.root, tc.rel)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SafeJoin(%q, %q) = %q, want error", tc.root, tc.rel, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SafeJoin(%q, %q) unexpected error: %v", tc.root, tc.rel, err)
			}
			want := filepath.Join(resolvedRoot, tc.wantRel)
			if !samePath(got, want) {
				t.Fatalf("SafeJoin(%q, %q) = %q, want %q", tc.root, tc.rel, got, want)
			}
		})
	}
}

func TestIsWithin_WindowsCaseFolding(t *testing.T) {
	if foldWindowsPath(`C:\Temp\`+"\u0130stanbul") == foldWindowsPath(`C:\Temp\Istanbul`) {
		t.Fatalf("foldWindowsPath must keep Turkish U+0130 distinct from ASCII I")
	}
	if foldWindowsPath(`C:\Temp\`+"\u0130stanbul") != foldWindowsPath(`C:\Temp\i`+"\u0307stanbul") {
		t.Fatalf("foldWindowsPath must match U+0130 with i+combining-dot")
	}
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific case-folding check")
	}
	if !isWithin(`C:\Temp\ProjectRoot`, `c:\temp\projectroot\brain\note.md`) {
		t.Fatalf("expected case-folded child path to be within root on Windows")
	}
	if isWithin(`C:\Temp\ProjectRoot`, `c:\temp\projectroot_other\note.md`) {
		t.Fatalf("expected sibling prefix directory to NOT be within root on Windows")
	}
	if isWithin(`C:\Temp\`+"\u0130stanbul", `C:\Temp\Istanbul\note.md`) {
		t.Fatalf("Turkish İstanbul root must NOT contain ASCII Istanbul child on Windows")
	}
	if !isWithin(`C:\Temp\`+"\u0130stanbul", `c:\temp\i`+"\u0307stanbul\\note.md") {
		t.Fatalf("Turkish İstanbul root should match i\\u0307stanbul child on Windows")
	}
}

func TestSafeJoin_BlocksSymlinkAndJunctionEscape(t *testing.T) {
	parent := testutil.TempDir(t)
	root := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	linkDir := filepath.Join(root, "escape_dir")
	linkCreated := false
	if err := os.Symlink(outside, linkDir); err == nil {
		linkCreated = true
	} else if runtime.GOOS == "windows" {
		// Directory junctions work without admin privileges on Windows.
		cmd := exec.Command("cmd", "/c", "mklink", "/J", linkDir, outside)
		if out, jerr := cmd.CombinedOutput(); jerr == nil {
			linkCreated = true
		} else {
			t.Skipf("OS denied symlink (%v) and junction (%v: %s)", err, jerr, string(out))
		}
	} else {
		t.Skipf("OS denied symlink creation: %v", err)
	}

	if !linkCreated {
		t.Skip("could not create directory link")
	}

	if got, err := SafeJoin(root, "escape_dir"); err == nil {
		t.Fatalf("expected error for escaping link dir, got %q", got)
	}
	if got, err := SafeJoin(root, "escape_dir/secret.txt"); err == nil {
		t.Fatalf("expected error for existing file via escaping link, got %q", got)
	}
	if got, err := SafeJoin(root, "escape_dir/new_dir/created.md"); err == nil {
		t.Fatalf("expected error for non-existent file via escaping link, got %q", got)
	}

	fileLink := filepath.Join(root, "escape_file.txt")
	if err := os.Symlink(outsideFile, fileLink); err == nil {
		if got, err := SafeJoin(root, "escape_file.txt"); err == nil {
			t.Fatalf("expected error for escaping file symlink, got %q", got)
		}
	}

	insideTarget := filepath.Join(root, "real_sub")
	if err := os.MkdirAll(insideTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	insideLink := filepath.Join(root, "inside_link")
	insideOK := false
	if err := os.Symlink(insideTarget, insideLink); err == nil {
		insideOK = true
	} else if runtime.GOOS == "windows" {
		if err := exec.Command("cmd", "/c", "mklink", "/J", insideLink, insideTarget).Run(); err == nil {
			insideOK = true
		}
	}
	if insideOK {
		got, err := SafeJoin(root, "inside_link/new.md")
		if err != nil {
			t.Fatalf("expected inside link to succeed, got error: %v", err)
		}
		resolvedTarget, _ := filepath.EvalSymlinks(insideTarget)
		want := filepath.Join(resolvedTarget, "new.md")
		if !samePath(got, want) {
			t.Fatalf("inside link SafeJoin = %q, want %q", got, want)
		}
	}
}

func TestSafeJoin_ResolvedSymlinkEscapeContract(t *testing.T) {
	parent := testutil.TempDir(t)
	root := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(root, "real_sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	resolvedOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}

	origEval := evalSymlinksFn
	origLstat := lstatFn
	t.Cleanup(func() {
		evalSymlinksFn = origEval
		lstatFn = origLstat
	})

	escapeDir := filepath.Join(root, "escape_dir")
	escapeFile := filepath.Join(root, "escape_file.txt")
	danglingLink := filepath.Join(root, "dangling")
	insideLink := filepath.Join(root, "inside_link")

	evalSymlinksFn = func(p string) (string, error) {
		switch {
		case strings.EqualFold(p, escapeDir):
			return resolvedOutside, nil
		case strings.EqualFold(p, escapeFile):
			return filepath.Join(resolvedOutside, "secret.txt"), nil
		case strings.EqualFold(p, danglingLink):
			return "", os.ErrNotExist
		case strings.EqualFold(p, insideLink):
			return filepath.Join(resolvedRoot, "real_sub"), nil
		default:
			return origEval(p)
		}
	}
	lstatFn = func(p string) (os.FileInfo, error) {
		if strings.EqualFold(p, danglingLink) {
			return origLstat(root)
		}
		return origLstat(p)
	}

	if got, err := SafeJoin(root, "escape_dir/new_dir/created.md"); err == nil {
		t.Fatalf("expected error for non-existent path through escaping symlink dir, got %q", got)
	}
	if got, err := SafeJoin(root, "escape_file.txt"); err == nil {
		t.Fatalf("expected error for escaping file symlink, got %q", got)
	}
	if got, err := SafeJoin(root, "dangling/child.md"); err == nil {
		t.Fatalf("expected fail-closed error for dangling symlink, got %q", got)
	}
	got, err := SafeJoin(root, "inside_link/new.md")
	if err != nil {
		t.Fatalf("expected inside symlink to succeed, got %v", err)
	}
	want := filepath.Join(resolvedRoot, "real_sub", "new.md")
	if !samePath(got, want) {
		t.Fatalf("inside symlink SafeJoin = %q, want %q", got, want)
	}
}
