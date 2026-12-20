package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestCodexUserPromptSubmitNativeTurnDedup(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	payload := `{"session_id":"cx-s1","turn_id":"turn-42","prompt":"Explain refresh token rotation policy in internal/auth/token.go","cwd":` + mustJSON(t, root) + `}`
	var out1 bytes.Buffer
	if err := HandleHook(context.Background(), "codex", "UserPromptSubmit", root, strings.NewReader(payload), &out1); err != nil {
		t.Fatalf("codex UserPromptSubmit err: %v", err)
	}
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out1.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal codex output: %v (raw=%q)", err, out1.String())
	}
	if resp.HookSpecificOutput.HookEventName != "UserPromptSubmit" || !strings.Contains(resp.HookSpecificOutput.AdditionalContext, "dec-session-rotation") {
		t.Fatalf("unexpected codex output: %+v", resp)
	}

	var out2 bytes.Buffer
	if err := HandleHook(context.Background(), "codex", "UserPromptSubmit", root, strings.NewReader(payload), &out2); err != nil {
		t.Fatalf("codex replay err: %v", err)
	}
	if out2.Len() != 0 {
		t.Fatalf("expected empty stdout on duplicate codex turn_id, got %q", out2.String())
	}
}

func TestCodexPostToolUseToolResponseAndApplyPatchAndReadGate(t *testing.T) {
	root, stateDir, bgCalls := setupTestProject(t, true)

	// 1. Read-only tool must NOT queue ChangedPaths or trigger bg sync.
	readPayload := `{"session_id":"cx-r","tool_name":"read_file","tool_input":{"file_path":"internal/auth/token.go"},"changed_paths":["internal/auth/token.go"],"cwd":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	_ = HandleHook(context.Background(), "codex", "PostToolUse", root, strings.NewReader(readPayload), &out)
	if evs, _ := DrainPendingEvents(stateDir); len(evs) != 0 {
		t.Fatalf("read_file must not queue ChangedPaths, got %+v", evs)
	}
	if len(*bgCalls) != 0 {
		t.Fatalf("read_file must not trigger bg sync, got %d", len(*bgCalls))
	}

	// 2. apply_patch must extract *** Update File paths.
	patchPayload := `{"session_id":"cx-p","tool_name":"apply_patch","tool_input":"*** Begin Patch\n*** Update File: internal/auth/token.go\n@@\n*** End Patch","cwd":` + mustJSON(t, root) + `}`
	_ = HandleHook(context.Background(), "codex", "PostToolUse", root, strings.NewReader(patchPayload), &out)
	evs, _ := DrainPendingEvents(stateDir)
	if len(evs) != 1 || len(evs[0].ChangedPaths) != 1 || evs[0].ChangedPaths[0] != "internal/auth/token.go" {
		t.Fatalf("apply_patch expected ChangedPaths=[internal/auth/token.go], got %+v", evs)
	}

	// 3. Missing exit_code with no error must NOT default to pass!
	noExitPayload := `{"session_id":"cx-ne","tool_name":"Bash","command":"go test ./internal/auth -run TestAuthWorkerRace","cwd":` + mustJSON(t, root) + `}`
	_ = HandleHook(context.Background(), "codex", "PostToolUse", root, strings.NewReader(noExitPayload), &out)
	if evs, _ := DrainPendingEvents(stateDir); len(evs) != 0 {
		t.Fatalf("missing exit_code must not queue pass event, got %+v", evs)
	}

	// 4. tool_response with "Exit code 1" (and no top-level exit_code) must queue fail and match solved/.
	respFail := `{"session_id":"cx-s2","turn_id":"turn-7","tool_name":"Bash","tool_input":{"command":"go test ./internal/auth -run TestAuthWorkerRace"},"tool_response":"Command failed with Exit code 1: SQLITE_BUSY_SNAPSHOT in TestAuthWorkerRace","cwd":` + mustJSON(t, root) + `}`
	var outFail bytes.Buffer
	if err := HandleHook(context.Background(), "codex", "PostToolUse", root, strings.NewReader(respFail), &outFail); err != nil {
		t.Fatalf("codex PostToolUse err: %v", err)
	}
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(outFail.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal codex PostToolUse: %v (raw=%q)", err, outFail.String())
	}
	if !strings.Contains(resp.HookSpecificOutput.AdditionalContext, "sol-sqlite-busy") {
		t.Fatalf("expected sol-sqlite-busy recall on tool_response Exit code 1, got %q", resp.HookSpecificOutput.AdditionalContext)
	}
	events, err := DrainPendingEvents(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].ExitCode != 1 || events[0].TestStatus != "fail" {
		t.Fatalf("expected queued fail event with exit_code=1, got %+v", events)
	}
}

func TestCodexStopNeverBlocksAndSpawnsSync(t *testing.T) {
	root, _, bgCalls := setupTestProject(t, true)

	var out bytes.Buffer
	if err := HandleHook(context.Background(), "codex", "Stop", root, strings.NewReader(`{"session_id":"cx-s3"}`), &out); err != nil {
		t.Fatalf("codex Stop err: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("codex Stop must emit empty stdout, got %q", out.String())
	}
	if len(*bgCalls) != 1 {
		t.Fatalf("expected 1 bg sync call on codex Stop, got %d", len(*bgCalls))
	}
}
