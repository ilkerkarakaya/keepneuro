package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func setupHermeticGlobalEnv(t *testing.T) (fakeHome, stateBase string) {
	t.Helper()
	base := testutil.TempDir(t)
	fakeHome = filepath.Join(base, "home")
	stateBase = filepath.Join(base, "state")
	if err := os.MkdirAll(fakeHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	t.Setenv("CODEX_HOME", "")
	restoreWS := workspace.SetUserHomeDirFuncForTest(func() (string, error) { return fakeHome, nil })
	restoreG := SetGlobalPathsForTest(
		func() (string, error) { return fakeHome, nil },
		func() (string, error) { return stateBase, nil },
		func(k string) string { return "" },
	)
	t.Cleanup(func() {
		restoreG()
		restoreWS()
	})
	return fakeHome, stateBase
}

func TestHookParentWalkFromSubdirAndRelativeEditPath(t *testing.T) {
	fakeHome, stateBase := setupHermeticGlobalEnv(t)
	repo := filepath.Join(fakeHome, "repos", "svc")
	sub := filepath.Join(repo, "apps", "api")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "main.go"), []byte("package api\nconst BrokerTimeoutSeconds = 45\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs.md"), []byte("# Broker Policy\nThe broker timeout is 45 seconds for production traffic.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Init(context.Background(), repo, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	// 1. UserPromptSubmit from nested subdir with omitted --root resolves parent repo via parent-walk.
	payload, _ := json.Marshal(map[string]any{
		"session_id": "sess-pw-1",
		"turn_id":    "turn-1",
		"cwd":        sub,
		"prompt":     "What is the broker timeout for production traffic?",
	})
	var out bytes.Buffer
	if err := HandleHookWithRegistration(context.Background(), "claude", "UserPromptSubmit", "", "project", bytes.NewReader(payload), &out); err != nil {
		t.Fatalf("HandleHook failed: %v", err)
	}
	if !strings.Contains(out.String(), "45") {
		t.Fatalf("expected parent-walk recall hit containing 45, got: %q", out.String())
	}

	// 2. PostToolUse with relative file_path "main.go" inside subdir apps/api must resolve to "apps/api/main.go".
	editPayload, _ := json.Marshal(map[string]any{
		"session_id": "sess-pw-1",
		"turn_id":    "turn-2",
		"cwd":        sub,
		"tool_name":  "Edit",
		"tool_input": map[string]any{"file_path": "main.go"},
	})
	out.Reset()
	if err := HandleHookWithRegistration(context.Background(), "claude", "PostToolUse", "", "project", bytes.NewReader(editPayload), &out); err != nil {
		t.Fatalf("PostToolUse failed: %v", err)
	}
	canonRepo, _ := workspace.ResolveRoot(repo)
	sd, _ := workspace.StateDirPath(canonRepo, stateBase)
	rawQ, err := os.ReadFile(filepath.Join(sd, PendingEventsFile))
	if err != nil {
		t.Fatalf("expected queued event in %s: %v", sd, err)
	}
	if !strings.Contains(string(rawQ), `"apps/api/main.go"`) {
		t.Fatalf("expected event changed_paths to resolve relative to event cwd (apps/api/main.go), got: %s", string(rawQ))
	}
}

func TestHookAntigravityMultiWorkspaceAmbiguousFailsClosed(t *testing.T) {
	fakeHome, _ := setupHermeticGlobalEnv(t)
	ws1 := filepath.Join(fakeHome, "ws1")
	ws2 := filepath.Join(fakeHome, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	_ = os.WriteFile(filepath.Join(ws1, "spec.md"), []byte("# Retry Policy\nMax retry budget is 77 attempts.\n"), 0o644)
	if _, err := Init(context.Background(), ws1, InitOpts{Harnesses: []string{"antigravity"}}); err != nil {
		t.Fatal(err)
	}

	// Ambiguous multi-workspace without cwd must fail closed (0 stdout).
	ambig, _ := json.Marshal(map[string]any{
		"conversationId":  "conv-ambig",
		"lastUserInput":   "What is the max retry budget?",
		"invocationNum":   0,
		"initialNumSteps": 0,
		"workspacePaths":  []string{ws1, ws2},
	})
	var out bytes.Buffer
	_ = HandleHookWithRegistration(context.Background(), "antigravity", "PreInvocation", "", "project", bytes.NewReader(ambig), &out)
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on ambiguous multi-workspace, got %q", out.String())
	}

	// Multi-workspace WITH cwd inside ws1 resolves ws1 cleanly.
	clearPay, _ := json.Marshal(map[string]any{
		"conversationId":  "conv-clear",
		"lastUserInput":   "What is the max retry budget?",
		"invocationNum":   0,
		"initialNumSteps": 0,
		"cwd":             ws1,
		"workspacePaths":  []string{ws1, ws2},
	})
	out.Reset()
	_ = HandleHookWithRegistration(context.Background(), "antigravity", "PreInvocation", "", "project", bytes.NewReader(clearPay), &out)
	if !strings.Contains(out.String(), "77") {
		t.Fatalf("expected hit when cwd disambiguates workspacePaths, got %q", out.String())
	}
}

func TestGlobalHooksSingleBrainFolderDedupAndDeinit(t *testing.T) {
	fakeHome, stateBase := setupHermeticGlobalEnv(t)
	repo1 := filepath.Join(fakeHome, "projects", "alpha")
	repo2 := filepath.Join(fakeHome, "projects", "beta")
	_ = os.MkdirAll(repo1, 0o755)
	_ = os.MkdirAll(repo2, 0o755)
	_ = os.WriteFile(filepath.Join(repo1, "notes.md"), []byte("# Alpha Policy\nAlpha cache TTL is 91 seconds.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo2, "notes.md"), []byte("# Beta Policy\nBeta cache TTL is 42 seconds.\n"), 0o644)

	// Pre-populate ~/.claude/settings.json with an unrelated user setting to verify lossless merge & restore.
	claudeDir := filepath.Join(fakeHome, ".claude")
	_ = os.MkdirAll(claudeDir, 0o755)
	claudeSettings := filepath.Join(claudeDir, "settings.json")
	origClaude := []byte("{\n  \"theme\": \"dark\",\n  \"hooks\": {\n    \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"echo user-stop\"}]}]\n  }\n}\n")
	if err := os.WriteFile(claudeSettings, origClaude, 0o600); err != nil {
		t.Fatal(err)
	}

	fakeBin := fakeProgram(t, filepath.Join(fakeHome, "bin", "kn-test-bin"))
	rep1, err := Init(context.Background(), repo1, InitOpts{
		Harnesses:   []string{"claude", "codex", "antigravity"},
		GlobalHooks: true,
		BinaryPath:  fakeBin,
	})
	if err != nil {
		t.Fatalf("Init --global-hooks failed: %v", err)
	}
	if len(rep1.GlobalHookFiles) != 3 {
		t.Fatalf("expected 3 global hook files updated, got %v", rep1.GlobalHookFiles)
	}
	// Single-folder footprint: repo1 must have brain/ and ZERO .claude/.codex/.agents dirs!
	for _, forbidden := range []string{".claude", ".codex", ".agents"} {
		if _, err := os.Stat(filepath.Join(repo1, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("single-folder --global-hooks mode must not create %s in repo1", forbidden)
		}
	}

	// Idempotent re-run must be a no-op on global files (zero rewrites).
	rep1Again, err := Init(context.Background(), repo1, InitOpts{
		Harnesses:   []string{"claude", "codex", "antigravity"},
		GlobalHooks: true,
		BinaryPath:  fakeBin,
	})
	if err != nil {
		t.Fatalf("second Init --global-hooks failed: %v", err)
	}
	if len(rep1Again.GlobalHookFiles) != 0 {
		t.Fatalf("expected idempotent re-run to make 0 global file writes, got %v", rep1Again.GlobalHookFiles)
	}

	// Routing gate: repo1 hook-sources.json routes claude -> "global"; "project" and "plugin" must yield silently!
	promptPay, _ := json.Marshal(map[string]any{
		"session_id": "sess-dedup",
		"turn_id":    "t1",
		"cwd":        repo1,
		"prompt":     "What is the Alpha cache TTL?",
	})
	var out bytes.Buffer
	_ = HandleHookWithRegistration(context.Background(), "claude", "UserPromptSubmit", "", "project", bytes.NewReader(promptPay), &out)
	if out.Len() != 0 {
		t.Fatalf("expected project registration to yield when hook-sources routes to global, got %q", out.String())
	}
	_ = HandleHookWithRegistration(context.Background(), "claude", "UserPromptSubmit", "", "global", bytes.NewReader(promptPay), &out)
	if !strings.Contains(out.String(), "91") {
		t.Fatalf("expected global registration to deliver Alpha cache TTL 91, got %q", out.String())
	}

	// Second repo plain Init (with claude/codex/agy detected via global dirs/PATH seam) skips project-local hooks automatically.
	prevLook := initLookPathFn
	initLookPathFn = func(name string) (string, error) {
		if name == "claude" || name == "codex" || name == "agy" || name == "kn" {
			return fakeBin, nil
		}
		return "", os.ErrNotExist
	}
	defer func() { initLookPathFn = prevLook }()

	rep2, err := Init(context.Background(), repo2, InitOpts{})
	if err != nil {
		t.Fatalf("repo2 plain Init failed: %v", err)
	}
	for _, forbidden := range []string{".claude", ".codex", ".agents"} {
		if _, err := os.Stat(filepath.Join(repo2, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("expected repo2 to stay single-folder brain/ when global hooks are active, found %s", forbidden)
		}
	}
	if rep2.HookSources["claude"] != "global" {
		t.Fatalf("expected repo2 claude source=global, got %+v", rep2.HookSources)
	}

	// Dry-run global deinit must be strictly read-only.
	dry, err := DeinitGlobalHooks(false)
	if err != nil {
		t.Fatalf("DeinitGlobalHooks dry-run failed: %v", err)
	}
	if len(dry.Planned) != 3 {
		t.Fatalf("expected 3 planned global removals/restores, got %v", dry.Planned)
	}

	// Apply global deinit restores exact original ~/.claude/settings.json bytes and deletes KeepNeuro-created files.
	applied, err := DeinitGlobalHooks(true)
	if err != nil {
		t.Fatalf("DeinitGlobalHooks apply failed: %v", err)
	}
	if len(applied.Restored) != 1 || len(applied.Removed) != 2 {
		t.Fatalf("expected 1 restored + 2 removed global files, got restored=%v removed=%v", applied.Restored, applied.Removed)
	}
	gotClaude, err := os.ReadFile(claudeSettings)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotClaude, origClaude) {
		t.Fatalf("expected exact pre-edit restore of settings.json;\ngot:\n%s\nwant:\n%s", gotClaude, origClaude)
	}
	if _, err := os.Stat(filepath.Join(stateBase, globalOwnershipFile)); !os.IsNotExist(err) {
		t.Fatalf("expected global-ownership.json cleaned after full teardown")
	}
}

func TestIDEMCPSetupAndByteAccurateDeinit(t *testing.T) {
	fakeHome, _ := setupHermeticGlobalEnv(t)
	repo := filepath.Join(fakeHome, "ide-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing opencode.jsonc with comments & trailing comma.
	origOpenCode := []byte("// user opencode config\n{\n  \"theme\": \"dark\",\n}\n")
	if err := os.WriteFile(filepath.Join(repo, "opencode.jsonc"), origOpenCode, 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-existing empty .vscode dir must NOT be accidentally treated as auto-MCP on plain init.
	if err := os.MkdirAll(filepath.Join(repo, ".vscode"), 0o755); err != nil {
		t.Fatal(err)
	}

	prevLook := initLookPathFn
	initLookPathFn = func(name string) (string, error) {
		if name == "kn" {
			return "/usr/local/bin/kn", nil
		}
		return "", os.ErrNotExist
	}
	defer func() { initLookPathFn = prevLook }()

	rep, err := Init(context.Background(), repo, InitOpts{
		Harnesses: []string{"none"},
		IDEs:      []string{"cursor", "vscode", "gemini", "opencode", "windsurf"},
	})
	if err != nil {
		t.Fatalf("Init --ide failed: %v", err)
	}
	if !strings.Contains(rep.WindsurfMCPMsg, "mcp_config.json") || !strings.Contains(rep.WindsurfMCPMsg, "keepneuro-ide-repo-") {
		t.Fatalf("expected project-unique Windsurf snippet, got %q", rep.WindsurfMCPMsg)
	}
	for _, rel := range []string{".cursor/mcp.json", ".vscode/mcp.json", ".gemini/settings.json", "opencode.jsonc"} {
		raw, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("expected %s to exist: %v", rel, err)
		}
		if !strings.Contains(string(raw), "keepneuro") {
			t.Fatalf("expected keepneuro entry in %s, got:\n%s", rel, string(raw))
		}
	}
	vsRaw, _ := os.ReadFile(filepath.Join(repo, ".vscode", "mcp.json"))
	if !strings.Contains(string(vsRaw), "${workspaceFolder}") {
		t.Fatalf("expected ${workspaceFolder} in .vscode/mcp.json, got:\n%s", string(vsRaw))
	}

	// Deinit must restore exact pre-edit opencode.jsonc (comments intact!) and remove created MCP files.
	drep, err := Deinit(repo, true)
	if err != nil {
		t.Fatalf("Deinit failed: %v", err)
	}
	if len(drep.Removed) < 3 || len(drep.Restored) < 1 {
		t.Fatalf("unexpected deinit report: %+v", drep)
	}
	gotOC, err := os.ReadFile(filepath.Join(repo, "opencode.jsonc"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotOC, origOpenCode) {
		t.Fatalf("expected exact pre-edit opencode.jsonc restoration;\ngot:\n%s\nwant:\n%s", gotOC, origOpenCode)
	}
	for _, rel := range []string{".cursor/mcp.json", ".vscode/mcp.json", ".gemini/settings.json"} {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed on deinit", rel)
		}
	}
}

func TestClaudePluginManifestsValid(t *testing.T) {
	// Resolve repository root from internal/adapter package directory.
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var plugin struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		License string `json:"license"`
	}
	rawPlugin, err := os.ReadFile(filepath.Join(repoRoot, ".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatalf("read .claude-plugin/plugin.json: %v", err)
	}
	if err := json.Unmarshal(rawPlugin, &plugin); err != nil {
		t.Fatalf("parse plugin.json: %v", err)
	}
	if plugin.Name != "keepneuro" || plugin.Version != schema.AppVersion || plugin.License != "MIT" {
		t.Fatalf("plugin.json mismatch: got %+v want version=%s", plugin, schema.AppVersion)
	}

	var market struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name    string `json:"name"`
			Source  string `json:"source"`
			Version string `json:"version"`
		} `json:"plugins"`
	}
	rawMarket, err := os.ReadFile(filepath.Join(repoRoot, ".claude-plugin", "marketplace.json"))
	if err != nil {
		t.Fatalf("read .claude-plugin/marketplace.json: %v", err)
	}
	if err := json.Unmarshal(rawMarket, &market); err != nil {
		t.Fatalf("parse marketplace.json: %v", err)
	}
	if market.Name != "keepneuro-marketplace" || len(market.Plugins) != 1 || market.Plugins[0].Source != "./" || market.Plugins[0].Version != schema.AppVersion {
		t.Fatalf("marketplace.json mismatch: %+v", market)
	}

	rawHooks, err := os.ReadFile(filepath.Join(repoRoot, "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks/hooks.json: %v", err)
	}
	var hooksDoc struct {
		Hooks map[string][]map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(rawHooks, &hooksDoc); err != nil {
		t.Fatalf("parse hooks/hooks.json: %v", err)
	}
	for _, ev := range []string{"UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop"} {
		if len(hooksDoc.Hooks[ev]) == 0 {
			t.Fatalf("hooks/hooks.json missing event %s", ev)
		}
	}
	if !strings.Contains(string(rawHooks), "--registration plugin") {
		t.Fatalf("hooks/hooks.json must pass --registration plugin")
	}
}
