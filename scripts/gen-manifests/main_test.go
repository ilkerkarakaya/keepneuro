package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestGenManifestsValidAndDeterministic(t *testing.T) {
	dir := testutil.TempDir(t)
	sumsPath := filepath.Join(dir, "SHA256SUMS.txt")
	sumsContent := strings.Join([]string{
		strings.Repeat("1", 64) + "  kn_2.6.0_darwin_arm64.tar.gz",
		strings.Repeat("2", 64) + "  kn_2.6.0_darwin_amd64.tar.gz",
		strings.Repeat("3", 64) + "  kn_2.6.0_linux_arm64.tar.gz",
		strings.Repeat("4", 64) + "  kn_2.6.0_linux_amd64.tar.gz",
		strings.Repeat("5", 64) + "  kn_2.6.0_windows_amd64.zip",
		strings.Repeat("6", 64) + "  kn_2.6.0_windows_arm64.zip",
		strings.Repeat("a", 64) + "  kn_2.6.0_linux_amd64.cdx.json",
	}, "\n") + "\n"
	if err := os.WriteFile(sumsPath, []byte(sumsContent), 0o644); err != nil {
		t.Fatal(err)
	}

	rbOut := filepath.Join(dir, "keepneuro.rb")
	scoopOut := filepath.Join(dir, "keepneuro.json")
	if err := run("v2.6.0", "ilkerkarakaya/keepneuro", sumsPath, rbOut, scoopOut); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	rbRaw, err := os.ReadFile(rbOut)
	if err != nil {
		t.Fatal(err)
	}
	rb := string(rbRaw)
	for _, want := range []string{
		"class Keepneuro < Formula",
		`version "2.6.0"`,
		"    on_arm do\n      url \"https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_darwin_arm64.tar.gz\"\n      sha256 \"" + strings.Repeat("1", 64) + "\"\n    end",
		"    on_intel do\n      url \"https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_darwin_amd64.tar.gz\"\n      sha256 \"" + strings.Repeat("2", 64) + "\"\n    end",
		"    on_arm do\n      url \"https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_linux_arm64.tar.gz\"\n      sha256 \"" + strings.Repeat("3", 64) + "\"\n    end",
		"    on_intel do\n      url \"https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_linux_amd64.tar.gz\"\n      sha256 \"" + strings.Repeat("4", 64) + "\"\n    end",
		`bin.install "kn"`,
	} {
		if !strings.Contains(rb, want) {
			t.Fatalf("keepneuro.rb missing exact arch block %q:\n%s", want, rb)
		}
	}

	scRaw, err := os.ReadFile(scoopOut)
	if err != nil {
		t.Fatal(err)
	}
	var m scoopManifest
	if err := json.Unmarshal(scRaw, &m); err != nil {
		t.Fatalf("unmarshal keepneuro.json: %v", err)
	}
	if m.Version != "2.6.0" || m.Bin != "kn.exe" || m.License != "MIT" {
		t.Fatalf("unexpected scoop metadata: %+v", m)
	}
	wantWin64URL := "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_windows_amd64.zip"
	wantWinArmURL := "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.0/kn_2.6.0_windows_arm64.zip"
	if m.Architecture["64bit"].Hash != strings.Repeat("5", 64) || m.Architecture["64bit"].URL != wantWin64URL {
		t.Fatalf("unexpected 64bit scoop entry: %+v", m.Architecture["64bit"])
	}
	if m.Architecture["arm64"].Hash != strings.Repeat("6", 64) || m.Architecture["arm64"].URL != wantWinArmURL {
		t.Fatalf("unexpected arm64 scoop entry: %+v", m.Architecture["arm64"])
	}

	// Reject colliding output paths.
	if err := run("2.6.0", "ilkerkarakaya/keepneuro", sumsPath, rbOut, rbOut); err == nil {
		t.Fatalf("expected error when -homebrew-out and -scoop-out collide")
	}
	if err := run("2.6.0", "ilkerkarakaya/keepneuro", sumsPath, sumsPath, ""); err == nil {
		t.Fatalf("expected error when -homebrew-out collides with -sums")
	}
}

func TestGenManifestsRejectsDuplicateOrMissingSums(t *testing.T) {
	dir := testutil.TempDir(t)
	dupPath := filepath.Join(dir, "dup.txt")
	dup := strings.Repeat("1", 64) + "  kn_2.6.0_darwin_arm64.tar.gz\n" + strings.Repeat("1", 64) + "  kn_2.6.0_darwin_arm64.tar.gz\n"
	_ = os.WriteFile(dupPath, []byte(dup), 0o644)
	if err := run("2.6.0", "ilkerkarakaya/keepneuro", dupPath, filepath.Join(dir, "a.rb"), ""); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate error, got %v", err)
	}

	missingPath := filepath.Join(dir, "missing.txt")
	_ = os.WriteFile(missingPath, []byte(strings.Repeat("1", 64)+"  kn_2.6.0_darwin_arm64.tar.gz\n"), 0o644)
	if err := run("2.6.0", "ilkerkarakaya/keepneuro", missingPath, filepath.Join(dir, "a.rb"), ""); err == nil || !strings.Contains(err.Error(), "missing required archive") {
		t.Fatalf("expected missing archive error, got %v", err)
	}
}
