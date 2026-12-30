//go:build windows

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestResolveRootExpandsWindowsShortPath(t *testing.T) {
	base := testutil.TempDir(t)
	longDir := filepath.Join(base, "KeepNeuro Very Long Directory Name 12345")
	if err := os.MkdirAll(longDir, 0o755); err != nil {
		t.Fatalf("mkdir longDir: %v", err)
	}

	in, err := windows.UTF16PtrFromString(longDir)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	buf := make([]uint16, len(longDir)+64)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 {
		t.Skipf("GetShortPathName unavailable on this volume: %v", err)
	}
	shortPath := windows.UTF16ToString(buf[:n])

	want, err := ResolveRoot(longDir)
	if err != nil {
		t.Fatalf("ResolveRoot(longDir): %v", err)
	}
	got, err := ResolveRoot(shortPath)
	if err != nil {
		t.Fatalf("ResolveRoot(shortPath=%q): %v", shortPath, err)
	}
	if !strings.EqualFold(got, want) || got != want {
		t.Fatalf("ResolveRoot(shortPath=%q) = %q, want %q", shortPath, got, want)
	}
}
