package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestInstallStatusReportsOutdatedGlobalHooks(t *testing.T) {
	home, state := testutil.TempDir(t), testutil.TempDir(t)
	defer SetGlobalPathsForTest(
		func() (string, error) { return home, nil },
		func() (string, error) { return state, nil },
		func(string) string { return "" },
	)()
	harnesses := []string{"claude", "codex", "antigravity"}
	for _, h := range harnesses {
		base, _, err := globalHookTargetPath(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(home, "kn.exe")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := InstallGlobalHooks(harnesses, bin); err != nil {
		t.Fatal(err)
	}
	status := func(h string) string {
		rep, err := InstallStatus(InstallOpts{Platforms: []string{h}})
		if err != nil || len(rep.Platforms) != 1 || rep.Platforms[0].HookMode != "global" {
			t.Fatalf("%s status: %+v err=%v", h, rep, err)
		}
		return rep.Platforms[0].HookStatus
	}
	for _, h := range harnesses {
		if got := status(h); got != "up-to-date" {
			t.Fatalf("%s fresh hooks: got %q", h, got)
		}
	}

	// v2.6.2 registered Claude hooks without the PowerShell tool.
	_, target, _ := globalHookTargetPath("claude")
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(string(raw), "|PowerShell", "")
	if old == string(raw) {
		t.Fatal("expected a PowerShell matcher in fresh hooks")
	}
	if err := os.WriteFile(target, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := status("claude"); got != "outdated" {
		t.Fatalf("v2.6.2 matcher: got %q, want outdated", got)
	}
}

func TestIncompleteGlobalHooksKeepProjectHooks(t *testing.T) {
	home, state := testutil.TempDir(t), testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", state)
	defer SetGlobalPathsForTest(
		func() (string, error) { return home, nil },
		func() (string, error) { return state, nil },
		func(string) string { return "" },
	)()
	root := testutil.TempDir(t)
	bin := filepath.Join(home, "kn.exe")
	for _, p := range []string{filepath.Join(home, ".claude", "x"), filepath.Join(root, ".git", "x"), bin} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	local := filepath.Join(root, ".claude", "settings.local.json")
	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, ProjectHooks: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := InstallGlobalHooks([]string{"claude"}, bin); err != nil {
		t.Fatal(err)
	}
	_, target, _ := globalHookTargetPath("claude")
	fresh, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	// The prompt event runs the wrong command.
	broken := strings.Replace(string(fresh), "claude UserPromptSubmit ", "claude Stop ", 1)
	if broken == string(fresh) {
		t.Fatal("edit had no effect")
	}
	if err := os.WriteFile(target, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if !globalHooksOutdated("claude") {
		t.Fatal("a hook that runs another event's command must be reported")
	}
	source := func() string {
		dir, err := filepath.Glob(filepath.Join(state, "projects", "*", "hook-sources.json"))
		if err != nil || len(dir) != 1 {
			t.Fatalf("hook sources: %v %v", dir, err)
		}
		hs, _ := LoadHookSources(filepath.Dir(dir[0]))
		return hs.Sources["claude"]
	}
	for _, opts := range []InitOpts{
		{Harnesses: []string{"claude"}, GlobalHooks: true, BinaryPath: bin},
		{},
	} {
		if _, err := Init(context.Background(), root, opts); err != nil {
			t.Fatal(err)
		}
		if raw, err := os.ReadFile(local); err != nil || !strings.Contains(string(raw), "UserPromptSubmit") || source() != "project" {
			t.Fatalf("global=%v: project hooks were dropped for incomplete global ones (source %q): %v", opts.GlobalHooks, source(), err)
		}
		if now, _ := os.ReadFile(target); string(now) != broken {
			t.Fatal("the user's global file was changed")
		}
	}
	// After the user removes the entries, the same command switches over.
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}, GlobalHooks: true, BinaryPath: bin}); err != nil {
		t.Fatal(err)
	}
	if globalHooksOutdated("claude") || source() != "global" {
		t.Fatalf("complete global hooks were not used (source %q)", source())
	}
}
