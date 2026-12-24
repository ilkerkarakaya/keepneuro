package memory

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestAutonomySolvedAndDecisionFilterIgnoredPaths(t *testing.T) {
	base := testutil.TempDir(t)
	root := filepath.Join(base, "repo")
	stateDir := filepath.Join(base, "state")
	for _, d := range []string{filepath.Join(root, "secrets"), filepath.Join(root, "src"), stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("secrets/\nsecret.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.go"), []byte("package main\nfunc SecretFunc() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "token.go"), []byte("package secrets\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "app.go"), []byte("package src\nfunc HandlePayment() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Fail -> edit ONLY ignored paths -> pass must skip (no_source_edit) and write 0 solved records.
	res1, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{
		{SessionID: "s1", Command: "go test ./...", Cwd: root, TestID: "TestIgnoredOnly", TestStatus: "fail", ExitCode: 1, ErrorSummary: "boom"},
		{SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"secret.go", "secrets/token.go"}},
		{SessionID: "s1", Command: "go test ./...", Cwd: root, TestID: "TestIgnoredOnly", TestStatus: "pass", ExitCode: 0},
	}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents ignored-only: %v", err)
	}
	if len(res1.Written) != 0 {
		t.Fatalf("expected 0 written records for ignored-only edits, got %v", res1.Written)
	}
	if len(res1.Skipped) == 0 || res1.Skipped[0].Reason != "no_source_edit" {
		t.Fatalf("expected no_source_edit skip, got %+v", res1.Skipped)
	}

	// 2. Fail -> edit BOTH ignored and non-ignored files -> pass writes solved record referencing ONLY src/app.go.
	res2, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{
		{SessionID: "s2", Command: "go test ./...", Cwd: root, TestID: "TestMixedEdit", TestStatus: "fail", ExitCode: 1, ErrorSummary: "panic"},
		{SessionID: "s2", EventType: "post_tool_use", ChangedPaths: []string{"secret.go", "src/app.go"}},
		{SessionID: "s2", Command: "go test ./...", Cwd: root, TestID: "TestMixedEdit", TestStatus: "pass", ExitCode: 0},
	}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents mixed: %v", err)
	}
	if len(res2.Written) != 1 {
		t.Fatalf("expected 1 written record, got %v", res2.Written)
	}
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(res2.Written[0])))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret.go") {
		t.Fatalf("ignored path secret.go leaked into solved record:\n%s", string(raw))
	}
	recs, err := LoadRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || !slices.Equal(recs[0].Record.FixRef, []string{"src/app.go"}) {
		t.Fatalf("expected FixRef=[src/app.go], got %+v", recs)
	}

	// 3. decision_confirmed with ONLY ignored files must skip (missing_source_diff).
	res3, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{
		{SessionID: "s3", EventType: "decision_confirmed", MessageRole: "user", Prompt: "Use WAL mode.", ChangedPaths: []string{"secret.go"}},
	}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents decision_confirmed: %v", err)
	}
	if len(res3.Written) != 0 {
		t.Fatalf("expected 0 written records for ignored-only decision_confirmed, got %v", res3.Written)
	}
	if len(res3.Skipped) == 0 || res3.Skipped[0].Reason != "missing_source_diff" {
		t.Fatalf("expected missing_source_diff skip, got %+v", res3.Skipped)
	}

	// 4. Fabricated never-existent path must NOT forge a solved record.
	res4, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{
		{SessionID: "s4", Command: "go test ./...", Cwd: root, TestID: "TestPhantom", TestStatus: "fail", ExitCode: 1, ErrorSummary: "err"},
		{SessionID: "s4", EventType: "post_tool_use", ChangedPaths: []string{"phantom/never_existed.go"}},
		{SessionID: "s4", Command: "go test ./...", Cwd: root, TestID: "TestPhantom", TestStatus: "pass", ExitCode: 0},
	}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents phantom: %v", err)
	}
	if len(res4.Written) != 0 {
		t.Fatalf("expected 0 written records for never-existent phantom path, got %v", res4.Written)
	}
}

func TestAutonomyDeletedGitHeadFileExcludedFromFixRefAndStillRecallable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	root := filepath.Join(base, "repo")
	stateDir := filepath.Join(base, "state")
	for _, d := range []string{filepath.Join(root, "src"), stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	oldFile := filepath.Join(root, "src", "obsolete.go")
	if err := os.WriteFile(oldFile, []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "src/obsolete.go")
	runGit("commit", "-q", "-m", "add obsolete")
	// Deleting the broken file IS the fix.
	if err := os.Remove(oldFile); err != nil {
		t.Fatal(err)
	}

	res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{
		{SessionID: "s-del", Command: "go test ./...", Cwd: root, TestID: "TestDeleteFix", TestStatus: "fail", ExitCode: 1, ErrorSummary: "duplicate symbol"},
		{SessionID: "s-del", EventType: "post_tool_use", ChangedPaths: []string{"src/obsolete.go"}},
		{SessionID: "s-del", Command: "go test ./...", Cwd: root, TestID: "TestDeleteFix", TestStatus: "pass", ExitCode: 0},
	}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents delete-fix: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("expected 1 solved record for deletion fix, got written=%v skipped=%+v", res.Written, res.Skipped)
	}
	recs, err := LoadRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 loaded record, got %d", len(recs))
	}
	if len(recs[0].Record.FixRef) != 0 {
		t.Fatalf("deleted file must NOT appear in FixRef (which would break recall evidence verification), got FixRef=%v", recs[0].Record.FixRef)
	}
	raw, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(res.Written[0])))
	if !strings.Contains(string(raw), "Deleted refs: src/obsolete.go") {
		t.Fatalf("expected Deleted refs note in solved record body, got:\n%s", string(raw))
	}
}
