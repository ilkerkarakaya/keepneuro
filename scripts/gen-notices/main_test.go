package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCollectNoticesFromCompiledKeepNeuroBinary(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	binName := "kn"
	if runtime.GOOS == "windows" {
		binName = "kn.exe"
	}
	binPath := filepath.Join(testutil.TempDir(t), binName)
	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "./cmd/kn")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build kn binary: %v\n%s", err, string(out))
	}

	b1, err := collectNotices(binPath, repoRoot)
	if err != nil {
		t.Fatalf("collectNotices: %v", err)
	}
	b2, err := collectNotices(binPath, repoRoot)
	if err != nil {
		t.Fatalf("collectNotices second run: %v", err)
	}
	r1, r2 := string(renderNotices(b1)), string(renderNotices(b2))
	if r1 != r2 {
		t.Fatal("renderNotices is not deterministic")
	}

	for _, want := range []string{
		"go-runtime",
		"modernc.org/sqlite",
		"LICENSE-3RD-PARTY.md",
		"golang.org/x/sys",
		"github.com/modelcontextprotocol/go-sdk",
		"gopkg.in/yaml.v3",
		"--- NOTICE ---",
	} {
		if !strings.Contains(r1, want) {
			t.Fatalf("expected consolidated notices to include %q", want)
		}
	}

	licDir := filepath.Join(testutil.TempDir(t), "licenses")
	if err := writeLicensesDir(licDir, b1); err != nil {
		t.Fatalf("writeLicensesDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(licDir, "modernc.org-sqlite", "LICENSE-3RD-PARTY.md")); err != nil {
		t.Fatalf("expected modernc LICENSE-3RD-PARTY.md in licenses dir: %v", err)
	}
	// Refusing to overwrite a non-empty directory protects existing user files.
	if err := writeLicensesDir(licDir, b1); err == nil {
		t.Fatalf("expected writeLicensesDir to refuse overwriting non-empty directory %q", licDir)
	}
}
