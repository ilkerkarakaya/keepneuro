package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func TestRulesConcurrentWriteSupersedeRemoveNoLossOrDeadlock(t *testing.T) {
	root := testutil.TempDir(t)
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))

	// Seed an initial rule to supersede.
	_, seedID, created, err := WriteRecordWithStatus(root, schema.MemoryRecordV2{
		Kind: "rule", Title: "Seed rule", IdempotencyKey: "seed-1",
	}, "Always run go vet before commit.")
	if err != nil || !created || seedID == "" {
		t.Fatalf("seed rule: created=%v id=%q err=%v", created, seedID, err)
	}
	// Re-writing with same idempotency key must report created=false.
	_, sameID, createdAgain, err := WriteRecordWithStatus(root, schema.MemoryRecordV2{
		Kind: "rule", Title: "Seed rule", IdempotencyKey: "seed-1",
	}, "Always run go vet before commit.")
	if err != nil || createdAgain || sameID != seedID {
		t.Fatalf("expected idempotent reuse created=false id=%s, got created=%v id=%s err=%v", seedID, createdAgain, sameID, err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers*3)
	keptIDs := make([]string, workers)

	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, keepID, c1, e1 := WriteRecordWithStatus(root, schema.MemoryRecordV2{
				Kind: "rule", Title: fmt.Sprintf("Keep rule %d", i), IdempotencyKey: fmt.Sprintf("keep-%d", i),
			}, fmt.Sprintf("Keep invariant number %d.", i))
			if e1 != nil || !c1 {
				errs <- fmt.Errorf("keep write %d: created=%v err=%v", i, c1, e1)
				return
			}
			keptIDs[i] = keepID

			// Add and surgically roll back a transient rule concurrently with other writers.
			_, tempID, c2, e2 := WriteRecordWithStatus(root, schema.MemoryRecordV2{
				Kind: "rule", Title: fmt.Sprintf("Temp rule %d", i), IdempotencyKey: fmt.Sprintf("temp-%d", i),
			}, fmt.Sprintf("Transient rollback rule %d.", i))
			if e2 != nil || !c2 {
				errs <- fmt.Errorf("temp write %d: created=%v err=%v", i, c2, e2)
				return
			}
			if _, e3 := RemoveRuleByID(root, tempID, ""); e3 != nil {
				errs <- fmt.Errorf("remove temp %d: %v", i, e3)
				return
			}
		}()
	}

	// Concurrently supersede the seed rule from another goroutine (verifying canonical lock ordering).
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, newID, _, e1 := WriteRecordWithStatus(root, schema.MemoryRecordV2{
			Kind: "rule", Title: "Replacement seed rule", IdempotencyKey: "seed-2",
		}, "Always run go vet and unit tests before commit.")
		if e1 != nil {
			errs <- fmt.Errorf("replacement write: %v", e1)
			return
		}
		if e2 := SupersedeExact(root, seedID, newID); e2 != nil {
			errs <- fmt.Errorf("supersede: %v", e2)
		}
	}()

	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	recs, err := LoadRecords(root)
	if err != nil {
		t.Fatalf("LoadRecords: %v", err)
	}
	byID := map[string]StoredRecord{}
	for _, r := range recs {
		byID[r.Record.ID] = r
	}
	for i, id := range keptIDs {
		if _, ok := byID[id]; !ok {
			t.Fatalf("concurrent rule %d (%s) was lost!", i, id)
		}
	}
	if byID[seedID].Record.Status != "superseded" {
		t.Fatalf("expected seed rule superseded, got %q", byID[seedID].Record.Status)
	}
}

func TestEvaluateADRCandidateUsesCanonicalLFHash(t *testing.T) {
	root := testutil.TempDir(t)
	adrRel := "docs/adr/0001-wal.md"
	adrAbs := filepath.Join(root, filepath.FromSlash(adrRel))
	if err := os.MkdirAll(filepath.Dir(adrAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	lf := "---\nstatus: Accepted\ntitle: WAL Mode\n---\nAlways use SQLite WAL mode.\n"
	crlf := "---\r\nstatus: Accepted\r\ntitle: WAL Mode\r\n---\r\nAlways use SQLite WAL mode.\r\n"
	if err := os.WriteFile(adrAbs, []byte(crlf), 0o644); err != nil {
		t.Fatal(err)
	}
	cand, skip := inspectADRDecision(root, "ek1", "s1", adrRel)
	if skip != nil || cand == nil {
		t.Fatalf("expected ADR candidate, got skip=%+v cand=%+v", skip, cand)
	}
	wantLF, _, _ := workspace.HashEvidenceBytes(adrRel, []byte(lf))
	if got := cand.rec.EvidenceHashes[adrRel]; got != wantLF {
		t.Fatalf("expected canonical LF hash %s, got %s", wantLF, got)
	}
}

func TestUndoLastAutoReconcilesCrashPendingIntentAndProtectsUserEdits(t *testing.T) {
	t.Run("untouched_post_crash_record_reconciled_and_undone", func(t *testing.T) {
		root := testutil.TempDir(t)
		stateDir := testutil.TempDir(t)
		t.Setenv("KEEPNEURO_STATE_DIR", stateDir)

		rec := schema.MemoryRecordV2{
			SchemaVersion:  schema.SchemaVersion,
			Kind:           "solved",
			ID:             "sol-crash-1",
			Title:          "Orphaned crash fix",
			Status:         "active",
			Autonomy:       "auto",
			IdempotencyKey: "auto-pending-key-1",
			CreatedAt:      "2026-12-11T10:00:00Z",
			UpdatedAt:      "2026-12-11T10:00:00Z",
		}
		body := "Fixed crash race in queue handler."
		rendered, err := renderMarkdownRecord(rec, body)
		if err != nil {
			t.Fatal(err)
		}
		origSHA := sha256Hex(rendered)

		// Persist WAL pending intent BEFORE Markdown write, then write Markdown and simulate SIGKILL before final journal commit.
		if err := saveJournal(stateDir, autoJournal{
			SchemaVersion: schema.SchemaVersion,
			SessionCounts: map[string]int{},
			WrittenKeys:   map[string]string{},
			Pending: &journalEntry{
				SessionID:      "real-sess-42",
				Kind:           "solved",
				RecordID:       rec.ID,
				IdempotencyKey: rec.IdempotencyKey,
				ContentSHA256:  origSHA,
				CreatedAt:      rec.CreatedAt,
			},
		}); err != nil {
			t.Fatal(err)
		}
		rel, err := WriteRecord(root, rec, body)
		if err != nil {
			t.Fatalf("WriteRecord: %v", err)
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))

		undoneRel, err := UndoLastAuto(root, stateDir)
		if err != nil {
			t.Fatalf("UndoLastAuto should reconcile pending WAL intent and undo untouched record: %v", err)
		}
		if undoneRel != rel {
			t.Fatalf("undone path mismatch: got %q want %q", undoneRel, rel)
		}
		if _, err := os.Stat(abs); !os.IsNotExist(err) {
			t.Fatalf("expected untouched record deleted by UndoLastAuto, got err=%v", err)
		}
	})

	t.Run("post_crash_user_edit_is_never_deleted_by_undo", func(t *testing.T) {
		root := testutil.TempDir(t)
		stateDir := testutil.TempDir(t)
		t.Setenv("KEEPNEURO_STATE_DIR", stateDir)

		rec := schema.MemoryRecordV2{
			SchemaVersion:  schema.SchemaVersion,
			Kind:           "solved",
			ID:             "sol-crash-2",
			Title:          "User edited after crash",
			Status:         "active",
			Autonomy:       "auto",
			IdempotencyKey: "auto-pending-key-2",
			CreatedAt:      "2026-12-11T10:00:00Z",
			UpdatedAt:      "2026-12-11T10:00:00Z",
		}
		body := "Original auto summary."
		rendered, err := renderMarkdownRecord(rec, body)
		if err != nil {
			t.Fatal(err)
		}
		origSHA := sha256Hex(rendered)

		if err := saveJournal(stateDir, autoJournal{
			SchemaVersion: schema.SchemaVersion,
			SessionCounts: map[string]int{},
			WrittenKeys:   map[string]string{},
			Pending: &journalEntry{
				SessionID:      "real-sess-99",
				Kind:           "solved",
				RecordID:       rec.ID,
				IdempotencyKey: rec.IdempotencyKey,
				ContentSHA256:  origSHA,
				CreatedAt:      rec.CreatedAt,
			},
		}); err != nil {
			t.Fatal(err)
		}
		rel, err := WriteRecord(root, rec, body)
		if err != nil {
			t.Fatal(err)
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		// User edits the file after the crash before running --undo-last.
		raw, _ := os.ReadFile(abs)
		edited := append(raw, []byte("\nManual human notes added after crash.\n")...)
		if err := os.WriteFile(abs, edited, 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := UndoLastAuto(root, stateDir); err == nil || !strings.Contains(err.Error(), "refusing to undo modified") {
			t.Fatalf("UndoLastAuto must REFUSE to delete user-edited post-crash record, got err=%v", err)
		}
		if _, err := os.Stat(abs); err != nil {
			t.Fatalf("user-edited file must remain intact on disk: %v", err)
		}
	})

	t.Run("adr_candidate_honors_active_gitignore", func(t *testing.T) {
		root := testutil.TempDir(t)
		adrRel := "docs/adr/0002-private.md"
		adrAbs := filepath.Join(root, filepath.FromSlash(adrRel))
		if err := os.MkdirAll(filepath.Dir(adrAbs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("docs/adr/0002-private.md\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(adrAbs, []byte("---\nstatus: Accepted\ntitle: Private ADR\n---\nConfidential body.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cand, skip := inspectADRDecision(root, "ek-ign", "s1", adrRel)
		if cand != nil || skip == nil || skip.Reason != "ignored_adr_path" {
			t.Fatalf("expected ignored ADR to be rejected with ignored_adr_path, got cand=%+v skip=%+v", cand, skip)
		}
	})
}
