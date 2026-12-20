package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

func TestDeliverRecallCompactHeaderOnRepeatTurnAndIncrementalStopSync(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	ctx := context.Background()

	// Add a completely separate decision for Turn 2 so Turn 1 doesn't already deliver it.
	turn2Doc := filepath.Join(root, "brain", "memory", "decisions", "dec-billing-webhook.md")
	if err := os.WriteFile(turn2Doc, []byte("---\nid: dec-billing-webhook\nkind: decision\nstatus: accepted\n---\n# BillingWebhook Retry Policy\n\nBillingWebhook uses exponential backoff with 5 retries and HMAC-SHA256 verification.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncWorkspace(ctx, root, false, nil); err != nil {
		t.Fatalf("SyncWorkspace: %v", err)
	}

	// Turn 1 in session gets full StrictEnvelopeHeader.
	p1 := `{"session_id":"sess-compact","turn_id":"t1","prompt":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?"}`
	var out1 bytes.Buffer
	if err := HandleHook(ctx, "claude", "UserPromptSubmit", root, strings.NewReader(p1), &out1); err != nil {
		t.Fatalf("turn 1 hook: %v", err)
	}
	var resp1 struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out1.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal turn 1: %v (raw=%q)", err, out1.String())
	}
	if !strings.HasPrefix(resp1.HookSpecificOutput.AdditionalContext, retrieval.StrictEnvelopeHeader) {
		t.Fatalf("turn 1 should use full StrictEnvelopeHeader, got %q", resp1.HookSpecificOutput.AdditionalContext)
	}

	// Turn 2 in same session (distinct topic) gets shorter CompactEnvelopeHeader.
	p2 := `{"session_id":"sess-compact","turn_id":"t2","prompt":"What is the BillingWebhook retry and HMAC-SHA256 policy?"}`
	var out2 bytes.Buffer
	if err := HandleHook(ctx, "claude", "UserPromptSubmit", root, strings.NewReader(p2), &out2); err != nil {
		t.Fatalf("turn 2 hook: %v", err)
	}
	var resp2 struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out2.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal turn 2: %v (raw=%q)", err, out2.String())
	}
	if !strings.HasPrefix(resp2.HookSpecificOutput.AdditionalContext, retrieval.CompactEnvelopeHeader) {
		t.Fatalf("turn 2 should use CompactEnvelopeHeader, got %q", resp2.HookSpecificOutput.AdditionalContext)
	}

	// Queue 1 changed file (write tool, no shell commands) and run incremental Stop sync -> scans ONLY that 1 file.
	newDoc := filepath.Join(root, "docs", "new_note.md")
	if err := os.MkdirAll(filepath.Dir(newDoc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newDoc, []byte("# QuantumCache\n\nQuantumCache TTL is 90s.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := QueueEvent(stateDir, schema.EventV2{
		EventType: "post_tool_use", Harness: "claude", SessionID: "sess-compact", ToolName: "Write", ChangedPaths: []string{"docs/new_note.md"},
	}); err != nil {
		t.Fatalf("QueueEvent: %v", err)
	}
	repDirty, err := SyncWorkspaceWithOpts(ctx, root, SyncOpts{Incremental: true})
	if err != nil {
		t.Fatalf("incremental dirty sync: %v", err)
	}
	if repDirty.IndexStats.Indexed != 1 || repDirty.IndexStats.Scanned != 1 {
		t.Fatalf("expected incremental dirty sync to index exactly 1 changed file, got %+v", repDirty.IndexStats)
	}

	// Untracked Bash/external file creation with empty ChangedPaths is still caught by Stop incremental sync!
	bashDoc := filepath.Join(root, "docs", "bash_created.md")
	if err := os.WriteFile(bashDoc, []byte("# BashCreated\n\nCreated outside Write tool.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repBash, err := SyncWorkspaceWithOpts(ctx, root, SyncOpts{Incremental: true})
	if err != nil {
		t.Fatalf("incremental bash fallback sync: %v", err)
	}
	if repBash.IndexStats.Indexed != 1 {
		t.Fatalf("expected Stop sync with empty ChangedPaths to catch Bash-created file, got %+v", repBash.IndexStats)
	}

	// Portable --root "." prefers stdin workspacePaths/cwd even when process cwd is unrelated!
	agyPayload := `{"conversationId":"conv-dot","invocationNum":1,"initialNumSteps":0,"lastUserInput":"Why do we rotate refresh tokens in internal/auth/token.go ValidateSessionToken?","workspacePaths":[` + mustJSON(t, root) + `]}`
	var dotOut bytes.Buffer
	if err := HandleHook(ctx, "antigravity", "PreInvocation", ".", strings.NewReader(agyPayload), &dotOut); err != nil {
		t.Fatalf("portable dot root hook: %v", err)
	}
	if !strings.Contains(dotOut.String(), "dec-session-rotation") {
		t.Fatalf("portable --root '.' failed to resolve workspacePaths from stdin, got %q", dotOut.String())
	}
}
