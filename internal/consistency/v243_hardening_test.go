package consistency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestPrepareIngestPackageRejectsIgnoredAndSymlink(t *testing.T) {
	root := testutil.TempDir(t)
	docsDir := filepath.Join(root, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("docs/Private.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DB_HOST=internal.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "Private.md"), []byte("# Private\nInternal only note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "public.md"), []byte("# Public\nTimeout is 42 seconds.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := PrepareIngestPackage(root, ".env", 2000); err == nil {
		t.Fatal("expected single-file PrepareIngestPackage to reject default-ignored .env")
	}
	if _, err := PrepareIngestPackage(root, "docs/Private.md", 2000); err == nil {
		t.Fatal("expected single-file PrepareIngestPackage to reject .gitignore-excluded file")
	}
	// On case-insensitive OSes (Windows/macOS), different case spelling must also be blocked.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if _, err := PrepareIngestPackage(root, "docs/private.md", 2000); err == nil {
			t.Fatal("expected case-alias docs/private.md to be rejected by active ignore rules")
		}
		if _, err := PrepareIngestPackage(root, "DOCS/PRIVATE.MD", 2000); err == nil {
			t.Fatal("expected uppercase case-alias DOCS/PRIVATE.MD to be rejected by active ignore rules")
		}
	}
	if pkg, err := PrepareIngestPackage(root, "docs/public.md", 2000); err != nil || len(pkg.Chunks) == 0 {
		t.Fatalf("expected non-ignored docs/public.md to succeed, got pkg=%+v err=%v", pkg, err)
	}

	// Best-effort symlink check (may require elevated privilege on some Windows hosts).
	linkPath := filepath.Join(docsDir, "link.md")
	if err := os.Symlink(filepath.Join(docsDir, "public.md"), linkPath); err == nil {
		if _, err := PrepareIngestPackage(root, "docs/link.md", 2000); err == nil {
			t.Fatal("expected single-file PrepareIngestPackage to reject symlink file")
		}
	}
}

func TestPrepareDeepAndCheckSkipActivelyIgnoredAndStaleFiles(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "policy.yaml"), []byte("broker:\n  retry_timeout: 5s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "secret-policy.yaml"), []byte("broker:\n  retry_timeout: 99s\n# CONFIDENTIAL_DEEP_MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := index.Open(stateDir, canonRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Sync(context.Background(), canonRoot, false); err != nil {
		t.Fatal(err)
	}

	// Step 1: Verify the conflicting pair IS selected BEFORE ignoring (proves test exercises real path).
	beforeRep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check before ignore: %v", err)
	}
	if len(beforeRep.Findings) == 0 {
		t.Fatal("expected Check to detect retry_limit conflict BEFORE .gitignore is added")
	}
	beforeDeep, err := PrepareDeepPackage(context.Background(), st, 5, 1500)
	if err != nil {
		t.Fatalf("PrepareDeepPackage before ignore: %v", err)
	}
	beforeRaw, _ := json.Marshal(beforeDeep)
	if !strings.Contains(string(beforeRaw), "secret-policy.yaml") {
		t.Fatalf("expected PrepareDeepPackage to include secret-policy.yaml BEFORE .gitignore, got: %s", string(beforeRaw))
	}

	// Step 2: Modify secret-policy.yaml on disk WITHOUT re-syncing -> PrepareDeepPackage must drop stale pair!
	if err := os.WriteFile(filepath.Join(root, "config", "secret-policy.yaml"), []byte("broker:\n  retry_timeout: 5s\n# STALE_DISK_EDIT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleDeep, err := PrepareDeepPackage(context.Background(), st, 5, 1500)
	if err != nil {
		t.Fatalf("PrepareDeepPackage stale check: %v", err)
	}
	staleRaw, _ := json.Marshal(staleDeep)
	if strings.Contains(string(staleRaw), "secret-policy.yaml") || strings.Contains(string(staleRaw), "STALE_DISK_EDIT") {
		t.Fatalf("PrepareDeepPackage must drop stale disk-diverged pair, got: %s", string(staleRaw))
	}

	// Step 3: Restore exact indexed bytes, then ignore config/secret-policy.yaml WITHOUT re-syncing.
	if err := os.WriteFile(filepath.Join(root, "config", "secret-policy.yaml"), []byte("broker:\n  retry_timeout: 99s\n# CONFIDENTIAL_DEEP_MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("config/secret-policy.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	afterRep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check after ignore: %v", err)
	}
	afterCheckRaw, _ := json.Marshal(afterRep)
	if strings.Contains(string(afterCheckRaw), "secret-policy.yaml") || strings.Contains(string(afterCheckRaw), "99") {
		t.Fatalf("Check leaked newly ignored file from older index: %s", string(afterCheckRaw))
	}

	afterDeep, err := PrepareDeepPackage(context.Background(), st, 5, 1500)
	if err != nil {
		t.Fatalf("PrepareDeepPackage after ignore: %v", err)
	}
	afterDeepRaw, _ := json.Marshal(afterDeep)
	if strings.Contains(string(afterDeepRaw), "CONFIDENTIAL_DEEP_MARKER") || strings.Contains(string(afterDeepRaw), "secret-policy.yaml") {
		t.Fatalf("PrepareDeepPackage leaked actively ignored file: %s", string(afterDeepRaw))
	}

	// Step 4: Ensure an ignored file sorting alphabetically FIRST does NOT hide a real conflict between two visible files!
	if err := os.WriteFile(filepath.Join(root, "docs", "policy-b.yaml"), []byte("broker:\n  retry_timeout: 15s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SyncPaths(context.Background(), canonRoot, []string{"docs/policy-b.yaml"}); err != nil {
		t.Fatal(err)
	}
	visRep, err := Check(context.Background(), st, CheckOpts{})
	if err != nil {
		t.Fatalf("Check with ignored first file + two visible conflicting files: %v", err)
	}
	if len(visRep.Findings) == 0 {
		t.Fatal("ignored file sorting first masked real conflict between visible docs/policy.yaml and docs/policy-b.yaml")
	}
	visRaw, _ := json.Marshal(visRep)
	if strings.Contains(string(visRaw), "secret-policy.yaml") {
		t.Fatalf("Check leaked ignored file alongside visible conflict: %s", string(visRaw))
	}
}

func TestCheckEvidenceAndApplyRejectIgnoredPaths(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, ".brain", "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("docs/Ignored.md\n.brain/wiki/blocked.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := []byte("# Secret Note\nDo not ingest this line.\n")
	if err := os.WriteFile(filepath.Join(root, "docs", "Ignored.md"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	pubBody := []byte("# Public\nSafe value 42.\n")
	if err := os.WriteFile(filepath.Join(root, "docs", "pub.md"), pubBody, 0o644); err != nil {
		t.Fatal(err)
	}
	sumIgnored := sha256.Sum256(body)
	sumPub := sha256.Sum256(pubBody)

	// 1. Ignored evidence path rejected (including lowercase case-alias on Windows/macOS).
	evPath := "docs/Ignored.md"
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		evPath = "docs/ignored.md"
	}
	payload, _ := json.Marshal(IngestApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		TargetRelPath: ".brain/wiki/ignored-ev.md",
		Title:         "Ignored Evidence",
		Kind:          "wiki",
		Body:          "Attempting to cite an ignored file.",
		Evidence: []schema.EvidenceV2{{
			Path:      evPath,
			LineStart: 1,
			LineEnd:   2,
			SHA256:    hex.EncodeToString(sumIgnored[:]),
			Excerpt:   "Do not ingest",
		}},
	})
	if _, err := ApplyIngestBatchLocked(root, stateDir, payload); err == nil || !strings.Contains(strings.ToLower(err.Error()), "ignore") {
		t.Fatalf("expected checkEvidence to reject actively ignored path, got err=%v", err)
	}

	// 2. Ignored wiki write target rejected BEFORE writing.
	blockedTarget, _ := json.Marshal(IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []IngestApplyPayload{{
			TargetRelPath: ".brain/wiki/blocked.md",
			Title:         "Blocked Target",
			Kind:          "wiki",
			Body:          "Safe value 42.",
			Evidence: []schema.EvidenceV2{{
				Path: "docs/pub.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sumPub[:]), Excerpt: "Safe value 42",
			}},
		}},
	})
	if _, err := ApplyIngestBatchLocked(root, stateDir, blockedTarget); err == nil || !strings.Contains(strings.ToLower(err.Error()), "ignore") {
		t.Fatalf("expected ApplyIngestBatchLocked to reject ignored target path, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".brain", "wiki", "blocked.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ignored target must not be written, got err=%v", err)
	}
}

func TestApplyIngestBatchLockedRollbackAndPostHashGuard(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	wikiDir := filepath.Join(root, ".brain", "wiki")
	docsDir := filepath.Join(root, "docs")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcBytes := []byte("# Spec\nValue is 777.\n")
	if err := os.WriteFile(filepath.Join(docsDir, "spec.md"), srcBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(srcBytes)
	ev := []schema.EvidenceV2{{
		Path: "docs/spec.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sum[:]), Excerpt: "Value is 777",
	}}
	existingPath := filepath.Join(wikiDir, "existing.md")
	origExisting := sealWiki([]byte("---\ntitle: Original\n---\noriginal existing wiki content\n"))
	if err := os.WriteFile(existingPath, origExisting, 0o644); err != nil {
		t.Fatal(err)
	}

	batch := IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []IngestApplyPayload{
			{TargetRelPath: ".brain/wiki/existing.md", Title: "One", Kind: "wiki", Body: "Updated one.", Evidence: ev},
			{TargetRelPath: ".brain/wiki/new-1.md", Title: "Two", Kind: "wiki", Body: "Created two.", Evidence: ev},
			{TargetRelPath: ".brain/wiki/new-2.md", Title: "Three", Kind: "wiki", Body: "Failing three.", Evidence: ev},
		},
	}
	rawBatch, _ := json.Marshal(batch)

	// Case 1: Mid-batch failure rolls back both overwritten and newly created files cleanly.
	origHook := ingestBeforeWriteHookFn
	calls := 0
	ingestBeforeWriteHookFn = func(path string, data []byte, perm os.FileMode) error {
		calls++
		if calls == 3 {
			return errors.New("injected write failure on item 3")
		}
		return nil
	}
	t.Cleanup(func() { ingestBeforeWriteHookFn = origHook })

	if _, err := ApplyIngestBatchLocked(root, stateDir, rawBatch); err == nil {
		t.Fatal("expected ApplyIngestBatchLocked to fail on injected item 3 error")
	}
	gotExisting, err := os.ReadFile(existingPath)
	if calls != 3 {
		t.Fatalf("rollback test did not reach third write: %d", calls)
	}
	if err != nil || string(gotExisting) != string(origExisting) {
		t.Fatalf("expected existing.md restored to original, got %q err=%v", string(gotExisting), err)
	}
	if _, err := os.Stat(filepath.Join(wikiDir, "new-1.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected new-1.md removed on rollback, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, ingestTxFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ingest-tx.json cleaned after clean rollback, got err=%v", err)
	}

	// Case 2: Post-hash guard preserves intervening external edit on item 1 when item 3 fails.
	calls = 0
	intervening := []byte("manual user edit during batch\n")
	ingestBeforeWriteHookFn = func(path string, data []byte, perm os.FileMode) error {
		calls++
		if calls == 3 {
			if err := os.WriteFile(existingPath, intervening, 0o644); err != nil {
				return err
			}
			return errors.New("injected failure after external edit")
		}
		return nil
	}
	_, err = ApplyIngestBatchLocked(root, stateDir, rawBatch)
	if err == nil || !strings.Contains(err.Error(), "preserved intervening edit") {
		t.Fatalf("expected joined error mentioning preserved intervening edit, got %v", err)
	}
	gotAfterGuard, _ := os.ReadFile(existingPath)
	if string(gotAfterGuard) != string(intervening) {
		t.Fatalf("post-hash guard must preserve intervening edit, got %q", string(gotAfterGuard))
	}
	if _, err := os.Stat(filepath.Join(wikiDir, "new-1.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected untouched new-1.md still removed on rollback, got err=%v", err)
	}
}

func TestApplyIngestBatchLockedCrashRecoveryCommittedAndCorruptGuard(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	wikiDir := filepath.Join(root, ".brain", "wiki")
	docsDir := filepath.Join(root, "docs")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}

	overwrittenAbs := filepath.Join(wikiDir, "overwritten.md")
	orphanAbs := filepath.Join(wikiDir, "orphan-new.md")
	editedAbs := filepath.Join(wikiDir, "externally-edited.md")

	preBytes := []byte("pre-crash original\n")
	postBytes := []byte("partial crash write\n")
	orphanBytes := []byte("partial crash orphan\n")
	userEditBytes := []byte("user edited after crash\n")

	if err := os.WriteFile(overwrittenAbs, postBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanAbs, orphanBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(editedAbs, userEditBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	preHash := sha256HexBytes(preBytes)
	bakPath := filepath.Join(stateDir, ingestBackupsDir, preHash+".bak")
	if err := workspace.WriteFileAtomic(bakPath, preBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Corrupt ingest-tx.json must FAIL CLOSED and NOT be silently deleted.
	txPath := filepath.Join(stateDir, ingestTxFile)
	if err := workspace.WriteFileAtomic(txPath, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcBytes := []byte("# Fresh\nFresh timeout 12s.\n")
	if err := os.WriteFile(filepath.Join(docsDir, "fresh.md"), srcBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(srcBytes)
	freshBatch, _ := json.Marshal(IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []IngestApplyPayload{{
			TargetRelPath: ".brain/wiki/fresh.md",
			Title:         "Fresh",
			Kind:          "wiki",
			Body:          "Fresh timeout is 12s.",
			Evidence: []schema.EvidenceV2{{
				Path: "docs/fresh.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sum[:]), Excerpt: "12s",
			}},
		}},
	})
	if _, err := ApplyIngestBatchLocked(root, stateDir, freshBatch); err == nil || !strings.Contains(err.Error(), "corrupt ingest recovery journal") {
		t.Fatalf("expected corrupt ingest-tx.json to fail closed, got err=%v", err)
	}
	if _, err := os.Stat(txPath); err != nil {
		t.Fatalf("corrupt ingest-tx.json must NOT be deleted on fail-closed error: %v", err)
	}

	// 2. Valid project-bound uncommitted ingest-tx.json recovers cleanly before applying fresh batch.
	tx := ingestTxRecord{
		SchemaVersion: schema.SchemaVersion,
		ProjectRoot:   canonRoot,
		Committed:     false,
		Entries: []ingestTxEntry{
			{TargetRel: ".brain/wiki/overwritten.md", Existed: true, PreHash: preHash, PostHash: sha256HexBytes(postBytes), Perm: 0o644},
			{TargetRel: ".brain/wiki/orphan-new.md", Existed: false, PostHash: sha256HexBytes(orphanBytes), Perm: 0o644},
			{TargetRel: ".brain/wiki/externally-edited.md", Existed: false, PostHash: sha256HexBytes([]byte("different-post-hash")), Perm: 0o644},
		},
	}
	txRaw, _ := json.MarshalIndent(tx, "", "  ")
	if err := workspace.WriteFileAtomic(txPath, txRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate transient journal-delete failure right after commit (2nd remove call; 1st clears prior recovery):
	// Committed=true ensures the next invocation cleans up ingest-tx.json WITHOUT rolling back committed fresh.md!
	origRemoveTx := ingestRemoveTxFn
	removeCalls := 0
	ingestRemoveTxFn = func(p string) error {
		if filepath.Base(p) == ingestTxFile {
			removeCalls++
			if removeCalls == 2 {
				return errors.New("transient post-commit remove failure")
			}
		}
		return origRemoveTx(p)
	}
	t.Cleanup(func() { ingestRemoveTxFn = origRemoveTx })

	targets, err := ApplyIngestBatchLocked(root, stateDir, freshBatch)
	if err != nil || len(targets) != 1 {
		t.Fatalf("ApplyIngestBatchLocked after crash recovery failed: targets=%v err=%v", targets, err)
	}
	gotOver, _ := os.ReadFile(overwrittenAbs)
	if string(gotOver) != string(preBytes) {
		t.Fatalf("crash recovery did not restore overwritten.md: got %q", string(gotOver))
	}
	if _, err := os.Stat(orphanAbs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("crash recovery did not delete orphan-new.md: err=%v", err)
	}
	gotEdited, _ := os.ReadFile(editedAbs)
	if string(gotEdited) != string(userEditBytes) {
		t.Fatalf("crash recovery clobbered user-edited file: got %q", string(gotEdited))
	}

	// Now ingest-tx.json still exists on disk with Committed=true (from failRemoveOnce).
	// Next ApplyIngestBatchLocked must preserve fresh.md (NOT roll it back!) and clean up ingest-tx.json!
	fresh2Batch, _ := json.Marshal(IngestBatchApplyPayload{
		SchemaVersion: schema.SchemaVersion,
		Items: []IngestApplyPayload{{
			TargetRelPath: ".brain/wiki/fresh2.md",
			Title:         "Fresh 2",
			Kind:          "wiki",
			Body:          "Second fresh timeout 12s.",
			Evidence: []schema.EvidenceV2{{
				Path: "docs/fresh.md", LineStart: 1, LineEnd: 2, SHA256: hex.EncodeToString(sum[:]), Excerpt: "12s",
			}},
		}},
	})
	if _, err := ApplyIngestBatchLocked(root, stateDir, fresh2Batch); err != nil {
		t.Fatalf("second ApplyIngestBatchLocked after Committed=true tx cleanup failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wikiDir, "fresh.md")); err != nil {
		t.Fatalf("Committed=true batch file fresh.md must NOT be rolled back by next call: %v", err)
	}
	if _, err := os.Stat(txPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected Committed=true ingest-tx.json cleaned up, got err=%v", err)
	}
}

func TestIngestTxAcceptsDoubleDotInFilenameAndRejectsTraversal(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	canon, err := workspace.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	validHash := strings.Repeat("a", 64)
	goodTx := ingestTxRecord{
		SchemaVersion: schema.SchemaVersion,
		ProjectRoot:   canon,
		Committed:     true,
		Entries: []ingestTxEntry{{
			TargetRel: ".brain/wiki/migration..notes.md",
			PostHash:  validHash,
		}},
	}
	rawGood, _ := json.Marshal(goodTx)
	if err := os.WriteFile(filepath.Join(stateDir, ingestTxFile), rawGood, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateIngestTxForDeinit(canon, stateDir); err != nil {
		t.Fatalf("valid filename .brain/wiki/migration..notes.md must be accepted by journal validator, got: %v", err)
	}

	badTx := ingestTxRecord{
		SchemaVersion: schema.SchemaVersion,
		ProjectRoot:   canon,
		Committed:     true,
		Entries: []ingestTxEntry{{
			TargetRel: ".brain/wiki/../escape.md",
			PostHash:  validHash,
		}},
	}
	rawBad, _ := json.Marshal(badTx)
	if err := os.WriteFile(filepath.Join(stateDir, ingestTxFile), rawBad, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateIngestTxForDeinit(canon, stateDir); err == nil {
		t.Fatal("traversal path .brain/wiki/../escape.md must be rejected by journal validator")
	}

	// Non-lowercase .brain/wiki/ prefix must be rejected so targetAbs and published normTarget never diverge on case-sensitive FS.
	if _, _, err := validateWikiTargetInRoot(canon, filepath.Join(canon, ".brain", "wiki"), ".Brain/wiki/note.md"); err == nil {
		t.Fatal("non-lowercase prefix .Brain/wiki/note.md must be rejected")
	}
}

func TestCheckCaseOnlyStagedRenameNoFalseAnchorDrift(t *testing.T) {
	in := &StagedOverlay{
		Blobs: map[string][]byte{
			"docs/spec.md": []byte("line 1\nExpectedAnchorToken\n"),
		},
		Deletes: map[string]bool{
			"docs/Spec.md": true,
		},
	}
	norm := normalizeStagedOverlay(in, true)
	if norm.Deletes["docs/spec.md"] {
		t.Fatal("case-only staged rename must not keep delete marker when live staged blob exists under same case-insensitive key")
	}
	pol := &checkPolicy{ov: norm, caseInsensitive: true, cache: map[string]bool{}}
	lines, err := readOverlayLinesPol(pol, "docs/spec.md")
	if err != nil {
		t.Fatalf("readOverlayLinesPol failed for case-only staged rename: %v", err)
	}
	if len(lines) < 2 || lines[1] != "ExpectedAnchorToken" {
		t.Fatalf("unexpected staged lines: %v", lines)
	}
}

// When a batch fails after publishing a page and the user edited that page in
// the meantime, the edit stays and the page from before the batch stays
// recoverable. The same holds when a crash leaves the rollback to the next run.
func TestFailedBatchKeepsPreviousPageAfterInterveningEdit(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash=%v", crash), func(t *testing.T) {
			root, err := workspace.ResolveRoot(testutil.TempDir(t)) // as every entry point does
			if err != nil {
				t.Fatal(err)
			}
			stateDir := testutil.TempDir(t)
			src := []byte("# Spec\nValue is 777.\n")
			page := filepath.Join(root, ".brain", "wiki", "existing.md")
			orig := []byte("---\ntitle: Original\n---\nwritten by hand\n")
			for p, b := range map[string][]byte{filepath.Join(root, "docs", "spec.md"): src, page: orig} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ev := []schema.EvidenceV2{{Path: "docs/spec.md", LineStart: 1, LineEnd: 2, SHA256: sha256HexBytes(src), Excerpt: "Value is 777"}}
			batch, _ := json.Marshal(IngestBatchApplyPayload{SchemaVersion: schema.SchemaVersion, Items: []IngestApplyPayload{
				{TargetRelPath: ".brain/wiki/existing.md", Title: "One", Kind: "wiki", Body: "Updated.", Evidence: ev},
				{TargetRelPath: ".brain/wiki/new.md", Title: "Two", Kind: "wiki", Body: "Created.", Evidence: ev},
			}})
			edit := []byte("edited while the batch was running\n")
			origHook, origRemove := ingestBeforeWriteHookFn, ingestRemoveTxFn
			t.Cleanup(func() { ingestBeforeWriteHookFn, ingestRemoveTxFn = origHook, origRemove })
			journal := filepath.Join(stateDir, ingestTxFile)
			var saved []byte
			calls := 0
			ingestBeforeWriteHookFn = func(string, []byte, os.FileMode) error {
				if calls++; calls < 2 {
					return nil
				}
				saved, _ = os.ReadFile(journal)
				if err := os.WriteFile(page, edit, 0o644); err != nil {
					return err
				}
				return errors.New("injected write failure")
			}
			previous := filepath.Join(stateDir, WikiPreviousDir, previousName(".brain/wiki/existing.md"))
			if _, err := ApplyIngestWithReplacement(root, stateDir, batch, ".brain/wiki/existing.md"); err == nil {
				t.Fatal("expected the batch to fail")
			}
			if crash {
				// Replay the state a crash would have left behind.
				if err := os.RemoveAll(filepath.Dir(previous)); err != nil {
					t.Fatal(err)
				}
				if err := stagePrevious(stateDir, ".brain/wiki/existing.md", sha256HexBytes(orig), orig); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(journal, saved, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := recoverInterruptedIngestTx(root, stateDir); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := os.ReadFile(page); err != nil || string(got) != string(edit) {
				t.Fatalf("user edit lost: %q %v", got, err)
			}
			if got, err := os.ReadFile(previous); err != nil || string(got) != string(orig) {
				t.Fatalf("page from before the batch is not recoverable: %q %v", got, err)
			}
			if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("journal left behind: %v", err)
			}
		})
	}
}

func TestIngestNullItemsIsASinglePage(t *testing.T) {
	root := testutil.TempDir(t)
	src := []byte("Value is 777.\n")
	if err := os.WriteFile(filepath.Join(root, "spec.md"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"schema_version":2,"items":null,"target_rel_path":".brain/wiki/a.md","title":"A","kind":"wiki","body":"B","evidence":[{"path":"spec.md","line_start":1,"line_end":1,"sha256":%q,"excerpt":"Value is 777"}]}`, sha256HexBytes(src))
	if out, err := ApplyIngestBatch(root, []byte(payload)); err != nil || len(out) != 1 {
		t.Fatalf("got %v, %v", out, err)
	}
	if _, err := ApplyIngestBatch(root, []byte(`{"schema_version":2,"items":[]}`)); err == nil {
		t.Fatal("an empty batch must be rejected")
	}
}
