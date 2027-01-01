package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/adapter"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestRunVersionAndHelp(t *testing.T) {
	for _, flagArg := range []string{"version", "--version", "-v"} {
		var out, errBuf bytes.Buffer
		code := run([]string{flagArg}, strings.NewReader(""), &out, &errBuf)
		if code != 0 {
			t.Fatalf("%s exit code = %d, want 0 (stderr=%q)", flagArg, code, errBuf.String())
		}
		if got, want := out.String(), "kn "+schema.AppVersion+"\n"; got != want {
			t.Fatalf("%s stdout = %q, want %q", flagArg, got, want)
		}
	}
	for _, helpArg := range []string{"--help", "-h", "help"} {
		var out, errBuf bytes.Buffer
		code := run([]string{helpArg}, strings.NewReader(""), &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "Usage:") || !strings.Contains(out.String(), "supersede") {
			t.Fatalf("%s failed: code=%d out=%q err=%q", helpArg, code, out.String(), errBuf.String())
		}
	}
}

func TestRunHookAlwaysExitsZero(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	for _, args := range [][]string{
		{"hook"},
		{"hook", "claude"},
		{"hook", "claude", "user-prompt-submit", "--root", root},
	} {
		var out, errBuf bytes.Buffer
		if code := run(args, strings.NewReader(`{}`), &out, &errBuf); code != 0 {
			t.Fatalf("args=%v exit code = %d, want 0 (stderr=%q)", args, code, errBuf.String())
		}
		if out.Len() != 0 {
			t.Fatalf("args=%v expected empty stdout, got %q", args, out.String())
		}
	}
}

func TestCLIEndToEndSmoke(t *testing.T) {
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	fakeHome := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("CODEX_HOME", filepath.Join(fakeHome, ".codex"))

	srcDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "cache.go"), []byte("package pkg\n\nconst CacheTTLSeconds = 60\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := func(stdin string, args ...string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		c := run(args, strings.NewReader(stdin), &out, &errBuf)
		return c, out.String(), errBuf.String()
	}

	// 1. init
	if c, out, eb := exec("", "init", "--root", root, "--harness", "claude,codex,antigravity", "--agents-bridge", "--json"); c != 0 {
		t.Fatalf("init failed (%d): out=%s err=%s", c, out, eb)
	}

	// 2. remember (auto-syncs immediately so recall finds it without manual kn sync)
	c, remOut, eb := exec("", "remember", "--root", root, "--kind", "decision", "--title", "Cache TTL policy", "--body", "CacheTTLSeconds in pkg/cache.go must stay 60 seconds for consistent invalidation.", "--scope", "cache")
	if c != 0 || !strings.Contains(remOut, "brain/memory/decisions/") {
		t.Fatalf("remember failed (%d): out=%s err=%s", c, remOut, eb)
	}
	c, recOut, eb := exec("", "recall", "CacheTTLSeconds invalidation policy", "--root", root, "--json")
	if c != 0 || !strings.Contains(recOut, "CacheTTLSeconds") {
		t.Fatalf("immediate recall after remember failed (%d): out=%s err=%s", c, recOut, eb)
	}

	// 3. remember second decision + supersede old -> new
	if c, out, eb := exec("", "remember", "--root", root, "--kind", "decision", "--title", "Cache TTL policy v2", "--body", "CacheTTLSeconds updated to 120 seconds.", "--scope", "cache"); c != 0 {
		t.Fatalf("remember v2 failed (%d): out=%s err=%s", c, out, eb)
	}
	if c, out, eb := exec("", "supersede", "decision-cache-ttl-policy", "decision-cache-ttl-policy-v2", "--root", root); c != 0 || !strings.Contains(out, "superseded") {
		t.Fatalf("supersede failed (%d): out=%s err=%s", c, out, eb)
	}

	// 4. sync (also test draining pending events -> fail->edit->pass with go test ./... base command match -> undo-last!)
	var initRep adapter.InitReport
	_, initJSON, _ := exec("", "init", "--root", root, "--json")
	_ = json.Unmarshal([]byte(initJSON), &initRep)
	_ = adapter.QueueEvent(initRep.StateDir, schema.EventV2{
		EventType: "post_tool_use", Harness: "claude", SessionID: "s1",
		Command: "go test ./pkg", Cwd: root, ExitCode: 1, TestID: "TestCacheTTL", TestStatus: "fail", ErrorSummary: "expected 60 got 30",
	})
	_ = adapter.QueueEvent(initRep.StateDir, schema.EventV2{
		EventType: "post_tool_use", Harness: "claude", SessionID: "s1",
		ChangedPaths: []string{"pkg/cache.go"},
	})
	_ = adapter.QueueEvent(initRep.StateDir, schema.EventV2{
		EventType: "post_tool_use", Harness: "claude", SessionID: "s1",
		Command: "go test ./pkg", Cwd: root, ExitCode: 0, TestID: "go test ./pkg", TestStatus: "pass",
	})
	if c, out, eb := exec("", "sync", "--root", root, "--json"); c != 0 {
		t.Fatalf("sync failed (%d): out=%s err=%s", c, out, eb)
	}

	// 5. check (both JSON and human-readable text)
	if c, out, eb := exec("", "check", "--root", root, "--json"); c != 0 {
		t.Fatalf("check --json failed (%d): out=%s err=%s", c, out, eb)
	}
	if c, out, eb := exec("", "check", "--root", root); c != 0 || !strings.Contains(out, "checked=") {
		t.Fatalf("check text failed (%d): out=%s err=%s", c, out, eb)
	}

	// 6. doctor (JSON + human-readable text)
	c, out, eb := exec("", "doctor", "--root", root, "--json")
	if c != 0 || !strings.Contains(out, `"healthy": true`) {
		t.Fatalf("doctor --json failed (%d): out=%s err=%s", c, out, eb)
	}
	c, out, eb = exec("", "doctor", "--root", root)
	if c != 0 || !strings.Contains(out, "usage: sessions=") {
		t.Fatalf("doctor text failed (%d): out=%s err=%s", c, out, eb)
	}

	// 7. doctor --undo-last (reverts auto-written solved TestCacheTTL)
	c, out, eb = exec("", "doctor", "--root", root, "--undo-last")
	if c != 0 || !strings.Contains(out, "brain/memory/solved/") {
		t.Fatalf("doctor --undo-last failed (%d): out=%s err=%s", c, out, eb)
	}

	// 8. ingest --prepare
	c, out, eb = exec("", "ingest", "pkg/cache.go", "--prepare", "--max-tokens", "500", "--root", root)
	if c != 0 || !strings.Contains(out, `"source_path": "pkg/cache.go"`) {
		t.Fatalf("ingest --prepare failed (%d): out=%s err=%s", c, out, eb)
	}

	// 9. hook (trusted)
	hookIn := `{"session_id":"cli-s1","turn_id":"t1","prompt":"Why must CacheTTLSeconds in pkg/cache.go stay updated?"}`
	// A hook says nothing when it needs longer than 250 ms, as on a busy machine.
	for try := 0; try == 0 || (out == "" && try < 10); try++ {
		c, out, eb = exec(hookIn, "hook", "claude", "UserPromptSubmit", "--root", root)
	}
	if c != 0 || !strings.Contains(out, "additionalContext") {
		t.Fatalf("hook failed (%d): out=%s err=%s", c, out, eb)
	}

	// 10. deinit dry-run human output + deinit --apply
	c, out, eb = exec("", "deinit", "--root", root)
	if c != 0 || !strings.Contains(out, "plan:") {
		t.Fatalf("deinit preview failed (%d): out=%s err=%s", c, out, eb)
	}
	if c, out, eb = exec("", "deinit", "--root", root, "--apply", "--json"); c != 0 {
		t.Fatalf("deinit --apply failed (%d): out=%s err=%s", c, out, eb)
	}
}

func TestCLIStatusAndRememberErgonomics(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	if err := os.MkdirAll(filepath.Join(root, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "db.go"), []byte("package main\nconst JournalMode = \"WAL\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		c := run(args, strings.NewReader(""), &out, &errBuf)
		return c, out.String(), errBuf.String()
	}

	if c, out, eb := exec("init", "--root", root, "--local", "--harness", "claude"); c != 0 {
		t.Fatalf("init --local failed (%d): out=%s err=%s", c, out, eb)
	}
	// Positional shorthand (defaults to kind=decision) + --evidence
	c, out1, eb := exec("remember", "Always enable SQLite WAL mode for concurrent reads", "--evidence", "db.go", "--root", root, "--json")
	if c != 0 || !strings.Contains(out1, `"id":`) {
		t.Fatalf("remember shorthand failed (%d): out=%s err=%s", c, out1, eb)
	}
	var rem1 map[string]string
	_ = json.Unmarshal([]byte(out1), &rem1)

	// Inline --supersedes with the SAME title must still allocate a distinct ID and succeed cleanly!
	c, out2, eb := exec("remember", "--title", "Always enable SQLite WAL mode for concurrent reads", "--body", "Use SQLite WAL with 5s busy timeout", "--supersedes", rem1["id"], "--root", root, "--json")
	if c != 0 || !strings.Contains(out2, rem1["id"]) {
		t.Fatalf("remember --supersedes (same title) failed (%d): out=%s err=%s", c, out2, eb)
	}

	// Missing --evidence file must fail closed!
	if c, _, _ := exec("remember", "Missing evidence check", "--evidence", "does-not-exist.go", "--root", root); c == 0 {
		t.Fatal("expected non-zero exit when --evidence points to missing file")
	}

	// Unknown --supersedes fails cleanly without leaving orphan file
	if c, _, _ := exec("remember", "Should not write", "--supersedes", "nonexistent-id", "--root", root); c == 0 {
		t.Fatal("expected non-zero exit for unknown --supersedes ID")
	}

	// kn status (text and JSON) shows active records
	c, stOut, eb := exec("status", "--root", root)
	if c != 0 || !strings.Contains(stOut, "active=1") {
		t.Fatalf("status text failed (%d): out=%s err=%s", c, stOut, eb)
	}
	c, stJSON, eb := exec("status", "--root", root, "--json")
	if c != 0 || !strings.Contains(stJSON, `"active_records": 1`) {
		t.Fatalf("status --json failed (%d): out=%s err=%s", c, stJSON, eb)
	}
}

func TestOfferUpdateNeedsAYes(t *testing.T) {
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	home := testutil.TempDir(t)
	defer adapter.SetGlobalPathsForTest(func() (string, error) { return home, nil }, func() (string, error) { return home, nil }, func(string) string { return "" })()
	for _, tc := range []struct {
		input       string
		interactive bool
		updates     bool
	}{
		{"\n", true, true}, {"y\n", true, true}, {"YES\n", true, true},
		{"n\n", true, false}, {"later\n", true, false}, {"", true, false}, {"y\n", false, false},
	} {
		var out bytes.Buffer
		offerUpdate(context.Background(), 2, tc.interactive, strings.NewReader(tc.input), &out)
		if got := strings.Contains(out.String(), "all assistants and projects"); got != tc.updates {
			t.Errorf("answer %q (terminal %v): updated=%v\n%s", tc.input, tc.interactive, got, out.String())
		}
		if !tc.updates && !strings.Contains(out.String(), "kn update") {
			t.Errorf("answer %q: the command is missing\n%s", tc.input, out.String())
		}
	}
	if offersUpdate([]string{"hook", "claude", "Stop"}) || offersUpdate([]string{"sync", "--bg"}) || offersUpdate([]string{"mcp"}) || !offersUpdate([]string{"status"}) {
		t.Error("only commands run by hand may ask")
	}
}
