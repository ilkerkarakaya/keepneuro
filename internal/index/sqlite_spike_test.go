package index_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestSQLiteWALAndFTS5Spike(t *testing.T) {
	dbPath := filepath.Join(testutil.TempDir(t), "spike.db")

	db, err := index.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	// Verify WAL journal mode.
	var journalMode string
	if err := db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode failed: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	// Verify busy_timeout=20.
	var busyTimeout int
	if err := db.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout failed: %v", err)
	}
	if busyTimeout != 20 {
		t.Fatalf("expected busy_timeout=20, got %d", busyTimeout)
	}

	// Create FTS5 virtual table.
	_, err = db.Exec(`
		CREATE VIRTUAL TABLE passages_fts USING fts5(
			doc_id UNINDEXED,
			title,
			body,
			tokenize = 'unicode61'
		);
	`)
	if err != nil {
		t.Fatalf("CREATE VIRTUAL TABLE FTS5 failed: %v", err)
	}

	// Insert bilingual Turkish + English passages.
	passages := []struct {
		docID string
		title string
		body  string
	}{
		{
			docID: "doc-1",
			title: "Veritabanı Mimarisi ve İndeksleme",
			body:  "SQLite WAL modu eşzamanlı okuma performansını artırır; Türkçe karakterler ğüşöçıİĞÜŞÖÇ arama motorunda doğru işlenmelidir.",
		},
		{
			docID: "doc-2",
			title: "Pure-Go Extraction Pipeline",
			body:  "KeepNeuro extracts PDF documents and indexes bilingual engineering notes with deterministic FTS5 retrieval under fifteen milliseconds.",
		},
		{
			docID: "doc-3",
			title: "Önbellek ve Hata Ayıklama Kararları",
			body:  "Bozuk akışlar ve şifreli dosyalar güvenli biçimde ayrıştırılmalı, bellek sınırı aşımı engellenmelidir.",
		},
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx failed: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO passages_fts(doc_id, title, body) VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	for _, p := range passages {
		if _, err := stmt.Exec(p.docID, p.title, p.body); err != nil {
			t.Fatalf("insert %s failed: %v", p.docID, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx failed: %v", err)
	}

	// Warm up FTS5 query cache with one query.
	var warmupID string
	if err := db.QueryRow(`SELECT doc_id FROM passages_fts WHERE passages_fts MATCH ? LIMIT 1`, "SQLite").Scan(&warmupID); err != nil {
		t.Fatalf("warmup MATCH query failed: %v", err)
	}

	// Measure warm bilingual MATCH queries.
	queries := []struct {
		name   string
		term   string
		wantID string
	}{
		{name: "turkish_diacritics", term: "eşzamanlı", wantID: "doc-1"},
		{name: "turkish_all_chars", term: "ğüşöçıİĞÜŞÖÇ", wantID: "doc-1"},
		{name: "english_phrase", term: "deterministic AND FTS5", wantID: "doc-2"},
		{name: "turkish_security", term: "şifreli", wantID: "doc-3"},
	}

	for _, q := range queries {
		t.Run(q.name, func(t *testing.T) {
			const iters = 100
			start := time.Now()
			var gotID string
			for i := 0; i < iters; i++ {
				err := db.QueryRow(`SELECT doc_id FROM passages_fts WHERE passages_fts MATCH ? ORDER BY bm25(passages_fts) LIMIT 1`, q.term).Scan(&gotID)
				if err != nil {
					t.Fatalf("MATCH %q failed on iter %d: %v", q.term, i, err)
				}
				if gotID != q.wantID {
					t.Fatalf("MATCH %q returned %q, want %q", q.term, gotID, q.wantID)
				}
			}
			totalElapsed := time.Since(start)
			avgLatency := totalElapsed / iters
			t.Logf("warm FTS5 MATCH %q -> %s avg %.4f ms/query (%d iters in %v)",
				q.term, gotID, float64(avgLatency.Nanoseconds())/1e6, iters, totalElapsed)
			if avgLatency >= 15*time.Millisecond {
				t.Fatalf("warm FTS5 MATCH %q avg %v exceeds 15ms budget", q.term, avgLatency)
			}
		})
	}
}
