package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAntigravityPreInvocationInjectsExactlyOncePerTurnNestedShape(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	// (a) With verified initialNumSteps=2 and invocationNum=0,1,2 (or repeated calls),
	// emit nested {"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]} EXACTLY ONCE.
	injected := 0
	for inv := 0; inv <= 2; inv++ {
		payload := fmt.Sprintf(`{"conversationId":"conv-1","invocationNum":%d,"initialNumSteps":2,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePaths":[%s]}`, inv, mustJSON(t, root))
		var out bytes.Buffer
		if err := HandleHook(context.Background(), "antigravity", "PreInvocation", root, strings.NewReader(payload), &out); err != nil {
			t.Fatalf("inv %d err: %v", inv, err)
		}
		if out.Len() == 0 {
			continue
		}
		var resp struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("inv %d invalid nested JSON: %v (raw=%q)", inv, err, out.String())
		}
		if len(resp.InjectSteps) == 0 || !strings.Contains(resp.InjectSteps[0].SystemMessage.SystemMessage, "dec-session-rotation") {
			t.Fatalf("inv %d unexpected nested injectSteps: %+v", inv, resp)
		}
		injected++
	}
	if injected != 1 {
		t.Fatalf("PreInvocation across invocationNum 0..2 emitted %d times, want EXACTLY 1", injected)
	}

	// Snake_case user_turn_seq also works and deduplicates across repeated calls.
	snakePayload := `{"conversationId":"conv-snake","user_turn_seq":4,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePath":` + mustJSON(t, root) + `}`
	snakeInjected := 0
	for i := 0; i < 3; i++ {
		var out bytes.Buffer
		_ = HandleHook(context.Background(), "antigravity", "PreInvocation", root, strings.NewReader(snakePayload), &out)
		if out.Len() > 0 {
			snakeInjected++
		}
	}
	if snakeInjected != 1 {
		t.Fatalf("snake_case user_turn_seq emitted %d times, want EXACTLY 1", snakeInjected)
	}
}

// The documented contract counts model calls from 0 within a turn, and
// initialNumSteps grows after every tool result. Only call 0 may inject.
func TestAntigravityPreInvocationIgnoresFollowUpCallsInTurn(t *testing.T) {
	root, _, _ := setupTestProject(t, true)
	call := func(conv string, inv, steps int) string {
		payload := fmt.Sprintf(`{"conversationId":%q,"invocationNum":%d,"initialNumSteps":%d,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePaths":[%s]}`, conv, inv, steps, mustJSON(t, root))
		var out bytes.Buffer
		if err := HandleHook(context.Background(), "antigravity", "PreInvocation", root, strings.NewReader(payload), &out); err != nil {
			t.Fatalf("call %d: %v", inv, err)
		}
		return out.String()
	}
	if got := call("conv-start", 0, 0); !strings.Contains(got, "dec-session-rotation") {
		t.Fatalf("first call of the turn must inject, got %q", got)
	}
	// A fresh conversation proves the gate itself, without help from session dedupe.
	for inv := 1; inv <= 3; inv++ {
		if got := call(fmt.Sprintf("conv-follow-%d", inv), inv, inv*4); got != "" {
			t.Fatalf("follow-up call %d must stay silent, got %q", inv, got)
		}
	}
}

func TestAntigravityPreInvocationFailClosedWithoutTurnSequence(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	// (b) Without verified user-turn sequence (both initialNumSteps and userTurnSeq omitted, or negative), emit EXACTLY ZERO.
	payloads := []string{
		`{"conversationId":"conv-2","lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePath":` + mustJSON(t, root) + `}`,
		`{"conversationId":"conv-2-neg","initialNumSteps":-1,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePath":` + mustJSON(t, root) + `}`,
	}
	for _, payload := range payloads {
		for i := 0; i < 3; i++ {
			var out bytes.Buffer
			if err := HandleHook(context.Background(), "antigravity", "PreInvocation", root, strings.NewReader(payload), &out); err != nil {
				t.Fatalf("call %d err: %v", i, err)
			}
			if out.Len() != 0 {
				t.Fatalf("PreInvocation without turn sequence must emit ZERO bytes, got %q", out.String())
			}
		}
	}
}

func TestAntigravityPreInvocationAcceptsTurnOneInitialNumStepsZero(t *testing.T) {
	root, _, _ := setupTestProject(t, true)

	// Official Antigravity Turn 1 emits initialNumSteps=0 with invocationNum=0.
	injected := 0
	for inv := 0; inv <= 2; inv++ {
		payload := fmt.Sprintf(`{"conversationId":"conv-turn1","invocationNum":%d,"initialNumSteps":0,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePath":%s}`, inv, mustJSON(t, root))
		var out bytes.Buffer
		if err := HandleHook(context.Background(), "antigravity", "PreInvocation", root, strings.NewReader(payload), &out); err != nil {
			t.Fatalf("inv %d err: %v", inv, err)
		}
		if out.Len() > 0 {
			if !strings.Contains(out.String(), "dec-session-rotation") {
				t.Fatalf("inv %d unexpected payload: %s", inv, out.String())
			}
			injected++
		}
	}
	if injected != 1 {
		t.Fatalf("Turn 1 initialNumSteps=0 across invocationNum 0..2 emitted %d times, want EXACTLY 1", injected)
	}
}

func TestAntigravityPostToolUseToolCallNestedReadGateAndNoOverwrite(t *testing.T) {
	root, stateDir, bgCalls := setupTestProject(t, true)

	// 1. Read-only tool via nested toolCall must NOT queue ChangedPaths.
	readPayload := `{"conversationId":"conv-3","toolCall":{"id":"tc1","name":"view_file","args":{"Path":"internal/auth/token.go"}},"workspacePath":` + mustJSON(t, root) + `}`
	var out bytes.Buffer
	_ = HandleHook(context.Background(), "antigravity", "PostToolUse", root, strings.NewReader(readPayload), &out)
	if out.Len() != 0 || len(*bgCalls) != 0 {
		t.Fatalf("view_file emitted output or bg sync: out=%q calls=%d", out.String(), len(*bgCalls))
	}
	if evs, _ := DrainPendingEvents(stateDir); len(evs) != 0 {
		t.Fatalf("view_file must not queue ChangedPaths, got %+v", evs)
	}

	// 2. Write tool via nested toolCall queues ChangedPaths and never emits overwriteResult.
	writePayload := `{"conversationId":"conv-3","toolCall":{"id":"tc2","name":"write_to_file","args":{"TargetFile":"internal/auth/token.go"}},"workspacePath":` + mustJSON(t, root) + `}`
	_ = HandleHook(context.Background(), "antigravity", "PostToolUse", root, strings.NewReader(writePayload), &out)
	if out.Len() != 0 || strings.Contains(out.String(), "overwriteResult") {
		t.Fatalf("PostToolUse must emit nothing and never overwriteResult, got %q", out.String())
	}
	evs, _ := DrainPendingEvents(stateDir)
	if len(evs) != 1 || len(evs[0].ChangedPaths) != 1 || evs[0].ChangedPaths[0] != "internal/auth/token.go" {
		t.Fatalf("expected nested toolCall write_to_file ChangedPaths, got %+v", evs)
	}

	// 3. Error alone without verified test command + exitCode must not set TestStatus.
	errPayload := `{"conversationId":"conv-3","toolName":"run_command","toolInput":{"CommandLine":"echo hello"},"error":"transient warning","workspacePath":` + mustJSON(t, root) + `}`
	_ = HandleHook(context.Background(), "antigravity", "PostToolUse", root, strings.NewReader(errPayload), &out)
	for _, ev := range func() []any {
		es, _ := DrainPendingEvents(stateDir)
		var r []any
		for _, e := range es {
			if e.TestStatus != "" {
				r = append(r, e)
			}
		}
		return r
	}() {
		t.Fatalf("unverified error must not set TestStatus, got %+v", ev)
	}
}

func TestAntigravityStopRespectsFullyIdleContinuationAndTerminationReason(t *testing.T) {
	root, _, bgCalls := setupTestProject(t, true)

	noSyncPayloads := []string{
		`{"conversationId":"conv-4","fullyIdle":false,"continuationActive":false,"terminationReason":"tool_call"}`,
		`{"conversationId":"conv-4","fullyIdle":true,"continuationActive":true,"terminationReason":"completed"}`,
		`{"conversationId":"conv-4","fullyIdle":true,"continuationActive":false,"terminationReason":"continue"}`,
		`{"conversationId":"conv-4","fullyIdle":true,"continuationActive":false,"terminationReason":"tool_call"}`,
	}
	for _, p := range noSyncPayloads {
		var out bytes.Buffer
		if err := HandleHook(context.Background(), "antigravity", "Stop", root, strings.NewReader(p), &out); err != nil {
			t.Fatal(err)
		}
		if out.Len() != 0 || len(*bgCalls) != 0 {
			t.Fatalf("Stop %s should emit nothing and spawn 0 syncs: out=%q calls=%d", p, out.String(), len(*bgCalls))
		}
	}

	// fullyIdle == true && !continuationActive && terminationReason == "completed" -> spawns bg sync.
	var out3 bytes.Buffer
	if err := HandleHook(context.Background(), "antigravity", "Stop", root, strings.NewReader(`{"conversationId":"conv-4","fullyIdle":true,"continuationActive":false,"terminationReason":"completed"}`), &out3); err != nil {
		t.Fatal(err)
	}
	if out3.Len() != 0 || strings.Contains(out3.String(), "continue") {
		t.Fatalf("Stop must never emit output, got %q", out3.String())
	}
	if len(*bgCalls) != 1 {
		t.Fatalf("idle Stop expected 1 bg sync call, got %d", len(*bgCalls))
	}
}

func TestAntigravityPostToolUseParsesErrorExitStatusWithoutExitCode(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)

	cases := []struct {
		name         string
		payload      string
		wantExitCode int
		wantTestID   string
	}{
		{
			name:         "documented_exit_status_1",
			payload:      `{"conversationId":"conv-err-1","toolCall":{"name":"run_command","args":{"CommandLine":"go test ./..."}},"error":"exit status 1","workspacePath":` + mustJSON(t, root) + `}`,
			wantExitCode: 1,
			wantTestID:   "go test ./...",
		},
		{
			name:         "parsed_exit_code_2_with_test_name",
			payload:      `{"conversationId":"conv-err-2","toolCall":{"name":"run_command","args":{"CommandLine":"go test ./internal/auth -run TestAuthWorkerRace"}},"error":"FAIL TestAuthWorkerRace: exit code 2","workspacePath":` + mustJSON(t, root) + `}`,
			wantExitCode: 2,
			wantTestID:   "TestAuthWorkerRace",
		},
		{
			name:         "recognized_test_command_error_defaults_exit_1",
			payload:      `{"conversationId":"conv-err-3","toolCall":{"name":"run_command","args":{"CommandLine":"pytest tests/test_auth.py"}},"error":"command failed: assertion error","workspacePath":` + mustJSON(t, root) + `}`,
			wantExitCode: 1,
			wantTestID:   "test_auth",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := HandleHook(context.Background(), "antigravity", "PostToolUse", root, strings.NewReader(tc.payload), &out); err != nil {
				t.Fatalf("HandleHook err: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("Antigravity PostToolUse must emit 0 bytes, got %q", out.String())
			}
			evs, err := DrainPendingEvents(stateDir)
			if err != nil {
				t.Fatalf("DrainPendingEvents: %v", err)
			}
			if len(evs) != 1 {
				t.Fatalf("expected 1 queued fail event, got %+v", evs)
			}
			if evs[0].TestStatus != "fail" || evs[0].ExitCode != tc.wantExitCode || evs[0].TestID != tc.wantTestID {
				t.Fatalf("unexpected queued event: got status=%q exit=%d testID=%q, want fail/%d/%q",
					evs[0].TestStatus, evs[0].ExitCode, evs[0].TestID, tc.wantExitCode, tc.wantTestID)
			}
		})
	}
}
