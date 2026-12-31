package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestEnsureProjectLocalDirRepairsGitignore(t *testing.T) {
	for _, tc := range []struct{ before, after string }{
		{"", "*\n"},
		{"# mine\nnotes", "# mine\nnotes\n*\n"},
		{"*\n!index.sqlite3\n", "*\n!index.sqlite3\n*\n"},
		{"*\r\n", "*\r\n"},
		{"# mine\n*\n!.gitignore\n", "# mine\n*\n!.gitignore\n"},
	} {
		root := testutil.TempDir(t)
		p := filepath.Join(root, ".brain", ".local", ".gitignore")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(tc.before), 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := EnsureProjectLocalDir(root, ".brain"); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(p); err != nil || string(got) != tc.after {
			t.Errorf("%q: got %q, want %q (%v)", tc.before, got, tc.after, err)
		}
	}
}

func TestInitStateRefusesRegistryInsideProject(t *testing.T) {
	root, err := ResolveRoot(testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", "")
	for _, k := range []string{"LOCALAPPDATA", "APPDATA", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "HOME", "USERPROFILE"} {
		t.Setenv(k, filepath.Join(root, "profile"))
	}
	_, err = ResolveProjectState(root, "", "", ResolveStateOpts{Create: true, PreferProject: true})
	if err == nil || !strings.Contains(err.Error(), "KEEPNEURO_STATE_DIR") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".brain")); !os.IsNotExist(err) {
		t.Fatalf("refused init left files: %v", err)
	}
}
