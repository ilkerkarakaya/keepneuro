package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDeinitGlobalHooksHandsOffRoutingToClaudePlugin(t *testing.T) {
	home := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Enable Claude plugin in isolated home.
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"enabledPlugins":{"keepneuro@keepneuro-marketplace":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	origHome, origState := initUserHomeDirFn, initGlobalStateBaseFn
	t.Cleanup(func() { initUserHomeDirFn, initGlobalStateBaseFn = origHome, origState })
	initUserHomeDirFn = func() (string, error) { return home, nil }
	initGlobalStateBaseFn = func() (string, error) { return stateBase, nil }
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	rep, err := Init(context.Background(), proj, InitOpts{
		GlobalHooks:  true,
		Harnesses:    []string{"claude"},
		BinaryPath:   fakeProgram(t, filepath.Join(home, "kn")),
		BootstrapGit: false,
	})
	if err != nil {
		t.Fatalf("Init --global-hooks failed: %v", err)
	}
	if rep.HookSources["claude"] != "global" {
		t.Fatalf("expected hook-sources claude=global, got %+v", rep.HookSources)
	}
	if allowHookRegistration(rep.StateDir, rep.ProjectRoot, "claude", "plugin") {
		t.Fatal("plugin must yield while global hook is active and routed")
	}

	// Uninstall global hooks -> hook-sources.json must hand off to plugin cleanly.
	if _, err := DeinitGlobalHooks(true); err != nil {
		t.Fatalf("DeinitGlobalHooks failed: %v", err)
	}
	if !allowHookRegistration(rep.StateDir, rep.ProjectRoot, "claude", "plugin") {
		t.Fatal("expected Claude plugin to be allowed after DeinitGlobalHooks(true)")
	}
}

func TestInitMergesHookSourcesAndPreservesEditedIDEEntry(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	// 1. Init Claude + Cursor IDE.
	rep1, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}, IDEs: []string{"cursor"}})
	if err != nil {
		t.Fatalf("Init 1: %v", err)
	}
	if rep1.HookSources["claude"] != "project" {
		t.Fatalf("expected claude=project, got %+v", rep1.HookSources)
	}

	// User customizes KeepNeuro entry inside .cursor/mcp.json.
	cursorPath := filepath.Join(proj, ".cursor", "mcp.json")
	customCfg := `{"mcpServers":{"keepneuro":{"command":"kn","args":["mcp","--root",".","--allow-write"]}}}` + "\n"
	if err := os.WriteFile(cursorPath, []byte(customCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Re-init adding Codex and re-running --ide cursor:
	//    - Claude hook-sources entry must be preserved alongside Codex.
	//    - User-edited Cursor keepneuro entry must be preserved with a warning.
	rep2, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"codex"}, IDEs: []string{"cursor"}})
	if err != nil {
		t.Fatalf("Init 2: %v", err)
	}
	if rep2.HookSources["claude"] != "project" || rep2.HookSources["codex"] != "project" {
		t.Fatalf("expected merged hook sources {claude:project, codex:project}, got %+v", rep2.HookSources)
	}
	gotCursor, err := os.ReadFile(cursorPath)
	if err != nil || !strings.Contains(string(gotCursor), "--allow-write") {
		t.Fatalf("expected user-edited Cursor keepneuro entry to be preserved, got: %s", string(gotCursor))
	}

	// 3. Deinit must ALSO preserve user-edited Cursor keepneuro entry as a conflict.
	drep, err := Deinit(proj, true)
	if err != nil {
		t.Fatalf("Deinit: %v", err)
	}
	gotAfterDeinit, err := os.ReadFile(cursorPath)
	if err != nil || !strings.Contains(string(gotAfterDeinit), "--allow-write") {
		t.Fatalf("expected Deinit to preserve user-edited Cursor entry, got: %s (planned=%+v)", string(gotAfterDeinit), drep.Planned)
	}
}

func TestClaudePostToolUseBashFailureResponseDoesNotQueuePass(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	canonRoot, _ := workspace.ResolveRoot(proj)
	h := hookCtx{canonRoot: canonRoot, stateDir: rep.StateDir}

	// Non-zero exit_code inside tool_response must NOT queue a false "pass".
	payload := []byte(`{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":1,"stderr":"FAIL"}}`)
	var out bytes.Buffer
	if err := handleClaudeHook(context.Background(), h, "PostToolUse", payload, &out); err != nil {
		t.Fatalf("handleClaudeHook: %v", err)
	}
	evs, err := DrainPendingEvents(rep.StateDir)
	if err != nil {
		t.Fatalf("DrainPendingEvents: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected 0 pass events when tool_response.exit_code=1, got %+v", evs)
	}

	// String exit_code "1", null exit_code, error-text without exit_code, and non-object tool_response must NOT queue a synthetic pass.
	for _, rawResp := range []string{
		`{"session_id":"s2","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":"1"}}`,
		`{"session_id":"s3","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":"raw ambiguous string"}`,
		`{"session_id":"s4","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"status":"failed"}}`,
		`{"session_id":"s5","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"stdout":"FAIL","stderr":"assertion failed"}}`,
		`{"session_id":"s6","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":null}}`,
		`{"session_id":"s6b","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":null}`,
	} {
		var buf bytes.Buffer
		if err := handleClaudeHook(context.Background(), h, "PostToolUse", []byte(rawResp), &buf); err != nil {
			t.Fatalf("handleClaudeHook: %v", err)
		}
	}
	evs2, err := DrainPendingEvents(rep.StateDir)
	if err != nil {
		t.Fatalf("DrainPendingEvents 2: %v", err)
	}
	if len(evs2) != 0 {
		t.Fatalf("expected 0 pass events on string/null/ambiguous responses, got %+v", evs2)
	}
	// Explicit exit_code:0 (inside tool_response OR top-level with tool_response:null) queues a verified pass.
	var okBuf bytes.Buffer
	if err := handleClaudeHook(context.Background(), h, "PostToolUse", []byte(`{"session_id":"s7","tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":0,"stdout":"ok"}}`), &okBuf); err != nil {
		t.Fatalf("handleClaudeHook pass: %v", err)
	}
	if err := handleClaudeHook(context.Background(), h, "PostToolUse", []byte(`{"session_id":"s7b","tool_name":"Bash","tool_input":{"command":"go test ./..."},"exit_code":0,"tool_response":null}`), &okBuf); err != nil {
		t.Fatalf("handleClaudeHook pass top-zero: %v", err)
	}
	evs3, err := DrainPendingEvents(rep.StateDir)
	if err != nil || len(evs3) != 2 || evs3[0].TestStatus != "pass" || evs3[1].TestStatus != "pass" {
		t.Fatalf("expected 2 verified pass events on explicit exit_code=0, got %+v (err=%v)", evs3, err)
	}
}

func TestOpenCodeAndDotMCPPreserveEditedEntries(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	if _, err := Init(context.Background(), proj, InitOpts{
		Harnesses: []string{"claude"},
		WithMCP:   true,
		IDEs:      []string{"opencode"},
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Customize both .mcp.json and opencode.json KeepNeuro entries.
	mcpPath := filepath.Join(proj, ".mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"keepneuro":{"command":"kn","args":["mcp","--root",".","--custom-flag"]}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ocPath := filepath.Join(proj, "opencode.json")
	if err := os.WriteFile(ocPath, []byte(`{"mcp":{"keepneuro":{"type":"local","command":["kn","mcp","--root",".","--custom-oc"],"enabled":true}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Re-init must preserve BOTH custom entries.
	if _, err := Init(context.Background(), proj, InitOpts{
		Harnesses: []string{"claude"},
		WithMCP:   true,
		IDEs:      []string{"opencode"},
	}); err != nil {
		t.Fatalf("Re-init: %v", err)
	}
	if b, _ := os.ReadFile(mcpPath); !strings.Contains(string(b), "--custom-flag") {
		t.Fatalf("re-init clobbered user-edited .mcp.json: %s", string(b))
	}
	if b, _ := os.ReadFile(ocPath); !strings.Contains(string(b), "--custom-oc") {
		t.Fatalf("re-init clobbered user-edited opencode.json: %s", string(b))
	}

	// Deinit must ALSO preserve BOTH custom entries as conflicts.
	if _, err := Deinit(proj, true); err != nil {
		t.Fatalf("Deinit: %v", err)
	}
	if b, _ := os.ReadFile(mcpPath); !strings.Contains(string(b), "--custom-flag") {
		t.Fatalf("deinit clobbered user-edited .mcp.json: %s", string(b))
	}
	if b, _ := os.ReadFile(ocPath); !strings.Contains(string(b), "--custom-oc") {
		t.Fatalf("deinit clobbered user-edited opencode.json: %s", string(b))
	}
}

func TestEvidenceGuardIgnoresMalformedInvalidSentinelHashes(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	srcPath := filepath.Join(proj, "src", "policy.go")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, []byte("package policy\nconst Retries = 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	decPath := filepath.Join(proj, ".brain", "memory", "decisions", "bad.md")
	if err := os.MkdirAll(filepath.Dir(decPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decPath, []byte("---\nschema_version: 2\nid: dec-bad-sha\nkind: decision\ntitle: Bad SHA\nstatus: active\nevidence:\n  - path: src/policy.go\n    sha256: not-a-hex-digest\n---\nBad SHA record.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(rep.StateDir, rep.ProjectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(context.Background(), rep.ProjectRoot, true); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	h := hookCtx{canonRoot: rep.ProjectRoot, stateDir: rep.StateDir, cfg: schema.DefaultConfig()}
	if notice := checkEditedEvidenceGuard(context.Background(), h, "s-guard", []string{"src/policy.go"}); notice != "" {
		t.Fatalf("expected PostToolUse guard to ignore malformed __invalid__ sentinel hash, got notice=%q", notice)
	}
}

func TestMCPCapWireOutputRespectsTightBudgetEvenWithZeroHits(t *testing.T) {
	out := enforceMCPResponseCap(RecallToolOutput{
		Query:        "xxxxxx",
		Abstained:    true,
		Reason:       "no_matches",
		BudgetTokens: 45,
		Hits:         []schema.RecallHitV2{},
	}, 45, false)
	inner, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(&mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(inner)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	actualToks := retrieval.EstimateTokens(string(wire))
	if out.UsedTokens > 45 || actualToks > 45 {
		t.Fatalf("expected UsedTokens and actual CallToolResult wire tokens <= 45, got UsedTokens=%d actual=%d (wire=%s)", out.UsedTokens, actualToks, string(wire))
	}
}

func TestDeinitPreservesUnmanagedLockAndReclaimFilesInStateDir(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	customLock := filepath.Join(rep.StateDir, "custom.lock")
	if err := os.WriteFile(customLock, []byte("user lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	reclaimNotes := filepath.Join(rep.StateDir, "sync.lock.reclaim.notes")
	if err := os.WriteFile(reclaimNotes, []byte("user reclaim notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptNotes := filepath.Join(rep.StateDir, "pending-events.corrupt-notes.txt")
	if err := os.WriteFile(corruptNotes, []byte("user corrupt notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	reclaimDir := filepath.Join(rep.StateDir, "archive.reclaim")
	if err := os.MkdirAll(reclaimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(reclaimDir, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("do not delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Deinit(proj, true); err != nil {
		t.Fatalf("Deinit: %v", err)
	}
	if b, err := os.ReadFile(customLock); err != nil || string(b) != "user lock" {
		t.Fatalf("Deinit removed unmanaged custom.lock: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(reclaimNotes); err != nil || string(b) != "user reclaim notes" {
		t.Fatalf("Deinit removed unmanaged sync.lock.reclaim.notes: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(corruptNotes); err != nil || string(b) != "user corrupt notes" {
		t.Fatalf("Deinit removed unmanaged pending-events.corrupt-notes.txt: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(keepFile); err != nil || string(b) != "do not delete" {
		t.Fatalf("Deinit removed unmanaged archive.reclaim directory: %q err=%v", string(b), err)
	}
}

func TestGlobalHooksIdempotentSecondCustomStateDirTrackedOnDeinit(t *testing.T) {
	home := testutil.TempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "xdg-state"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "localappdata"))

	state1 := testutil.TempDir(t)
	state2 := testutil.TempDir(t)
	proj1 := testutil.TempDir(t)
	proj2 := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(proj1, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj2, "b.go"), []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("KEEPNEURO_STATE_DIR", state1)
	rep1, err := Init(context.Background(), proj1, InitOpts{Harnesses: []string{"claude"}, GlobalHooks: true})
	if err != nil {
		t.Fatalf("Init proj1: %v", err)
	}
	// Second project uses a DIFFERENT KEEPNEURO_STATE_DIR while global hook file bytes already match (hasPrev=true).
	t.Setenv("KEEPNEURO_STATE_DIR", state2)
	rep2, err := Init(context.Background(), proj2, InitOpts{Harnesses: []string{"claude"}, GlobalHooks: true})
	if err != nil {
		t.Fatalf("Init proj2: %v", err)
	}
	if _, err := DeinitGlobalHooks(true); err != nil {
		t.Fatalf("DeinitGlobalHooks: %v", err)
	}
	for _, sd := range []string{rep1.StateDir, rep2.StateDir} {
		if hs, ok := LoadHookSources(sd); ok && hs.Sources["claude"] == "global" {
			t.Fatalf("expected global deinit to clear claude global routing in custom state dir %s, got %+v", sd, hs.Sources)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestHandleHookUnreservesTurnOnStdoutWriteError(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	docPath := filepath.Join(proj, "docs", "broker.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("# Broker Policy\n\nQuantumFrameLimit is strictly 4194304 bytes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	payload := []byte(`{"session_id":"s-pipe","turn_id":"t1","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(payload), failingWriter{}); err != nil {
		t.Fatalf("HandleHook broken pipe must fail open, got: %v", err)
	}
	u, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	rem, deliv, err := u.SessionSnapshot(context.Background(), "s-pipe", 900)
	_ = u.Close()
	if err != nil {
		t.Fatal(err)
	}
	if rem != 900 || len(deliv) != 0 {
		t.Fatalf("failed stdout write left phantom reservation in usage.sqlite3: rem=%d deliv=%+v", rem, deliv)
	}
	// Next turn with working stdout MUST still receive the hit (no phantom dedup!).
	var okOut bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(payload), &okOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(okOut.String(), "QuantumFrameLimit") {
		t.Fatalf("expected subsequent turn to recall QuantumFrameLimit after broken-pipe unreserve, got %q", okOut.String())
	}
}

func TestHandleHookConcurrentSessionBudgetNeverExceeded(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	docA := filepath.Join(proj, "docs", "alpha.md")
	docB := filepath.Join(proj, "docs", "beta.md")
	if err := os.MkdirAll(filepath.Dir(docA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docA, []byte("# Alpha Policy\n\nAlphaQuorumThreshold is strictly 771122 bytes and governs all primary settlement partitions across cluster shards with mandatory quorum verification on every commit batch.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docB, []byte("# Beta Policy\n\nBetaQuorumThreshold is strictly 882233 bytes and governs all secondary failover partitions across replica shards with mandatory quorum verification on every commit batch.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Configure the minimum valid session cap (120 tokens) so at most ONE delivery fits across concurrent hooks.
	const tightCap = 120
	cfgPath := filepath.Join(proj, ".brain", "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("schema_version: 2\ntoken_budget_turn: 120\ntoken_budget_session: 120\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed usage.sqlite3 before launching concurrent hooks.
	uInit, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = uInit.Close()

	const workers = 6
	prompts := []string{
		`{"session_id":"s-conc","turn_id":"t1","prompt":"What is AlphaQuorumThreshold in docs/alpha.md?"}`,
		`{"session_id":"s-conc","turn_id":"t2","prompt":"What is BetaQuorumThreshold in docs/beta.md?"}`,
		`{"session_id":"s-conc","turn_id":"t3","prompt":"What is AlphaQuorumThreshold in docs/alpha.md?"}`,
		`{"session_id":"s-conc","turn_id":"t4","prompt":"What is BetaQuorumThreshold in docs/beta.md?"}`,
		`{"session_id":"s-conc","turn_id":"t5","prompt":"What is AlphaQuorumThreshold in docs/alpha.md?"}`,
		`{"session_id":"s-conc","turn_id":"t6","prompt":"What is BetaQuorumThreshold in docs/beta.md?"}`,
	}
	if raceDetectorEnabled {
		origWD := hookWatchdog
		hookWatchdog = 2 * time.Second
		t.Cleanup(func() { hookWatchdog = origWD })
	}
	var emitted int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			var out bytes.Buffer
			if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader([]byte(prompts[idx])), &out); err != nil {
				t.Errorf("worker %d err: %v", idx, err)
				return
			}
			if out.Len() > 0 {
				atomic.AddInt32(&emitted, 1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	u, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	sum, serr := u.Summary(context.Background())
	_ = u.Close()
	if serr != nil {
		t.Fatalf("usage read: %v", serr)
	}
	if sum.TotalTokens > tightCap {
		t.Fatalf("concurrent hooks exceeded session cap %d: raw TotalTokens=%d", tightCap, sum.TotalTokens)
	}
	if int(emitted) != sum.TurnsInjected {
		t.Fatalf("emitted stdout count (%d) diverged from recorded turns_injected (%d); total_tokens=%d", emitted, sum.TurnsInjected, sum.TotalTokens)
	}
	if emitted == 0 {
		t.Fatal("expected at least 1 concurrent hook to deliver within budget")
	}
}

func TestHandleHookSHARevertABANeverEmitsUnrecordedOutput(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	docPath := filepath.Join(proj, "docs", "broker.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	verA := "# Broker Policy\n\nQuantumFrameLimit is strictly 4194304 bytes (rev A).\n"
	verB := "# Broker Policy\n\nQuantumFrameLimit is strictly 8388608 bytes (rev B).\n"
	if err := os.WriteFile(docPath, []byte(verA), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	resync := func() {
		st, err := index.Open(rep.StateDir, rep.ProjectRoot)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Sync(context.Background(), rep.ProjectRoot, true); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		_ = st.Close()
	}

	// Turn 1: deliver rev A.
	var out1 bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader([]byte(`{"session_id":"s-aba","turn_id":"t1","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)), &out1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out1.String(), "4194304") {
		t.Fatalf("turn 1 expected rev A delivery, got %q", out1.String())
	}

	// Turn 2: update to rev B -> deliver rev B.
	if err := os.WriteFile(docPath, []byte(verB), 0o644); err != nil {
		t.Fatal(err)
	}
	resync()
	var out2 bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader([]byte(`{"session_id":"s-aba","turn_id":"t2","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)), &out2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), "8388608") {
		t.Fatalf("turn 2 expected rev B delivery, got %q", out2.String())
	}

	// Turn 3: revert file back to rev A -> already delivered earlier in session, MUST emit 0 bytes (zero unrecorded output).
	if err := os.WriteFile(docPath, []byte(verA), 0o644); err != nil {
		t.Fatal(err)
	}
	resync()
	var out3 bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader([]byte(`{"session_id":"s-aba","turn_id":"t3","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)), &out3); err != nil {
		t.Fatal(err)
	}
	if out3.Len() != 0 {
		t.Fatalf("turn 3 (SHA A->B->A revert) emitted unrecorded output: %q", out3.String())
	}
}

type blockingWriter struct {
	unblock chan struct{}
	err     error
}

func (w blockingWriter) Write(p []byte) (int, error) {
	<-w.unblock
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

type deadlineBlockingWriter struct {
	mu       sync.Mutex
	deadline time.Time
	wrote    int32
}

func (w *deadlineBlockingWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	w.mu.Unlock()
	return nil
}

func (w *deadlineBlockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	dl := w.deadline
	w.mu.Unlock()
	if !dl.IsZero() {
		d := time.Until(dl)
		if d <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		time.Sleep(d)
		return 0, os.ErrDeadlineExceeded
	}
	atomic.AddInt32(&w.wrote, int32(len(p)))
	return len(p), nil
}

func TestHandleHookBlockedStdoutRespectsWatchdogAndRollsBack(t *testing.T) {
	stateBase := testutil.TempDir(t)
	proj := testutil.TempDir(t)
	docPath := filepath.Join(proj, "docs", "broker.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("# Broker Policy\n\nQuantumFrameLimit is strictly 4194304 bytes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)
	rep, err := Init(context.Background(), proj, InitOpts{Harnesses: []string{"claude"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	origWD := hookWatchdog
	wdLimit := 140 * time.Millisecond
	wdBound := 400 * time.Millisecond
	reconcileWait := 20 * time.Second // only a failure waits this long
	if raceDetectorEnabled {
		wdLimit = 600 * time.Millisecond
		wdBound = 1800 * time.Millisecond
	}
	hookWatchdog = wdLimit
	t.Cleanup(func() { hookWatchdog = origWD })

	// 1. Deadline-capable stdout (mirrors *os.File pipes): kernel deadline aborts write synchronously with zero late writes.
	dw := &deadlineBlockingWriter{}
	payload := []byte(`{"session_id":"s-blk","turn_id":"t1","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)
	t0 := time.Now()
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(payload), dw); err != nil {
		t.Fatalf("HandleHook deadline-blocked stdout must fail open, got %v", err)
	}
	if elapsed := time.Since(t0); elapsed > wdBound {
		t.Fatalf("HandleHook deadline-blocked stdout exceeded watchdog bound: elapsed=%v", elapsed)
	}
	if atomic.LoadInt32(&dw.wrote) != 0 {
		t.Fatalf("deadline-blocked stdout wrote %d bytes after deadline", atomic.LoadInt32(&dw.wrote))
	}

	// 2. Non-deadline io.Writer that fails on unblock (broken/closed pipe): rolls back within watchdog
	//    and leaves ZERO phantom delivery even after the blocked write returns an error.
	reconcileDone := make(chan struct{}, 2)
	origLateHook := hookLateReconcileDoneHook
	hookLateReconcileDoneHook = func() { reconcileDone <- struct{}{} }
	t.Cleanup(func() { hookLateReconcileDoneHook = origLateHook })

	unblockErr := make(chan struct{})
	t1 := time.Now()
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(payload), blockingWriter{unblock: unblockErr, err: io.ErrClosedPipe}); err != nil {
		t.Fatalf("HandleHook blocked stdout must fail open, got %v", err)
	}
	if elapsed := time.Since(t1); elapsed > wdBound {
		t.Fatalf("HandleHook with blocked stdout exceeded watchdog bound: elapsed=%v", elapsed)
	}
	close(unblockErr)
	select {
	case <-reconcileDone:
	case <-time.After(reconcileWait):
		t.Fatal("timed out waiting for closed-pipe blocked writer goroutine to finish")
	}
	// Verify SQLite lock was released and ZERO phantom delivery was committed.
	u, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	rem, deliv, err := u.SessionSnapshot(context.Background(), "s-blk", 900)
	_ = u.Close()
	if err != nil {
		t.Fatal(err)
	}
	if rem != 900 || len(deliv) != 0 {
		t.Fatalf("blocked stdout left phantom reservation in usage.sqlite3: rem=%d deliv=%+v", rem, deliv)
	}

	// 3. Non-deadline io.Writer that actually succeeds AFTER watchdog rollback (late write),
	//    EVEN WHEN another concurrent turn already delivered the exact same (record_id, record_sha)
	//    AND another SQLite writer briefly holds a BEGIN IMMEDIATE lock during reconciliation:
	//    retries across lock contention and charges the late-emitted tokens accurately.
	unblockLate := make(chan struct{})
	latePayload := []byte(`{"session_id":"s-late","turn_id":"t-late-1","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(latePayload), blockingWriter{unblock: unblockLate}); err != nil {
		t.Fatalf("HandleHook late-write stdout must fail open, got %v", err)
	}
	// Concurrent second turn delivers the same record in the same session while turn 1 is still blocked.
	var secondOut bytes.Buffer
	secondPayload := []byte(`{"session_id":"s-late","turn_id":"t-late-2","prompt":"What is QuantumFrameLimit in docs/broker.md?"}`)
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(secondPayload), &secondOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(secondOut.String(), "QuantumFrameLimit") {
		t.Fatalf("expected concurrent second turn to deliver after first turn rollback, got %q", secondOut.String())
	}
	uBeforeLate, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	sumBeforeLate, err := uBeforeLate.Summary(context.Background())
	_ = uBeforeLate.Close()
	if err != nil || sumBeforeLate.TurnsInjected != 1 || sumBeforeLate.TotalTokens <= 0 {
		t.Fatalf("expected 1 injected turn before late write, got %+v (err=%v)", sumBeforeLate, err)
	}
	// Hold a brief SQLite write lock (60ms) across unblock to force busy retry inside RecordLateDelivery.
	lockDB, err := index.OpenSQLite(filepath.Join(rep.StateDir, "usage.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		_ = lockDB.Close()
		t.Fatal(err)
	}
	if _, err := lockConn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		_ = lockConn.Close()
		_ = lockDB.Close()
		t.Fatal(err)
	}
	close(unblockLate)
	time.Sleep(60 * time.Millisecond)
	_, _ = lockConn.ExecContext(context.Background(), `ROLLBACK`)
	_ = lockConn.Close()
	_ = lockDB.Close()

	select {
	case <-reconcileDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for late-write reconciliation to complete under lock contention")
	}
	uLate, err := telemetry.Open(rep.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	sumAfterLate, err := uLate.Summary(context.Background())
	_ = uLate.Close()
	if err != nil {
		t.Fatal(err)
	}
	if sumAfterLate.TurnsInjected != 2 || sumAfterLate.TotalTokens <= sumBeforeLate.TotalTokens {
		t.Fatalf("late stdout write under concurrent delivery+lock went unrecorded: before=%+v after=%+v", sumBeforeLate, sumAfterLate)
	}

	// Subsequent healthy hook on s-blk must immediately succeed (proving no leaked lock!).
	var okOut bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", proj, bytes.NewReader(payload), &okOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(okOut.String(), "QuantumFrameLimit") {
		t.Fatalf("expected subsequent hook to succeed after blocked-stdout rollback, got %q", okOut.String())
	}
}
