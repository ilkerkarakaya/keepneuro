package adapter

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

func TestPostToolUseEvidenceGuardFiresOncePerRecordAndRespectsExactPath(t *testing.T) {
	root, stateDir, _ := setupTestProject(t, true)
	ctx := context.Background()

	// Create dedicated target files so fixture records in setupTestProject do not interfere.
	targetRel := "internal/auth/guard_target.go"
	targetAbs := filepath.Join(root, filepath.FromSlash(targetRel))
	if err := os.WriteFile(targetAbs, []byte("package auth\nfunc ValidateNonce() bool { return true }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	decRel := "internal/auth/policy_target.go"
	decAbs := filepath.Join(root, filepath.FromSlash(decRel))
	if err := os.WriteFile(decAbs, []byte("package auth\nconst MaxRetry = 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a solved record pinned to internal/auth/guard_target.go and a decision pinned to internal/auth/policy_target.go.
	evs, err := memory.ValidateEvidencePaths(root, []string{targetRel})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:            "solved",
		ID:              "sol-token-fix-1",
		Title:           "Fixed replay check in ValidateNonce",
		Status:          "active",
		Evidence:        evs,
		FixRef:          []string{targetRel},
		ErrorSignatures: []string{"ERR_REPLAY_401"},
	}, "Always validate token nonce before issuing refresh token."); err != nil {
		t.Fatal(err)
	}
	decEvs, err := memory.ValidateEvidencePaths(root, []string{decRel})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:     "decision",
		ID:       "dec-retry-cap-1",
		Title:    "Keep auth retry cap at 3",
		Status:   "active",
		Evidence: decEvs,
	}, "MaxRetry must stay at 3 to avoid lockouts."); err != nil {
		t.Fatal(err)
	}
	// Also create an unrelated file with the SAME basename ("guard_target.go") in another folder!
	otherDir := filepath.Join(root, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "guard_target.go"), []byte("package other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sync(ctx, root, false); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	// 1. Editing other/guard_target.go (same basename, different canonical path) MUST emit 0 bytes!
	if err := os.WriteFile(filepath.Join(otherDir, "guard_target.go"), []byte("package other\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var outOther bytes.Buffer
	otherPayload := `{"session_id":"guard-s1","turn_id":"t1","tool_name":"Edit","tool_input":{"file_path":"other/guard_target.go"}}`
	if err := HandleHook(ctx, "claude", "PostToolUse", root, strings.NewReader(otherPayload), &outOther); err != nil {
		t.Fatal(err)
	}
	if outOther.Len() != 0 {
		t.Fatalf("basename collision on other/guard_target.go must emit 0 bytes, got %q", outOther.String())
	}

	// 2. Editing internal/auth/guard_target.go WITHOUT changing its content (same SHA) MUST emit 0 bytes!
	var outUnchanged bytes.Buffer
	editPayload := `{"session_id":"guard-s1","turn_id":"t2","tool_name":"Edit","tool_input":{"file_path":"internal/auth/guard_target.go"}}`
	if err := HandleHook(ctx, "claude", "PostToolUse", root, strings.NewReader(editPayload), &outUnchanged); err != nil {
		t.Fatal(err)
	}
	if outUnchanged.Len() != 0 {
		t.Fatalf("unchanged SHA must emit 0 bytes, got %q", outUnchanged.String())
	}

	// 3. Actually modify internal/auth/guard_target.go -> MUST fire compact Fix-Guard once!
	orig, _ := os.ReadFile(targetAbs)
	if err := os.WriteFile(targetAbs, append(orig, []byte("\n// modified\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	var out1 bytes.Buffer
	if err := HandleHook(ctx, "claude", "PostToolUse", root, strings.NewReader(editPayload), &out1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out1.String(), "sol-token-fix-1") || !strings.Contains(out1.String(), "Fix-Guard") {
		t.Fatalf("expected Fix-Guard notice for sol-token-fix-1, got %q", out1.String())
	}
	if toks := retrieval.EstimateTokens(out1.String()); toks > 100 {
		t.Fatalf("Fix-Guard hook JSON unexpectedly verbose (%d tokens): %s", toks, out1.String())
	}

	// 4. Second edit to same file in SAME session MUST dedup and emit 0 bytes!
	var out2 bytes.Buffer
	editPayload2 := `{"session_id":"guard-s1","turn_id":"t3","tool_name":"Edit","tool_input":{"file_path":"internal/auth/guard_target.go"}}`
	if err := HandleHook(ctx, "claude", "PostToolUse", root, strings.NewReader(editPayload2), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.Len() != 0 {
		t.Fatalf("expected max 1 Fix-Guard warning per (session, record), second edit emitted %q", out2.String())
	}

	// 5. Multi-file patch touching ALREADY-GUARDED guard_target.go + NEWLY DRIFTED policy_target.go
	// in the SAME session MUST NOT starve dec-retry-cap-1!
	origDec, _ := os.ReadFile(decAbs)
	if err := os.WriteFile(decAbs, append(origDec, []byte("\n// changed\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	var outMulti bytes.Buffer
	multiPatch := `{"session_id":"guard-s1","turn_id":"t4","tool_name":"apply_patch","tool_input":"*** Begin Patch\n*** Update File: internal/auth/guard_target.go\n*** Update File: internal/auth/policy_target.go\n*** End Patch"}`
	if err := HandleHook(ctx, "codex", "PostToolUse", root, strings.NewReader(multiPatch), &outMulti); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outMulti.String(), "dec-retry-cap-1") || !strings.Contains(outMulti.String(), "Drift") {
		t.Fatalf("expected Drift notice for dec-retry-cap-1 without starvation by already-guarded guard_target.go, got %q", outMulti.String())
	}

	// 6. Antigravity PostToolUse must STILL emit 0 bytes (protocol invariant)!
	var outAgy bytes.Buffer
	if err := HandleHook(ctx, "antigravity", "PostToolUse", root, strings.NewReader(`{"session_id":"guard-agy","tool_name":"Edit","tool_input":{"file_path":"internal/auth/guard_target.go"}}`), &outAgy); err != nil {
		t.Fatal(err)
	}
	if outAgy.Len() != 0 {
		t.Fatalf("Antigravity PostToolUse must NEVER emit stdout, got %q", outAgy.String())
	}

	// 7. Deleted/modified pinned memory record MUST fail-closed (0 bytes) even before next index sync!
	if err := os.Remove(filepath.Join(root, "brain", "memory", "solved", "sol-token-fix-1.md")); err != nil {
		// Find actual written filename under brain/memory/solved/.
		entries, _ := os.ReadDir(filepath.Join(root, "brain", "memory", "solved"))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".md") {
				_ = os.Remove(filepath.Join(root, "brain", "memory", "solved", e.Name()))
			}
		}
	}
	var outDeletedRec bytes.Buffer
	if err := HandleHook(ctx, "claude", "PostToolUse", root, strings.NewReader(`{"session_id":"guard-s-deleted","turn_id":"t1","tool_name":"Edit","tool_input":{"file_path":"internal/auth/guard_target.go"}}`), &outDeletedRec); err != nil {
		t.Fatal(err)
	}
	if outDeletedRec.Len() != 0 {
		t.Fatalf("deleted pinned memory record must fail-closed and emit 0 bytes, got %q", outDeletedRec.String())
	}

	// 8. Hard <=60-token ceiling even with 200-char filename and long record ID.
	longName := strings.Repeat("very_long_segment_", 12) + "target.go"
	notice := formatEvidenceGuardNotice(guardCandidate{
		recID:      "sol-" + strings.Repeat("identifier-", 8),
		recPath:    "brain/memory/solved/" + strings.Repeat("note-", 12) + ".md",
		editedPath: "internal/deep/nested/" + longName,
		isSolved:   true,
	}, strings.Repeat("Long architectural title words ", 8))
	if notice == "" {
		t.Fatalf("expected truncated non-empty guard notice for long filename")
	}
	if toks := retrieval.EstimateTokens(notice); toks > maxGuardNoticeToks {
		t.Fatalf("expected guard notice <= %d tokens even for 200-char filename, got %d: %q", maxGuardNoticeToks, toks, notice)
	}
}
