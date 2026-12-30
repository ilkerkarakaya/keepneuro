package tier1_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// TestTier1_LargeRepositoryAndBM25F validates KeepNeuro at realistic multi-thousand-file scale:
// 2,000 files by default in standard test runs; 10,000 files when KEEPNEURO_SCALE_TEST=1.
func TestTier1_LargeRepositoryAndBM25F(t *testing.T) {
	fileCount := 2000
	if os.Getenv("KEEPNEURO_SCALE_TEST") == "1" {
		fileCount = 10000
	}

	root := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)

	// Seed realistic polyglot repository structure across 20 services.
	for i := 0; i < fileCount; i++ {
		svc := fmt.Sprintf("services/svc-%02d", i%20)
		var rel, body string
		switch i % 5 {
		case 0:
			rel = fmt.Sprintf("%s/mod_%05d.go", svc, i)
			body = fmt.Sprintf("package svc%02d\n\nconst Limit%05d = %d\n\n// HandleOp%05d processes request batch %d.\nfunc HandleOp%05d(id string) error { return nil }\n", i%20, i, (i%50)+1, i, i, i)
		case 1:
			rel = fmt.Sprintf("%s/worker_%05d.ts", svc, i)
			body = fmt.Sprintf("export const WORKER_PORT_%05d = %d;\nexport async function runWorker%05d(jobId: string): Promise<void> { return; }\n", i, 8000+(i%100), i)
		case 2:
			rel = fmt.Sprintf("%s/engine_%05d.rs", svc, i)
			body = fmt.Sprintf("pub const RETRY_%05d: u32 = %d;\npub struct Shard%05d {}\npub fn flush_shard_%05d() {}\n", i, (i%7)+1, i, i)
		case 3:
			rel = fmt.Sprintf("%s/service_%05d.py", svc, i)
			body = fmt.Sprintf("BATCH_CAP_%05d = %d\nclass Pipeline%05d:\n    pass\ndef run_pipeline_%05d(x):\n    return x\n", i, (i%64)+1, i, i)
		default:
			rel = fmt.Sprintf("%s/doc_%05d.md", svc, i)
			body = fmt.Sprintf("# Service %02d Note %05d\n\nStandard operational note for shard %d and queue worker %d.\n", i%20, i, i%20, i)
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Seed target source file before init.
	guardSrc := "package svc03\n\n// EnforceQuorumLease validates the 12s leader lease invariant.\nfunc EnforceQuorumLease(epoch uint64) bool { return epoch > 0 }\n"
	guardSum := sha256.Sum256([]byte(guardSrc))
	guardSHA := hex.EncodeToString(guardSum[:])
	guardAbs := filepath.Join(root, "services", "svc-03", "quorum_guard.go")
	if err := os.MkdirAll(filepath.Dir(guardAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guardAbs, []byte(guardSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	env := fixtureEnv{root: root, stateBaseDir: stateBase}

	// 1. Measure cold kn init + parallel chunked sync across N files.
	syncStart := time.Now()
	out, stderr, code := env.runKN(nil, nil, "init", "--root", root, "--harness", "claude")
	syncDur := time.Since(syncStart)
	if code != 0 {
		t.Fatalf("scale kn init (%d files) failed: code=%d stderr=%s stdout=%s", fileCount, code, stderr, out)
	}

	// Add needle memory records inside .brain/memory/ and incrementally sync them.
	needles := map[string]string{
		".brain/memory/decisions/dec-scale-quorum.md": "---\nid: dec-scale-quorum\nkind: decision\nstatus: accepted\nscope: prod\nevidence:\n  - path: services/svc-03/quorum_guard.go\n    sha256: " + guardSHA + "\nevidence_hashes:\n  services/svc-03/quorum_guard.go: " + guardSHA + "\n---\n# ADR-404: Quorum Guard Policy\n\nAll Raft quorum writes in QuorumGuard must enforce lease_ttl=12s and synchronous=NORMAL.\n",
		".brain/memory/solved/sol-scale-deadlock.md":  "---\nid: sol-scale-deadlock\nkind: solved\nstatus: active\nscope: prod\nerror_signatures:\n  - ERR_QUORUM_DEADLOCK_901\n---\n# Fix ERR_QUORUM_DEADLOCK_901\n\nResolved ERR_QUORUM_DEADLOCK_901 by acquiring shard locks in ascending shard ID order.\n",
	}
	for rel, content := range needles {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Measure incremental sync latency (scans N files mtime-skip + indexes 2 needles).
	incStart := time.Now()
	if _, stderr, code := env.runKN(nil, nil, "sync", "--root", root); code != 0 {
		t.Fatalf("incremental sync failed: code=%d stderr=%s", code, stderr)
	}
	incDur := time.Since(incStart)

	// Measure DB size (contentless BM25F compactness).
	entries, _ := os.ReadDir(filepath.Join(stateBase, "projects"))
	var dbSizeBytes int64
	if len(entries) > 0 {
		dbPath := filepath.Join(stateBase, "projects", entries[0].Name(), "index.sqlite3")
		if fi, err := os.Stat(dbPath); err == nil {
			dbSizeBytes = fi.Size()
		}
	}

	// 3. Measure 20x cold kn hook HIT (indexed file_anchors + BM25F) and 20x MISS latency at scale!
	control := newProcessControl(t, func(p []byte) (string, string, int) {
		return env.runKN(p, nil, "hook", "claude", "UserPromptSubmit", "--root", root)
	})
	missPayload := []byte(`{"session_id":"scale-miss","turn_id":"t1","prompt":"thanks, please continue"}`)
	warmUp(t, "chat", func() { _, _, _ = env.runKN(missPayload, nil, "hook", "claude", "UserPromptSubmit", "--root", root) })
	warmUp(t, "hit", func() {
		_, _, _ = env.runKN([]byte(`{"session_id":"scale-warm","turn_id":"t1","prompt":"Why does EnforceQuorumLease require lease_ttl in ADR-404?"}`), nil, "hook", "claude", "UserPromptSubmit", "--root", root)
	})

	const runs = 20
	hitDurs := make([]time.Duration, 0, runs)
	missDurs := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		control(i)
		st := time.Now()
		hout, _, hcode := env.runKN(missPayload, nil, "hook", "claude", "UserPromptSubmit", "--root", root)
		missDurs = append(missDurs, time.Since(st))
		if hcode != 0 || len(hout) != 0 {
			t.Fatalf("scale MISS %d expected 0 bytes, got code=%d out=%q", i, hcode, hout)
		}

		q := fmt.Sprintf(`{"session_id":"scale-hit-%d","turn_id":"t1","prompt":"Why does EnforceQuorumLease require lease_ttl in ADR-404?"}`, i)
		wantID := "dec-scale-quorum"
		if i%2 == 1 {
			q = fmt.Sprintf(`{"session_id":"scale-hit-%d","turn_id":"t1","prompt":"How was ERR_QUORUM_DEADLOCK_901 fixed?"}`, i)
			wantID = "sol-scale-deadlock"
		}
		st = time.Now()
		hout, _, hcode = env.runKN([]byte(q), nil, "hook", "claude", "UserPromptSubmit", "--root", root)
		hitDurs = append(hitDurs, time.Since(st))
		if hcode != 0 || !strings.Contains(hout, wantID) {
			t.Fatalf("scale HIT %d missed expected needle %q: code=%d out=%q", i, wantID, hcode, hout)
		}
	}

	_, missP50, missP95, _ := latencyStats(missDurs)
	_, hitP50, hitP95, hitMax := latencyStats(hitDurs)
	allDurs := append(append([]time.Duration(nil), missDurs...), hitDurs...)
	_, _, allP95, _ := latencyStats(allDurs)

	t.Logf("SCALE (%d files): init+sync=%v | incr_sync=%v | db_size=%.2f MB | MISS p50=%.2fms p95=%.2fms | HIT p50=%.2fms p95=%.2fms max=%.2fms | ALL p95=%.2fms",
		fileCount, syncDur.Round(time.Millisecond), incDur.Round(time.Millisecond),
		float64(dbSizeBytes)/(1024*1024),
		ms(missP50), ms(missP95), ms(hitP50), ms(hitP95), ms(hitMax), ms(allP95))

	if os.Getenv("CI") == "" {
		maxSync := 15 * time.Second
		if fileCount >= 10000 {
			maxSync = 30 * time.Second
		}
		if syncDur > maxSync {
			t.Errorf("initial sync for %d files took %v, want <= %v", fileCount, syncDur, maxSync)
		}
		if hitMax > 250*time.Millisecond {
			t.Errorf("scale cold HIT max %.2fms exceeded 250ms watchdog", ms(hitMax))
		}
		if allP95 > 75*time.Millisecond {
			t.Errorf("scale cold combined p95 %.2fms exceeded 75ms gate (hitP95=%.2fms)", ms(allP95), ms(hitP95))
		}
	}
}
