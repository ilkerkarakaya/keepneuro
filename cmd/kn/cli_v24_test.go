package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCLIV24StatusTaxReceiptsAndFreshCheck(t *testing.T) {
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# Guide\n\n## Cache TTL\nCache timeout is 30 seconds.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 30 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "spec.md"), []byte("| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 30 s | prod |\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", root, "--harness", "claude"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("init failed (%d): %s", code, errBuf.String())
	}

	// Remember a decision that overlaps CLAUDE.md's Cache TTL section.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"remember", "--root", root, "--kind", "decision", "--title", "Cache TTL", "--body", "Cache timeout is 30 seconds.", "--evidence", "config/prod.yaml"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("remember failed (%d): %s", code, errBuf.String())
	}

	// 1. kn status --tax --json MUST detect CLAUDE.md and duplicate section.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"status", "--root", root, "--tax", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("status --tax failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"CLAUDE.md"`) || !strings.Contains(out.String(), `"duplicates_memory_id"`) {
		t.Fatalf("expected CLAUDE.md duplicate section in --tax JSON, got:\n%s", out.String())
	}

	// 2. Trigger one hook recall, then check kn status --receipts --json.
	out.Reset()
	errBuf.Reset()
	hookIn := `{"session_id":"cli-rcpt-1","turn_id":"t1","prompt":"What is the worker timeout policy in config/prod.yaml?"}`
	if code := run([]string{"hook", "claude", "UserPromptSubmit", "--root", root}, strings.NewReader(hookIn), &out, &errBuf); code != 0 {
		t.Fatalf("hook failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"status", "--root", root, "--receipts", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("status --receipts failed (%d): %s", code, errBuf.String())
	}
	var rcpt struct {
		Sessions      int `json:"sessions"`
		TurnsInjected int `json:"turns_injected"`
	}
	if err := json.Unmarshal(out.Bytes(), &rcpt); err != nil {
		t.Fatalf("parse receipts JSON: %v\n%s", err, out.String())
	}
	if rcpt.Sessions < 1 || rcpt.TurnsInjected < 1 {
		t.Fatalf("expected >=1 session and injected turn in receipts, got %+v\nraw=%s", rcpt, out.String())
	}

	// 3. Edit config/prod.yaml to contradict docs/spec.md WITHOUT running kn sync -> kn check --changed MUST catch it fresh!
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 90 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", root, "--changed", "config/prod.yaml", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(out.String(), "numeric_unit") {
		t.Fatalf("expected fresh kn check --changed to detect numeric_unit without prior sync (code=%d): %s / %s", code, out.String(), errBuf.String())
	}
}

func TestCLIV24CheckStagedDetectsFreshStagedConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 15 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "spec.md"), []byte("| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 15 s | prod |\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "chore: init")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", root, "--harness", "claude", "--local"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("init failed (%d): %s", code, errBuf.String())
	}

	// 1. With ZERO staged files, kn check --staged --strict MUST return 0 (never run full-repo scan).
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("expected exit 0 with zero staged files, got code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}

	// 2. Stage a conflicting change, THEN restore the working tree to clean values!
	// kn check --staged MUST STILL catch the staged stage-0 conflict!
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 45 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config/prod.yaml")
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 15 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(out.String(), "numeric_unit") {
		t.Fatalf("expected kn check --staged to catch staged stage-0 conflict even after working tree restored (code=%d): %s / %s", code, out.String(), errBuf.String())
	}

	// 3. Reset prod.yaml cleanly, then verify anchor_drift on staged blob (while working tree still matches!)
	// and staged deletion (`git rm --cached`) while file still exists on disk, plus clean `git mv` with no ghost!
	runGit("reset", "HEAD", "config/prod.yaml")
	if err := os.WriteFile(filepath.Join(root, "docs", "anchor.md"), []byte("Verified timeout `timeout: 15 s` [verified:config/prod.yaml:L2=timeout: 15 s]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".brain", "memory", "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".brain", "memory", "decisions", "dec-ref.md"), []byte("---\nid: dec-ref\nkind: decision\nstatus: active\n---\nSee `config/prod.yaml` for worker timeout.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/anchor.md")
	runGit("commit", "-m", "docs: add verified anchor")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", root}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("sync failed (%d): %s", code, errBuf.String())
	}

	// Stage a modified anchor target that breaks anchor_drift, then restore working tree!
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 99 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config/prod.yaml")
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 15 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(out.String(), "anchor_drift") {
		t.Fatalf("expected kn check --staged to catch anchor_drift from stage-0 blob (code=%d): %s / %s", code, out.String(), errBuf.String())
	}

	// Stage deletion (`git rm --cached config/prod.yaml`) while working tree file still exists on disk!
	runGit("reset", "HEAD", "config/prod.yaml")
	runGit("rm", "--cached", "config/prod.yaml")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(out.String(), "symbol_ref") {
		t.Fatalf("expected kn check --staged to catch missing staged-deleted file in symbol_ref (code=%d): %s / %s", code, out.String(), errBuf.String())
	}

	// Clean rename (`git mv docs/spec.md docs/spec-renamed.md`) must NOT keep ghost docs/spec.md!
	runGit("reset", "HEAD", "config/prod.yaml")
	runGit("mv", "docs/spec.md", "docs/spec-renamed.md")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected clean git mv to exit 0 without ghost file conflicts (code=%d): %s / %s", code, out.String(), errBuf.String())
	}

	// 4. Staged unsupported file (web/app.css) anchored in a doc must NOT be marked deleted in overlay!
	runGit("reset", "--hard", "HEAD")
	if err := os.MkdirAll(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "web", "app.css"), []byte("body { color: red; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "ui.md"), []byte("Theme anchor [verified:web/app.css:L1=color: red]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "web/app.css", "docs/ui.md")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected staged .css file referenced by anchor to pass (not marked deleted), got code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}

	// 5. Staged anchor relying ONLY on an UNSTAGED working-tree edit on config/prod.yaml MUST FAIL!
	runGit("reset", "--hard", "HEAD")
	if err := os.WriteFile(filepath.Join(root, "config", "prod.yaml"), []byte("worker:\n  timeout: 77 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "anchor.md"), []byte("Staged anchor [verified:config/prod.yaml:L2=timeout: 77 s]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stage ONLY docs/anchor.md (leaving config/prod.yaml unstaged at HEAD's 15 s!).
	runGit("add", "docs/anchor.md")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"check", "--root", root, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 || !strings.Contains(out.String(), "anchor_drift") {
		t.Fatalf("expected kn check --staged to reject staged anchor relying on unstaged working-tree edit (code=%d): %s / %s", code, out.String(), errBuf.String())
	}
}
