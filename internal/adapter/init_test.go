package adapter

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestInitRefusesForeignBrainAndUnknownHarness(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	if err := os.MkdirAll(filepath.Join(root, ".brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".brain", "custom-notes.txt"), []byte("user owned foreign brain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), root, InitOpts{}); err == nil {
		t.Fatalf("expected Init to refuse foreign brain/")
	}

	cleanRoot := testutil.TempDir(t)
	if _, err := Init(context.Background(), cleanRoot, InitOpts{Harnesses: []string{"bogus"}}); err == nil {
		t.Fatalf("expected Init to reject unknown harness")
	}
}

type fakeSymlinkInfo struct{ fs.FileInfo }

func (f fakeSymlinkInfo) Mode() fs.FileMode  { return os.ModeSymlink | 0o777 }
func (f fakeSymlinkInfo) ModTime() time.Time { return time.Now() }

func TestInitAndDeinitRefuseSymlinkPaths(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	writeTestFile(t, filepath.Join(root, ".claude", "settings.local.json"), `{}`)

	orig := initLstatFn
	initLstatFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(filepath.ToSlash(name), "/.claude/settings.local.json") {
			fi, err := orig(name)
			if err != nil {
				return nil, err
			}
			return fakeSymlinkInfo{fi}, nil
		}
		return orig(name)
	}
	t.Cleanup(func() { initLstatFn = orig })

	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude"}}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected Init to refuse symlinked .claude/settings.local.json, got %v", err)
	}
	if _, err := Deinit(root, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected Deinit to refuse symlinked .claude/settings.local.json, got %v", err)
	}
}

func TestInitShapesExactRestoreAndPreservesMigrateBackups(t *testing.T) {
	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	fakeHome := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("CODEX_HOME", filepath.Join(fakeHome, ".codex"))

	// Pre-populate user settings (including large integer + no trailing newline on AGENTS.md!).
	preClaude := "{\n  \"bigId\": 9007199254740993,\n  \"permissions\": {\"allow\": [\"Bash(git status)\"]},\n  \"hooks\": {\"Stop\": [{\"id\": \"user-stop\", \"hooks\": [{\"type\": \"command\", \"command\": \"echo user\"}]}]}\n}\n"
	preCodexToml := "# User codex config\nmodel = \"o3\"\n\n[mcp_servers.custom]\ncommand = \"custom-mcp\"\n"
	preAgyHooks := "{\n  \"user-group\": {\"Stop\": [{\"type\": \"command\", \"command\": \"echo agy\"}]}\n}\n"
	preAgentsMD := "# Project Guidelines\n\nNo trailing newline here" // intentionally no trailing \n

	writeTestFile(t, filepath.Join(root, ".claude", "settings.local.json"), preClaude)
	writeTestFile(t, filepath.Join(root, ".codex", "config.toml"), preCodexToml)
	writeTestFile(t, filepath.Join(root, ".agents", "hooks.json"), preAgyHooks)
	writeTestFile(t, filepath.Join(root, "AGENTS.md"), preAgentsMD)

	binWithSpace := fakeProgram(t, filepath.Join(testutil.TempDir(t), "Program Files", "KeepNeuro", "kn.exe"))
	rep1, err := Init(context.Background(), root, InitOpts{BinaryPath: binWithSpace, AgentsBridge: true, WithMCP: true})
	if err != nil {
		t.Fatalf("Init 1: %v", err)
	}
	if rep1.CodexStatus != "pending_trust" || rep1.AntigravityMCPMsg == "" {
		t.Fatalf("unexpected InitReport: %+v", rep1)
	}

	// Verify exact Antigravity .agents/hooks.json shape: top-level "keepneuro-v2" with flat PreInvocation/Stop and grouped PostToolUse.
	var agyObj map[string]any
	agyRaw, _ := os.ReadFile(filepath.Join(root, ".agents", "hooks.json"))
	if err := json.Unmarshal(agyRaw, &agyObj); err != nil {
		t.Fatal(err)
	}
	knAgy, ok := agyObj[keepNeuroTag].(map[string]any)
	if !ok {
		t.Fatalf("expected top-level %q in .agents/hooks.json, got %s", keepNeuroTag, string(agyRaw))
	}
	if pre, ok := knAgy["PreInvocation"].([]any); !ok || len(pre) != 1 || pre[0].(map[string]any)["type"] != "command" {
		t.Fatalf("expected flat PreInvocation array, got %+v", knAgy["PreInvocation"])
	}
	if ptu, ok := knAgy["PostToolUse"].([]any); !ok || len(ptu) != 1 || ptu[0].(map[string]any)["matcher"] != antigravityPostToolMatcher {
		t.Fatalf("expected grouped PostToolUse array with narrowed write/shell matcher, got %+v", knAgy["PostToolUse"])
	}

	// Verify exact Codex .codex/hooks.json shape: matcher group with hooks[] array.
	var cxObj map[string]any
	cxRaw, _ := os.ReadFile(filepath.Join(root, ".codex", "hooks.json"))
	if err := json.Unmarshal(cxRaw, &cxObj); err != nil {
		t.Fatal(err)
	}
	cxPTU := cxObj["hooks"].(map[string]any)["PostToolUse"].([]any)[0].(map[string]any)
	if cxPTU["matcher"] != "Bash|apply_patch" || len(cxPTU["hooks"].([]any)) != 1 {
		t.Fatalf("unexpected Codex PostToolUse shape: %+v", cxPTU)
	}
	cxCmd, _ := cxPTU["hooks"].([]any)[0].(map[string]any)["command"].(string)
	if runtime.GOOS == "windows" && !strings.HasPrefix(cxCmd, "& '") {
		t.Fatalf("expected Windows Codex hook command to use PowerShell call operator (& '...'), got %q", cxCmd)
	}
	if got := quotePowerShellArg(`C:\Users\O'Brien\kn.exe`); got != `'C:\Users\O''Brien\kn.exe'` {
		t.Fatalf("quotePowerShellArg escaping mismatch: %q", got)
	}

	// Verify quoted binary path & Claude matchers in .claude/settings.local.json.
	claudeRaw, _ := os.ReadFile(filepath.Join(root, ".claude", "settings.local.json"))
	if !strings.Contains(string(claudeRaw), `Program Files`) || !strings.Contains(string(claudeRaw), `--root`) || !strings.Contains(string(claudeRaw), `Edit|Write|MultiEdit|NotebookEdit|Bash`) {
		t.Fatalf("unexpected Claude settings: %s", string(claudeRaw))
	}

	// Verify AGENTS.md bridge strictly <= 40 tokens.
	agentsAfter, _ := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	sIdx, eIdx := strings.Index(string(agentsAfter), agentsBridgeStart), strings.Index(string(agentsAfter), agentsBridgeEnd)
	if sIdx < 0 || eIdx < sIdx {
		t.Fatalf("AGENTS.md missing keepneuro bridge markers")
	}
	if toks := retrieval.EstimateTokens(string(agentsAfter)[sIdx : eIdx+len(agentsBridgeEnd)]); toks > 40 {
		t.Fatalf("AGENTS.md bridge exceeds 40 tokens: got %d", toks)
	}

	// Idempotent re-Init produces zero duplicate entries.
	if _, err := Init(context.Background(), root, InitOpts{BinaryPath: binWithSpace, AgentsBridge: true, WithMCP: true}); err != nil {
		t.Fatalf("Init 2: %v", err)
	}
	codexAfter2, _ := os.ReadFile(filepath.Join(root, ".codex", "config.toml"))
	if strings.Count(string(codexAfter2), codexBlockStart) != 1 {
		t.Fatalf("duplicate codex block after re-Init")
	}

	// Create a migrate-backups/ artifact in stateDir that Deinit MUST preserve!
	migBak := filepath.Join(rep1.StateDir, "migrate-backups", "b1", "manifest.json")
	writeTestFile(t, migBak, `{"backup_id":"b1"}`)

	// Dry-run Deinit mutates zero files.
	dry, err := Deinit(root, false)
	if err != nil || dry.Applied || len(dry.Planned) == 0 {
		t.Fatalf("Deinit dry-run unexpected: rep=%+v err=%v", dry, err)
	}
	if !workspace.IsTrusted(rep1.StateDir, rep1.ProjectRoot) {
		t.Fatalf("dry-run Deinit must not remove trust.json")
	}

	// Apply Deinit.
	applied, err := Deinit(root, true)
	if err != nil || !applied.Applied {
		t.Fatalf("Deinit apply: rep=%+v err=%v", applied, err)
	}
	if workspace.IsTrusted(rep1.StateDir, rep1.ProjectRoot) {
		t.Fatalf("trust.json must be removed after Deinit --apply")
	}

	// migrate-backups MUST still exist!
	if _, err := os.Stat(migBak); err != nil {
		t.Fatalf("Deinit deleted migrate-backups/: %v", err)
	}

	// ALL pre-existing files MUST be restored byte-for-byte (including bigId & no trailing newline!).
	for rel, want := range map[string]string{
		".claude/settings.local.json": preClaude,
		".codex/config.toml":          preCodexToml,
		".agents/hooks.json":          preAgyHooks,
		"AGENTS.md":                   preAgentsMD,
	} {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s after Deinit: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("%s not restored byte-for-byte:\ngot:  %q\nwant: %q", rel, string(got), want)
		}
	}

	// Files created solely by Init (.mcp.json, .codex/hooks.json) must be deleted cleanly.
	for _, rel := range []string{".mcp.json", ".codex/hooks.json"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s created by Init should be deleted on Deinit", rel)
		}
	}
}

func TestInitPreservesExistingUserKeepNeuroMCP(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	preMCP := `{"mcpServers":{"keepneuro":{"command":"custom-user-kn"}}}`
	preToml := "[mcp_servers.keepneuro]\ncommand = \"custom-user-kn\"\n"
	writeTestFile(t, filepath.Join(root, ".mcp.json"), preMCP)
	writeTestFile(t, filepath.Join(root, ".codex", "config.toml"), preToml)

	rep, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude", "codex"}, WithMCP: true})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if len(rep.Warnings) < 2 {
		t.Fatalf("expected warnings for pre-existing user keepneuro MCP entries, got %+v", rep.Warnings)
	}
	gotMCP, _ := os.ReadFile(filepath.Join(root, ".mcp.json"))
	gotToml, _ := os.ReadFile(filepath.Join(root, ".codex", "config.toml"))
	if string(gotMCP) != preMCP || string(gotToml) != preToml {
		t.Fatalf("pre-existing user keepneuro MCP was overwritten: mcp=%q toml=%q", string(gotMCP), string(gotToml))
	}
}

func TestInitEditReInitDeinitPreservesUserEdits(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	writeTestFile(t, filepath.Join(root, ".claude", "settings.local.json"), `{"env":{"INIT_VAR":"1"}}`)
	writeTestFile(t, filepath.Join(root, ".codex", "config.toml"), "model = \"gpt-5\"\n")

	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude", "codex"}, WithMCP: true}); err != nil {
		t.Fatalf("first Init: %v", err)
	}

	// Simulate user editing managed files AFTER first Init.
	claudePath := filepath.Join(root, ".claude", "settings.local.json")
	rawClaude, _ := os.ReadFile(claudePath)
	editedClaude := strings.Replace(string(rawClaude), `"INIT_VAR":"1"`, `"INIT_VAR":"1","USER_ADDED":"keep-me"`, 1)
	if editedClaude == string(rawClaude) {
		editedClaude = strings.Replace(string(rawClaude), `"INIT_VAR": "1"`, `"INIT_VAR": "1", "USER_ADDED": "keep-me"`, 1)
	}
	if err := os.WriteFile(claudePath, []byte(editedClaude), 0o644); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(root, ".codex", "config.toml")
	rawCodex, _ := os.ReadFile(codexPath)
	if err := os.WriteFile(codexPath, append(rawCodex, []byte("\nuser_custom_flag = true\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	// Second Init must NOT overwrite backup or erase user edits on later Deinit!
	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude", "codex"}, WithMCP: true}); err != nil {
		t.Fatalf("second Init: %v", err)
	}
	if _, err := Deinit(root, true); err != nil {
		t.Fatalf("Deinit --apply: %v", err)
	}

	finalClaude, _ := os.ReadFile(claudePath)
	if !strings.Contains(string(finalClaude), "USER_ADDED") || strings.Contains(string(finalClaude), "keepneuro-v2") {
		t.Fatalf("Claude user edit lost or KeepNeuro hook remained:\n%s", string(finalClaude))
	}
	finalCodex, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(finalCodex), "user_custom_flag = true") || strings.Contains(string(finalCodex), "BEGIN keepneuro-v2") {
		t.Fatalf("Codex user edit lost or KeepNeuro block remained:\n%s", string(finalCodex))
	}
}

func TestQuoteShellArgSafety(t *testing.T) {
	got := quotePOSIXArg(`/tmp/it's $HOME $(whoami)`)
	want := `'/tmp/it'\''s $HOME $(whoami)'`
	if got != want {
		t.Fatalf("quotePOSIXArg = %q, want %q", got, want)
	}
}

func TestInitLocalGitExcludeEmptyDirCleanupAndUniqueMCPKey(t *testing.T) {
	root := filepath.Join(testutil.TempDir(t), "My Billing App")
	if err := os.MkdirAll(filepath.Join(root, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	excludePath := filepath.Join(root, ".git", "info", "exclude")
	writeTestFile(t, excludePath, "# Existing user rule\n*.tmp\n")

	rep, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"all"}, Local: true, WithMCP: true})
	if err != nil {
		t.Fatalf("Init --local: %v", err)
	}
	if !strings.Contains(rep.AntigravityMCPMsg, `"keepneuro-my-billing-app"`) {
		t.Fatalf("expected project-unique Antigravity MCP key, got:\n%s", rep.AntigravityMCPMsg)
	}
	exclRaw, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exclRaw), ".brain/") || !strings.Contains(string(exclRaw), "*.tmp") {
		t.Fatalf("expected --local block preserving user rules in .git/info/exclude:\n%s", string(exclRaw))
	}

	if _, err := Deinit(root, true); err != nil {
		t.Fatalf("Deinit --apply: %v", err)
	}
	exclAfter, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(exclAfter), codexBlockStart) || !strings.Contains(string(exclAfter), "*.tmp") {
		t.Fatalf("Deinit must strip keepneuro block while preserving user .git/info/exclude:\n%s", string(exclAfter))
	}
	for _, dir := range []string{".claude", ".codex", ".agents"} {
		if _, err := os.Stat(filepath.Join(root, dir)); !os.IsNotExist(err) {
			t.Fatalf("expected emptied harness dir %s to be removed on Deinit --apply", dir)
		}
	}
}

func TestInitAutoDetectHarnesses(t *testing.T) {
	origEnv := initGetenvFn
	initGetenvFn = func(string) string { return "" }
	t.Cleanup(func() { initGetenvFn = origEnv })
	origLP := initLookPathFn
	initLookPathFn = func(file string) (string, error) {
		if file == "claude" || file == "kn" {
			return "/usr/local/bin/" + file, nil
		}
		return "", os.ErrNotExist
	}
	t.Cleanup(func() { initLookPathFn = origLP })

	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	rep, err := Init(context.Background(), root, InitOpts{})
	if err != nil {
		t.Fatalf("auto-detect Init: %v", err)
	}
	if len(rep.Harnesses) != 1 || rep.Harnesses[0] != "claude" {
		t.Fatalf("expected auto-detected [claude], got %+v", rep.Harnesses)
	}
	if _, err := os.Stat(filepath.Join(root, ".codex")); !os.IsNotExist(err) {
		t.Fatal("auto-detect must not create .codex when only claude is detected")
	}

	// Explicit --harness all overrides auto-detection.
	repAll, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"all"}, WithMCP: true})
	if err != nil {
		t.Fatalf("Init --harness all: %v", err)
	}
	if len(repAll.Harnesses) != 3 {
		t.Fatalf("expected 3 harnesses with --harness all, got %+v", repAll.Harnesses)
	}
	if !strings.Contains(repAll.AntigravityMCPMsg, "~/.gemini/config/mcp_config.json") {
		t.Fatalf("expected Antigravity 2.0 MCP path ~/.gemini/config/mcp_config.json, got %q", repAll.AntigravityMCPMsg)
	}

	// Zero detected harnesses must NOT write all 3 harnesses (6 files); initialize brain/ only + hint.
	initLookPathFn = func(file string) (string, error) { return "", os.ErrNotExist }
	emptyRoot := testutil.TempDir(t)
	repNone, err := Init(context.Background(), emptyRoot, InitOpts{})
	if err != nil {
		t.Fatalf("Init with zero detected harnesses: %v", err)
	}
	if len(repNone.Harnesses) != 0 {
		t.Fatalf("expected 0 harnesses when none detected, got %+v", repNone.Harnesses)
	}
	for _, unexpected := range []string{".claude", ".codex", ".agents", ".mcp.json"} {
		if _, err := os.Stat(filepath.Join(emptyRoot, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("zero-harness Init must not create %s", unexpected)
		}
	}
	if len(repNone.Warnings) == 0 {
		t.Fatal("expected hint warning when no harness was detected")
	}
	manual, err := Init(context.Background(), testutil.TempDir(t), InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, warning := range manual.Warnings {
		if strings.Contains(warning, "absolute binary path") {
			t.Fatalf("manual init has no integration command to configure: %q", warning)
		}
	}

	// Deinit must succeed even if .brain/config.yaml is corrupted so users are never trapped.
	if err := os.WriteFile(filepath.Join(root, ".brain", "config.yaml"), []byte("broken: [yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Deinit(root, true); err != nil {
		t.Fatalf("Deinit should recover gracefully from corrupted .brain/config.yaml, got: %v", err)
	}
}

func TestInitRollbackOnFailureLeavesZeroPartialFiles(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	// Trigger failure mid-Init when reaching .codex/hooks.json (after brain/ and .claude/ are created).
	writeTestFile(t, filepath.Join(root, ".codex", "hooks.json"), `{}`)
	orig := initLstatFn
	initLstatFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(filepath.ToSlash(name), "/.codex/hooks.json") {
			fi, err := orig(name)
			if err != nil {
				return nil, err
			}
			return fakeSymlinkInfo{fi}, nil
		}
		return orig(name)
	}
	t.Cleanup(func() { initLstatFn = orig })

	if _, err := Init(context.Background(), root, InitOpts{Harnesses: []string{"claude", "codex"}, WithMCP: true}); err == nil {
		t.Fatal("expected Init to fail on symlinked .codex/hooks.json")
	}
	if _, err := os.Stat(filepath.Join(root, ".brain")); !os.IsNotExist(err) {
		t.Fatal("expected newly created brain/ to be rolled back on Init failure")
	}
	if _, err := os.Stat(filepath.Join(root, ".claude")); !os.IsNotExist(err) {
		t.Fatal("expected newly created .claude/ to be rolled back on Init failure")
	}
	if _, err := os.Stat(filepath.Join(root, ".mcp.json")); !os.IsNotExist(err) {
		t.Fatal("expected newly created .mcp.json to be rolled back on Init failure")
	}
}

func TestInitHooksOnlyDefaultAndProjectFirstDetect(t *testing.T) {
	origEnv := initGetenvFn
	initGetenvFn = func(string) string { return "" }
	t.Cleanup(func() { initGetenvFn = origEnv })
	origLP := initLookPathFn
	initLookPathFn = func(file string) (string, error) {
		switch file {
		case "claude", "codex", "agy", "kn":
			return "/usr/local/bin/" + file, nil
		default:
			return "", os.ErrNotExist
		}
	}
	t.Cleanup(func() { initLookPathFn = origLP })

	// 1. Default Init on hook-capable harnesses is hooks-only (no .mcp.json, no .codex/config.toml, no Antigravity MCP snippet).
	rootAll := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	repAll, err := Init(context.Background(), rootAll, InitOpts{Harnesses: []string{"all"}})
	if err != nil {
		t.Fatalf("default hooks-only Init: %v", err)
	}
	if repAll.AntigravityMCPMsg != "" {
		t.Fatalf("default hooks-only Init must not emit AntigravityMCPMsg, got %q", repAll.AntigravityMCPMsg)
	}
	for _, mustExist := range []string{".claude/settings.local.json", ".codex/hooks.json", ".agents/hooks.json"} {
		if _, err := os.Stat(filepath.Join(rootAll, filepath.FromSlash(mustExist))); err != nil {
			t.Fatalf("expected hook config %s: %v", mustExist, err)
		}
	}
	for _, mustNotExist := range []string{".mcp.json", ".codex/config.toml"} {
		if _, err := os.Stat(filepath.Join(rootAll, filepath.FromSlash(mustNotExist))); !os.IsNotExist(err) {
			t.Fatalf("default hooks-only Init must not create %s", mustNotExist)
		}
	}

	// 2. Project-first detectHarnesses: when .claude/ exists, ignore codex/agy on PATH.
	rootProj := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(rootProj, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	repProj, err := Init(context.Background(), rootProj, InitOpts{})
	if err != nil {
		t.Fatalf("project-first Init: %v", err)
	}
	if len(repProj.Harnesses) != 1 || repProj.Harnesses[0] != "claude" {
		t.Fatalf("expected project-first [claude] only, got %+v", repProj.Harnesses)
	}
	for _, untouched := range []string{".codex", ".agents", ".mcp.json"} {
		if _, err := os.Stat(filepath.Join(rootProj, untouched)); !os.IsNotExist(err) {
			t.Fatalf("project-first Init must not create %s when only .claude/ exists", untouched)
		}
	}
}

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInitActiveSessionAutoDetect(t *testing.T) {
	origLP := initLookPathFn
	origEnv := initGetenvFn
	initLookPathFn = func(file string) (string, error) {
		switch file {
		case "claude", "codex", "agy", "kn":
			return "/usr/local/bin/" + file, nil
		default:
			return "", os.ErrNotExist
		}
	}
	t.Cleanup(func() {
		initLookPathFn = origLP
		initGetenvFn = origEnv
	})

	setEnvMap := func(m map[string]string) {
		initGetenvFn = func(k string) string { return m[k] }
	}

	// 1. Active Claude Code session ignores codex/agy on PATH and binds only claude.
	setEnvMap(map[string]string{"CLAUDECODE": "1", "VSCODE_PID": "999"})
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	rClaude := testutil.TempDir(t)
	repClaude, err := Init(context.Background(), rClaude, InitOpts{})
	if err != nil {
		t.Fatalf("Init active claude: %v", err)
	}
	if repClaude.ActiveSession != "claude" || len(repClaude.Harnesses) != 1 || repClaude.Harnesses[0] != "claude" || len(repClaude.IDEs) != 0 {
		t.Fatalf("expected active claude only, got session=%q harnesses=%v ides=%v", repClaude.ActiveSession, repClaude.Harnesses, repClaude.IDEs)
	}

	// 2. Active Antigravity session ignores inherited VSCODE_PID and passive CLAUDE_CODE_SSE_PORT.
	setEnvMap(map[string]string{"ANTIGRAVITY_AGENT": "1", "VSCODE_PID": "999", "CLAUDE_CODE_SSE_PORT": "12345"})
	rAgy := testutil.TempDir(t)
	repAgy, err := Init(context.Background(), rAgy, InitOpts{})
	if err != nil {
		t.Fatalf("Init active antigravity: %v", err)
	}
	if repAgy.ActiveSession != "antigravity" || len(repAgy.Harnesses) != 1 || repAgy.Harnesses[0] != "antigravity" || len(repAgy.IDEs) != 0 {
		t.Fatalf("expected active antigravity only, got session=%q harnesses=%v ides=%v", repAgy.ActiveSession, repAgy.Harnesses, repAgy.IDEs)
	}

	// 3. Nested Codex CLI inside Antigravity selects inner Codex CLI (and preserves pre-existing .claude/).
	setEnvMap(map[string]string{"CODEX_THREAD_ID": "th-1", "ANTIGRAVITY_AGENT": "1"})
	rCodex := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(rCodex, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	repCodex, err := Init(context.Background(), rCodex, InitOpts{})
	if err != nil {
		t.Fatalf("Init nested codex: %v", err)
	}
	if repCodex.ActiveSession != "codex" || len(repCodex.Harnesses) != 2 || repCodex.Harnesses[0] != "claude" || repCodex.Harnesses[1] != "codex" {
		t.Fatalf("expected preserved claude + active codex, got session=%q harnesses=%v", repCodex.ActiveSession, repCodex.Harnesses)
	}

	// 4. Active Cursor session (with inherited VSCODE_PID) auto-wires Cursor MCP and zero hook dirs.
	setEnvMap(map[string]string{"CURSOR_AGENT": "1", "VSCODE_PID": "999"})
	rCursor := testutil.TempDir(t)
	repCursor, err := Init(context.Background(), rCursor, InitOpts{})
	if err != nil {
		t.Fatalf("Init active cursor: %v", err)
	}
	if repCursor.ActiveSession != "cursor" || len(repCursor.Harnesses) != 0 || len(repCursor.IDEs) != 1 || repCursor.IDEs[0] != "cursor" {
		t.Fatalf("expected active cursor MCP only, got session=%q harnesses=%v ides=%v", repCursor.ActiveSession, repCursor.Harnesses, repCursor.IDEs)
	}
	if _, err := os.Stat(filepath.Join(rCursor, ".cursor", "mcp.json")); err != nil {
		t.Fatalf("expected .cursor/mcp.json created: %v", err)
	}
	for _, noDir := range []string{".claude", ".codex", ".agents"} {
		if _, err := os.Stat(filepath.Join(rCursor, noDir)); !os.IsNotExist(err) {
			t.Fatalf("active Cursor init must not create %s", noDir)
		}
	}

	// 5. Active VS Code, Windsurf, Gemini CLI, and OpenCode sessions auto-wire their exact IDE MCP configs.
	for _, tc := range []struct {
		env      map[string]string
		wantIDE  string
		wantFile string
	}{
		{map[string]string{"VSCODE_PID": "4242"}, "vscode", ".vscode/mcp.json"},
		{map[string]string{"WINDSURF_SESSION": "ws-1", "VSCODE_PID": "4242"}, "windsurf", ""},
		{map[string]string{"GEMINI_CLI": "1"}, "gemini", ".gemini/settings.json"},
		{map[string]string{"OPENCODE": "1"}, "opencode", "opencode.json"},
	} {
		setEnvMap(tc.env)
		dir := testutil.TempDir(t)
		rep, err := Init(context.Background(), dir, InitOpts{})
		if err != nil {
			t.Fatalf("Init active %s: %v", tc.wantIDE, err)
		}
		if rep.ActiveSession != tc.wantIDE || len(rep.Harnesses) != 0 || len(rep.IDEs) != 1 || rep.IDEs[0] != tc.wantIDE {
			t.Fatalf("active %s: got session=%q harnesses=%v ides=%v", tc.wantIDE, rep.ActiveSession, rep.Harnesses, rep.IDEs)
		}
		if tc.wantFile != "" {
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(tc.wantFile))); err != nil {
				t.Fatalf("active %s expected %s: %v", tc.wantIDE, tc.wantFile, err)
			}
		} else if !strings.Contains(rep.WindsurfMCPMsg, "mcp_config.json") {
			t.Fatalf("active windsurf expected WindsurfMCPMsg, got %q", rep.WindsurfMCPMsg)
		}
	}

	// 6. Explicit --harness none overrides active session detection cleanly.
	setEnvMap(map[string]string{"ANTIGRAVITY_AGENT": "1"})
	rNone := testutil.TempDir(t)
	repNone, err := Init(context.Background(), rNone, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("Init --harness none: %v", err)
	}
	if len(repNone.Harnesses) != 0 || len(repNone.IDEs) != 0 {
		t.Fatalf("expected explicit --harness none to skip wiring, got harnesses=%v ides=%v", repNone.Harnesses, repNone.IDEs)
	}
}

func TestInitCoexistsWithForeignLegacyBrainDirAndPreservesVerifiedLegacy(t *testing.T) {
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	origGetenv := initGetenvFn
	initGetenvFn = func(string) string { return "" }
	t.Cleanup(func() { initGetenvFn = origGetenv })

	// 1. Foreign user brain/ (e.g. Handbook brain/status.md + brain/wiki/decisions.md)
	// MUST NOT block kn init; KeepNeuro initializes .brain/ and preserves + indexes user brain/.
	rForeign := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(rForeign, "brain", "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	origUserDoc := "# Handbook Status\nUniqueTokenHandbookCoexist=42\n"
	if err := os.WriteFile(filepath.Join(rForeign, "brain", "status.md"), []byte(origUserDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	repF, err := Init(context.Background(), rForeign, InitOpts{Harnesses: []string{"none"}})
	if err != nil {
		t.Fatalf("Init must succeed alongside foreign brain/, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rForeign, ".brain", "config.yaml")); err != nil {
		t.Fatalf("expected .brain/config.yaml created: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(rForeign, "brain", "status.md")); err != nil || string(got) != origUserDoc {
		t.Fatalf("foreign brain/status.md must remain untouched: err=%v got=%q", err, string(got))
	}
	if repF.IndexFiles < 1 {
		t.Fatalf("expected user brain/status.md indexed alongside .brain/, indexed=%d", repF.IndexFiles)
	}

	// 2. Verified existing KeepNeuro v2 legacy brain/ stays in brain/ seamlessly without creating .brain/.
	rLegacy := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(rLegacy, "brain", "memory", "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rLegacy, "brain", "config.yaml"), []byte("schema_version: 2\nautonomy: auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), rLegacy, InitOpts{Harnesses: []string{"none"}}); err != nil {
		t.Fatalf("Init on verified legacy brain/ failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rLegacy, ".brain")); !os.IsNotExist(err) {
		t.Fatalf("re-init on verified legacy brain/ must not create duplicate .brain/ (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(rLegacy, "brain", ".brain-ignore")); err != nil {
		t.Fatalf("expected legacy brain/.brain-ignore ensured: %v", err)
	}
}
