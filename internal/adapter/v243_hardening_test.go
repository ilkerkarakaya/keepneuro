package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestAntigravityContradictoryRootPayloadsFailClosed(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repoA := filepath.Join(fakeHome, "work", "repo-a")
	subA := filepath.Join(repoA, "internal", "svc")
	outside := filepath.Join(fakeHome, "work", "untrusted-other")
	for _, d := range []string{subA, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreHome := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	if _, err := Init(context.Background(), repoA, InitOpts{Harnesses: []string{"antigravity"}}); err != nil {
		t.Fatalf("Init repoA: %v", err)
	}
	decPath := filepath.Join(repoA, ".brain", "memory", "decisions", "antigravity-cwd-check.md")
	decBody := `---
id: dec-agy-cwd-guard
kind: decision
status: active
scope: prod
confidence: HIGH
title: QuartzBeacon Telemetry Port Policy
---
# QuartzBeacon Telemetry Port Policy

QuartzBeacon listens strictly on loopback port 9417 for local metrics.
`
	if err := os.WriteFile(decPath, []byte(decBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncWorkspace(context.Background(), repoA, false, nil); err != nil {
		t.Fatalf("SyncWorkspace: %v", err)
	}

	assertSilent := func(name, explicitRoot string, payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		var out bytes.Buffer
		if err := HandleHook(context.Background(), "antigravity", "PreInvocation", explicitRoot, bytes.NewReader(b), &out); err != nil {
			t.Fatalf("%s: HandleHook err: %v", name, err)
		}
		if out.Len() != 0 {
			t.Fatalf("%s must fail closed (0 bytes), got: %q", name, out.String())
		}
	}

	// 1. workspacePath trusted, cwd outside workspacePath (parent-walk path).
	assertSilent("cwd_outside_workspacePath", "", map[string]any{
		"conversationId": "agy-c1", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePath": repoA, "cwd": outside,
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 2. workspacePaths=[repoA], cwd outside workspacePaths[0].
	assertSilent("cwd_outside_workspacePaths", "", map[string]any{
		"conversationId": "agy-c2", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePaths": []string{repoA}, "cwd": outside,
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 3. workspacePath disagrees with workspacePaths.
	assertSilent("workspacePath_disagrees_workspacePaths", "", map[string]any{
		"conversationId": "agy-c3", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePath": repoA, "workspacePaths": []string{outside},
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 4. Explicit --root repoA with contradictory payload cwd=outside MUST also fail closed!
	assertSilent("explicit_root_contradicted_by_cwd", repoA, map[string]any{
		"conversationId": "agy-c4", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePath": outside, "cwd": outside,
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 4b. Malformed/wrong-typed workspacePath (e.g. number instead of string) must fail closed, NOT fall back to explicit --root!
	assertSilent("malformed_workspacePath_type", repoA, map[string]any{
		"conversationId": "agy-c4b", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePath": 12345,
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 4c. Explicit --root repoA with declared child workspacePath inside a nested untrusted .git repo must NOT serve outer repoA!
	nestedGitChild := filepath.Join(repoA, "nested-child-repo")
	if err := os.MkdirAll(filepath.Join(nestedGitChild, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	assertSilent("explicit_root_vs_nested_child_git_repo", repoA, map[string]any{
		"conversationId": "agy-c4c", "invocationNum": 0, "userTurnSeq": 1,
		"workspacePath": nestedGitChild, "cwd": nestedGitChild,
		"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
	})

	// 4d. Explicit --root repoA with EMPTY payload paths while process CWD is inside nested untrusted .git child MUST fail closed!
	prevWD, wdErr := os.Getwd()
	if wdErr == nil {
		if chErr := os.Chdir(nestedGitChild); chErr == nil {
			defer func() { _ = os.Chdir(prevWD) }()
			assertSilent("explicit_root_empty_payload_cwd_in_nested_child_git_repo", repoA, map[string]any{
				"conversationId": "agy-c4d", "invocationNum": 0, "userTurnSeq": 1,
				"lastUserInput": "What port does QuartzBeacon listen on for local metrics?",
			})
			_ = os.Chdir(prevWD)
		}
	}

	// 5. Consistent payload — cwd inside workspacePath + matching workspacePaths -> succeeds!
	goodPay, _ := json.Marshal(map[string]any{
		"conversationId": "agy-consistent-1",
		"invocationNum":  0,
		"userTurnSeq":    1,
		"workspacePath":  repoA,
		"workspacePaths": []string{repoA},
		"cwd":            subA,
		"lastUserInput":  "What port does QuartzBeacon listen on for local metrics?",
	})
	var outGood bytes.Buffer
	if err := HandleHook(context.Background(), "antigravity", "PreInvocation", "", bytes.NewReader(goodPay), &outGood); err != nil {
		t.Fatalf("HandleHook goodPay err: %v", err)
	}
	if !strings.Contains(outGood.String(), "9417") {
		t.Fatalf("expected valid subdir cwd inside workspacePath to deliver 9417, got: %q", outGood.String())
	}
}

func TestInstallGlobalHooksFirstTargetWriteFailureAndScopedRollback(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(base, "repo")
	for _, d := range []string{filepath.Join(fakeHome, ".claude"), filepath.Join(fakeHome, ".codex"), repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreGlobal := SetGlobalPathsForTest(
		func() (string, error) { return fakeHome, nil },
		func() (string, error) { return stateBase, nil },
		func(k string) string {
			if k == "KEEPNEURO_STATE_DIR" {
				return stateBase
			}
			return ""
		},
	)
	defer restoreGlobal()

	// Seed an unrelated pre-existing global Codex entry so we verify rollback NEVER clobbers other harnesses.
	if _, _, _, err := InstallGlobalHooks([]string{"codex"}, fakeProgram(t, filepath.Join(base, "fake-kn"))); err != nil {
		t.Fatalf("seed codex global hook: %v", err)
	}

	// Case 1: First-target WriteFileAtomic fails AFTER ledger entry was written -> ledger MUST roll back claude while keeping codex!
	origWrite := globalWriteFileFn
	globalWriteFileFn = func(path string, data []byte, perm os.FileMode) error {
		return errors.New("injected first-target write failure")
	}
	_, _, _, err := InstallGlobalHooks([]string{"claude"}, fakeProgram(t, filepath.Join(base, "fake-kn")))
	globalWriteFileFn = origWrite
	if err == nil {
		t.Fatal("expected InstallGlobalHooks to fail on injected first-target write failure")
	}
	ledger, lerr := loadGlobalLedger(stateBase)
	if lerr != nil {
		t.Fatalf("loadGlobalLedger: %v", lerr)
	}
	if _, hasClaude := ledger.Entries["claude"]; hasClaude {
		t.Fatalf("first-target write failure left dangling claude entry in global ledger: %+v", ledger.Entries)
	}
	if _, hasCodex := ledger.Entries["codex"]; !hasCodex {
		t.Fatalf("rollback clobbered unrelated codex entry in global ledger: %+v", ledger.Entries)
	}

	// Case 2: Mid-Init failure AFTER claude global hooks succeeded -> rolls back claude file + ledger while keeping codex!
	claudeSettings := filepath.Join(fakeHome, ".claude", "settings.json")
	origSettings := []byte("{\n  \"hooks\": {\n    \"UserPromptSubmit\": [\n      {\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"echo existing-user-hook\"\n          }\n        ]\n      }\n    ]\n  }\n}\n")
	if err := os.WriteFile(claudeSettings, origSettings, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "AGENTS.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Init(context.Background(), repo, InitOpts{
		Harnesses:    []string{"claude"},
		GlobalHooks:  true,
		AgentsBridge: true,
		BinaryPath:   fakeProgram(t, filepath.Join(base, "fake-kn")),
	})
	if err == nil {
		t.Fatal("expected Init to fail when AGENTS.md is a directory")
	}
	gotSettings, rerr := os.ReadFile(claudeSettings)
	if rerr != nil || string(gotSettings) != string(origSettings) {
		t.Fatalf("mid-init failure did not roll back ~/.claude/settings.json!\ngot:\n%s\nerr=%v", string(gotSettings), rerr)
	}
	ledger2, _ := loadGlobalLedger(stateBase)
	if _, hasClaude := ledger2.Entries["claude"]; hasClaude {
		t.Fatalf("mid-init rollback left dangling claude ledger entry: %+v", ledger2.Entries)
	}
	if _, hasCodex := ledger2.Entries["codex"]; !hasCodex {
		t.Fatalf("mid-init rollback clobbered unrelated codex ledger entry: %+v", ledger2.Entries)
	}
}

func TestReadJSONAndJSONCRejectTrailingGarbageAndDuplicateKeys(t *testing.T) {
	dir := testutil.TempDir(t)

	badJSON := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badJSON, []byte(`{"a": 1} {"b": 2}`), 0o644)
	if _, err := readJSONObject(badJSON); err == nil {
		t.Fatal("expected readJSONObject to reject trailing JSON object")
	}

	badJSONC := filepath.Join(dir, "bad.jsonc")
	_ = os.WriteFile(badJSONC, []byte("{\"a\": 1} /* ok comment */ trailing\n"), 0o644)
	if _, err := readJSONCObject(badJSONC); err == nil {
		t.Fatal("expected readJSONCObject to reject trailing tokens after object")
	}

	unterm := filepath.Join(dir, "unterm.jsonc")
	_ = os.WriteFile(unterm, []byte("{\"a\": 1 /* unterminated comment\n"), 0o644)
	if _, err := readJSONCObject(unterm); err == nil {
		t.Fatal("expected readJSONCObject to reject unterminated block comment")
	}

	dupMCP := []byte("{\n  \"mcp\": {\"a\": {}},\n  \"mcp\": {\"b\": {}}\n}\n")
	if _, _, err := spliceJSONCOpenCodeMCP(dupMCP, map[string]any{"type": "local"}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate mcp key rejected, got err=%v", err)
	}
}

func TestOpenCodeJSONCLosslessCommentPreservationInitAndDeinit(t *testing.T) {
	t.Run("existing_mcp_block_preserves_comments_across_init_reinit_edit_and_deinit", func(t *testing.T) {
		base := testutil.TempDir(t)
		repo := filepath.Join(base, "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))

		orig := `// Top-level team config comment
{
  /* Primary model selection */
  "model": "example/model",
  "mcp": {
    "existing": { "type": "local", "command": ["echo", "hi"] } // keep inline comment
  }
}
`
		ocPath := filepath.Join(repo, "opencode.jsonc")
		if err := os.WriteFile(ocPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}, IDEs: []string{"opencode"}, BinaryPath: "kn"}); err != nil {
			t.Fatalf("Init opencode.jsonc: %v", err)
		}
		afterInit, _ := os.ReadFile(ocPath)
		for _, want := range []string{"// Top-level team config comment", "/* Primary model selection */", "// keep inline comment", `"keepneuro"`} {
			if !strings.Contains(string(afterInit), want) {
				t.Fatalf("after Init, expected opencode.jsonc to contain %q, got:\n%s", want, string(afterInit))
			}
		}
		if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}, IDEs: []string{"opencode"}, BinaryPath: fakeProgram(t, filepath.Join(base, "custom", "kn"))}); err != nil {
			t.Fatalf("re-Init opencode.jsonc: %v", err)
		}
		afterReinit, _ := os.ReadFile(ocPath)
		userEdited := strings.Replace(string(afterReinit), `"model": "example/model",`, `"model": "example/model-v2", // user later edit`, 1)
		if err := os.WriteFile(ocPath, []byte(userEdited), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Deinit(repo, true); err != nil {
			t.Fatalf("Deinit opencode.jsonc: %v", err)
		}
		afterDeinit, _ := os.ReadFile(ocPath)
		s3 := string(afterDeinit)
		for _, want := range []string{"// Top-level team config comment", "/* Primary model selection */", "// keep inline comment", "// user later edit", `"existing"`} {
			if !strings.Contains(s3, want) {
				t.Fatalf("after Deinit, expected %q preserved, got:\n%s", want, s3)
			}
		}
		if strings.Contains(s3, "keepneuro") {
			t.Fatalf("after Deinit, expected keepneuro removed, got:\n%s", s3)
		}
		if _, err := readJSONCObject(ocPath); err != nil {
			t.Fatalf("after Deinit, invalid JSONC: %v\n%s", err, s3)
		}
	})

	t.Run("existing_empty_mcp_with_comment_preserves_mcp_object_on_deinit", func(t *testing.T) {
		base := testutil.TempDir(t)
		repo := filepath.Join(base, "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))

		orig := "{\n  \"theme\": \"dark\",\n  \"mcp\": {\n    // user reserved mcp placeholder\n  }\n}\n"
		ocPath := filepath.Join(repo, "opencode.jsonc")
		if err := os.WriteFile(ocPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}, IDEs: []string{"opencode"}, BinaryPath: "kn"}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		afterInit, _ := os.ReadFile(ocPath)
		// Edit theme so exact .bak restore is bypassed and lossless strip runs.
		edited := strings.Replace(string(afterInit), `"dark"`, `"light"`, 1)
		if err := os.WriteFile(ocPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Deinit(repo, true); err != nil {
			t.Fatalf("Deinit: %v", err)
		}
		afterDeinit, _ := os.ReadFile(ocPath)
		s := string(afterDeinit)
		if !strings.Contains(s, "// user reserved mcp placeholder") || !strings.Contains(s, `"mcp"`) || strings.Contains(s, "keepneuro") {
			t.Fatalf("expected user mcp block + comment preserved and keepneuro removed, got:\n%s", s)
		}
		if _, err := readJSONCObject(ocPath); err != nil {
			t.Fatalf("invalid JSONC after deinit: %v\n%s", err, s)
		}
	})

	t.Run("no_initial_mcp_key_preserves_comments_across_init_and_deinit", func(t *testing.T) {
		base := testutil.TempDir(t)
		repo := filepath.Join(base, "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))

		orig := "{\n  // solo key comment\n  \"theme\": \"dark\"\n}\n"
		ocPath := filepath.Join(repo, "opencode.jsonc")
		if err := os.WriteFile(ocPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}, IDEs: []string{"opencode"}, BinaryPath: "kn"}); err != nil {
			t.Fatalf("Init opencode.jsonc without mcp: %v", err)
		}
		afterInit, _ := os.ReadFile(ocPath)
		edited := strings.Replace(string(afterInit), `"dark"`, `"midnight"`, 1)
		if err := os.WriteFile(ocPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Deinit(repo, true); err != nil {
			t.Fatalf("Deinit: %v", err)
		}
		afterDeinit, _ := os.ReadFile(ocPath)
		s := string(afterDeinit)
		if !strings.Contains(s, "// solo key comment") || !strings.Contains(s, `"midnight"`) || strings.Contains(s, `"mcp"`) {
			t.Fatalf("expected comment + midnight preserved and KeepNeuro-created mcp removed, got:\n%s", s)
		}
		if _, err := readJSONCObject(ocPath); err != nil {
			t.Fatalf("invalid JSONC after deinit: %v\n%s", err, s)
		}
	})
}

func TestDeinitRefusesUncommittedIngestTxAndWorktreeExcludeRollbackIsScoped(t *testing.T) {
	base := testutil.TempDir(t)
	stateBase := filepath.Join(base, "state")
	mainRepo := filepath.Join(base, "main-repo")
	wtRepo := filepath.Join(base, "wt-repo")
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
	for _, d := range []string{filepath.Join(mainRepo, ".git", "info"), wtGitDir, wtRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	canonMain, _ := workspace.ResolveRoot(mainRepo)
	canonWT, _ := workspace.ResolveRoot(wtRepo)
	_ = os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(canonWT, ".git")+"\n"), 0o644)

	// 1. Main repo initializes with --local, writing its scoped block to .git/info/exclude.
	repMain, err := Init(context.Background(), canonMain, InitOpts{Harnesses: []string{"none"}, Local: true})
	if err != nil {
		t.Fatalf("Init main --local: %v", err)
	}
	excludePath := filepath.Join(canonMain, ".git", "info", "exclude")
	mainMarker, _ := gitExcludeMarkers(workspace.ProjectID(canonMain))

	// 2. Worktree initializes with --local, then FAILS during index/trust (sabotage trust.json as dir).
	// Scoped rollback must remove ONLY wt's block while keeping mainRepo's block intact!
	wtSD, err := workspace.StateDir(canonWT, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtSD, "trust.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), canonWT, InitOpts{Harnesses: []string{"none"}, Local: true}); err == nil {
		t.Fatal("expected wt Init to fail when trust.json is a directory")
	}
	exRaw, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	wtMarker, _ := gitExcludeMarkers(workspace.ProjectID(canonWT))
	if !strings.Contains(string(exRaw), mainMarker) {
		t.Fatalf("worktree rollback clobbered main repo exclude block! exclude:\n%s", string(exRaw))
	}
	if strings.Contains(string(exRaw), wtMarker) {
		t.Fatalf("worktree rollback did not remove its own exclude block! exclude:\n%s", string(exRaw))
	}

	// 3. Uncommitted, schema-mismatched, cross-project, or empty-entry ingest-tx.json blocks deinit --apply fail-closed.
	txPath := filepath.Join(repMain.StateDir, "ingest-tx.json")
	validHash := strings.Repeat("a", 64)
	validEntry := `[{"target_rel":".brain/wiki/ok.md","existed":false,"post_hash":"` + validHash + `","perm":420}]`
	if err := os.WriteFile(txPath, []byte(`{"schema_version":2,"project_root":`+jsonQuote(canonMain)+`,"committed":false,"entries":`+validEntry+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(canonMain, true); err == nil || !strings.Contains(err.Error(), "ingest recovery journal") {
		t.Fatalf("expected deinit --apply to refuse while uncommitted ingest-tx.json exists, got err=%v", err)
	}
	// Committed journal with empty entries, missing project_root, or wrong schema_version must ALSO be refused.
	if err := os.WriteFile(txPath, []byte(`{"schema_version":2,"project_root":`+jsonQuote(canonMain)+`,"committed":true,"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(canonMain, true); err == nil {
		t.Fatal("expected deinit --apply to refuse ingest-tx.json with empty entries")
	}
	if err := os.WriteFile(txPath, []byte(`{"schema_version":2,"committed":true,"entries":`+validEntry+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(canonMain, true); err == nil {
		t.Fatal("expected deinit --apply to refuse ingest-tx.json missing project_root")
	}
	if err := os.WriteFile(txPath, []byte(`{"schema_version":99,"project_root":`+jsonQuote(canonMain)+`,"committed":true,"entries":`+validEntry+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(canonMain, true); err == nil {
		t.Fatal("expected deinit --apply to refuse ingest-tx.json with mismatched schema_version")
	}
	// Once marked committed=true with valid entries, schema_version, and project_root, deinit --apply succeeds cleanly.
	if err := os.WriteFile(txPath, []byte(`{"schema_version":2,"project_root":`+jsonQuote(canonMain)+`,"committed":true,"entries":`+validEntry+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(canonMain, true); err != nil {
		t.Fatalf("expected deinit --apply to succeed after valid committed ingest-tx.json, got err=%v", err)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestGlobalHooksReinitAlreadyTrustedUsesCommitToken(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(fakeHome, "work", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreGlobal := SetGlobalPathsForTest(
		func() (string, error) { return fakeHome, nil },
		func() (string, error) { return stateBase, nil },
		func(k string) string { return "" },
	)
	defer restoreGlobal()
	restoreHome := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	// 1. Project is ALREADY trusted from an initial local Init.
	rep, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("initial Init: %v", err)
	}
	if !workspace.IsTrusted(rep.StateDir, rep.ProjectRoot) {
		t.Fatal("expected project to be trusted after initial Init")
	}

	// 2. Simulate an interrupted --global-hooks re-init on this already-trusted project
	// before WriteTrustWithToken published tok1 to trust.json.
	_, targetPath, err := globalHookTargetPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("{\"user\":true}\n")
	postBytes := []byte("{\"user\":true,\"hooks\":{\"Stop\":[]}}\n")
	preHash := sha256Bytes(origBytes)
	postHash := sha256Bytes(postBytes)
	if err := os.MkdirAll(filepath.Join(stateBase, globalBackupsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateBase, globalBackupsDir, preHash+".bak"), origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, postBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	tok1 := "11112222333344445555666677778888"
	tx := globalHooksTxRecord{
		SchemaVersion:   2,
		Committed:       false,
		CommitToken:     tok1,
		ProjectRoot:     rep.ProjectRoot,
		ProjectStateDir: rep.StateDir,
		Entries: []globalHooksTxEntry{{
			Harness:  "claude",
			Path:     targetPath,
			Existed:  true,
			PreHash:  preHash,
			PostHash: postHash,
			Perm:     0o600,
		}},
	}
	txBytes, _ := json.MarshalIndent(tx, "", "  ")
	txPath := filepath.Join(stateBase, globalHooksTxFile)
	if err := os.WriteFile(txPath, txBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Recovery MUST roll back targetPath because trust.json does NOT carry tok1!
	if err := recoverInterruptedGlobalHooksTx(stateBase); err != nil {
		t.Fatalf("recoverInterruptedGlobalHooksTx (uncommitted re-init): %v", err)
	}
	got, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, origBytes) {
		t.Fatalf("expected uncommitted re-init to roll back to origBytes, got:\n%s", string(got))
	}

	// 3. Now simulate a crash AFTER WriteTrustWithToken(tok1) published trust.json:
	// recovery MUST treat the transaction as committed and preserve postBytes.
	if err := os.WriteFile(targetPath, postBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(txPath, txBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteTrustWithToken(rep.StateDir, rep.ProjectRoot, tok1); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedGlobalHooksTx(stateBase); err != nil {
		t.Fatalf("recoverInterruptedGlobalHooksTx (committed re-init): %v", err)
	}
	got2, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got2, postBytes) {
		t.Fatalf("expected committed re-init to preserve postBytes, got:\n%s", string(got2))
	}
	if _, err := os.Stat(txPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected committed global-hooks-tx.json to be cleaned up, stat err=%v", err)
	}
}

func TestGitExcludeNoTrailingNewlineRoundTrip(t *testing.T) {
	for _, removeFirst := range []string{"main", "wt"} {
		t.Run("remove_"+removeFirst+"_first", func(t *testing.T) {
			base := testutil.TempDir(t)
			stateBase := filepath.Join(base, "state")
			mainRepo := filepath.Join(base, "main-repo")
			wtRepo := filepath.Join(base, "wt-repo")
			wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
			for _, d := range []string{filepath.Join(mainRepo, ".git", "info"), wtGitDir, wtRepo} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
			canonMain, _ := workspace.ResolveRoot(mainRepo)
			canonWT, _ := workspace.ResolveRoot(wtRepo)
			_ = os.WriteFile(filepath.Join(canonWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644)
			_ = os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(canonWT, ".git")+"\n"), 0o644)

			excludePath := filepath.Join(canonMain, ".git", "info", "exclude")
			orig := "*.log" // intentionally no trailing newline
			if err := os.WriteFile(excludePath, []byte(orig), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Init(context.Background(), canonMain, InitOpts{Harnesses: []string{"antigravity"}, Local: true}); err != nil {
				t.Fatalf("Init main --local: %v", err)
			}
			// Verify brain/ is NOT self-ignored by .git/info/exclude when no-trailing-nl tag is active!
			dec := "---\nid: dec-local-nonl\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: LocalExcludeRecallCheck\ntags: [LocalExcludeToken]\n---\n\nAlways set LocalExcludeToken=NONL-OK-77.\n"
			if err := os.WriteFile(filepath.Join(canonMain, ".brain", "memory", "decisions", "nonl.md"), []byte(dec), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := SyncWorkspace(context.Background(), canonMain, false, nil); err != nil {
				t.Fatalf("SyncWorkspace main: %v", err)
			}
			var hookOut bytes.Buffer
			req, _ := json.Marshal(map[string]any{
				"conversationId": "c-nonl", "invocationNum": 0, "userTurnSeq": 1,
				"workspacePath": canonMain, "lastUserInput": "What is LocalExcludeToken?",
			})
			if err := HandleHook(context.Background(), "antigravity", "PreInvocation", canonMain, bytes.NewReader(req), &hookOut); err != nil {
				t.Fatalf("HandleHook recall on --local nonl repo: %v", err)
			}
			if !strings.Contains(hookOut.String(), "NONL-OK-77") {
				t.Fatalf("expected active recall from brain/ with --local on no-trailing-nl exclude, got: %q", hookOut.String())
			}

			// Re-init main + init linked worktree with --local.
			if _, err := Init(context.Background(), canonMain, InitOpts{Harnesses: []string{"antigravity"}, Local: true}); err != nil {
				t.Fatalf("re-Init main --local: %v", err)
			}
			if _, err := Init(context.Background(), canonWT, InitOpts{Harnesses: []string{"none"}, Local: true}); err != nil {
				t.Fatalf("Init wt --local: %v", err)
			}

			// Remove in both orders and confirm exact byte-for-byte original "*.log" (zero extra trailing LF).
			if removeFirst == "main" {
				if _, err := Deinit(canonMain, true); err != nil {
					t.Fatalf("Deinit main: %v", err)
				}
				if _, err := Deinit(canonWT, true); err != nil {
					t.Fatalf("Deinit wt: %v", err)
				}
			} else {
				if _, err := Deinit(canonWT, true); err != nil {
					t.Fatalf("Deinit wt: %v", err)
				}
				if _, err := Deinit(canonMain, true); err != nil {
					t.Fatalf("Deinit main: %v", err)
				}
			}
			got, err := os.ReadFile(excludePath)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != orig {
				t.Fatalf("expected byte-for-byte %q after init+deinit (%s first), got %q", orig, removeFirst, string(got))
			}
		})
	}
}

func TestLocalInitReconcilesPendingCommittedGlobalHooksTx(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(fakeHome, "work", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreGlobal := SetGlobalPathsForTest(
		func() (string, error) { return fakeHome, nil },
		func() (string, error) { return stateBase, nil },
		func(k string) string { return "" },
	)
	defer restoreGlobal()
	restoreHome := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	rep, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatal(err)
	}
	_, targetPath, err := globalHookTargetPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("{\"user\":true}\n")
	postBytes := []byte("{\"user\":true,\"hooks\":{\"Stop\":[]}}\n")
	preHash, postHash := sha256Bytes(origBytes), sha256Bytes(postBytes)
	_ = os.MkdirAll(filepath.Join(stateBase, globalBackupsDir), 0o700)
	_ = os.WriteFile(filepath.Join(stateBase, globalBackupsDir, preHash+".bak"), origBytes, 0o600)
	_ = os.WriteFile(targetPath, postBytes, 0o600)

	tok := "aaaabbbbccccddddeeeeffff00001111"
	if err := workspace.WriteTrustWithToken(rep.StateDir, rep.ProjectRoot, tok); err != nil {
		t.Fatal(err)
	}
	txPath := filepath.Join(stateBase, globalHooksTxFile)
	txBytes, _ := json.MarshalIndent(globalHooksTxRecord{
		SchemaVersion: 2, Committed: false, CommitToken: tok,
		ProjectRoot: rep.ProjectRoot, ProjectStateDir: rep.StateDir,
		Entries: []globalHooksTxEntry{{Harness: "claude", Path: targetPath, Existed: true, PreHash: preHash, PostHash: postHash, Perm: 0o600}},
	}, "", "  ")
	if err := os.WriteFile(txPath, txBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// A subsequent local Init (without --global-hooks) MUST reconcile global-hooks-tx.json
	// before overwriting trust.json, preserving the committed global hooks.
	if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"none"}}); err != nil {
		t.Fatalf("local Init after crashed global commit: %v", err)
	}
	if _, serr := os.Stat(txPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected global-hooks-tx.json to be reconciled and deleted, stat err=%v", serr)
	}
	got, _ := os.ReadFile(targetPath)
	if !bytes.Equal(got, postBytes) {
		t.Fatalf("committed global hook was erroneously rolled back! got:\n%s", string(got))
	}
}

func TestImplicitHookRejectsDeclaredWorkspaceMismatchAndWrongTypedPayload(t *testing.T) {
	base := testutil.TempDir(t)
	fakeHome := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	repo := filepath.Join(fakeHome, "work", "trusted-parent")
	nestedTrusted := filepath.Join(repo, "nested-trusted")
	nestedUntrustedGit := filepath.Join(repo, "untrusted-child-repo")
	legitSubdir := filepath.Join(repo, "internal", "svc")
	for _, d := range []string{nestedTrusted, filepath.Join(nestedUntrustedGit, ".git"), legitSubdir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	restoreHome := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	defer restoreHome()

	if _, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"antigravity", "codex", "claude"}, BinaryPath: "kn"}); err != nil {
		t.Fatalf("Init parent: %v", err)
	}
	if _, err := Init(context.Background(), nestedTrusted, InitOpts{Harnesses: []string{"antigravity"}, BinaryPath: "kn"}); err != nil {
		t.Fatalf("Init nested: %v", err)
	}
	dec := "---\nid: dec-guard\nkind: decision\nstatus: active\nconfidence: HIGH\ntitle: Dispatch Token Rule\ntags: [DispatchToken]\n---\n\nAlways set DispatchToken=ALPHA-99.\n"
	if err := os.WriteFile(filepath.Join(repo, ".brain", "memory", "decisions", "d1.md"), []byte(dec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedTrusted, ".brain", "memory", "decisions", "d2.md"), []byte(dec), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncWorkspace(context.Background(), repo, false, nil); err != nil {
		t.Fatalf("SyncWorkspace parent: %v", err)
	}
	if _, err := SyncWorkspace(context.Background(), nestedTrusted, false, nil); err != nil {
		t.Fatalf("SyncWorkspace nested: %v", err)
	}

	// 1a. Implicit root (".") where declared workspacePath=parent contradicts cwd=nested-trusted
	// (FindTrustedAncestor resolves nestedTrusted, which does NOT contain declaredWS=parent) -> fail closed.
	zero := 0
	payloadBytes, _ := json.Marshal(map[string]any{
		"conversationId":  "c1",
		"lastUserInput":   "What is DispatchToken?",
		"invocationNum":   0,
		"initialNumSteps": zero,
		"workspacePath":   repo,
		"cwd":             nestedTrusted,
	})
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "antigravity", "PreInvocation", ".", bytes.NewReader(payloadBytes), &out); err != nil {
		t.Fatalf("HandleHook mismatch: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected zero output when declared workspacePath disagrees with resolved nested trusted root, got: %s", out.String())
	}

	// 1b. Implicit root (".") in an untrusted nested git repo must stop at .git boundary and emit 0 bytes.
	payloadUntrusted, _ := json.Marshal(map[string]any{
		"conversationId":  "c1b",
		"lastUserInput":   "What is DispatchToken?",
		"invocationNum":   0,
		"initialNumSteps": zero,
		"workspacePath":   nestedUntrustedGit,
	})
	out.Reset()
	_ = HandleHook(context.Background(), "antigravity", "PreInvocation", ".", bytes.NewReader(payloadUntrusted), &out)
	if out.Len() != 0 {
		t.Fatalf("expected zero output in untrusted nested git repo, got: %s", out.String())
	}

	// 1c. Legitimate Antigravity CLI subdir parent-walk (workspacePath=repo/internal/svc) resolves parent repo cleanly
	// under BOTH implicit "." and explicit --root <repo>.
	payloadSubdir, _ := json.Marshal(map[string]any{
		"conversationId":  "c1c",
		"lastUserInput":   "What is DispatchToken?",
		"invocationNum":   0,
		"initialNumSteps": zero,
		"workspacePath":   legitSubdir,
	})
	out.Reset()
	if err := HandleHook(context.Background(), "antigravity", "PreInvocation", ".", bytes.NewReader(payloadSubdir), &out); err != nil {
		t.Fatalf("HandleHook subdir implicit: %v", err)
	}
	if !strings.Contains(out.String(), "ALPHA-99") {
		t.Fatalf("expected legitimate Antigravity subdir parent-walk (implicit) to deliver recall, got: %s", out.String())
	}
	payloadSubdirExp, _ := json.Marshal(map[string]any{
		"conversationId":  "c1d",
		"lastUserInput":   "What is DispatchToken?",
		"invocationNum":   0,
		"initialNumSteps": zero,
		"workspacePath":   legitSubdir,
	})
	out.Reset()
	if err := HandleHook(context.Background(), "antigravity", "PreInvocation", repo, bytes.NewReader(payloadSubdirExp), &out); err != nil {
		t.Fatalf("HandleHook subdir explicit: %v", err)
	}
	if !strings.Contains(out.String(), "ALPHA-99") {
		t.Fatalf("expected legitimate Antigravity subdir hook (explicit --root) to deliver recall, got: %s", out.String())
	}
	// 1d. Explicit --root <repo> MUST still fail closed when payload points into a nested untrusted .git repo or nested trusted child!
	for name, badDir := range map[string]string{"nested_untrusted_git": nestedUntrustedGit, "nested_trusted_child": nestedTrusted} {
		pBad, _ := json.Marshal(map[string]any{
			"conversationId": "c1e-" + name, "lastUserInput": "What is DispatchToken?",
			"invocationNum": 0, "initialNumSteps": zero, "workspacePath": badDir,
		})
		out.Reset()
		_ = HandleHook(context.Background(), "antigravity", "PreInvocation", repo, bytes.NewReader(pBad), &out)
		if out.Len() != 0 {
			t.Fatalf("explicit --root %s must fail closed, got: %s", name, out.String())
		}
	}

	// 2. Wrong-typed JSON field (e.g. exit_code as string / invocationNum as string) must fail closed in all 3 harnesses.
	badCodex := `{"session_id":"s1","cwd":` + jsonQuote(repo) + `,"prompt":"What is DispatchToken?","exit_code":"1"}`
	out.Reset()
	_ = HandleHook(context.Background(), "codex", "UserPromptSubmit", repo, strings.NewReader(badCodex), &out)
	if out.Len() != 0 {
		t.Fatalf("expected codex hook to fail closed on wrong-typed JSON, got: %s", out.String())
	}
	badClaude := `{"session_id":"s1","cwd":` + jsonQuote(repo) + `,"prompt":"What is DispatchToken?","is_interrupt":"true"}`
	out.Reset()
	_ = HandleHook(context.Background(), "claude", "UserPromptSubmit", repo, strings.NewReader(badClaude), &out)
	if out.Len() != 0 {
		t.Fatalf("expected claude hook to fail closed on wrong-typed JSON, got: %s", out.String())
	}
	badAgy := `{"conversationId":"c2","workspacePath":` + jsonQuote(repo) + `,"lastUserInput":"What is DispatchToken?","invocationNum":"2","userTurnSeq":1}`
	out.Reset()
	_ = HandleHook(context.Background(), "antigravity", "PreInvocation", repo, strings.NewReader(badAgy), &out)
	if out.Len() != 0 {
		t.Fatalf("expected antigravity hook to fail closed on wrong-typed JSON, got: %s", out.String())
	}
}

func TestOpenCodeConcurrentEditNotClobberedByInitRollback(t *testing.T) {
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))

	ocPath := filepath.Join(repo, "opencode.jsonc")
	orig := "{\n  // v1\n  \"theme\": \"dark\"\n}\n"
	concurrentEdit := "{\n  // v2 concurrent user save\n  \"theme\": \"solarized\"\n}\n"
	if err := os.WriteFile(ocPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	prevHook := openCodeBeforeConcurrentCheckFn
	openCodeBeforeConcurrentCheckFn = func() {
		_ = os.WriteFile(ocPath, []byte(concurrentEdit), 0o644)
	}
	defer func() { openCodeBeforeConcurrentCheckFn = prevHook }()

	_, err := Init(context.Background(), repo, InitOpts{
		Harnesses:  []string{"claude"},
		IDEs:       []string{"opencode"},
		BinaryPath: "kn",
	})
	if err == nil || !strings.Contains(err.Error(), "concurrent modification") {
		t.Fatalf("expected concurrent modification error from Init, got: %v", err)
	}
	got, rerr := os.ReadFile(ocPath)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(got) != concurrentEdit {
		t.Fatalf("Init rollback clobbered concurrent user edit in opencode.jsonc!\nwant:\n%s\ngot:\n%s", concurrentEdit, string(got))
	}
	if _, serr := os.Stat(filepath.Join(repo, ".claude", "settings.local.json")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected earlier claude hook file to be rolled back on Init failure, stat err=%v", serr)
	}
}
