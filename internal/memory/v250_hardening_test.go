package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestValidateEvidencePathsRejectsIgnoredFiles(t *testing.T) {
	root := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("secret/\n*.key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "secret"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret", "creds.txt"), []byte("hidden"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs.md"), []byte("# OK\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := ValidateEvidencePaths(root, []string{"secret/creds.txt"}); err == nil {
		t.Fatal("expected ValidateEvidencePaths to fail closed on gitignored file")
	}
	evs, err := ValidateEvidencePaths(root, []string{"docs.md"})
	if err != nil || len(evs) != 1 || len(evs[0].SHA256) != 64 {
		t.Fatalf("expected non-ignored evidence to hash cleanly, got evs=%+v err=%v", evs, err)
	}
}

func TestAutoADRSupersedeAndUndoRestoresPriorActiveADR(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	adrPath := filepath.Join(root, "docs", "adr", "0001-storage.md")
	if err := os.MkdirAll(filepath.Dir(adrPath), 0o755); err != nil {
		t.Fatal(err)
	}
	adrV1 := "---\nstatus: accepted\ntitle: Storage Engine Decision\n---\n# ADR-001: Storage Engine\n\nUse SQLite WAL mode with synchronous=NORMAL.\n"
	if err := os.WriteFile(adrPath, []byte(adrV1), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	res1, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID:    "s1",
		EventType:    "post_tool_use",
		ChangedPaths: []string{"docs/adr/0001-storage.md"},
	}}, cfg)
	if err != nil || len(res1.Written) != 1 {
		t.Fatalf("first ADR commit failed: res=%+v err=%v", res1, err)
	}
	adr1Rel := res1.Written[0]

	// Update ADR content -> second auto ADR supersedes the first.
	adrV2 := "---\nstatus: accepted\ntitle: Storage Engine Decision\n---\n# ADR-001: Storage Engine\n\nUse SQLite WAL mode with synchronous=NORMAL and busy_timeout=5000ms.\n"
	if err := os.WriteFile(adrPath, []byte(adrV2), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID:    "s2",
		EventType:    "post_tool_use",
		ChangedPaths: []string{"docs/adr/0001-storage.md"},
	}}, cfg)
	if err != nil || len(res2.Written) != 1 {
		t.Fatalf("second ADR commit failed: res=%+v err=%v", res2, err)
	}
	adr2Rel := res2.Written[0]

	raw1AfterSup, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(adr1Rel)))
	if err != nil || !strings.Contains(string(raw1AfterSup), "status: superseded") {
		t.Fatalf("expected first ADR to be superseded after v2 commit, got:\n%s", string(raw1AfterSup))
	}

	// Undo last auto commit -> removes adr2Rel AND restores adr1Rel back to active status!
	undone, err := UndoLastAuto(root, stateDir)
	if err != nil || undone != adr2Rel {
		t.Fatalf("UndoLastAuto got (%q, %v), want %q", undone, err, adr2Rel)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(adr2Rel))); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted by undo, stat err=%v", adr2Rel, err)
	}
	raw1AfterUndo, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(adr1Rel)))
	if err != nil {
		t.Fatalf("read restored ADR-1: %v", err)
	}
	if !strings.Contains(string(raw1AfterUndo), "status: active") || strings.Contains(string(raw1AfterUndo), "superseded_by:") {
		t.Fatalf("expected ADR-1 restored to active without dangling superseded_by, got:\n%s", string(raw1AfterUndo))
	}
}

func TestAutoADRCrashRecoveryAndPendingUndoRefusal(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	adrPath := filepath.Join(root, "docs", "adr", "0002-queue.md")
	if err := os.MkdirAll(filepath.Dir(adrPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adrPath, []byte("---\nstatus: accepted\ntitle: Queue Policy\n---\n# ADR-002\n\nUse bounded channels.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	res1, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0002-queue.md"},
	}}, cfg)
	if err != nil || len(res1.Written) != 1 {
		t.Fatalf("first ADR commit failed: res=%+v err=%v", res1, err)
	}
	adr1Rel := res1.Written[0]

	if err := os.WriteFile(adrPath, []byte("---\nstatus: accepted\ntitle: Queue Policy\n---\n# ADR-002\n\nUse bounded channels with backpressure.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s2", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0002-queue.md"},
	}}, cfg)
	if err != nil || len(res2.Written) != 1 {
		t.Fatalf("second ADR commit failed: res=%+v err=%v", res2, err)
	}
	adr2Rel := res2.Written[0]

	// Modify prior superseded ADR on disk -> UndoLastAutoWithPaths MUST refuse cleanly WITHOUT deleting adr2Rel!
	adr1Abs := filepath.Join(root, filepath.FromSlash(adr1Rel))
	origSupBytes, err := os.ReadFile(adr1Abs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adr1Abs, append(origSupBytes, []byte("\nUser manual note.\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := UndoLastAutoWithPaths(root, stateDir); err == nil {
		t.Fatal("expected undo to refuse when superseded prior ADR was manually modified")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(adr2Rel))); err != nil {
		t.Fatalf("new ADR %s was deleted despite refused undo: %v", adr2Rel, err)
	}

	// Restore exact superseded bytes -> UndoLastAutoWithPaths succeeds and returns BOTH adr2Rel and adr1Rel.
	if err := os.WriteFile(adr1Abs, origSupBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	undone, affected, err := UndoLastAutoWithPaths(root, stateDir)
	if err != nil || undone != adr2Rel {
		t.Fatalf("UndoLastAutoWithPaths got (%q, %v, %v), want %q", undone, affected, err, adr2Rel)
	}
	sawOld, sawNew := false, false
	for _, p := range affected {
		if p == adr1Rel {
			sawOld = true
		}
		if p == adr2Rel {
			sawNew = true
		}
	}
	if !sawOld || !sawNew {
		t.Fatalf("expected affected paths to include both %q and %q, got %v", adr1Rel, adr2Rel, affected)
	}
}

func TestExtractRuleCandidateSingleSentenceOnly(t *testing.T) {
	// A rule must begin a line. Text on a preceding line is not retained.
	if ExtractRuleCandidate("Fix auth. Rule: In this repo, always pass context.Context first.") != "" {
		t.Fatal("inline instruction became a rule")
	}
	got := ExtractRuleCandidate("Fix the login crash in auth.go.\nRule: In this repo, always pass context.Context first.")
	if got != "Rule: In this repo, always pass context.Context first." {
		t.Fatalf("unexpected extracted rule: %q", got)
	}
	// Multiple rule sentences in one prompt are ambiguous -> reject.
	if amb := ExtractRuleCandidate("In this repo, always use WAL. In this repo, never use global mutexes."); amb != "" {
		t.Fatalf("expected ambiguous multi-rule prompt to be rejected, got %q", amb)
	}
	// Scope on one line and intent on a separate sentence -> reject (no fallback to entire prompt).
	if split := ExtractRuleCandidate("In this repo, inspect router.go.\nAlways run unit tests."); split != "" {
		t.Fatalf("expected split scope/intent across sentences to be rejected, got %q", split)
	}
	// Unrelated leading prefix in the same sentence -> reject.
	if pfx := ExtractRuleCandidate("Customer Orion, in this repo always use WAL."); pfx != "" {
		t.Fatalf("expected unrelated leading prefix in rule sentence to be rejected, got %q", pfx)
	}
	// Multiple/contradictory intents in the same sentence -> reject.
	if contra := ExtractRuleCandidate("In this repo always use WAL and never use WAL."); contra != "" {
		t.Fatalf("expected contradictory multi-intent sentence to be rejected, got %q", contra)
	}
	// Prefix substring without word boundary ("in this report" != "in this repo") -> reject.
	if sub := ExtractRuleCandidate("In this report, always round totals."); sub != "" {
		t.Fatalf("expected non-boundary scope substring ('in this report') to be rejected, got %q", sub)
	}
}

func TestAutoADRCrashRecoveryNeverAdoptsUserEditedPostHash(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	adrPath := filepath.Join(root, "docs", "adr", "0003-cache.md")
	if err := os.MkdirAll(filepath.Dir(adrPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adrPath, []byte("---\nstatus: accepted\ntitle: Cache Policy\n---\n# ADR-003\n\nUse bounded LRU.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	res1, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0003-cache.md"},
	}}, cfg)
	if err != nil || len(res1.Written) != 1 {
		t.Fatalf("commit 1 failed: %+v err=%v", res1, err)
	}
	adr1Rel := res1.Written[0]

	if err := os.WriteFile(adrPath, []byte("---\nstatus: accepted\ntitle: Cache Policy\n---\n# ADR-003\n\nUse bounded LRU with 64 MiB cap.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s2", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0003-cache.md"},
	}}, cfg)
	if err != nil || len(res2.Written) != 1 {
		t.Fatalf("commit 2 failed: %+v err=%v", res2, err)
	}
	adr2Rel := res2.Written[0]

	// Simulate a crash right BEFORE final journal commit by moving Entries[1] back into Pending,
	// then simulate a user editing ADR-1 on disk after the crash.
	j, err := loadJournal(stateDir)
	if err != nil || len(j.Entries) < 2 {
		t.Fatalf("loadJournal: %+v err=%v", j, err)
	}
	last := j.Entries[len(j.Entries)-1]
	j.Entries = j.Entries[:len(j.Entries)-1]
	delete(j.WrittenKeys, last.IdempotencyKey)
	j.Pending = &last
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatal(err)
	}
	adr1Abs := filepath.Join(root, filepath.FromSlash(adr1Rel))
	cur1, err := os.ReadFile(adr1Abs)
	if err != nil {
		t.Fatal(err)
	}
	userNote := "\nManual user post-crash annotation.\n"
	if err := os.WriteFile(adr1Abs, append(cur1, []byte(userNote)...), 0o644); err != nil {
		t.Fatal(err)
	}

	// UndoLastAuto reconciles Pending first: it MUST NOT adopt the user-edited SHA as trusted PostSHA256,
	// so undo MUST refuse cleanly and preserve BOTH ADR-1 (with userNote) and ADR-2!
	if _, err := UndoLastAuto(root, stateDir); err == nil {
		t.Fatal("expected UndoLastAuto to refuse when superseded ADR-1 was manually edited after crash")
	}
	after1, err := os.ReadFile(adr1Abs)
	if err != nil || !strings.Contains(string(after1), "Manual user post-crash annotation.") {
		t.Fatalf("user post-crash edit on ADR-1 was clobbered: %q (err=%v)", string(after1), err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(adr2Rel))); err != nil {
		t.Fatalf("ADR-2 was deleted despite refused undo: %v", err)
	}
}

func TestSupersedeCheckedAtRefusesConcurrentPreEditAndRuleUndoPreservesPerm(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	// 1. SupersedeCheckedAt refuses when expectedPreSHA does not match current file on disk.
	rel1, id1, _, err := WriteRecordWithStatus(root, schema.MemoryRecordV2{Kind: "decision", Title: "Old Dec"}, "Old body.")
	if err != nil {
		t.Fatal(err)
	}
	_, id2, _, err := WriteRecordWithStatus(root, schema.MemoryRecordV2{Kind: "decision", Title: "New Dec"}, "New body.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SupersedeCheckedAt(root, id1, id2, "2026-01-01T00:00:00Z", strings.Repeat("0", 64)); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on stale expectedPreSHA, got %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel1))); strings.Contains(string(b), "status: superseded") {
		t.Fatalf("SupersedeCheckedAt mutated record despite precondition mismatch")
	}

	// 2. Auto rule undo preserves existing 0600 permissions on .brain/memory/rules.md (POSIX).
	res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-rule", EventType: "user_prompt", MessageRole: "user",
		Prompt: "Rule: In this repo, always validate checksums before swap.",
	}}, cfg)
	if err != nil || len(res.Written) != 1 {
		t.Fatalf("auto rule write failed: res=%+v err=%v", res, err)
	}
	rulesAbs := filepath.Join(root, ".brain", "memory", "rules.md")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(rulesAbs, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := UndoLastAuto(root, stateDir); err != nil {
		t.Fatalf("UndoLastAuto rule: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(rulesAbs)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected rules.md to preserve 0600 perm on rule undo, got %o", fi.Mode().Perm())
		}
	}
}

func TestAutoADRRedactsMarkdownTablePasswordInSummary(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	adrPath := filepath.Join(root, "docs", "adr", "0004-db.md")
	if err := os.MkdirAll(filepath.Dir(adrPath), 0o755); err != nil {
		t.Fatal(err)
	}
	adrContent := "---\nstatus: accepted\ntitle: DB Auth Table\n---\n# ADR-004\n\n| Service | Password | Timeout |\n| --- | --- | --- |\n| AuthDB | ADRTableLeakSecret99 | 15 s |\n"
	if err := os.WriteFile(adrPath, []byte(adrContent), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"
	res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-tbl", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0004-db.md"},
	}}, cfg)
	if err != nil || len(res.Written) != 1 {
		t.Fatalf("ProcessSessionEvents: res=%+v err=%v", res, err)
	}
	written, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(res.Written[0])))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(written), "ADRTableLeakSecret99") {
		t.Fatalf("auto ADR copied unredacted Markdown table Password column into memory: %s", string(written))
	}
}

func TestRuleUndoCrashRecoveryDoesNotDeleteEarlierRule(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	// Commit Rule A and Rule B.
	if res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-r1", EventType: "user_prompt", MessageRole: "user",
		Prompt: "Rule: In this repo, always keep RuleAlphaOne intact.",
	}}, cfg); err != nil || len(res.Written) != 1 {
		t.Fatalf("commit rule A: %+v err=%v", res, err)
	}
	if res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-r2", EventType: "user_prompt", MessageRole: "user",
		Prompt: "Rule: In this repo, always verify RuleBetaTwo before merge.",
	}}, cfg); err != nil || len(res.Written) != 1 {
		t.Fatalf("commit rule B: %+v err=%v", res, err)
	}

	// Simulate crash AFTER persisting PendingUndo for Rule B and removing Rule B from rules.md,
	// BEFORE popping Rule B from journal.Entries!
	j, err := loadJournal(stateDir)
	if err != nil || len(j.Entries) != 2 {
		t.Fatalf("loadJournal: %+v err=%v", j, err)
	}
	ruleB := j.Entries[1]
	j.PendingUndo = &ruleB
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatal(err)
	}
	rulesAbs := filepath.Join(root, ".brain", "memory", "rules.md")
	if _, err := undoAutoRule(root, rulesAbs, ruleB); err != nil {
		t.Fatalf("simulate pre-crash rule B removal: %v", err)
	}

	// Next UndoLastAuto MUST complete PendingUndo for Rule B ONLY and preserve Rule A!
	if _, err := UndoLastAuto(root, stateDir); err != nil {
		t.Fatalf("UndoLastAuto after rule crash: %v", err)
	}
	after, err := os.ReadFile(rulesAbs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), "RuleAlphaOne") {
		t.Fatalf("crash-recovery undo erroneously deleted earlier Rule A! rules.md:\n%s", string(after))
	}
	if strings.Contains(string(after), "RuleBetaTwo") {
		t.Fatalf("Rule B still present after pending undo: %s", string(after))
	}

	// Also verify: if a rule's end marker is corrupted/unclosed in rules.md, UndoLastAuto MUST refuse
	// cleanly instead of treating it as absent and advancing to delete an earlier valid rule.
	if res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-r3", EventType: "user_prompt", MessageRole: "user",
		Prompt: "Rule: In this repo, always validate RuleGammaThree on commit.",
	}}, cfg); err != nil || len(res.Written) != 1 {
		t.Fatalf("commit rule C: %+v err=%v", res, err)
	}
	curRules, err := os.ReadFile(rulesAbs)
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.LastIndex(string(curRules), "<!-- kn-rule:end -->")
	if idx < 0 {
		t.Fatalf("expected closing rule marker in rules.md")
	}
	if err := os.WriteFile(rulesAbs, []byte(string(curRules)[:idx]), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := UndoLastAuto(root, stateDir); err == nil {
		t.Fatal("expected UndoLastAuto to refuse on corrupted/unclosed rule block instead of deleting Rule A")
	}
	// Also verify durable pending_undo recovery refuses on the exact same corrupted rule block (never drops journal entry).
	j2, err := loadJournal(stateDir)
	if err != nil || len(j2.Entries) < 2 {
		t.Fatalf("loadJournal after refused corrupt undo: %+v err=%v", j2, err)
	}
	corruptEntry := j2.Entries[len(j2.Entries)-1]
	j2.PendingUndo = &corruptEntry
	if err := saveJournal(stateDir, j2); err != nil {
		t.Fatal(err)
	}
	if _, err := UndoLastAuto(root, stateDir); err == nil {
		t.Fatal("expected pending_undo recovery to refuse on corrupted/unclosed rule block instead of dropping journal entry")
	}
	stillRules, _ := os.ReadFile(rulesAbs)
	if !strings.Contains(string(stillRules), "RuleAlphaOne") {
		t.Fatalf("corrupted Rule C undo erroneously deleted earlier Rule A! rules.md:\n%s", string(stillRules))
	}
}

func TestExecuteDurableUndoValidatesTargetBeforeRestoringPriorADRs(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	priorRel := ".brain/memory/decisions/prior-adr.md"
	newRel := ".brain/memory/decisions/new-adr.md"
	priorPre := "---\nschema_version: 2\nid: dec-prior\nkind: decision\ntitle: Prior ADR\nstatus: active\nautonomy: auto\n---\nPrior.\n"
	priorPost := "---\nschema_version: 2\nid: dec-prior\nkind: decision\ntitle: Prior ADR\nstatus: superseded\nsuperseded_by: dec-new\nautonomy: auto\n---\nPrior.\n"
	newOrig := "---\nschema_version: 2\nid: dec-new\nkind: decision\ntitle: New ADR\nstatus: active\nautonomy: auto\n---\nNew.\n"
	newModified := "---\nschema_version: 2\nid: dec-new\nkind: decision\ntitle: New ADR\nstatus: superseded\nsuperseded_by: dec-v3\nautonomy: auto\n---\nNew.\n"

	if err := os.MkdirAll(filepath.Join(root, ".brain", "memory", "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	priorAbs := filepath.Join(root, filepath.FromSlash(priorRel))
	newAbs := filepath.Join(root, filepath.FromSlash(newRel))
	if err := os.WriteFile(priorAbs, []byte(priorPost), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate concurrent `kn supersede` having modified new-adr.md.
	if err := os.WriteFile(newAbs, []byte(newModified), 0o644); err != nil {
		t.Fatal(err)
	}
	entry := journalEntry{
		Kind:           "decision",
		RecordID:       "dec-new",
		RelPath:        newRel,
		IdempotencyKey: "k-new",
		ContentSHA256:  sha256Hex(newOrig),
		Superseded: []supersededSnapshot{{
			RecordID:   "dec-prior",
			RelPath:    priorRel,
			PreRaw:     []byte(priorPre),
			PreSHA256:  sha256Hex(priorPre),
			PostSHA256: sha256Hex(priorPost),
		}},
	}
	j := autoJournal{Entries: []journalEntry{entry}, WrittenKeys: map[string]string{"k-new": newRel}, SessionCounts: map[string]int{}}
	if _, err := executeDurableUndo(root, stateDir, &j, entry); err == nil {
		t.Fatal("expected executeDurableUndo to refuse when new ADR was modified")
	}
	// Critical invariant (Sol P1-3): prior-adr.md MUST NOT have been prematurely restored!
	afterPrior, err := os.ReadFile(priorAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterPrior) != priorPost {
		t.Fatalf("executeDurableUndo mutated prior ADR before verifying target ADR hash!\ngot:\n%s\nwant:\n%s", string(afterPrior), priorPost)
	}

	// Sol Tur-15 P1-2: if PendingUndo was persisted right before crash (zero prior ADRs restored yet)
	// and a subsequent `kn supersede` modified new-adr.md, reconcilePendingUndo MUST abort and clear
	// the obsolete PendingUndo so queued syncs are never deadlocked, while preserving all files and entries.
	j.PendingUndo = &entry
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilePendingUndo(root, stateDir, &j); err != nil {
		t.Fatalf("expected reconcilePendingUndo to clear obsolete unstarted PendingUndo without deadlocking, got: %v", err)
	}
	if j.PendingUndo != nil {
		t.Fatalf("expected PendingUndo cleared after aborting unstarted superseded undo, got %+v", j.PendingUndo)
	}
	reloaded, err := loadJournal(stateDir)
	if err != nil || reloaded.PendingUndo != nil || len(reloaded.Entries) != 1 {
		t.Fatalf("expected persisted cleared PendingUndo with preserved Entries, got %+v err=%v", reloaded, err)
	}
	if afterNew, _ := os.ReadFile(newAbs); string(afterNew) != newModified {
		t.Fatalf("reconcilePendingUndo altered superseded new-adr.md: %s", string(afterNew))
	}

	// Sol Tur-16 P1-2: if target ADR stayed unchanged while a prior superseded ADR was modified
	// (zero prior ADRs restored to PreSHA256), BOTH reconcilePendingUndo AND UndoLastAuto must
	// clear the obsolete unstarted PendingUndo without deadlocking future syncs.
	if err := os.WriteFile(newAbs, []byte(newOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	priorOther := "---\nschema_version: 2\nid: dec-prior\nkind: decision\ntitle: Prior ADR\nstatus: superseded\nsuperseded_by: dec-v4\nautonomy: auto\n---\nPrior.\n"
	if err := os.WriteFile(priorAbs, []byte(priorOther), 0o644); err != nil {
		t.Fatal(err)
	}
	j.PendingUndo = &entry
	if err := saveJournal(stateDir, j); err != nil {
		t.Fatal(err)
	}
	if _, err := UndoLastAuto(root, stateDir); err == nil {
		t.Fatal("expected UndoLastAuto to refuse when prior superseded ADR was modified")
	}
	reloaded2, err := loadJournal(stateDir)
	if err != nil || reloaded2.PendingUndo != nil {
		t.Fatalf("expected UndoLastAuto to clear obsolete unstarted PendingUndo after prior ADR modification, got %+v err=%v", reloaded2, err)
	}
	if err := os.WriteFile(priorAbs, []byte(priorOther), 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded2.PendingUndo = &entry
	if err := saveJournal(stateDir, reloaded2); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilePendingUndo(root, stateDir, &reloaded2); err != nil {
		t.Fatalf("expected reconcilePendingUndo to clear obsolete unstarted PendingUndo when prior ADR was modified, got: %v", err)
	}
	if reloaded2.PendingUndo != nil {
		t.Fatalf("expected PendingUndo cleared, got %+v", reloaded2.PendingUndo)
	}
	// Sol Tur-17 P1-2: if prior ADR was deleted/moved after crash while target still exists,
	// reconcilePendingUndo MUST also clear the obsolete unstarted PendingUndo so queued syncs never deadlock.
	if err := os.Remove(priorAbs); err != nil {
		t.Fatal(err)
	}
	reloaded2.PendingUndo = &entry
	if err := saveJournal(stateDir, reloaded2); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilePendingUndo(root, stateDir, &reloaded2); err != nil {
		t.Fatalf("expected reconcilePendingUndo to clear obsolete PendingUndo when prior ADR was deleted, got: %v", err)
	}
	if reloaded2.PendingUndo != nil {
		t.Fatalf("expected PendingUndo cleared after prior ADR deletion, got %+v", reloaded2.PendingUndo)
	}
	// Sol Tur-18 P1-2: if BOTH new ADR and prior ADR are missing when PendingUndo is reconciled,
	// reconcilePendingUndo MUST still clear PendingUndo so queued syncs never deadlock.
	if err := os.Remove(newAbs); err != nil {
		t.Fatal(err)
	}
	reloaded2.PendingUndo = &entry
	if err := saveJournal(stateDir, reloaded2); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilePendingUndo(root, stateDir, &reloaded2); err != nil {
		t.Fatalf("expected reconcilePendingUndo to clear PendingUndo when both target and prior ADR are absent, got: %v", err)
	}
	if reloaded2.PendingUndo != nil {
		t.Fatalf("expected PendingUndo cleared when target and prior ADR are absent, got %+v", reloaded2.PendingUndo)
	}
	// Sol Tur-18 P1-3: if new ADR landed before crash and prior ADR was deleted/moved before
	// reconcilePendingAutoJournal runs, reconciliation MUST complete and clear Pending without deadlocking sync.
	if err := os.WriteFile(newAbs, []byte(newOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	jPend := autoJournal{
		WrittenKeys:   map[string]string{},
		SessionCounts: map[string]int{},
		Pending: &journalEntry{
			Kind:           "decision",
			RecordID:       "dec-new",
			RelPath:        newRel,
			IdempotencyKey: "k-pend-missing-prior",
			ContentSHA256:  sha256Hex(newOrig),
			Superseded:     entry.Superseded,
		},
	}
	recsLoaded := []StoredRecord{{
		RelPath: newRel,
		Record: schema.MemoryRecordV2{
			ID: "dec-new", Kind: "decision", Autonomy: "auto", IdempotencyKey: "k-pend-missing-prior",
		},
	}}
	if _, err := reconcilePendingAutoJournal(root, stateDir, &jPend, recsLoaded); err != nil {
		t.Fatalf("expected reconcilePendingAutoJournal to complete when prior ADR was deleted after crash, got: %v", err)
	}
	if jPend.Pending != nil || len(jPend.Entries) != 1 {
		t.Fatalf("expected Pending promoted cleanly with 1 entry, got pending=%+v entries=%d", jPend.Pending, len(jPend.Entries))
	}
	// Sol Tur-19 P1-2: if new ADR NEVER landed before crash and prior ADR was edited afterwards,
	// reconcilePendingAutoJournal MUST preserve the user edit AND clear Pending without deadlocking sync.
	userEditedPrior := priorPost + "\n<!-- user edit -->\n"
	if err := os.WriteFile(priorAbs, []byte(userEditedPrior), 0o644); err != nil {
		t.Fatal(err)
	}
	jNotLanded := autoJournal{
		WrittenKeys:   map[string]string{},
		SessionCounts: map[string]int{},
		Pending: &journalEntry{
			Kind:           "decision",
			RecordID:       "dec-never-landed",
			RelPath:        ".brain/memory/decisions/never.md",
			IdempotencyKey: "k-never-landed",
			Superseded:     entry.Superseded,
		},
	}
	if _, err := reconcilePendingAutoJournal(root, stateDir, &jNotLanded, nil); err != nil {
		t.Fatalf("expected !landed reconcile to preserve edited prior ADR and clear Pending, got: %v", err)
	}
	if jNotLanded.Pending != nil {
		t.Fatalf("expected !landed Pending cleared, got %+v", jNotLanded.Pending)
	}
	if gotPrior, _ := os.ReadFile(priorAbs); string(gotPrior) != userEditedPrior {
		t.Fatalf("!landed reconcile clobbered user-edited prior ADR: %s", string(gotPrior))
	}
	// Sol Tur-19 P1-3: if crash occurred AFTER prior ADR was restored to PreSHA256 and BEFORE new ADR
	// was deleted, and user subsequently edited new ADR, reconcilePendingUndo MUST preserve BOTH files
	// AND clear PendingUndo instead of permanently deadlocking queued syncs.
	if err := os.WriteFile(priorAbs, []byte(priorPre), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newAbs, []byte(newModified), 0o644); err != nil {
		t.Fatal(err)
	}
	jPartial := autoJournal{
		Entries:       []journalEntry{entry},
		WrittenKeys:   map[string]string{"k-new": newRel},
		SessionCounts: map[string]int{},
		PendingUndo:   &entry,
	}
	if err := saveJournal(stateDir, jPartial); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilePendingUndo(root, stateDir, &jPartial); err != nil {
		t.Fatalf("expected partial-undo reconcile to clear unrecoverable PendingUndo without deadlocking, got: %v", err)
	}
	if jPartial.PendingUndo != nil {
		t.Fatalf("expected partial-undo PendingUndo cleared, got %+v", jPartial.PendingUndo)
	}
	if gotPrior, _ := os.ReadFile(priorAbs); string(gotPrior) != priorPre {
		t.Fatalf("partial-undo reconcile altered restored prior ADR: %s", string(gotPrior))
	}
	if gotNew, _ := os.ReadFile(newAbs); string(gotNew) != newModified {
		t.Fatalf("partial-undo reconcile altered user-edited new ADR: %s", string(gotNew))
	}

	// Sol Tur-20 P1-2 & P1-3:
	// (a) !landed reconcile MUST restore matching PostSHA256 prior ADR under memory.lock + WriteFileAtomicIfMatch
	//     and report restored paths via ProcessSessionEvents.Touched.
	// (b) reconcilePendingUndo completing a real undo MUST report both restored prior ADR and removed target ADR
	//     via ProcessSessionEvents.Touched so incremental SyncPaths never leaves index.sqlite3 stale.
	if err := os.WriteFile(priorAbs, []byte(priorPost), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(newAbs)
	jRollback := autoJournal{
		WrittenKeys:   map[string]string{},
		SessionCounts: map[string]int{},
		Pending: &journalEntry{
			Kind:           "decision",
			RecordID:       "dec-never-landed-2",
			RelPath:        ".brain/memory/decisions/never2.md",
			IdempotencyKey: "k-never-landed-2",
			Superseded:     entry.Superseded,
		},
	}
	if err := saveJournal(stateDir, jRollback); err != nil {
		t.Fatal(err)
	}
	resRB, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{EventType: "post_tool_use", SessionID: "s1", ToolName: "Edit"}}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents !landed rollback: %v", err)
	}
	if gotPrior, _ := os.ReadFile(priorAbs); string(gotPrior) != priorPre {
		t.Fatalf("expected !landed rollback to restore prior ADR, got:\n%s", string(gotPrior))
	}
	if !slices.Contains(resRB.Touched, priorRel) {
		t.Fatalf("expected !landed rollback path %q in ProcessResult.Touched, got %v", priorRel, resRB.Touched)
	}

	if err := os.WriteFile(priorAbs, []byte(priorPost), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newAbs, []byte(newOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	jUndoOK := autoJournal{
		Entries:       []journalEntry{entry},
		WrittenKeys:   map[string]string{"k-new": newRel},
		SessionCounts: map[string]int{},
		PendingUndo:   &entry,
	}
	if err := saveJournal(stateDir, jUndoOK); err != nil {
		t.Fatal(err)
	}
	resUndo, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{EventType: "post_tool_use", SessionID: "s1", ToolName: "Edit"}}, schema.DefaultConfig())
	if err != nil {
		t.Fatalf("ProcessSessionEvents PendingUndo completion: %v", err)
	}
	if !slices.Contains(resUndo.Touched, priorRel) || !slices.Contains(resUndo.Touched, newRel) {
		t.Fatalf("expected PendingUndo completion to report both %q and %q in ProcessResult.Touched, got %v", priorRel, newRel, resUndo.Touched)
	}

	// Sol Tur-21 P1-2: if executeDurableUndoLocked fails AFTER Step 1/Step 2 mutated files
	// (e.g. Step 3 saveJournal fails), it MUST still return all already-mutated paths in affected.
	if err := os.WriteFile(priorAbs, []byte(priorPost), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newAbs, []byte(newOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	badStateFile := filepath.Join(testutil.TempDir(t), "not-a-dir")
	if err := os.WriteFile(badStateFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	jPartialFail := autoJournal{
		Entries:       []journalEntry{entry},
		WrittenKeys:   map[string]string{"k-new": newRel},
		SessionCounts: map[string]int{},
		PendingUndo:   &entry,
	}
	partialAffected, partialErr := executeDurableUndo(root, badStateFile, &jPartialFail, entry)
	if partialErr == nil {
		t.Fatal("expected executeDurableUndo to fail when saveJournal targets a non-directory stateDir")
	}
	if !slices.Contains(partialAffected, priorRel) || !slices.Contains(partialAffected, newRel) {
		t.Fatalf("expected partial undo failure to still report mutated paths %q and %q, got %v", priorRel, newRel, partialAffected)
	}

	// Sol Tur-21 P1-3: replaying an already-journaled event (e.g. crash between auto-journal commit
	// and index sync) MUST surface both the written ADR and its superseded prior ADR in res.Touched
	// even when skipped as duplicate_idempotency_key.
	replayRoot := testutil.TempDir(t)
	replayState := testutil.TempDir(t)
	adrSrc := filepath.Join(replayRoot, "docs", "adr", "0009-retry.md")
	if err := os.MkdirAll(filepath.Dir(adrSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adrSrc, []byte("---\nstatus: accepted\ntitle: Retry Policy\n---\n# ADR-009\n\nUse 3 retries.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgAuto := schema.DefaultConfig()
	cfgAuto.Autonomy = "auto"
	ev1 := []schema.EventV2{{SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0009-retry.md"}}}
	r1, err := ProcessSessionEvents(replayRoot, replayState, ev1, cfgAuto)
	if err != nil || len(r1.Written) != 1 {
		t.Fatalf("replay setup 1 failed: %+v err=%v", r1, err)
	}
	if err := os.WriteFile(adrSrc, []byte("---\nstatus: accepted\ntitle: Retry Policy\n---\n# ADR-009\n\nUse 5 retries with jitter.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev2 := []schema.EventV2{{SessionID: "s2", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0009-retry.md"}}}
	r2, err := ProcessSessionEvents(replayRoot, replayState, ev2, cfgAuto)
	if err != nil || len(r2.Written) != 1 {
		t.Fatalf("replay setup 2 failed: %+v err=%v", r2, err)
	}
	r2Replay, err := ProcessSessionEvents(replayRoot, replayState, ev2, cfgAuto)
	if err != nil {
		t.Fatalf("replay ProcessSessionEvents failed: %v", err)
	}
	if len(r2Replay.Written) != 0 {
		t.Fatalf("expected duplicate replay to write 0 records, got %v", r2Replay.Written)
	}
	if !slices.Contains(r2Replay.Touched, r2.Written[0]) || !slices.Contains(r2Replay.Touched, r1.Written[0]) {
		t.Fatalf("expected duplicate replay to surface both %q and superseded %q in Touched, got %v", r2.Written[0], r1.Written[0], r2Replay.Touched)
	}

	// Sol Tur-22 P1-2: auto-journal.json monotonic Revision prevents ABA hash collision when
	// UndoLastAuto restores Entries/WrittenKeys/SessionCounts to a previous logical state.
	abaRoot := testutil.TempDir(t)
	abaState := testutil.TempDir(t)
	abaADR := filepath.Join(abaRoot, "docs", "adr", "0010-aba.md")
	if err := os.MkdirAll(filepath.Dir(abaADR), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abaADR, []byte("---\nstatus: accepted\ntitle: ABA Guard\n---\n# ADR-010\n\nVersion 1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProcessSessionEvents(abaRoot, abaState, []schema.EventV2{{SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0010-aba.md"}}}, cfgAuto); err != nil {
		t.Fatalf("aba commit 1: %v", err)
	}
	rawBefore, err := os.ReadFile(filepath.Join(abaState, "auto-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	jBefore, err := loadJournal(abaState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abaADR, []byte("---\nstatus: accepted\ntitle: ABA Guard\n---\n# ADR-010\n\nVersion 2.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProcessSessionEvents(abaRoot, abaState, []schema.EventV2{{SessionID: "s1", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0010-aba.md"}}}, cfgAuto); err != nil {
		t.Fatalf("aba commit 2: %v", err)
	}
	if _, _, err := UndoLastAutoWithPaths(abaRoot, abaState); err != nil {
		t.Fatalf("aba undo 2: %v", err)
	}
	rawAfter, err := os.ReadFile(filepath.Join(abaState, "auto-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	jAfter, err := loadJournal(abaState)
	if err != nil {
		t.Fatal(err)
	}
	if jAfter.Revision <= jBefore.Revision || sha256Hex(string(rawAfter)) == sha256Hex(string(rawBefore)) {
		t.Fatalf("expected strictly monotonic Revision and distinct auto-journal.json digest after write+undo (before rev=%d, after rev=%d)", jBefore.Revision, jAfter.Revision)
	}
}

func TestAutoADRPreservesSourceEvidenceAndRedactsYAMLTitleTable(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs", "adr"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcCore := []byte("package src\nconst CoreTimeout = 50\n")
	if err := os.WriteFile(filepath.Join(root, "src", "core.go"), srcCore, 0o644); err != nil {
		t.Fatal(err)
	}
	pinnedSHA := sha256Hex(string(srcCore))
	adrRel := "docs/adr/0011-safe-frontmatter.md"
	adrContent := "---\n" +
		"status: accepted\n" +
		"title: >\n" +
		"  User | Password\n" +
		"  --- | ---\n" +
		"  admin | DeskLamp\n" +
		"evidence:\n" +
		"  - src/core.go\n" +
		"evidence_hashes:\n" +
		"  src/core.go: " + pinnedSHA + "\n" +
		"---\n# ADR-011\n\nPreserve pinned evidence.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(adrRel)), []byte(adrContent), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := schema.DefaultConfig()
	cfg.Autonomy = "auto"

	res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-safe", EventType: "post_tool_use", ChangedPaths: []string{adrRel},
	}}, cfg)
	if err != nil || len(res.Written) != 1 {
		t.Fatalf("expected auto ADR write, got res=%+v err=%v", res, err)
	}
	writtenRel := res.Written[0]
	if strings.Contains(strings.ToLower(writtenRel), "desklamp") {
		t.Fatalf("YAML title table secret leaked into generated decision filename: %q", writtenRel)
	}
	rawRec, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(writtenRel)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawRec), "DeskLamp") {
		t.Fatalf("YAML title table secret leaked into generated decision record: %s", string(rawRec))
	}
	recs, err := LoadRecords(root)
	if err != nil || len(recs) != 1 {
		t.Fatalf("LoadRecords: len=%d err=%v", len(recs), err)
	}
	gotRec := recs[0].Record
	if gotRec.EvidenceHashes["src/core.go"] != pinnedSHA {
		t.Fatalf("source ADR pinned evidence hash for src/core.go was dropped: %+v", gotRec.EvidenceHashes)
	}
	if gotRec.EvidenceHashes[adrRel] == "" {
		t.Fatalf("expected ADR self evidence hash preserved alongside source evidence: %+v", gotRec.EvidenceHashes)
	}

	// Malformed evidence_hashes in source ADR must fail closed (skipped, never auto-promoted).
	badRel := "docs/adr/0012-bad-evidence.md"
	badContent := "---\nstatus: accepted\ntitle: Bad Evidence ADR\nevidence_hashes: not-a-map\n---\n# ADR-012\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(badRel)), []byte(badContent), 0o644); err != nil {
		t.Fatal(err)
	}
	badRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-bad", EventType: "post_tool_use", ChangedPaths: []string{badRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("ProcessSessionEvents bad ADR: %v", err)
	}
	if len(badRes.Written) != 0 {
		t.Fatalf("expected malformed-evidence ADR to be skipped, got written=%+v", badRes.Written)
	}

	// P1-22D: Updating a multi-evidence ADR MUST supersede the prior active auto-decision!
	adrContentV2 := strings.Replace(adrContent, "Preserve pinned evidence.", "Preserve pinned evidence v2.", 1)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(adrRel)), []byte(adrContentV2), 0o644); err != nil {
		t.Fatal(err)
	}
	resV2, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-safe-v2", EventType: "post_tool_use", ChangedPaths: []string{adrRel},
	}}, cfg)
	if err != nil || len(resV2.Written) != 1 {
		t.Fatalf("expected multi-evidence ADR v2 write, got res=%+v err=%v", resV2, err)
	}
	allRecs, err := LoadRecords(root)
	if err != nil || len(allRecs) != 2 {
		t.Fatalf("expected 2 records after multi-evidence ADR update, got len=%d err=%v", len(allRecs), err)
	}
	activeCount, supersededCount := 0, 0
	for _, r := range allRecs {
		switch r.Record.Status {
		case "active":
			activeCount++
		case "superseded":
			supersededCount++
		}
	}
	if activeCount != 1 || supersededCount != 1 {
		t.Fatalf("expected 1 active + 1 superseded after multi-evidence ADR update, got active=%d superseded=%d", activeCount, supersededCount)
	}

	// P1-23B: Reverting ADR back to V1 (V1 -> V2 -> V1) MUST write a fresh active V1 decision
	// and supersede V2 instead of silently skipping on V1's old idempotency key; a subsequent
	// replay of V1 must then be idempotent (0 new writes).
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(adrRel)), []byte(adrContent), 0o644); err != nil {
		t.Fatal(err)
	}
	resRev, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-safe-rev", EventType: "post_tool_use", ChangedPaths: []string{adrRel},
	}}, cfg)
	if err != nil || len(resRev.Written) != 1 {
		t.Fatalf("P1-23B: expected V1->V2->V1 revert to write fresh active V1 decision, got res=%+v err=%v", resRev, err)
	}
	afterRev, err := LoadRecords(root)
	if err != nil || len(afterRev) != 3 {
		t.Fatalf("P1-23B: expected 3 records after V1->V2->V1 revert, got len=%d err=%v", len(afterRev), err)
	}
	revActive, revSup := 0, 0
	var activeBody string
	for _, r := range afterRev {
		switch r.Record.Status {
		case "active":
			revActive++
			activeBody = r.Body
		case "superseded":
			revSup++
		}
	}
	if revActive != 1 || revSup != 2 || strings.Contains(activeBody, "evidence v2.") {
		t.Fatalf("P1-23B: expected 1 active V1 + 2 superseded after revert, got active=%d superseded=%d body=%q", revActive, revSup, activeBody)
	}
	resRevReplay, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-adr-safe-rev-replay", EventType: "post_tool_use", ChangedPaths: []string{adrRel},
	}}, cfg)
	if err != nil || len(resRevReplay.Written) != 0 {
		t.Fatalf("P1-23B: replay of reverted V1 must be idempotent, got res=%+v err=%v", resRevReplay, err)
	}

	// P1-22B: UTF-8 BOM frontmatter with invalid evidence and unclosed frontmatter on an adr-*.md
	// filename MUST NOT fall through to frontmatter-less MADR parsing.
	bomRel := "docs/adr/adr-013-bom-bad.md"
	bomContent := "\xef\xbb\xbf---\nstatus: accepted\ntitle: BOM Bad\nevidence_hashes: invalid\n---\n# ADR-013\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(bomRel)), []byte(bomContent), 0o644); err != nil {
		t.Fatal(err)
	}
	unclosedRel := "docs/adr/adr-014-unclosed.md"
	unclosedContent := "---\nstatus: accepted\ntitle: Unclosed Bad\nevidence_hashes: invalid\n# ADR-014\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(unclosedRel)), []byte(unclosedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{bomRel, unclosedRel} {
		r, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
			SessionID: "s-bom-" + rel, EventType: "post_tool_use", ChangedPaths: []string{rel},
		}}, cfg)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if len(r.Written) != 0 {
			t.Fatalf("%s: expected BOM/unclosed bad frontmatter ADR to fail closed, got written=%+v", rel, r.Written)
		}
	}

	// P1-22C: Partial evidence_hashes in source ADR (2 paths in evidence, only 1 in evidence_hashes)
	// MUST fail closed instead of auto-filling the missing hash during WriteRecordWithDigest.
	if err := os.WriteFile(filepath.Join(root, "src", "extra.go"), []byte("package src\nconst Extra = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	partialRel := "docs/adr/adr-015-partial-ev.md"
	partialContent := "---\nstatus: accepted\ntitle: Partial Hash ADR\nevidence:\n  - src/core.go\n  - src/extra.go\nevidence_hashes:\n  src/core.go: " + pinnedSHA + "\n---\n# ADR-015\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(partialRel)), []byte(partialContent), 0o644); err != nil {
		t.Fatal(err)
	}
	partialRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-partial", EventType: "post_tool_use", ChangedPaths: []string{partialRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("partial ADR: %v", err)
	}
	if len(partialRes.Written) != 0 {
		t.Fatalf("expected partial-hash source ADR to be rejected without auto-filling missing hash, got written=%+v", partialRes.Written)
	}

	// P1-24B: MADR containing `status: accepted` inside a fenced code block BEFORE
	// real `## Status\n\n[Superseded](ADR-999.md)` MUST NOT be promoted as active.
	fencedRel := "docs/adr/adr-016-fenced-status.md"
	fencedContent := "# ADR-016 Example\n\n```yaml\nstatus: accepted\n```\n\n## Status\n\n[Superseded](ADR-999.md)\n\n## Decision\n\nOld plan.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(fencedRel)), []byte(fencedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	fencedRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-fenced-madr", EventType: "post_tool_use", ChangedPaths: []string{fencedRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("fenced MADR: %v", err)
	}
	if len(fencedRes.Written) != 0 {
		t.Fatalf("P1-24B: fenced `status: accepted` before `## Status [Superseded]` must not auto-write active ADR, got written=%+v", fencedRes.Written)
	}

	// Tur-25 P1-24B: 4-space indented code block `    Accepted` inside `## Status` BEFORE
	// real `[Superseded](ADR-999.md)` must be skipped (never promoted as active).
	indentedRel := "docs/adr/adr-017-indented-status.md"
	indentedContent := "# ADR-017 Indented\n\n## Status\n\n    Accepted\n\n[Superseded](ADR-999.md)\n\n## Decision\n\nRetired.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(indentedRel)), []byte(indentedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	indentedRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-indented-madr", EventType: "post_tool_use", ChangedPaths: []string{indentedRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("indented MADR: %v", err)
	}
	if len(indentedRes.Written) != 0 {
		t.Fatalf("Tur-25 P1-24B: indented code `Accepted` under `## Status` must not shadow `[Superseded]`, got written=%+v", indentedRes.Written)
	}

	// Tur-26 P1-25B: Space+tab (` \tAccepted`, 4 tab-expanded columns) and indented HTML comment
	// closer (`    -->`) inside `## Status` must follow CommonMark §2.2/§4.4/§4.6 rules.
	spaceTabRel := "docs/adr/adr-018-spacetab-comment.md"
	spaceTabContent := "# ADR-018 SpaceTab\n\n## Status\n\n \tAccepted\n\n<!--\nStatus: Accepted\n    -->\n\n[Superseded](ADR-999.md)\n\n## Decision\n\nRetired.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(spaceTabRel)), []byte(spaceTabContent), 0o644); err != nil {
		t.Fatal(err)
	}
	spaceTabRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-spacetab-madr", EventType: "post_tool_use", ChangedPaths: []string{spaceTabRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("space+tab MADR: %v", err)
	}
	if len(spaceTabRes.Written) != 0 {
		t.Fatalf("Tur-26 P1-25B: ` \\tAccepted` and indented `-->` under `## Status` must not promote `[Superseded]` ADR, got written=%+v", spaceTabRes.Written)
	}

	// Tur-27 P1-25B: Line-1 4-space indented code block (`    Status: Accepted`) MUST preserve
	// its leading indentation through redactADRMarkdown so it never shadows `## Status\n\nStatus: [Superseded]`.
	line1IndentRel := "docs/adr/adr-019-line1-indent.md"
	line1IndentContent := "    Status: Accepted\n\n## Status\n\nStatus: [Superseded](ADR-999.md)\n\n## Decision\n\nRetired.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(line1IndentRel)), []byte(line1IndentContent), 0o644); err != nil {
		t.Fatal(err)
	}
	line1Res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-line1-indent-madr", EventType: "post_tool_use", ChangedPaths: []string{line1IndentRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("line1-indent MADR: %v", err)
	}
	if len(line1Res.Written) != 0 {
		t.Fatalf("Tur-27 P1-25B: line-1 `    Status: Accepted` must not be trimmed into active status before `## Status\\n\\nStatus: [Superseded]`, got written=%+v", line1Res.Written)
	}

	// Tur-28/29 P1-25B: Dated status timeline (`Accepted` followed by `- **2026-04-01:** [Superseded](ADR-999.md)`
	// and `- 2026-04-01: [Superseded](ADR-999.md)`) under `## Status` must prevent active auto-ADR.
	for _, tc := range []struct {
		rel  string
		line string
	}{
		{"docs/adr/adr-020-dated-timeline.md", "- 2026-04-01: [Superseded](ADR-999.md)"},
		{"docs/adr/adr-021-bold-dated-timeline.md", "- **2026-04-01:** [Superseded](ADR-999.md)"},
		{"docs/adr/adr-022-linked-bold-dated-timeline.md", "- [**2026-04-01**](log.md): [Superseded](ADR-999.md)"},
		{"docs/adr/adr-023-single-link-dated-timeline.md", "- [2026-04-01: Superseded](ADR-999.md)"},
	} {
		datedTimelineContent := "# ADR Timeline\n\n## Status\n\nAccepted\n\n" + tc.line + "\n\n## Decision\n\nRetired.\n"
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte(datedTimelineContent), 0o644); err != nil {
			t.Fatal(err)
		}
		datedRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
			SessionID: "s-" + tc.rel, EventType: "post_tool_use", ChangedPaths: []string{tc.rel},
		}}, cfg)
		if err != nil {
			t.Fatalf("%s: %v", tc.rel, err)
		}
		if len(datedRes.Written) != 0 {
			t.Fatalf("Tur-28/29 P1-25B (%s): dated status timeline %q must prevent active auto-ADR, got written=%+v", tc.rel, tc.line, datedRes.Written)
		}
	}

	// Tur-31 P1: Consecutive `- Status: Accepted` followed by `- Status: Superseded` outside `## Status`
	// MUST let the superseding entry win so the retired ADR is never auto-recorded as active.
	consecRel := "docs/adr/adr-024-consecutive-status.md"
	consecContent := "# ADR-024 Consecutive\n\n- Status: Accepted\n- Status: Superseded\n\n## Decision\n\nRetired.\n"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(consecRel)), []byte(consecContent), 0o644); err != nil {
		t.Fatal(err)
	}
	consecRes, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-consec-madr", EventType: "post_tool_use", ChangedPaths: []string{consecRel},
	}}, cfg)
	if err != nil {
		t.Fatalf("consecutive status MADR: %v", err)
	}
	if len(consecRes.Written) != 0 {
		t.Fatalf("Tur-31 P1: consecutive `- Status: Accepted` + `- Status: Superseded` must not auto-write active ADR, got written=%+v", consecRes.Written)
	}

	// Tur-32 P1 #2, #5, #6:
	// - #2: YAML frontmatter `status: accepted` + body `## Status\n\n[Superseded](ADR-999.md)` must NOT auto-write active.
	// - #5: First `- Status: Superseded` past content line 35 must still be detected.
	// - #6: Blockquote-wrapped fenced code (`> ```yaml\n> status: accepted\n> ``` `) must NOT auto-write active.
	for _, tc := range []struct {
		rel  string
		body string
	}{
		{
			"docs/adr/adr-025-fm-body-superseded.md",
			"---\nstatus: accepted\ntitle: Conflicting FM Body\n---\n# ADR-025\n\n## Status\n\n[Superseded](ADR-999.md)\n\n## Decision\n\nOld.\n",
		},
		{
			"docs/adr/adr-026-late-status.md",
			"# ADR-026 Late\n\n" + strings.Repeat("Context line.\n", 40) + "\n- Status: Superseded\n",
		},
		{
			"docs/adr/adr-027-blockquote-fence.md",
			"# ADR-027 Quoted Fence\n\n> ```yaml\n> status: accepted\n> ```\n\n## Context\n\nDraft only.\n",
		},
		{
			// Tur-33 P1 #2: Duplicate YAML `status: accepted` + `Status: rejected` -> rejected wins (never active).
			"docs/adr/adr-028-dup-yaml-rejected.md",
			"---\nstatus: accepted\nStatus: rejected\ntitle: Dup Rejected\n---\n# ADR-028\n\nBody.\n",
		},
		{
			// Tur-33 P1 #3: Blockquoted `> Status: Accepted` followed by `Status: Draft` under `## Status` -> Draft (never active).
			"docs/adr/adr-029-quoted-accepted-draft.md",
			"# ADR-029 Quoted Draft\n\n## Status\n\n> Status: Accepted\n\nStatus: Draft\n\n## Decision\n\nWIP.\n",
		},
		{
			// Tur-37 P1 37-C: Setext heading `Accepted risks\n--------------` after `Proposed` MUST close
			// `Status` section WITHOUT promoting `Proposed` to `accepted`.
			"docs/adr/adr-030-setext-accepted-risks.md",
			"Status\n------\n\nProposed\n\nAccepted risks\n--------------\n\nSome risk notes.\n",
		},
		{
			// Tur-38 P1 38-F: CommonMark §4.6 Type-1 HTML block `<pre>` interrupts paragraph before `---`
			// so Setext lookahead MUST NOT swallow `<pre>` and expose `status: accepted` inside it.
			"docs/adr/adr-031-setext-html-pre.md",
			"## Status\n\nProposed\n\nExample:\n<pre>\n---\nstatus: accepted\n...\n</pre>\n",
		},
		{
			// Tur-38 P1 38-F sibling: CommonMark §4.6 Type-6 HTML block `<div>` interrupts paragraph before `---`.
			"docs/adr/adr-032-setext-html-div.md",
			"## Status\n\nProposed\n\nExample:\n<div>\n---\nstatus: accepted\n</div>\n",
		},
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(tc.rel)), []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		r, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
			SessionID: "s-" + tc.rel, EventType: "post_tool_use", ChangedPaths: []string{tc.rel},
		}}, cfg)
		if err != nil {
			t.Fatalf("%s: %v", tc.rel, err)
		}
		if len(r.Written) != 0 {
			t.Fatalf("Tur-32 (%s): retired/quoted-fence ADR must not auto-write active record, got written=%+v", tc.rel, r.Written)
		}
	}

	// Tur-39 P1 39-D: Frontmatter accepted ADR containing an indented plain YAML secret
	// (`password:\n  A1b2C3d4E5f6`) must be blocked by security filter, and even a short 6-digit
	// indented password (`password:\n  643921`) must never be copied into .brain/memory/decisions/.
	indentedSecretADR := "docs/adr/adr-033-indented-secret.md"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(indentedSecretADR)), []byte("---\nstatus: accepted\ntitle: Database\n---\npassword:\n  A1b2C3d4E5f6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rSec, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-tur39-d-secret", EventType: "post_tool_use", ChangedPaths: []string{indentedSecretADR},
	}}, cfg)
	if err != nil {
		t.Fatalf("Tur-39-D secret ADR: %v", err)
	}
	if len(rSec.Written) != 0 {
		t.Fatalf("Tur-39-D: accepted ADR with indented YAML secret must be blocked, got written=%+v", rSec.Written)
	}
	shortPinADR := "docs/adr/adr-034-indented-short-pin.md"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(shortPinADR)), []byte("---\nstatus: accepted\ntitle: Database Pin\n---\npassword:\n  643921\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rPin, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-tur39-d-pin", EventType: "post_tool_use", ChangedPaths: []string{shortPinADR},
	}}, cfg)
	if err != nil {
		t.Fatalf("Tur-39-D short-pin ADR: %v", err)
	}
	for _, wp := range rPin.Written {
		data, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(wp)))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if strings.Contains(string(data), "643921") || strings.Contains(string(data), "A1b2C3d4E5f6") {
			t.Fatalf("Tur-39-D: autonomous ADR leaked password into %s: %s", wp, string(data))
		}
	}
	// Tur-40 P1 40-A: Accepted ADR containing `password: # owner=db\n# rotated\n  A1b2C3d4E5f6` must be blocked.
	inlineEqADR := "docs/adr/adr-035-yaml-inline-eq.md"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(inlineEqADR)), []byte("---\nstatus: accepted\ntitle: Database Owner\n---\npassword: # owner=db\n# rotated\n  A1b2C3d4E5f6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rEq, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{
		SessionID: "s-tur40-a-eq", EventType: "post_tool_use", ChangedPaths: []string{inlineEqADR},
	}}, cfg)
	if err != nil {
		t.Fatalf("Tur-40-A inline-eq ADR: %v", err)
	}
	if len(rEq.Written) != 0 {
		t.Fatalf("Tur-40-A: accepted ADR with `password: # owner=db` secret must be blocked, got written=%+v", rEq.Written)
	}
}

// Undo must stop at the newest automatic note when a crash and then a merge
// conflict (or another manual edit) make that note unreadable.
func TestUndoNeverSkipsUnreadableNewestNote(t *testing.T) {
	const conflict = "\n<<<<<<< ours\nred\n=======\nblue\n>>>>>>> theirs\n"
	for name, edit := range map[string]func(string) string{
		"merge conflict":  func(s string) string { return s + conflict },
		"broken header":   func(s string) string { return strings.Replace(s, "title:", "title: [", 1) },
		"ownership edit":  func(s string) string { return strings.Replace(s, "autonomy: auto", "autonomy: manual", 1) },
		"unchanged entry": nil,
	} {
		t.Run(name, func(t *testing.T) {
			root, stateDir := testutil.TempDir(t), testutil.TempDir(t)
			cfg := schema.DefaultConfig()
			cfg.Autonomy = "auto"
			var rels []string
			for i, topic := range []string{"cache", "color"} {
				doc := fmt.Sprintf("docs/adr/000%d-%s.md", i+3, topic)
				abs := filepath.Join(root, filepath.FromSlash(doc))
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf("---\nstatus: accepted\ntitle: %s policy\n---\n# ADR-00%d\n\nUse the bounded %s policy.\n", topic, i+3, topic)
				if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{SessionID: topic, EventType: "post_tool_use", ChangedPaths: []string{doc}}}, cfg)
				if err != nil || len(res.Written) != 1 {
					t.Fatalf("%s: %+v err=%v", topic, res, err)
				}
				rels = append(rels, filepath.Join(root, filepath.FromSlash(res.Written[0])))
			}
			// The newest note reached disk, its final journal update did not.
			j, err := loadJournal(stateDir)
			if err != nil || len(j.Entries) != 2 {
				t.Fatalf("journal: %+v err=%v", j, err)
			}
			last := j.Entries[1]
			j.Entries = j.Entries[:1]
			delete(j.WrittenKeys, last.IdempotencyKey)
			last.RelPath = ""
			j.Pending = &last
			if err := saveJournal(stateDir, j); err != nil {
				t.Fatal(err)
			}
			if edit != nil {
				raw, err := os.ReadFile(rels[1])
				if err != nil {
					t.Fatal(err)
				}
				next := edit(string(raw))
				if next == string(raw) {
					t.Fatal("edit had no effect")
				}
				if err := os.WriteFile(rels[1], []byte(next), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for try := 0; try < 2; try++ {
				_, err := UndoLastAuto(root, stateDir)
				if _, serr := os.Stat(rels[0]); edit != nil && serr != nil {
					t.Fatalf("try %d removed the older independent note: %v", try, serr)
				}
				_, serr := os.Stat(rels[1])
				if edit != nil && (err == nil || serr != nil) {
					t.Fatalf("try %d: the edited note must stay and undo must refuse: err=%v stat=%v", try, err, serr)
				}
				if edit == nil {
					if err != nil || !errors.Is(serr, os.ErrNotExist) {
						t.Fatalf("clean pending note was not undone: err=%v stat=%v", err, serr)
					}
					return
				}
			}
			// An unreadable note must not block later automatic notes.
			doc := filepath.Join(root, "docs", "adr", "0009-queue.md")
			if err := os.WriteFile(doc, []byte("---\nstatus: accepted\ntitle: queue policy\n---\n# ADR-009\n\nUse one bounded queue.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			res, err := ProcessSessionEvents(root, stateDir, []schema.EventV2{{SessionID: "queue", EventType: "post_tool_use", ChangedPaths: []string{"docs/adr/0009-queue.md"}}}, cfg)
			if err != nil || len(res.Written) != 1 {
				t.Fatalf("later note blocked: %+v err=%v", res, err)
			}
		})
	}
}
