package index

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

func newTestProjectAndStore(t *testing.T) (string, *Store) {
	t.Helper()
	projDir := testutil.TempDir(t)
	stateBase := testutil.TempDir(t)
	canonRoot, err := workspace.ResolveRoot(projDir)
	if err != nil {
		t.Fatalf("ResolveRoot: %v", err)
	}
	stateDir, err := workspace.StateDir(canonRoot, stateBase)
	if err != nil {
		t.Fatalf("StateDir: %v", err)
	}
	st, err := Open(stateDir, canonRoot)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return canonRoot, st
}

func writeTestFile(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", rel, err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", rel, err)
	}
}

func assertZeroOrphans(t *testing.T, db *sql.DB) {
	t.Helper()
	checks := []struct {
		name string
		sql  string
	}{
		{"orphan_passages", `SELECT COUNT(*) FROM passages WHERE file_path NOT IN (SELECT path FROM files)`},
		{"orphan_fts", `SELECT COUNT(*) FROM passages_fts WHERE rowid NOT IN (SELECT id FROM passages)`},
		{"missing_fts", `SELECT COUNT(*) FROM passages WHERE id NOT IN (SELECT rowid FROM passages_fts)`},
		{"orphan_anchors", `SELECT COUNT(*) FROM file_anchors WHERE file_path NOT IN (SELECT path FROM files)`},
		{"orphan_symbols", `SELECT COUNT(*) FROM symbols WHERE file_path NOT IN (SELECT path FROM files)`},
		{"orphan_claims", `SELECT COUNT(*) FROM claims WHERE file_path NOT IN (SELECT path FROM files)`},
		{"orphan_extract_pages", `SELECT COUNT(*) FROM extract_pages WHERE file_path NOT IN (SELECT path FROM files)`},
	}
	for _, c := range checks {
		var n int
		if err := db.QueryRow(c.sql).Scan(&n); err != nil {
			t.Fatalf("check %s failed: %v", c.name, err)
		}
		if n != 0 {
			t.Fatalf("integrity violation %s: found %d rows", c.name, n)
		}
	}
}

func TestSyncFullAndIncrementalLifecycle(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "src/main.go", []byte("package main\n\ntype Engine struct{}\n\nfunc RunEngine() string { return \"ok\" }\n"))
	writeTestFile(t, root, "docs/spec.md", []byte("---\nid: spec-01\nstatus: active\nscope: prod\n---\n# Architecture\n\n| Service | Timeout |\n| --- | --- |\n| api | 250 ms |\n\nOriginalSpecMarker\n"))
	writeTestFile(t, root, ".brain/memory/decisions/d1.md", []byte("---\nid: dec-01\nstatus: accepted\nscope: core\n---\n# WAL Decision\n\nUse WAL mode for concurrent reads.\n"))
	writeTestFile(t, root, ".brain/wiki/notes.md", []byte("# Notlar\n\nEşzamanlı şifreli indeksleme mimarisi.\n"))
	writeTestFile(t, root, ".brain/.cache/scratch.md", []byte("# Ignored Cache\n\nShould never be indexed.\n"))
	writeTestFile(t, root, "assets/blob.bin", []byte{0x00, 0x01, 0x02, 0x03})

	s1, err := st.Sync(ctx, root, true)
	if err != nil {
		t.Fatalf("full Sync failed: %v", err)
	}
	if s1.Indexed != 4 || s1.Removed != 0 || s1.Errors != 0 {
		t.Fatalf("unexpected full sync stats: %+v", s1)
	}
	assertZeroOrphans(t, st.DB())

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Files != 4 || stats.DerivedFiles != 2 || stats.Passages == 0 || stats.Symbols == 0 || stats.Claims == 0 || stats.LastSyncAt == "" {
		t.Fatalf("unexpected store stats: %+v", stats)
	}

	// Verify derived flag & frontmatter fields.
	checkFileMeta := func(rel string, wantDerived int, wantID, wantStatus, wantScope string) {
		t.Helper()
		var der int
		var rid, rst, scp string
		err := st.DB().QueryRow(`SELECT derived, record_id, record_status, scope FROM files WHERE path = ?`, rel).Scan(&der, &rid, &rst, &scp)
		if err != nil {
			t.Fatalf("query file %s: %v", rel, err)
		}
		if der != wantDerived || rid != wantID || rst != wantStatus || scp != wantScope {
			t.Fatalf("file %s meta = (%d,%q,%q,%q), want (%d,%q,%q,%q)", rel, der, rid, rst, scp, wantDerived, wantID, wantStatus, wantScope)
		}
	}
	checkFileMeta("src/main.go", 0, "", "", "")
	checkFileMeta("docs/spec.md", 0, "spec-01", "active", "prod")
	checkFileMeta(".brain/memory/decisions/d1.md", 1, "dec-01", "accepted", "core")
	checkFileMeta(".brain/wiki/notes.md", 1, "", "", "")

	// Verify FTS5 bilingual match (direct + folded Turkish tokens).
	var matchPath string
	if err := st.DB().QueryRow(`SELECT p.file_path FROM passages_fts JOIN passages p ON p.id = passages_fts.rowid WHERE passages_fts MATCH ? LIMIT 1`, "eszamanli").Scan(&matchPath); err != nil {
		t.Fatalf("FTS5 Turkish folded match failed: %v", err)
	}
	if matchPath != ".brain/wiki/notes.md" {
		t.Fatalf("FTS5 match path = %q, want .brain/wiki/notes.md", matchPath)
	}

	// Incremental sync with no changes skips everything.
	s2, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("noop Sync failed: %v", err)
	}
	if s2.Skipped != 4 || s2.Indexed != 0 || s2.Removed != 0 {
		t.Fatalf("expected 4 skipped on noop sync, got %+v", s2)
	}

	// Edit docs/spec.md (also bump mtime to avoid same-tick filesystem granularity).
	writeTestFile(t, root, "docs/spec.md", []byte("---\nid: spec-01\nstatus: revised\nscope: staging\n---\n# Architecture\n\nUpdatedSpecMarker\n"))
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "docs", "spec.md"), future, future)

	s3, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("edit Sync failed: %v", err)
	}
	if s3.Indexed != 1 || s3.Skipped != 3 || s3.Removed != 0 {
		t.Fatalf("unexpected edit sync stats: %+v", s3)
	}
	checkFileMeta("docs/spec.md", 0, "spec-01", "revised", "staging")
	var oldHits, newHits int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'OriginalSpecMarker'`).Scan(&oldHits)
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'UpdatedSpecMarker'`).Scan(&newHits)
	if oldHits != 0 || newHits != 1 {
		t.Fatalf("FTS after edit: oldHits=%d newHits=%d, want 0 and 1", oldHits, newHits)
	}
	assertZeroOrphans(t, st.DB())

	// Rename src/main.go -> src/app.go.
	if err := os.Rename(filepath.Join(root, "src", "main.go"), filepath.Join(root, "src", "app.go")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	s4, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("rename Sync failed: %v", err)
	}
	if s4.Indexed != 1 || s4.Removed != 1 {
		t.Fatalf("unexpected rename sync stats: %+v", s4)
	}
	assertZeroOrphans(t, st.DB())

	// Delete .brain/wiki/notes.md.
	if err := os.Remove(filepath.Join(root, ".brain", "wiki", "notes.md")); err != nil {
		t.Fatalf("remove notes.md: %v", err)
	}
	s5, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("delete Sync failed: %v", err)
	}
	if s5.Removed != 1 {
		t.Fatalf("expected 1 removed, got %+v", s5)
	}
	assertZeroOrphans(t, st.DB())

	// Add docs/spec.md to .gitignore and src/app.go to .brain/.brain-ignore.
	writeTestFile(t, root, ".gitignore", []byte("docs/spec.md\n"))
	writeTestFile(t, root, ".brain/.brain-ignore", []byte("src/app.go\n"))
	s6, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("ignore Sync failed: %v", err)
	}
	if s6.Removed != 2 {
		t.Fatalf("expected 2 removed after ignore rules, got %+v", s6)
	}
	finalStats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("final Stats: %v", err)
	}
	if finalStats.Files != 1 || finalStats.DerivedFiles != 1 {
		t.Fatalf("expected 1 remaining derived file, got %+v", finalStats)
	}
	assertZeroOrphans(t, st.DB())
}

func buildTestPDF() []byte {
	var objects []string
	add := func(body string) int {
		objects = append(objects, body)
		return len(objects)
	}
	flate := func(raw []byte) []byte {
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return buf.Bytes()
	}
	stream := func(dict string, raw []byte) string {
		if dict != "" {
			return fmt.Sprintf("<< %s /Length %d >>\nstream\n%s\nendstream", dict, len(raw), string(raw))
		}
		return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(raw), string(raw))
	}

	fontObj := add(`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>`)
	c1 := add(stream(`/Filter /FlateDecode`, flate([]byte("BT /F1 12 Tf 72 720 Td (AlphaPdfPageOne) Tj ET"))))
	c2 := add(stream(``, []byte("BT /F1 12 Tf 72 720 Td (BetaPdfPageTwo) Tj ET")))
	p1 := add(fmt.Sprintf(`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, c1))
	p2 := add(fmt.Sprintf(`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>`, fontObj, c2))
	pagesObj := add(fmt.Sprintf(`<< /Type /Pages /Kids [%d 0 R %d 0 R] /Count 2 >>`, p1, p2))
	rootObj := add(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, rootObj, xrefPos)
	return buf.Bytes()
}

func TestSyncPDFExtractPagesAtomicity(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "docs/manual.pdf", buildTestPDF())
	res, err := st.Sync(ctx, root, true)
	if err != nil {
		t.Fatalf("PDF Sync failed: %v", err)
	}
	if res.Indexed != 1 || res.Errors != 0 {
		t.Fatalf("unexpected PDF sync stats: %+v", res)
	}
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.ExtractPages != 2 || stats.Passages != 2 {
		t.Fatalf("expected 2 extract_pages and 2 passages, got %+v", stats)
	}
	var hits int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'BetaPdfPageTwo'`).Scan(&hits); err != nil || hits != 1 {
		t.Fatalf("FTS PDF match = %d (err=%v), want 1", hits, err)
	}
	assertZeroOrphans(t, st.DB())

	// Deleting PDF removes extract_pages + passages + passages_fts atomically.
	if err := os.Remove(filepath.Join(root, "docs", "manual.pdf")); err != nil {
		t.Fatalf("remove pdf: %v", err)
	}
	res2, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("PDF delete Sync failed: %v", err)
	}
	if res2.Removed != 1 {
		t.Fatalf("expected 1 removed, got %+v", res2)
	}
	stats2, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats after delete: %v", err)
	}
	if stats2.Files != 0 || stats2.ExtractPages != 0 || stats2.Passages != 0 {
		t.Fatalf("expected empty store after PDF delete, got %+v", stats2)
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncPathsIncrementalAndDeletion(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "a.md", []byte("# A\nAlphaInitial\n"))
	writeTestFile(t, root, "b.md", []byte("# B\nBetaInitial\n"))
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	writeTestFile(t, root, "a.md", []byte("# A\nAlphaUpdated\n"))
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "a.md"), future, future)
	writeTestFile(t, root, "c.md", []byte("# C\nGammaAdded\n"))
	writeTestFile(t, root, ".gitignore", []byte("ignored.md\n"))
	writeTestFile(t, root, "ignored.md", []byte("# Ignored\nShouldNotIndex\n"))
	if err := os.Remove(filepath.Join(root, "b.md")); err != nil {
		t.Fatalf("remove b.md: %v", err)
	}

	res, err := st.SyncPaths(ctx, root, []string{"a.md", "b.md", "c.md", "ignored.md"})
	if err != nil {
		t.Fatalf("SyncPaths failed: %v", err)
	}
	if res.Indexed != 2 || res.Removed != 1 {
		t.Fatalf("unexpected SyncPaths stats: %+v", res)
	}
	assertZeroOrphans(t, st.DB())

	// Newly ignored existing file is removed by SyncPaths.
	writeTestFile(t, root, ".brain/.brain-ignore", []byte("c.md\n"))
	res2, err := st.SyncPaths(ctx, root, []string{"c.md"})
	if err != nil {
		t.Fatalf("SyncPaths ignore removal failed: %v", err)
	}
	if res2.Removed != 1 {
		t.Fatalf("expected 1 removed for newly ignored path, got %+v", res2)
	}

	// Touch a.md (mtime changes, content SHA-256 unchanged) -> skipped and mtime updated.
	touchTime := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "a.md"), touchTime, touchTime)
	resTouch, err := st.SyncPaths(ctx, root, []string{"a.md", "../outside.md", "/etc/passwd"})
	if err != nil {
		t.Fatalf("SyncPaths touch+escape failed: %v", err)
	}
	if resTouch.Skipped != 1 || resTouch.Indexed != 0 || resTouch.Errors != 2 {
		t.Fatalf("expected Skipped=1 Indexed=0 Errors=2, got %+v", resTouch)
	}

	stats, _ := st.Stats(ctx)
	if stats.Files != 1 {
		t.Fatalf("expected 1 file remaining, got %+v", stats)
	}
	assertZeroOrphans(t, st.DB())
}

func buildEncryptedTestPDF() []byte {
	var objects []string
	add := func(body string) int {
		objects = append(objects, body)
		return len(objects)
	}
	pagesObj := add(`<< /Type /Pages /Kids [] /Count 0 >>`)
	rootObj := add(fmt.Sprintf(`<< /Type /Catalog /Pages %d 0 R >>`, pagesObj))
	encObj := add(`<< /Filter /Standard /V 2 /R 3 /Length 128 >>`)

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R /Encrypt %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, rootObj, encObj, xrefPos)
	return buf.Bytes()
}

func TestSyncPDFEncryptedAndMalformedResilience(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "docs/ok.md", []byte("# OK\nHealthyDocument\n"))
	writeTestFile(t, root, "docs/encrypted.pdf", buildEncryptedTestPDF())
	writeTestFile(t, root, "docs/broken.pdf", []byte("%PDF-1.4\nnot-a-valid-xref"))

	res, err := st.Sync(ctx, root, true)
	if err != nil {
		t.Fatalf("Sync should not abort on bad PDFs: %v", err)
	}
	if res.Indexed != 1 || res.Errors != 2 {
		t.Fatalf("unexpected sync stats: %+v (want Indexed=1 Errors=2)", res)
	}
	assertZeroOrphans(t, st.DB())

	checkStatus := func(rel, want string) {
		t.Helper()
		var got string
		if err := st.DB().QueryRow(`SELECT status FROM files WHERE path = ?`, rel).Scan(&got); err != nil {
			t.Fatalf("query status for %s: %v", rel, err)
		}
		if got != want {
			t.Fatalf("status(%s) = %q, want %q", rel, got, want)
		}
	}
	checkStatus("docs/ok.md", extract.StatusOK)
	checkStatus("docs/encrypted.pdf", extract.StatusEncrypted)
	checkStatus("docs/broken.pdf", extract.StatusUnsupported)

	// Next incremental sync must skip unchanged bad PDFs cleanly without errors.
	res2, err := st.Sync(ctx, root, false)
	if err != nil {
		t.Fatalf("second incremental Sync failed: %v", err)
	}
	if res2.Skipped != 3 || res2.Indexed != 0 || res2.Errors != 0 {
		t.Fatalf("expected Skipped=3 Indexed=0 Errors=0, got %+v", res2)
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncPathsBackslashAndCaseInsensitivePaths(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "docs/spec.md", []byte("# Spec\nBackslashPathContent\n"))
	writeTestFile(t, root, ".brain/.cache/scratch.md", []byte("# Cache\nMustBeExcluded\n"))
	writeTestFile(t, root, ".brain/memory/d1.md", []byte("# Decision\nMixedCaseDerived\n"))

	inputs := []string{"docs/spec.md", ".Brain/.cache/scratch.md", ".Brain/Memory/d1.md"}
	if runtime.GOOS == "windows" {
		inputs = []string{`docs\spec.md`, `.Brain\.cache\scratch.md`, `.Brain\Memory\d1.md`}
	}
	res, err := st.SyncPaths(ctx, root, inputs)
	if err != nil {
		t.Fatalf("SyncPaths failed: %v", err)
	}
	if res.Errors != 0 {
		t.Fatalf("unexpected errors: %+v", res)
	}
	assertZeroOrphans(t, st.DB())

	var specDerived int
	if err := st.DB().QueryRow(`SELECT derived FROM files WHERE path = 'docs/spec.md'`).Scan(&specDerived); err != nil || specDerived != 0 {
		t.Fatalf("docs/spec.md derived = %d (err=%v), want 0", specDerived, err)
	}

	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		var cacheCount int
		_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE LOWER(path) LIKE '.brain/.cache/%'`).Scan(&cacheCount)
		if cacheCount != 0 {
			t.Fatalf("expected .brain/.cache/scratch.md excluded, found %d rows", cacheCount)
		}
		var memDerived int
		if err := st.DB().QueryRow(`SELECT derived FROM files WHERE path = '.brain/memory/d1.md'`).Scan(&memDerived); err != nil || memDerived != 1 {
			t.Fatalf(".brain/memory/d1.md derived = %d (err=%v), want 1", memDerived, err)
		}
	}

	// Verify SafeJoin failure in SyncPaths cleans up stale DB entries when present.
	if _, err := st.DB().Exec(`INSERT INTO files(path, sha256, mtime_ns, size_bytes, kind, status, derived, updated_at) VALUES ('../stale.md', 'abc', 1, 1, 'markdown', 'ok', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed stale row: %v", err)
	}
	resStale, err := st.SyncPaths(ctx, root, []string{"../stale.md"})
	if err != nil {
		t.Fatalf("SyncPaths stale escape failed: %v", err)
	}
	if resStale.Removed != 1 || resStale.Errors != 1 {
		t.Fatalf("expected Removed=1 Errors=1 for stale escaping entry, got %+v", resStale)
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncAtomicRollbackOnSimulatedCrash(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "v1.md", []byte("# V1\nInitialCommittedToken\n"))
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	writeTestFile(t, root, "v1.md", []byte("# V1\nCrashedUncommittedToken\n"))
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "v1.md"), future, future)
	writeTestFile(t, root, "v2.md", []byte("# V2\nSecondUncommittedToken\n"))

	simErr := errors.New("simulated crash before commit")
	st.beforeCommitHook = func() error { return simErr }
	t.Cleanup(func() { st.beforeCommitHook = nil })

	_, err := st.Sync(ctx, root, false)
	if !errors.Is(err, simErr) {
		t.Fatalf("expected simulated crash error, got %v", err)
	}
	st.beforeCommitHook = nil

	// Previous committed snapshot must remain completely intact.
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Files != 1 {
		t.Fatalf("expected 1 committed file after rollback, got %d", stats.Files)
	}
	var oldHits, crashHits int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'InitialCommittedToken'`).Scan(&oldHits)
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'CrashedUncommittedToken'`).Scan(&crashHits)
	if oldHits != 1 || crashHits != 0 {
		t.Fatalf("snapshot mismatch after rollback: oldHits=%d crashHits=%d", oldHits, crashHits)
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncVaultMismatch(t *testing.T) {
	_, st := newTestProjectAndStore(t)
	otherDir := testutil.TempDir(t)
	ctx := context.Background()

	if _, err := st.Sync(ctx, otherDir, false); !errors.Is(err, ErrVaultMismatch) {
		t.Fatalf("Sync mismatch err = %v, want ErrVaultMismatch", err)
	}
	if _, err := st.SyncPaths(ctx, otherDir, []string{"a.md"}); !errors.Is(err, ErrVaultMismatch) {
		t.Fatalf("SyncPaths mismatch err = %v, want ErrVaultMismatch", err)
	}
}

func TestConcurrentSyncAndReaders(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "base.md", []byte("# Base\nConcurrentStableToken\n"))
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	stop := make(chan struct{})

	// 4 concurrent reader goroutines under WAL mode.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if _, err := st.Stats(ctx); err != nil {
						errCh <- fmt.Errorf("reader Stats: %w", err)
						return
					}
					var c int
					if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH 'ConcurrentStableToken'`).Scan(&c); err != nil {
						errCh <- fmt.Errorf("reader MATCH: %w", err)
						return
					}
					if c < 1 {
						errCh <- fmt.Errorf("reader saw missing committed row: count=%d", c)
						return
					}
				}
			}
		}()
	}

	// 3 concurrent writer goroutines serialized by sync.lock.
	var writerWG sync.WaitGroup
	for w := 0; w < 3; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			rel := fmt.Sprintf("w%d.md", id)
			for iter := 0; iter < 4; iter++ {
				writeTestFile(t, root, rel, []byte(fmt.Sprintf("# Worker %d\nIteration %d\n", id, iter)))
				if iter%2 == 0 {
					if _, err := st.SyncPaths(ctx, root, []string{rel}); err != nil {
						errCh <- fmt.Errorf("writer %d SyncPaths: %w", id, err)
						return
					}
				} else {
					if _, err := st.Sync(ctx, root, false); err != nil {
						errCh <- fmt.Errorf("writer %d Sync: %w", id, err)
						return
					}
				}
			}
		}(w)
	}

	writerWG.Wait()
	close(stop)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncHeadingSecretRedactionAndBrainIgnoreSyncPathsAndLockLost(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	secretKey := "AKIA" + "IOSFODNN7EXAMPLE"
	writeTestFile(t, root, "docs/secret-head.md", []byte("# Config "+secretKey+"\n\nClean body text.\n"))
	writeTestFile(t, root, "docs/drop-me.md", []byte("# Drop\nWill be ignored via .brain/.brain-ignore.\n"))
	writeTestFile(t, root, ".brain/memory/solved/drift.md", []byte("---\nid: sol-drift-01\nkind: solved\nstatus: active\nerror_signatures:\n  - ERR_TOKEN_DRIFT_99\nevidence:\n  - path: internal/auth/token.go\n---\n# Drift Fix\nUse monotonic clock.\n"))

	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Secret inside heading must never reach SQLite passages or passages_fts.
	var leakedPassages, leakedFTS int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages WHERE heading LIKE ? OR body LIKE ?`, "%"+secretKey+"%", "%"+secretKey+"%").Scan(&leakedPassages)
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM passages_fts WHERE passages_fts MATCH ?`, secretKey).Scan(&leakedFTS)
	if leakedPassages != 0 || leakedFTS != 0 {
		t.Fatalf("heading secret leaked into SQLite: passages=%d fts=%d", leakedPassages, leakedFTS)
	}

	// Verify typed kind, error_signatures, and evidence_paths on .brain/memory/ record.
	var kind, errSigs, evidPaths string
	if err := st.DB().QueryRow(`SELECT kind, error_signatures, evidence_paths FROM files WHERE path = '.brain/memory/solved/drift.md'`).Scan(&kind, &errSigs, &evidPaths); err != nil {
		t.Fatalf("query drift.md metadata: %v", err)
	}
	if kind != "solved" || errSigs != "ERR_TOKEN_DRIFT_99" || evidPaths != "internal/auth/token.go" {
		t.Fatalf("drift.md metadata = (%q,%q,%q), want (solved, ERR_TOKEN_DRIFT_99, internal/auth/token.go)", kind, errSigs, evidPaths)
	}

	// SyncPaths on .brain/.brain-ignore alone must purge newly ignored existing files atomically.
	writeTestFile(t, root, ".brain/.brain-ignore", []byte("docs/drop-me.md\n"))
	res, err := st.SyncPaths(ctx, root, []string{".brain/.brain-ignore"})
	if err != nil {
		t.Fatalf("SyncPaths .brain/.brain-ignore: %v", err)
	}
	if res.Removed != 1 {
		t.Fatalf("expected 1 removed via .brain/.brain-ignore SyncPaths, got %+v", res)
	}
	var dropCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = 'docs/drop-me.md'`).Scan(&dropCount)
	if dropCount != 0 {
		t.Fatalf("expected docs/drop-me.md purged from files, found %d", dropCount)
	}
	assertZeroOrphans(t, st.DB())

	// Lock loss right before COMMIT must abort and roll back with ErrLockLost.
	writeTestFile(t, root, "docs/uncommitted.md", []byte("# Uncommitted\nLostLockMarker\n"))
	st.beforeCommitHook = func() error {
		return os.WriteFile(filepath.Join(st.stateDir, "sync.lock"), []byte(`{"pid":99999,"token":"reclaimed-by-other","created_at":"2026-12-02T00:00:00Z"}`), 0o600)
	}
	t.Cleanup(func() { st.beforeCommitHook = nil })

	_, err = st.Sync(ctx, root, false)
	if !errors.Is(err, ErrLockLost) {
		t.Fatalf("expected ErrLockLost when lock reclaimed before commit, got %v", err)
	}
	st.beforeCommitHook = nil

	var lostCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = 'docs/uncommitted.md'`).Scan(&lostCount)
	if lostCount != 0 {
		t.Fatalf("expected rollback on ErrLockLost, but docs/uncommitted.md was committed")
	}
	assertZeroOrphans(t, st.DB())
}

func TestSyncPathsSweepsBrainMemoryWhenAutoJournalChanged(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, "docs/other.md", []byte("# Other\nInitial.\n"))
	writeTestFile(t, root, ".brain/memory/decisions/old.md", []byte("---\nschema_version: 2\nid: dec-old\nkind: decision\ntitle: Old\nstatus: active\n---\nOld.\n"))
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Simulate a crash AFTER auto-journal.json committed a new ADR + superseding old.md,
	// BEFORE SyncPaths could update index.sqlite3.
	writeTestFile(t, root, ".brain/memory/decisions/old.md", []byte("---\nschema_version: 2\nid: dec-old\nkind: decision\ntitle: Old\nstatus: superseded\nsuperseded_by: dec-new\n---\nOld.\n"))
	writeTestFile(t, root, ".brain/memory/decisions/new.md", []byte("---\nschema_version: 2\nid: dec-new\nkind: decision\ntitle: New\nstatus: active\n---\nNew.\n"))
	if err := os.WriteFile(filepath.Join(st.stateDir, "auto-journal.json"), []byte(`{"schema_version":1,"entries":[{"record_id":"dec-new"}]}`), 0o600); err != nil {
		t.Fatalf("write auto-journal.json: %v", err)
	}

	// Next narrow SyncPaths only receives an unrelated changed file.
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nUpdated.\n"))
	if _, err := st.SyncPaths(ctx, root, []string{"docs/other.md"}); err != nil {
		t.Fatalf("SyncPaths after journal crash: %v", err)
	}
	var oldStatus, newStatus string
	if err := st.DB().QueryRow(`SELECT record_status FROM files WHERE path = '.brain/memory/decisions/old.md'`).Scan(&oldStatus); err != nil {
		t.Fatalf("query old.md: %v", err)
	}
	if err := st.DB().QueryRow(`SELECT record_status FROM files WHERE path = '.brain/memory/decisions/new.md'`).Scan(&newStatus); err != nil {
		t.Fatalf("query new.md: %v", err)
	}
	if oldStatus != "superseded" || newStatus != "active" {
		t.Fatalf("expected old=superseded and new=active after auto-journal sweep, got old=%q new=%q", oldStatus, newStatus)
	}

	// Simulate crash after undo deleted new.md and updated auto-journal.json.
	if err := os.Remove(filepath.Join(root, ".brain", "memory", "decisions", "new.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.stateDir, "auto-journal.json"), []byte(`{"schema_version":1,"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SyncPaths(ctx, root, []string{"docs/other.md"}); err != nil {
		t.Fatalf("SyncPaths after undo crash: %v", err)
	}
	var newCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = '.brain/memory/decisions/new.md'`).Scan(&newCount)
	if newCount != 0 {
		t.Fatalf("expected deleted .brain/memory/decisions/new.md removed from index via auto-journal sweep, found %d", newCount)
	}

	// Sol Tur-22 P1-3: ignored subdirectory under .brain/memory/ (including chmod 0000 on POSIX)
	// must be skipped before reading and MUST NOT block unrelated incremental SyncPaths.
	writeTestFile(t, root, ".gitignore", []byte(".brain/memory/private/\n"))
	writeTestFile(t, root, ".brain/memory/private/secret.md", []byte("---\nschema_version: 2\nid: dec-secret\n---\nSecret.\n"))
	privDir := filepath.Join(root, ".brain", "memory", "private")
	if runtime.GOOS != "windows" {
		_ = os.Chmod(privDir, 0o000)
		t.Cleanup(func() { _ = os.Chmod(privDir, 0o755) })
	}
	if err := os.WriteFile(filepath.Join(st.stateDir, "auto-journal.json"), []byte(`{"schema_version":1,"revision":99,"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nAfter ignored private dir.\n"))
	stPriv, err := st.SyncPaths(ctx, root, []string{"docs/other.md"})
	if err != nil {
		t.Fatalf("SyncPaths blocked by ignored .brain/memory/private dir: %v", err)
	}
	if stPriv.Errors != 0 {
		t.Fatalf("expected 0 errors when .brain/memory/private is ignored, got %+v", stPriv)
	}
	var privCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = '.brain/memory/private/secret.md'`).Scan(&privCount)
	if privCount != 0 {
		t.Fatalf("expected ignored .brain/memory/private/secret.md excluded from index, found %d", privCount)
	}

	// Sol Tur-23 P1-2: concurrent SyncPaths while auto-journal.json has an active `pending` WAL intent
	// MUST NOT advance auto_journal_sig; if the auto-writer subsequently writes a new ADR and crashes
	// before clearing `pending`, the next unrelated SyncPaths MUST still sweep .brain/memory/ and index it.
	pendingJSON := `{"schema_version":1,"revision":100,"pending":{"record_id":"dec-inflight","rel_path":".brain/memory/decisions/inflight.md"},"entries":[]}`
	if err := os.WriteFile(filepath.Join(st.stateDir, "auto-journal.json"), []byte(pendingJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nWhile pending active.\n"))
	if _, err := st.SyncPaths(ctx, root, []string{"docs/other.md"}); err != nil {
		t.Fatalf("SyncPaths during pending WAL: %v", err)
	}
	// Auto-writer now writes the ADR to disk and crashes BEFORE updating auto-journal.json!
	writeTestFile(t, root, ".brain/memory/decisions/inflight.md", []byte("---\nschema_version: 2\nid: dec-inflight\nkind: decision\ntitle: Inflight\nstatus: active\n---\nInflight.\n"))
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nAfter crash with same pending journal.\n"))
	if _, err := st.SyncPaths(ctx, root, []string{"docs/other.md"}); err != nil {
		t.Fatalf("SyncPaths after crash with unchanged pending journal: %v", err)
	}
	var inflightStatus string
	if err := st.DB().QueryRow(`SELECT record_status FROM files WHERE path = '.brain/memory/decisions/inflight.md'`).Scan(&inflightStatus); err != nil {
		t.Fatalf("expected inflight.md swept & indexed despite unchanged pending journal: %v", err)
	}
	if inflightStatus != "active" {
		t.Fatalf("expected inflight.md status=active, got %q", inflightStatus)
	}
	assertZeroOrphans(t, st.DB())
}

func TestExtractEvidenceMetaFailsClosedOnExplicitNullOrEmptySHA256(t *testing.T) {
	cases := []struct {
		name string
		fm   map[string]any
	}{
		{
			name: "explicit_null_sha256",
			fm: map[string]any{
				"evidence": []any{map[string]any{"path": "src/auth.go", "sha256": nil}},
			},
		},
		{
			name: "explicit_empty_sha256",
			fm: map[string]any{
				"evidence": []any{map[string]any{"path": "src/auth.go", "sha256": "   "}},
			},
		},
		{
			name: "mixed_case_invalid_sha256",
			fm: map[string]any{
				"evidence": []any{map[string]any{"Path": "src/auth.go", "SHA256": ""}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, hashesJSON := ExtractEvidenceMeta(tc.fm)
			if hashesJSON != `{"src/auth.go":"__invalid__"}` {
				t.Fatalf("%s: expected fail-closed __invalid__ pin for src/auth.go, got %q", tc.name, hashesJSON)
			}
		})
	}
	// Omitting sha256 entirely remains an unpinned path (no invalid hash marker).
	paths, hashesJSON := ExtractEvidenceMeta(map[string]any{
		"evidence": []any{map[string]any{"path": "src/auth.go"}},
	})
	if len(paths) != 1 || paths[0] != "src/auth.go" || hashesJSON != "" {
		t.Fatalf("expected unpinned evidence path without sha256 key to have empty hashes, got paths=%v hashes=%q", paths, hashesJSON)
	}
}

func TestSyncSnapshotsGitInfoExcludeBeforeCommit(t *testing.T) {
	root, st := newTestProjectAndStore(t)
	ctx := context.Background()

	writeTestFile(t, root, ".git/info/exclude", []byte("# initial\n"))
	writeTestFile(t, root, "docs/secret.md", []byte("# Secret\nSecretExcludeToken\n"))
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nInitial.\n"))

	// Mutate .git/info/exclude RIGHT BEFORE Sync commits its batch (after Sync already loaded the old rules).
	st.beforeCommitHook = func() error {
		return os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("docs/secret.md\n"), 0o644)
	}
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatalf("Sync with concurrent git exclude update: %v", err)
	}
	st.beforeCommitHook = nil

	// Sync MUST have persisted the pre-walk git_exclude_sig, NOT the post-walk unapplied one,
	// so the very next narrow SyncPaths detects the change and purges docs/secret.md.
	if !st.gitExcludeChanged(ctx, root) {
		t.Fatal("expected gitExcludeChanged=true when .git/info/exclude changed during Sync")
	}
	writeTestFile(t, root, "docs/other.md", []byte("# Other\nUpdated.\n"))
	if _, err := st.SyncPaths(ctx, root, []string{"docs/other.md"}); err != nil {
		t.Fatalf("SyncPaths after concurrent git exclude change: %v", err)
	}
	var secretCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM files WHERE path = 'docs/secret.md'`).Scan(&secretCount)
	if secretCount != 0 {
		t.Fatalf("expected docs/secret.md purged after concurrent .git/info/exclude change, found %d", secretCount)
	}
	assertZeroOrphans(t, st.DB())
}

// A newer kn must read every file again once, because the file hashes do not
// change when its extractors do.
func TestSyncRebuildsAnIndexBuiltByAnOlderVersion(t *testing.T) {
	ctx, root, state := context.Background(), testutil.TempDir(t), testutil.TempDir(t)
	for name, body := range map[string]string{"a.md": "# Alpha\n\nalpha body\n", "b.md": "# Beta\n\nbeta body\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := Open(state, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sync := func(paths ...string) SyncStats {
		t.Helper()
		var stats SyncStats
		if len(paths) > 0 {
			stats, err = st.SyncPaths(ctx, root, paths)
		} else {
			stats, err = st.Sync(ctx, root, false)
		}
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}
	needsRebuild := func() bool {
		t.Helper()
		ro, err := OpenReadOnly(state, root)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		return ro.NeedsRebuild()
	}
	if got := sync(); got.Indexed != 2 || needsRebuild() {
		t.Fatalf("first sync: %+v rebuild=%v", got, needsRebuild())
	}
	if got := sync(); got.Indexed != 0 || got.Skipped != 2 {
		t.Fatalf("unchanged files were read again: %+v", got)
	}
	set := func(version string) {
		t.Helper()
		if _, err := st.DB().Exec(`UPDATE metadata SET value = ? WHERE key = ?`, version, builtByKey); err != nil {
			t.Fatal(err)
		}
	}
	for _, older := range []string{"2.6.2", ""} {
		for _, paths := range [][]string{nil, {"a.md"}} {
			set(older)
			if !needsRebuild() {
				t.Fatalf("index of %q must be due for a rebuild", older)
			}
			if got := sync(paths...); got.Indexed != 2 || needsRebuild() {
				t.Fatalf("index of %q, paths %v: %+v rebuild=%v", older, paths, got, needsRebuild())
			}
		}
	}
	// An older kn must not undo the work of a newer one.
	set("99.0.0")
	if got := sync(); needsRebuild() || got.Indexed != 0 {
		t.Fatalf("index of a newer version was rebuilt: %+v", got)
	}
	// A file that cannot be extracted must not make every later sync a full one.
	if err := os.WriteFile(filepath.Join(root, "broken.docx"), []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	set("2.6.2")
	if got := sync(); got.Errors == 0 {
		t.Fatalf("expected an extraction error: %+v", got)
	}
	if got := sync(); needsRebuild() || got.Indexed != 0 || got.Skipped < 2 {
		t.Fatalf("a broken file causes endless rebuilds: %+v rebuild=%v", got, needsRebuild())
	}
}
