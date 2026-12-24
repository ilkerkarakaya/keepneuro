package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func setupTestProject(t *testing.T, trusted bool) (root, stateDir string, bgCalls *[]string) {
	t.Helper()
	root = testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", stateBase)

	for _, dir := range []string{"brain/memory/decisions", "brain/memory/solved", "brain/wiki", "internal/auth"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgYAML := "schema_version: 2\ntoken_budget_turn: 200\ntoken_budget_session: 600\nautonomy: auto\n"
	if err := os.WriteFile(filepath.Join(root, "brain", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "auth", "token.go"), []byte("package auth\n\nfunc ValidateSessionToken(tok string) bool { return tok != \"\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:       "decision",
		ID:         "dec-session-rotation",
		Title:      "Refresh token rotation policy",
		Confidence: "HIGH",
		Scope:      "auth",
		FixRef:     []string{"internal/auth/token.go"},
		Tags:       []string{"auth", "rotation", "token"},
	}, "Always rotate refresh tokens via ValidateSessionToken in internal/auth/token.go to prevent replay attacks."); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:            "solved",
		ID:              "sol-sqlite-busy",
		Title:           "Fix SQLITE_BUSY_SNAPSHOT in auth worker",
		Confidence:      "HIGH",
		ErrorSignatures: []string{"SQLITE_BUSY_SNAPSHOT", "TestAuthWorkerRace"},
		FixRef:          []string{"internal/auth/token.go"},
	}, "Resolved SQLITE_BUSY_SNAPSHOT during TestAuthWorkerRace by switching write transactions to BEGIN IMMEDIATE."); err != nil {
		t.Fatal(err)
	}

	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, err = workspace.StateDir(canonRoot, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if trusted {
		if err := workspace.WriteTrust(stateDir, canonRoot); err != nil {
			t.Fatal(err)
		}
	}
	st, err := index.Open(stateDir, canonRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(context.Background(), canonRoot, false); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	calls := &[]string{}
	origSpawn := spawnBgSync
	origWatchdog := hookWatchdog
	hookWatchdog = 2 * time.Second
	spawnBgSync = func(bin, r string) error {
		*calls = append(*calls, r)
		return nil
	}
	t.Cleanup(func() {
		spawnBgSync = origSpawn
		hookWatchdog = origWatchdog
		_ = removeAllRetry(stateDir)
	})
	return canonRoot, stateDir, calls
}

func TestClaudeUserPromptSubmitAndDedup(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)

	payload := `{"session_id":"cl-s1","turn_id":"t1","prompt":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", root, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("HandleHook err: %v", err)
	}
	if out.Len() == 0 {
		t.Fatalf("expected non-empty UserPromptSubmit output")
	}
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (raw=%q)", err, out.String())
	}
	if resp.HookSpecificOutput.HookEventName != "UserPromptSubmit" {
		t.Fatalf("hookEventName = %q, want UserPromptSubmit", resp.HookSpecificOutput.HookEventName)
	}
	if !strings.Contains(resp.HookSpecificOutput.AdditionalContext, "dec-session-rotation") {
		t.Fatalf("expected dec-session-rotation citation, got %q", resp.HookSpecificOutput.AdditionalContext)
	}

	// Replaying the same turn_id must emit nothing (idempotent).
	var out2 bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", root, strings.NewReader(payload), &out2); err != nil {
		t.Fatalf("HandleHook replay err: %v", err)
	}
	if out2.Len() != 0 {
		t.Fatalf("expected empty stdout on duplicate turn_id, got %q", out2.String())
	}

	// Verify no raw prompt persisted in pending-events.jsonl.
	rawQueue, _ := os.ReadFile(filepath.Join(stateDir, PendingEventsFile))
	if strings.Contains(string(rawQueue), "Why do we rotate refresh tokens") {
		t.Fatalf("raw prompt leaked into pending-events.jsonl")
	}
}

func TestColdHookZeroSQLiteFastPath(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	payload := `{"session_id":"cl-miss","turn_id":"t1","prompt":"merhaba nasilsin","cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", root, strings.NewReader(payload), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on chitchat, got %q", out.String())
	}
	// usage.sqlite3 must NOT even be created on a zero-signal miss!
	if _, err := os.Stat(filepath.Join(stateDir, "usage.sqlite3")); !os.IsNotExist(err) {
		t.Fatalf("expected usage.sqlite3 not to be opened/created on zero-signal prompt")
	}
}

func TestClaudePostToolUseFailureMatchesSolvedAndInterruptAndExitCode(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)

	// Interrupt must be ignored completely (no queue, no recall).
	intPayload := `{"session_id":"cl-int","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestAuthWorkerRace"},"error":"SQLITE_BUSY_SNAPSHOT","is_interrupt":true,"cwd":` + mustJSON(t, root) + `}`
	var intOut bytes.Buffer
	_ = HandleHook(context.Background(), "claude", "PostToolUseFailure", root, strings.NewReader(intPayload), &intOut)
	if intOut.Len() != 0 {
		t.Fatalf("is_interrupt must emit nothing, got %q", intOut.String())
	}
	if evs, _ := DrainPendingEvents(stateDir); len(evs) != 0 {
		t.Fatalf("is_interrupt must not queue events, got %+v", evs)
	}

	// Normal failure with "Exit code 2" in error string.
	payload := `{"session_id":"cl-s2","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestAuthWorkerRace"},"error":"FAIL TestAuthWorkerRace: SQLITE_BUSY_SNAPSHOT (Exit code 2)","cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "PostToolUseFailure", root, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("HandleHook err: %v", err)
	}
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal PostToolUseFailure output: %v (raw=%q)", err, out.String())
	}
	if resp.HookSpecificOutput.HookEventName != "PostToolUseFailure" || !strings.Contains(resp.HookSpecificOutput.AdditionalContext, "sol-sqlite-busy") {
		t.Fatalf("unexpected PostToolUseFailure output: %+v", resp)
	}
	events, err := DrainPendingEvents(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].TestStatus != "fail" || events[0].ExitCode != 2 {
		t.Fatalf("expected queued fail event with exit_code=2, got %+v", events)
	}
}

func TestClaudeFailEditPassStopWritesSolvedRecord(t *testing.T) {
	root, stateDir, bgCalls := setupTestProject(t, true)

	failPayload := `{"session_id":"cl-e2e","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestNewTokenBug"},"error":"FAIL TestOtherHelper: assertion failed","cwd":` + mustJSON(t, root) + `}`
	editPayload := `{"session_id":"cl-e2e","tool_name":"Edit","tool_input":{"file_path":"internal/auth/token.go"},"cwd":` + mustJSON(t, root) + `}`
	passPayload := `{"session_id":"cl-e2e","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestNewTokenBug"},"tool_response":{"exit_code":0},"cwd":` + mustJSON(t, root) + `}`
	stopPayload := `{"session_id":"cl-e2e"}`

	var out bytes.Buffer
	_ = HandleHook(context.Background(), "claude", "PostToolUseFailure", root, strings.NewReader(failPayload), &out)
	_ = HandleHook(context.Background(), "claude", "PostToolUse", root, strings.NewReader(editPayload), &out)
	_ = HandleHook(context.Background(), "claude", "PostToolUse", root, strings.NewReader(passPayload), &out)
	if len(*bgCalls) != 0 {
		t.Fatalf("mid-turn edits must not trigger bg sync before Stop, got %d", len(*bgCalls))
	}
	_ = HandleHook(context.Background(), "claude", "Stop", root, strings.NewReader(stopPayload), &out)
	if len(*bgCalls) != 1 {
		t.Fatalf("Stop expected 1 bg sync call, got %d", len(*bgCalls))
	}

	// Simulate what the spawned `kn sync --bg` executes.
	rep, err := SyncWorkspace(context.Background(), root, false, nil)
	if err != nil {
		t.Fatalf("SyncWorkspace: %v", err)
	}
	if len(rep.MemoryWritten) != 1 || !strings.HasPrefix(rep.MemoryWritten[0], "brain/memory/solved/") {
		t.Fatalf("expected 1 auto-written solved/ record from fail->edit->pass chain, got %+v", rep)
	}
	// Queue must now be empty because fail was closed by pass.
	if rem, _ := DrainPendingEvents(stateDir); len(rem) != 0 {
		t.Fatalf("expected empty pending queue after resolved fail->edit->pass, got %+v", rem)
	}
}

func TestClaudeStopNeverBlocksAndTriggersBgSync(t *testing.T) {
	root, _, bgCalls := setupTestProject(t, true)

	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "Stop", root, strings.NewReader(`{"session_id":"cl-s3"}`), &out); err != nil {
		t.Fatalf("Stop err: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("Stop must emit empty stdout, got %q", out.String())
	}
	if len(*bgCalls) != 1 {
		t.Fatalf("expected 1 background sync call on Stop, got %d", len(*bgCalls))
	}
}

func TestUntrustedRepoAllHooksSilent(t *testing.T) {
	root, _, bgCalls := setupTestProject(t, false)

	cases := []struct {
		harness, event, payload string
	}{
		{"claude", "UserPromptSubmit", `{"session_id":"u1","turn_id":"t1","prompt":"ValidateSessionToken refresh token rotation"}`},
		{"codex", "UserPromptSubmit", `{"session_id":"u1","turn_id":"t1","prompt":"ValidateSessionToken refresh token rotation"}`},
		{"antigravity", "PreInvocation", `{"conversationId":"u1","initialNumSteps":2,"lastUserInput":"ValidateSessionToken refresh token rotation"}`},
		{"claude", "Stop", `{"session_id":"u1"}`},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		if err := HandleHook(context.Background(), tc.harness, tc.event, root, strings.NewReader(tc.payload), &out); err != nil {
			t.Fatalf("%s/%s returned error on untrusted repo: %v", tc.harness, tc.event, err)
		}
		if out.Len() != 0 {
			t.Fatalf("%s/%s emitted stdout on untrusted repo: %q", tc.harness, tc.event, out.String())
		}
	}
	if len(*bgCalls) != 0 {
		t.Fatalf("untrusted repo must not spawn background sync, got %d", len(*bgCalls))
	}
}

type blockingReader struct{ unblock chan struct{} }

func (b blockingReader) Read(_ []byte) (int, error) { <-b.unblock; return 0, os.ErrClosed }

func TestHandleHookWatchdogTimeout(t *testing.T) {
	root, _, _ := setupTestProject(t, true)
	orig := hookWatchdog
	hookWatchdog = 40 * time.Millisecond
	t.Cleanup(func() { hookWatchdog = orig })

	br := blockingReader{unblock: make(chan struct{})}
	defer close(br.unblock)

	start := time.Now()
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "UserPromptSubmit", root, br, &out); err != nil {
		t.Fatalf("watchdog timeout must return nil, got %v", err)
	}
	elapsed := time.Since(start)
	if out.Len() != 0 {
		t.Fatalf("watchdog timeout must emit empty stdout, got %q", out.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("watchdog took %v, want prompt exit around 40ms", elapsed)
	}
}

func TestPendingEventsBoundedAndSanitizesSecrets(t *testing.T) {
	stateDir := testutil.TempDir(t)
	var seed strings.Builder
	for i := 0; i < MaxPendingEvents-2; i++ {
		seed.WriteString(`{"schema_version":2,"event_type":"post_tool_use","harness":"claude","session_id":"s-cap","timestamp":"2026-01-01T00:00:00Z"}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(stateDir, PendingEventsFile), []byte(seed.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		if err := QueueEvent(stateDir, schema.EventV2{
			EventType:  "post_tool_use",
			Harness:    "claude",
			SessionID:  "s-cap",
			Prompt:     "SUPER_SECRET_RAW_PROMPT_MUST_NOT_BE_WRITTEN",
			Command:    "curl -H 'Authorization: Bearer ghp_1234567890abcdef1234567890abcdef1234' https://example.com",
			PromptHash: promptHash("prompt"),
		}); err != nil {
			t.Fatalf("QueueEvent %d: %v", i, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, PendingEventsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SUPER_SECRET_RAW_PROMPT") || strings.Contains(string(raw), "ghp_1234567890") {
		t.Fatalf("raw prompt or secret leaked into %s", PendingEventsFile)
	}
	events, err := DrainPendingEvents(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != MaxPendingEvents {
		t.Fatalf("queued events = %d, want capped at %d", len(events), MaxPendingEvents)
	}
}

func TestClaudePostToolUseQueuesEditAndPass(t *testing.T) {
	root, stateDir, bgCalls := setupTestProject(t, true)
	editPayload := `{"session_id":"cl-s4","tool_name":"Edit","tool_input":{"file_path":"internal/auth/token.go"},"cwd":` + mustJSON(t, root) + `}`
	passPayload := `{"session_id":"cl-s4","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestAuthWorkerRace"},"tool_response":{"exit_code":0},"cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	_ = HandleHook(context.Background(), "claude", "PostToolUse", root, strings.NewReader(editPayload), &out)
	_ = HandleHook(context.Background(), "claude", "PostToolUse", root, strings.NewReader(passPayload), &out)
	if out.Len() != 0 {
		t.Fatalf("PostToolUse must emit empty stdout, got %q", out.String())
	}
	if len(*bgCalls) != 0 {
		t.Fatalf("expected 0 mid-turn bg sync calls on PostToolUse, got %d", len(*bgCalls))
	}
	events, err := DrainPendingEvents(stateDir)
	if err != nil || len(events) != 2 || len(events[0].ChangedPaths) != 1 || events[1].TestStatus != "pass" {
		t.Fatalf("unexpected queued PostToolUse events: %+v (err=%v)", events, err)
	}
}

func TestErrorChannelAbstainsOnAmbiguousSolvedMatches(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:            "solved",
		ID:              "sol-sqlite-busy-alt",
		Title:           "Fix SQLITE_BUSY_SNAPSHOT in auth worker retry",
		Confidence:      "HIGH",
		ErrorSignatures: []string{"SQLITE_BUSY_SNAPSHOT", "TestAuthWorkerRace"},
		FixRef:          []string{"internal/auth/token.go"},
	}, "Resolved SQLITE_BUSY_SNAPSHOT during TestAuthWorkerRace by increasing busy_timeout."); err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	payload := `{"session_id":"cl-ambig","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestAuthWorkerRace"},"error":"SQLITE_BUSY_SNAPSHOT TestAuthWorkerRace","cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	if err := HandleHook(context.Background(), "claude", "PostToolUseFailure", root, strings.NewReader(payload), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected abstention on ambiguous solved matches (s1/s2 < 1.8), got %q", out.String())
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestConcurrentSyncWorkspaceQueueDurability(t *testing.T) {
	t.Run("exact_multiset_commit_preserves_concurrently_appended_events", func(t *testing.T) {
		stateDir := testutil.TempDir(t)
		ev1 := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: "s-race", Command: "go test -run TestOne", TestID: "TestOne", TestStatus: "pass", Timestamp: "2026-01-01T00:00:01Z"}
		ev2 := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: "s-race", Command: "go test -run TestTwo", TestID: "TestTwo", TestStatus: "pass", Timestamp: "2026-01-01T00:00:02Z"}
		ev3 := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: "s-race", Command: "go test -run TestThree", TestID: "TestThree", TestStatus: "pass", Timestamp: "2026-01-01T00:00:03Z"}
		ev4 := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: "s-race", Command: "go test -run TestFour", TestID: "TestFour", TestStatus: "pass", Timestamp: "2026-01-01T00:00:04Z"}
		if err := QueueEvent(stateDir, ev1); err != nil {
			t.Fatal(err)
		}
		if err := QueueEvent(stateDir, ev2); err != nil {
			t.Fatal(err)
		}
		// Two overlapping readers snapshot the same prefix [ev1, ev2].
		_, linesA, err := peekPendingEvents(stateDir)
		if err != nil || len(linesA) != 2 {
			t.Fatalf("peek A: len=%d err=%v", len(linesA), err)
		}
		_, linesB, err := peekPendingEvents(stateDir)
		if err != nil || len(linesB) != 2 {
			t.Fatalf("peek B: len=%d err=%v", len(linesB), err)
		}
		// New unprocessed events arrive before either commits.
		if err := QueueEvent(stateDir, ev3); err != nil {
			t.Fatal(err)
		}
		if err := QueueEvent(stateDir, ev4); err != nil {
			t.Fatal(err)
		}
		// Both overlapping commits run — neither may drop ev3 or ev4!
		if err := commitPendingEvents(stateDir, linesA, nil); err != nil {
			t.Fatalf("commit A: %v", err)
		}
		if err := commitPendingEvents(stateDir, linesB, nil); err != nil {
			t.Fatalf("commit B: %v", err)
		}
		rem, err := DrainPendingEvents(stateDir)
		if err != nil {
			t.Fatalf("DrainPendingEvents: %v", err)
		}
		if len(rem) != 2 || rem[0].TestID != "TestThree" || rem[1].TestID != "TestFour" {
			t.Fatalf("expected unprocessed [TestThree, TestFour] preserved, got %+v", rem)
		}
	})

	t.Run("concurrent_sync_workspace_and_queue_append_drop_zero_chains", func(t *testing.T) {
		root, stateDir, _ := setupTestProject(t, true)
		queueChain := func(sess, testID string) {
			t.Helper()
			for _, ev := range []schema.EventV2{
				{EventType: "post_tool_use_failure", Harness: "claude", SessionID: sess, ToolName: "Bash", Command: "go test ./internal/auth -run " + testID, Cwd: root, ExitCode: 1, TestID: testID, TestStatus: "fail"},
				{EventType: "post_tool_use", Harness: "claude", SessionID: sess, ToolName: "Edit", Cwd: root, ChangedPaths: []string{"internal/auth/token.go"}},
				{EventType: "post_tool_use", Harness: "claude", SessionID: sess, ToolName: "Bash", Command: "go test ./internal/auth -run " + testID, Cwd: root, ExitCode: 0, TestID: testID, TestStatus: "pass"},
			} {
				if err := QueueEvent(stateDir, ev); err != nil {
					t.Fatalf("QueueEvent %s: %v", testID, err)
				}
			}
		}
		queueChain("s-conc-1", "TestConcChainAlpha")

		start := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		var written []string
		var errs []error

		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rep, err := SyncWorkspace(context.Background(), root, false, nil)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, err)
					return
				}
				written = append(written, rep.MemoryWritten...)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			queueChain("s-conc-2", "TestConcChainBeta")
		}()
		close(start)
		wg.Wait()

		if len(errs) > 0 {
			t.Fatalf("concurrent SyncWorkspace errors: %v", errs)
		}
		// Final drain sync guarantees any chain appended right as the last worker released its lock is processed.
		finalRep, err := SyncWorkspace(context.Background(), root, false, nil)
		if err != nil {
			t.Fatalf("final SyncWorkspace: %v", err)
		}
		written = append(written, finalRep.MemoryWritten...)

		joined := strings.Join(written, "\n")
		if len(written) != 2 || !strings.Contains(strings.ToLower(joined), "alpha") || !strings.Contains(strings.ToLower(joined), "beta") {
			t.Fatalf("expected both concurrent chains (alpha & beta) persisted without loss, got written=%v", written)
		}
		if rem, _ := DrainPendingEvents(stateDir); len(rem) != 0 {
			t.Fatalf("expected empty pending queue after final drain, got %+v", rem)
		}
	})
}
