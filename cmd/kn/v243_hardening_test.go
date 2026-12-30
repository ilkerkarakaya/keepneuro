package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestCheckStagedFallbackReaderRejectsTrackedSymlinkMode(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")

	// Commit a tracked symlink entry (mode 120000) directly into Git's index without needing OS symlink privileges.
	if err := os.WriteFile(filepath.Join(repo, "docs", "real.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const secretTarget = "/etc/secret-symlink-target"
	blobCmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	blobCmd.Stdin = strings.NewReader(secretTarget)
	blobOut, err := blobCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object: %v\n%s", err, string(blobOut))
	}
	blobHash := strings.TrimSpace(string(blobOut))
	runGit("add", "docs/real.txt")
	runGit("update-index", "--add", "--cacheinfo", "120000,"+blobHash+",docs/link.md")
	runGit("commit", "-q", "-m", "initial")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// Stage a decision record referencing the unmodified tracked symlink via both anchor_drift and fix_ref.
	// Before the mode-120000 guard, FallbackReader would read the symlink blob and leak secretTarget in EvidenceB!
	decPath := filepath.Join(repo, ".brain", "memory", "decisions", "sym.md")
	decBody := "---\nid: dec-sym\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Symlink Ref\nfix_ref:\n  - docs/link.md\n---\n\nSee `ExpectedToken` docs/link.md:L1-L1.\n"
	if err := os.WriteFile(decPath, []byte(decBody), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/sym.md")

	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", repo, "--staged", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn check --staged failed (%d): %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), secretTarget) {
		t.Fatalf("kn check --staged leaked tracked stage-0 symlink (120000) content into JSON output:\n%s", out.String())
	}
	var rep struct {
		Findings []struct {
			Rule    string `json:"rule"`
			Message string `json:"message"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("parse check JSON: %v\n%s", err, out.String())
	}
	foundSymbolRef := false
	for _, f := range rep.Findings {
		if f.Rule == "symbol_ref" && strings.Contains(f.Message, "docs/link.md") {
			foundSymbolRef = true
			break
		}
	}
	if !foundSymbolRef {
		t.Fatalf("expected symbol_ref finding rejecting tracked symlink docs/link.md, got findings: %+v", rep.Findings)
	}
}

func TestCheckStagedReconcilesUnstagedWorkingTreeClaims(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")

	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(repo, "config", "prod.yaml")
	if err := os.WriteFile(cfgPath, []byte("worker:\n  timeout: 30 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config/prod.yaml")
	runGit("commit", "-q", "-m", "commit worker timeout 30s")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// Make an UNSTAGED working-tree edit (30 s -> 90 s) and run `kn sync` so index.sqlite3
	// holds the unstaged working-tree value (90 s), while Git stage-0 still holds 30 s!
	if err := os.WriteFile(cfgPath, []byte("worker:\n  timeout: 90 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}

	// Now stage a spec doc claiming `worker timeout = 90 s` in prod (matching ONLY the unstaged WT, NOT stage-0 30 s).
	specPath := filepath.Join(repo, "docs", "spec.md")
	specBody := "| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 90 s | prod |\n"
	if err := os.WriteFile(specPath, []byte(specBody), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/spec.md")

	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", repo, "--staged", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("kn check --staged failed (%d): %s", code, errBuf.String())
	}
	var rep struct {
		Findings []struct {
			Rule      string `json:"rule"`
			EvidenceA struct {
				Path  string `json:"path"`
				Value string `json:"value"`
			} `json:"evidence_a"`
			EvidenceB struct {
				Path  string `json:"path"`
				Value string `json:"value"`
			} `json:"evidence_b"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("parse check JSON: %v\n%s", err, out.String())
	}
	foundDrift := false
	for _, f := range rep.Findings {
		if f.Rule == "numeric_unit" {
			foundDrift = true
			break
		}
	}
	if !foundDrift {
		t.Fatalf("expected kn check --staged to reconcile unstaged working-tree edit in index.sqlite3 against stage-0 (30 s vs 90 s), got findings: %+v\nraw:\n%s", rep.Findings, out.String())
	}
}

func TestCheckStagedHydratesUnsyncedCleanTrackedFileAndAssumeUnchanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-q", "-m", "init")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// Part A: Commit a NEW clean config file into HEAD WITHOUT running `kn sync` (simulating `git pull`).
	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(repo, "config", "prod.yaml")
	if err := os.WriteFile(cfgPath, []byte("worker:\n  timeout: 30 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config/prod.yaml")
	runGit("commit", "-q", "-m", "pull clean config 30s")

	// Stage a contradicting spec doc (90 s) and run `kn check --staged --strict --json`.
	specPath := filepath.Join(repo, "docs", "spec.md")
	if err := os.WriteFile(specPath, []byte("| Service | Timeout | Scope |\n| --- | --- | --- |\n| worker | 90 s | prod |\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/spec.md")

	assertDetectsDrift := func(label string) {
		t.Helper()
		out.Reset()
		errBuf.Reset()
		code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
		if code == 0 {
			t.Fatalf("%s: expected --staged --strict to exit non-zero on numeric_unit conflict, got exit 0:\n%s", label, out.String())
		}
		var rep struct {
			Findings []struct {
				Rule string `json:"rule"`
			} `json:"findings"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("%s: parse JSON: %v\n%s", label, err, out.String())
		}
		for _, f := range rep.Findings {
			if f.Rule == "numeric_unit" {
				return
			}
		}
		t.Fatalf("%s: expected numeric_unit finding, got: %+v", label, rep.Findings)
	}
	assertDetectsDrift("unsynced_clean_pulled_config")

	// Part B: Mark config/prod.yaml --assume-unchanged, overwrite working tree to 90 s, and run `kn sync`
	// so index.sqlite3 holds 90 s while `git diff-files` reports nothing!
	runGit("update-index", "--assume-unchanged", "config/prod.yaml")
	if err := os.WriteFile(cfgPath, []byte("worker:\n  timeout: 90 s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}
	assertDetectsDrift("assume_unchanged_reconciled_to_stage0")
}

func TestCheckStagedRejectsAnchorToUntrackedDraftFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-q", "-m", "init")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// Create an UNTRACKED local draft file and sync it into index.sqlite3.
	if err := os.WriteFile(filepath.Join(repo, "docs", "draft.md"), []byte("DraftToken = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}

	// Stage a decision anchoring to the UNTRACKED docs/draft.md (will be broken once committed!).
	decPath := filepath.Join(repo, ".brain", "memory", "decisions", "draft-anchor.md")
	decBody := "---\nid: dec-draft\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Draft Anchor\n---\n\nSee `DraftToken` ^[verified:docs/draft.md:L1-L1].\n"
	if err := os.WriteFile(decPath, []byte(decBody), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/draft-anchor.md")

	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected --staged --strict to reject staged anchor referencing untracked docs/draft.md, got exit 0:\n%s", out.String())
	}
}

func TestCheckStagedUnstagedGitignoreCannotSuppressStagedError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-q", "-m", "init")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// Stage a decision with a broken verified anchor.
	decPath := filepath.Join(repo, ".brain", "memory", "decisions", "broken.md")
	decBody := "---\nid: dec-broken\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Broken Anchor\n---\n\nSee `MissingTok` ^[verified:docs/absent.md:L1-L1].\n"
	if err := os.WriteFile(decPath, []byte(decBody), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/broken.md")

	// Add the staged file to UNSTAGED working-tree .gitignore (must NOT suppress staged error!).
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".brain/memory/decisions/broken.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code == 0 {
		t.Fatalf("unstaged .gitignore edit suppressed staged error under --staged --strict:\n%s", out.String())
	}
}

func TestCheckStagedRejectsIntentToAddUntrackedBrainAndMalformedNestedIgnore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	stateBase := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-q", "-m", "init")

	var out, errBuf bytes.Buffer
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn init failed (%d): %s", code, errBuf.String())
	}

	// 1. `git add -N` (intent-to-add) placeholder — both live AND after deleting working file — must NOT satisfy a staged reference.
	if err := os.WriteFile(filepath.Join(repo, "docs", "placeholder.md"), []byte("PlaceholderTok = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-N", "docs/placeholder.md")
	decITA := filepath.Join(repo, ".brain", "memory", "decisions", "ita.md")
	if err := os.WriteFile(decITA, []byte("---\nid: dec-ita\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: ITA Ref\nfix_ref:\n  - docs/placeholder.md\n---\n\nSee `PlaceholderTok` ^[verified:docs/placeholder.md:L1-L1].\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/ita.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to reject reference to live git add -N placeholder, got exit 0:\n%s", out.String())
	}
	if err := os.Remove(filepath.Join(repo, "docs", "placeholder.md")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to reject reference to deleted git add -N placeholder, got exit 0:\n%s", out.String())
	}

	// 2. Untracked brain/ file must NOT satisfy a staged anchor reference.
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "docs", "placeholder.md"))
	untrackedBrain := filepath.Join(repo, ".brain", "wiki", "local-only.md")
	if err := os.MkdirAll(filepath.Dir(untrackedBrain), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untrackedBrain, []byte("LocalOnlyToken = 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	docRef := filepath.Join(repo, "docs", "cite-brain.md")
	if err := os.WriteFile(docRef, []byte("See `LocalOnlyToken` ^[verified:.brain/wiki/local-only.md:L1-L1].\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/cite-brain.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to reject staged anchor referencing untracked brain/ file, got exit 0:\n%s", out.String())
	}

	// 3. Malformed nested staged sub/.gitignore must fail closed (non-zero exit), never silently pass!
	runGit("reset", "--hard", "HEAD")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", ".gitignore"), []byte("[z-a].md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "sub/.gitignore")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected malformed staged nested sub/.gitignore to fail closed, got exit 0:\n%s", out.String())
	}

	// 4. Empty staged `--staged --deep --prepare` must return a valid DeepPackage JSON (not CheckReport or plain text).
	runGit("reset", "--hard", "HEAD")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--deep", "--prepare"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("empty --staged --deep --prepare failed (%d): %s", code, errBuf.String())
	}
	var pkg struct {
		SchemaVersion int `json:"schema_version"`
		CheckedFiles  int `json:"checked_files"`
	}
	if err := json.Unmarshal(out.Bytes(), &pkg); err != nil || pkg.SchemaVersion != 2 || strings.Contains(out.String(), "checked_files") {
		t.Fatalf("expected empty DeepPackage JSON from --staged --deep --prepare, got:\n%s (err=%v)", out.String(), err)
	}

	// 5. Unstaged working-tree deletion of a tracked config file MUST NOT hide a numeric_unit conflict in stage-0.
	runGit("reset", "--hard", "HEAD")
	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(repo, "config", "worker.yaml")
	if err := os.WriteFile(cfgPath, []byte("worker:\n  timeout: 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config/worker.yaml")
	runGit("commit", "-q", "-m", "add config")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}
	// Delete config/worker.yaml in working tree WITHOUT staging the deletion.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "limits.yaml"), []byte("worker:\n  timeout: 90s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/limits.yaml")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to still detect numeric_unit conflict against stage-0 config/worker.yaml even when deleted in working tree, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `"numeric_unit"`) {
		t.Fatalf("expected numeric_unit finding against stage-0 config/worker.yaml, got:\n%s", out.String())
	}

	// 6. Untracked local brain/ memory record MUST NOT mask a dangling superseded_by in a staged record.
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "docs", "limits.yaml"))
	decDir := filepath.Join(repo, ".brain", "memory", "decisions")
	if err := os.MkdirAll(decDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decDir, "local-new.md"), []byte("---\nid: dec-untracked-new\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Untracked New\n---\n\nLocal only.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decDir, "staged-old.md"), []byte("---\nid: dec-staged-old\nkind: decision\nstatus: superseded\nsuperseded_by: dec-untracked-new\nconfidence: HIGH\ntitle: Staged Old\n---\n\nSuperseded by untracked local record.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}
	runGit("add", ".brain/memory/decisions/staged-old.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to report dangling superseded_by when target exists only in untracked brain/, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `dangling superseded_by`) {
		t.Fatalf("expected dangling superseded_by finding, got:\n%s", out.String())
	}

	// 7. Staging ONLY a successor's ID rename MUST surface the unchanged predecessor's dangling superseded_by.
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(decDir, "local-new.md"))
	_ = os.Remove(filepath.Join(decDir, "staged-old.md"))
	if err := os.WriteFile(filepath.Join(decDir, "succ.md"), []byte("---\nid: dec-succ-v1\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Successor\n---\n\nCurrent rule.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decDir, "pred.md"), []byte("---\nid: dec-pred\nkind: decision\nstatus: superseded\nsuperseded_by: dec-succ-v1\nconfidence: HIGH\ntitle: Predecessor\n---\n\nOld rule.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/succ.md", ".brain/memory/decisions/pred.md")
	runGit("commit", "-q", "-m", "add lifecycle chain")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
	}
	// Rename ONLY succ.md's ID without touching pred.md.
	if err := os.WriteFile(filepath.Join(decDir, "succ.md"), []byte("---\nid: dec-succ-v2\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Successor\n---\n\nCurrent rule.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/succ.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to surface unchanged predecessor's dangling superseded_by when successor ID is renamed, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `dangling superseded_by`) {
		t.Fatalf("expected dangling superseded_by finding after successor ID rename, got:\n%s", out.String())
	}

	// 8. Replacing a tracked gitlink (160000) with a regular YAML file (100644) MUST be checked as a staged addition.
	runGit("reset", "--hard", "HEAD")
	headCommit := strings.TrimSpace(runGit("rev-parse", "HEAD"))
	runGit("update-index", "--add", "--cacheinfo", "160000,"+headCommit+",docs/submod.yaml")
	runGit("commit", "-q", "-m", "add gitlink")
	runGit("rm", "-q", "--cached", "docs/submod.yaml")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "submod.yaml"), []byte("worker:\n  timeout: 90s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/submod.yaml")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected --staged --strict to detect conflict when gitlink is replaced by a regular YAML file, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `"numeric_unit"`) {
		t.Fatalf("expected numeric_unit finding for gitlink->regular replacement, got:\n%s", out.String())
	}

	// 9. Case-insensitive FS: alternate-case stale SQLite row must be purged so it never causes false conflict against exact stage-0 casing.
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "docs", "submod.yaml"))
	if workspace.IsPathCaseInsensitive(repo) {
		if err := os.MkdirAll(filepath.Join(repo, "CaseCfg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "CaseCfg", "alt.yaml"), []byte("cache:\n  ttl: 30s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "CaseCfg/alt.yaml")
		runGit("commit", "-q", "-m", "add CaseCfg/alt.yaml")
		// Rename on disk to alternate casing with stale conflicting value, sync DB, then remove locally.
		_ = os.RemoveAll(filepath.Join(repo, "CaseCfg"))
		if err := os.MkdirAll(filepath.Join(repo, "casecfg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "casecfg", "alt.yaml"), []byte("cache:\n  ttl: 90s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"sync", "--root", repo}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("kn sync failed (%d): %s", code, errBuf.String())
		}
		_ = os.RemoveAll(filepath.Join(repo, "casecfg"))
		if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "docs", "00-cache.yaml"), []byte("cache:\n  ttl: 30s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "docs/00-cache.yaml")
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("expected alternate-case stale SQLite row casecfg/alt.yaml to be purged against stage-0 CaseCfg/alt.yaml, got exit %d:\n%s\n%s", code, out.String(), errBuf.String())
		}
	}

	// 10. Case-only successor ID rename (`dec-succ-v1` -> `dec-Succ-v1`) MUST still surface dangling superseded_by.
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "docs", "00-cache.yaml"))
	if err := os.WriteFile(filepath.Join(decDir, "succ.md"), []byte("---\nid: dec-Succ-v1\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Successor\n---\n\nCase-changed ID.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".brain/memory/decisions/succ.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected case-only successor ID rename (dec-succ-v1 -> dec-Succ-v1) to fail --staged --strict, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `dangling superseded_by`) {
		t.Fatalf("expected dangling superseded_by finding after case-only ID rename, got:\n%s", out.String())
	}

	// 11. Empty SQLite index + staging ONLY `.gitignore` hiding a committed successor MUST surface dangling superseded_by.
	runGit("reset", "--hard", "HEAD")
	// Remove local index.sqlite3 completely so SQLite starts empty.
	_ = os.RemoveAll(stateBase)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init", "--root", repo, "--harness", "none"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("re-init failed (%d): %s", code, errBuf.String())
	}
	// Delete index.sqlite3 inside stateBase so check --staged starts from a genuinely empty DB!
	_ = filepath.Walk(stateBase, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasPrefix(filepath.Base(p), "index.sqlite3") {
			_ = os.Remove(p)
		}
		return nil
	})
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".brain/memory/decisions/succ.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected staging .gitignore hiding succ.md on empty SQLite index to fail --staged --strict, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `dangling superseded_by`) {
		t.Fatalf("expected dangling superseded_by finding when .gitignore hides succ.md on empty index, got:\n%s", out.String())
	}

	// 12. Pre-existing ignored successor committed in HEAD MUST NOT fail an unrelated staged edit (even on empty SQLite index).
	runGit("commit", "-q", "-m", "commit pre-existing gitignore hiding succ.md")
	_ = filepath.Walk(stateBase, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasPrefix(filepath.Base(p), "index.sqlite3") {
			_ = os.Remove(p)
		}
		return nil
	})
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "unrelated.md"), []byte("# Unrelated\nJust a note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/unrelated.md")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("expected pre-existing ignored successor in HEAD NOT to fail unrelated staged edit, got exit %d:\n%s\n%s", code, out.String(), errBuf.String())
	}

	// 13. HEAD has malformed docs/.gitignore AND root .gitignore hiding succ.md; staging ONLY fixing docs/.gitignore MUST pass!
	runGit("reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "docs", "unrelated.md"))
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", ".gitignore"), []byte("[z-a].md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/.gitignore")
	runGit("commit", "-q", "-m", "commit malformed docs/.gitignore alongside pre-existing root ignore")
	// Now stage fixing docs/.gitignore while root .gitignore still hides succ.md.
	if err := os.WriteFile(filepath.Join(repo, "docs", ".gitignore"), []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "docs/.gitignore")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--root", repo, "--staged", "--strict", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("expected fixing malformed HEAD docs/.gitignore NOT to falsely blame pre-existing ignored succ.md, got exit %d:\n%s\n%s", code, out.String(), errBuf.String())
	}
}

func TestOfflineGitCommandBlocksProtocolAllowOverrides(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	src := testutil.TempDir(t)
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit(src, "init", "-q")
	runGit(src, "config", "user.email", "test@example.com")
	runGit(src, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(src, "add", "a.txt")
	runGit(src, "commit", "-q", "-m", "init")

	t.Setenv("GIT_ALLOW_PROTOCOL", "file:https:ssh:ext:kn-offline-disabled:/")
	blockedURLs := []string{
		"file://" + filepath.ToSlash(src),
		"kn-offline-disabled::foo",
		"::bar",
		"/::bar",
		"/://bar",
		"ext::sh -c echo",
	}
	for _, u := range blockedURLs {
		cmd := workspace.OfflineGitCommand(context.Background(), src, "-c", "protocol.file.allow=always", "-c", "protocol.ext.allow=always", "ls-remote", u)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected OfflineGitCommand to block %q, got success:\n%s", u, string(out))
		}
		if strings.Contains(string(out), "is not a git command") || strings.Contains(string(out), "remote helper") {
			t.Fatalf("OfflineGitCommand allowed %q to reach remote-helper lookup:\n%s", u, string(out))
		}
	}
	// Also verify attacker-controlled remote.<name>.vcs helper bypass is blocked BEFORE remote-helper lookup.
	runGit(src, "config", "remote.evil.url", "https://example.com/a.git")
	for _, vcs := range []string{"/", "ext", "kn-offline-disabled", "file"} {
		runGit(src, "config", "remote.evil.vcs", vcs)
		cmd := workspace.OfflineGitCommand(context.Background(), src, "-c", "protocol."+vcs+".allow=always", "ls-remote", "evil")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected OfflineGitCommand to block remote.evil.vcs=%q, got success:\n%s", vcs, string(out))
		}
		if strings.Contains(string(out), "is not a git command") || strings.Contains(string(out), "remote helper") {
			t.Fatalf("OfflineGitCommand allowed remote.evil.vcs=%q to reach remote-helper lookup:\n%s", vcs, string(out))
		}
	}
}

func TestLoadGitHeadTreeSnapshotUnbornVsCorruptObjectDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := testutil.TempDir(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	// 1. Genuine unborn HEAD -> empty snapshot, nil error.
	snap, err := loadGitHeadTreeSnapshot(context.Background(), repo)
	if err != nil || len(snap) != 0 {
		t.Fatalf("expected unborn HEAD to return empty map with nil error, got len=%d err=%v", len(snap), err)
	}
	// 2. Existing branch whose commit object is missing (broken GIT_OBJECT_DIRECTORY) -> MUST fail closed!
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-q", "-m", "init")
	// 2. Unborn `refs/heads/r21-unborn` MUST return empty HEAD even when `refs/tags/HEAD` exists.
	runGit("update-ref", "refs/tags/HEAD", "HEAD")
	runGit("symbolic-ref", "HEAD", "refs/heads/r21-unborn")
	snapUnbornTag, err := loadGitHeadTreeSnapshot(context.Background(), repo)
	if err != nil || len(snapUnbornTag) != 0 {
		t.Fatalf("expected unborn refs/heads/r21-unborn with refs/tags/HEAD tag to return empty map, got len=%d err=%v", len(snapUnbornTag), err)
	}
	// 3. Symbolic HEAD pointing outside `refs/heads/` — directly OR via chain `HEAD -> refs/tags/alias -> refs/heads/missing` — MUST fail closed.
	runGit("symbolic-ref", "HEAD", "refs/tags/r21-missing")
	if _, err := loadGitHeadTreeSnapshot(context.Background(), repo); err == nil {
		t.Fatal("expected symbolic HEAD pointing to refs/tags/r21-missing to fail closed")
	}
	runGit("symbolic-ref", "refs/tags/r22-alias", "refs/heads/r22-missing")
	runGit("symbolic-ref", "HEAD", "refs/tags/r22-alias")
	if _, err := loadGitHeadTreeSnapshot(context.Background(), repo); err == nil {
		t.Fatal("expected chained symbolic HEAD -> refs/tags/r22-alias -> refs/heads/r22-missing to fail closed")
	}
	// 4. Detached HEAD on commit C2 while `refs/tags/HEAD` points to commit C1 MUST read C2 cleanly with zero ambiguity.
	runGit("checkout", "-q", "-f", "-B", "main", "refs/tags/HEAD")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("c2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "b.txt")
	runGit("commit", "-q", "-m", "c2")
	runGit("checkout", "-q", "--detach", "refs/heads/main")
	snapDetached, err := loadGitHeadTreeSnapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("expected detached HEAD alongside refs/tags/HEAD to resolve unambiguously, got err=%v", err)
	}
	if _, ok := snapDetached["b.txt"]; !ok {
		t.Fatalf("expected detached HEAD snapshot to reflect C2 (b.txt), not refs/tags/HEAD (C1): %+v", snapDetached)
	}
	// 5. A branch literally named after HEAD's 40-hex commit OID (even pointing elsewhere) MUST NOT fail ls-tree.
	runGit("update-ref", "-d", "refs/tags/HEAD")
	runGit("checkout", "-q", "main")
	c2OID := strings.TrimSpace(func() string {
		o, e := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/main").CombinedOutput()
		if e != nil {
			t.Fatalf("rev-parse main: %v\n%s", e, string(o))
		}
		return string(o)
	}())
	runGit("update-ref", "refs/heads/"+c2OID, c2OID)
	snapHexRef, err := loadGitHeadTreeSnapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("expected loadGitHeadTreeSnapshot to succeed even when refs/heads/<HEAD-OID> exists, got err=%v", err)
	}
	if _, ok := snapHexRef["b.txt"]; !ok {
		t.Fatalf("expected hex-ref HEAD snapshot to contain b.txt: %+v", snapHexRef)
	}
	runGit("update-ref", "-d", "refs/heads/"+c2OID)
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(repo, ".git", "refs"))
	if _, err := loadGitHeadTreeSnapshot(context.Background(), repo); err == nil {
		t.Fatal("expected loadGitHeadTreeSnapshot to fail closed when existing HEAD branch has missing commit object")
	}
	// 5. Cancelled/timed-out context MUST fail closed (never confuse Windows TerminateProcess exit code 1 with unborn HEAD).
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := loadGitHeadTreeSnapshot(cctx, repo); err == nil {
		t.Fatal("expected loadGitHeadTreeSnapshot to fail closed on cancelled context")
	}
}
