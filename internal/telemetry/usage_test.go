package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestUsageStoreConcurrentSessionCapAndDedup(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	const (
		sessionID  = "sess-concurrent"
		sessionCap = 600
		workers    = 16
	)

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		admitted []DeliveredItem
		errs     []error
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			turnKey := fmt.Sprintf("turn-%02d", idx)
			cands := []DeliveredItem{
				{RecordID: "rec-shared", RecordSHA: "sha-shared", Tokens: 90},
				{RecordID: fmt.Sprintf("rec-%02d", idx), RecordSHA: fmt.Sprintf("sha-%02d", idx), Tokens: 80},
				{RecordID: fmt.Sprintf("rec-%02d", idx), RecordSHA: fmt.Sprintf("sha-%02d", idx), Tokens: 80}, // intra-turn dup
				{RecordID: "rec-zero", RecordSHA: "sha-zero", Tokens: 0},
			}
			got, err := store.ReserveAndRecord(ctx, sessionID, turnKey, cands, sessionCap)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			admitted = append(admitted, got...)
		}(i)
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}

	seen := map[string]bool{}
	totalTokens := 0
	for _, it := range admitted {
		if it.Tokens <= 0 {
			t.Fatalf("admitted non-positive token item: %+v", it)
		}
		key := it.RecordID + "@" + it.RecordSHA
		if seen[key] {
			t.Fatalf("duplicate admission of %s", key)
		}
		seen[key] = true
		totalTokens += it.Tokens
	}
	if totalTokens > sessionCap {
		t.Fatalf("total admitted tokens %d exceeded cap %d", totalTokens, sessionCap)
	}
	if totalTokens == 0 {
		t.Fatalf("expected at least some items admitted")
	}

	rem, err := store.RemainingBudget(ctx, sessionID, sessionCap)
	if err != nil {
		t.Fatalf("RemainingBudget: %v", err)
	}
	if rem != sessionCap-totalTokens {
		t.Fatalf("RemainingBudget = %d, want %d", rem, sessionCap-totalTokens)
	}

	deliv, err := store.DeliveredMap(ctx, sessionID)
	if err != nil {
		t.Fatalf("DeliveredMap: %v", err)
	}
	if len(deliv) != len(admitted) {
		t.Fatalf("DeliveredMap len = %d, want %d", len(deliv), len(admitted))
	}
	for _, it := range admitted {
		if deliv[it.RecordID] != it.RecordSHA {
			t.Fatalf("DeliveredMap[%q] = %q, want %q", it.RecordID, deliv[it.RecordID], it.RecordSHA)
		}
	}
}

func TestUsageStoreTurnKeyIdempotency(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	first, err := store.ReserveAndRecord(ctx, "sess-1", "turn-pre-1", []DeliveredItem{
		{RecordID: "rec-a", RecordSHA: "sha-1", Tokens: 120},
	}, 0) // defaults to 600
	if err != nil {
		t.Fatalf("first ReserveAndRecord: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first admitted len = %d, want 1", len(first))
	}

	// Replaying the exact same (sessionID, turnKey) must return empty and not mutate counters.
	replay, err := store.ReserveAndRecord(ctx, "sess-1", "turn-pre-1", []DeliveredItem{
		{RecordID: "rec-a", RecordSHA: "sha-1", Tokens: 120},
		{RecordID: "rec-b", RecordSHA: "sha-2", Tokens: 100},
	}, 600)
	if err != nil {
		t.Fatalf("replay ReserveAndRecord: %v", err)
	}
	if len(replay) != 0 {
		t.Fatalf("replay admitted len = %d, want 0 (idempotent)", len(replay))
	}

	// RecordAbstain on an already-recorded turnKey is also a no-op.
	if err := store.RecordAbstain(ctx, "sess-1", "turn-pre-1"); err != nil {
		t.Fatalf("RecordAbstain existing turn: %v", err)
	}

	// RecordAbstain on a fresh turnKey is idempotent on replay.
	if err := store.RecordAbstain(ctx, "sess-1", "turn-abstain-1"); err != nil {
		t.Fatalf("RecordAbstain 1: %v", err)
	}
	if err := store.RecordAbstain(ctx, "sess-1", "turn-abstain-1"); err != nil {
		t.Fatalf("RecordAbstain 2: %v", err)
	}

	rem, err := store.RemainingBudget(ctx, "sess-1", 0)
	if err != nil {
		t.Fatalf("RemainingBudget: %v", err)
	}
	if rem != 780 {
		t.Fatalf("RemainingBudget = %d, want 780", rem)
	}

	sum, err := store.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.TurnsInjected != 1 || sum.TurnsAbstained != 1 || sum.TotalTokens != 120 || sum.UniqueDelivered != 1 {
		t.Fatalf("unexpected Summary: %+v", sum)
	}
}

func TestUsageStoreUpdatedSHAAdmitted(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	got1, err := store.ReserveAndRecord(ctx, "sess-sha", "turn-1", []DeliveredItem{
		{RecordID: "rec-1", RecordSHA: "sha-old", Tokens: 100},
	}, 600)
	if err != nil || len(got1) != 1 {
		t.Fatalf("turn-1 got=%v err=%v", got1, err)
	}

	got2, err := store.ReserveAndRecord(ctx, "sess-sha", "turn-2", []DeliveredItem{
		{RecordID: "rec-1", RecordSHA: "sha-old", Tokens: 100},
		{RecordID: "rec-1", RecordSHA: "sha-new", Tokens: 110},
	}, 600)
	if err != nil {
		t.Fatalf("turn-2: %v", err)
	}
	if len(got2) != 1 || got2[0].RecordSHA != "sha-new" {
		t.Fatalf("turn-2 admitted = %+v, want only sha-new", got2)
	}

	deliv, err := store.DeliveredMap(ctx, "sess-sha")
	if err != nil {
		t.Fatalf("DeliveredMap: %v", err)
	}
	if deliv["rec-1"] != "sha-new" {
		t.Fatalf("DeliveredMap[rec-1] = %q, want sha-new", deliv["rec-1"])
	}
}

func TestUsageStoreZeroPromptOrContentPrivacy(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	store, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.ReserveAndRecord(ctx, "sess-priv", "turn-1", []DeliveredItem{
		{RecordID: "rec-100", RecordSHA: "deadbeef1234", Tokens: 75},
	}, 600); err != nil {
		t.Fatalf("ReserveAndRecord: %v", err)
	}
	if err := store.RecordAbstain(ctx, "sess-priv", "turn-2"); err != nil {
		t.Fatalf("RecordAbstain: %v", err)
	}
	if err := store.RecordAbstainReason(ctx, "below_strict_floor"); err != nil {
		t.Fatalf("RecordAbstainReason: %v", err)
	}
	if err := store.MarkApplied(ctx, "sess-priv", []string{"rec-100"}); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rawDB, err := index.OpenSQLiteReadOnly(filepath.Join(stateDir, "usage.sqlite3"))
	if err != nil {
		t.Fatalf("OpenSQLiteReadOnly: %v", err)
	}
	defer rawDB.Close()

	allowedTables := map[string]bool{"sessions": true, "turns": true, "deliveries": true, "abstain_reasons": true}
	forbiddenColTerms := []string{"prompt", "body", "snippet", "content", "excerpt", "query", "text", "file"}

	rows, err := rawDB.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		if !allowedTables[name] {
			t.Fatalf("unexpected table %q in usage.sqlite3", name)
		}
		tables = append(tables, name)
	}
	_ = rows.Close()
	if len(tables) != len(allowedTables) {
		t.Fatalf("tables = %v, want %v", tables, allowedTables)
	}

	for _, tbl := range tables {
		colRows, err := rawDB.Query(`PRAGMA table_info(` + tbl + `)`)
		if err != nil {
			t.Fatalf("table_info %s: %v", tbl, err)
		}
		var cols []string
		for colRows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := colRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				t.Fatalf("scan table_info: %v", err)
			}
			low := strings.ToLower(name)
			for _, bad := range forbiddenColTerms {
				if strings.Contains(low, bad) {
					t.Fatalf("table %s has forbidden content column %q", tbl, name)
				}
			}
			cols = append(cols, name)
		}
		_ = colRows.Close()

		dataRows, err := rawDB.Query(`SELECT * FROM ` + tbl)
		if err != nil {
			t.Fatalf("select %s: %v", tbl, err)
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		rowCount := 0
		for dataRows.Next() {
			rowCount++
			if err := dataRows.Scan(ptrs...); err != nil {
				t.Fatalf("scan row %s: %v", tbl, err)
			}
			for i, v := range vals {
				s := fmt.Sprint(v)
				if len(s) > 64 {
					t.Fatalf("table %s col %s holds unexpectedly long value (%d chars): %q", tbl, cols[i], len(s), s)
				}
			}
		}
		_ = dataRows.Close()
		if rowCount == 0 {
			t.Fatalf("expected non-empty rows in table %s", tbl)
		}
	}
}

func TestUsageStoreMarkAppliedAndSummary(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	if _, err := store.ReserveAndRecord(ctx, "s1", "t1", []DeliveredItem{
		{RecordID: "r1", RecordSHA: "a1", Tokens: 100},
		{RecordID: "r2", RecordSHA: "a2", Tokens: 150},
	}, 600); err != nil {
		t.Fatalf("s1 t1: %v", err)
	}
	if _, err := store.ReserveAndRecord(ctx, "s2", "t1", []DeliveredItem{
		{RecordID: "r1", RecordSHA: "a1", Tokens: 100},
	}, 600); err != nil {
		t.Fatalf("s2 t1: %v", err)
	}
	if err := store.RecordAbstain(ctx, "s2", "t2"); err != nil {
		t.Fatalf("s2 t2 abstain: %v", err)
	}
	if err := store.MarkApplied(ctx, "s1", []string{"r1"}); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}

	sum, err := store.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	want := UsageSummary{
		Sessions:        2,
		TotalTokens:     350,
		TurnsInjected:   2,
		TurnsAbstained:  1,
		UniqueDelivered: 3,
		AppliedCount:    1,
	}
	if !reflect.DeepEqual(sum, want) {
		t.Fatalf("Summary = %+v, want %+v", sum, want)
	}

	// Verify zero-content abstain reason counters accept enum tokens and reject freeform text.
	_ = store.RecordAbstainReason(ctx, "below_strict_floor")
	_ = store.RecordAbstainReason(ctx, "below_strict_floor")
	_ = store.RecordAbstainReason(ctx, "raw user prompt secret sk-123456")
	sum2, err := store.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary after abstain reasons: %v", err)
	}
	if sum2.AbstainReasons["below_strict_floor"] != 2 || len(sum2.AbstainReasons) != 1 {
		t.Fatalf("unexpected AbstainReasons: %+v", sum2.AbstainReasons)
	}

	remUnknown, err := store.RemainingBudget(ctx, "unknown-sess", 600)
	if err != nil || remUnknown != 600 {
		t.Fatalf("RemainingBudget unknown = %d, err = %v; want 600", remUnknown, err)
	}
}

func TestUsageStoreFailOpenOnSQLiteBusy(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	store, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	locker, err := index.OpenSQLite(filepath.Join(stateDir, "usage.sqlite3"))
	if err != nil {
		t.Fatalf("open locker db: %v", err)
	}
	defer locker.Close()

	lockConn, err := locker.Conn(ctx)
	if err != nil {
		t.Fatalf("locker conn: %v", err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatalf("BEGIN EXCLUSIVE: %v", err)
	}

	admitted, err := store.ReserveAndRecord(ctx, "sess-busy", "turn-busy-1", []DeliveredItem{
		{RecordID: "r1", RecordSHA: "s1", Tokens: 50},
	}, 600)
	if err != nil || len(admitted) != 0 {
		t.Fatalf("expected fail-open (nil, nil) on busy; got admitted=%v err=%v", admitted, err)
	}
	if err := store.RecordAbstain(ctx, "sess-busy", "turn-busy-2"); err != nil {
		t.Fatalf("RecordAbstain expected fail-open nil on busy; got %v", err)
	}

	if _, err := lockConn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}

	admitted, err = store.ReserveAndRecord(ctx, "sess-busy", "turn-after-lock", []DeliveredItem{
		{RecordID: "r1", RecordSHA: "s1", Tokens: 50},
	}, 600)
	if err != nil || len(admitted) != 1 {
		t.Fatalf("expected success after lock release; got admitted=%v err=%v", admitted, err)
	}
}

func TestUsageStoreCrossConnectionCapAndDedup(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	s1, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer s1.Close()
	s2, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer s2.Close()

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		admitted []DeliveredItem
	)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		st := s1
		if i%2 == 1 {
			st = s2
		}
		go func(idx int, store *UsageStore) {
			defer wg.Done()
			got, err := store.ReserveAndRecord(ctx, "sess-xconn", fmt.Sprintf("turn-%02d", idx), []DeliveredItem{
				{RecordID: "shared-rec", RecordSHA: "sha-1", Tokens: 100},
				{RecordID: fmt.Sprintf("rec-%02d", idx), RecordSHA: "sha-1", Tokens: 120},
			}, 600)
			if err != nil {
				t.Errorf("ReserveAndRecord %d: %v", idx, err)
				return
			}
			mu.Lock()
			admitted = append(admitted, got...)
			mu.Unlock()
		}(i, st)
	}
	wg.Wait()

	seen := map[string]bool{}
	total := 0
	for _, it := range admitted {
		k := it.RecordID + "@" + it.RecordSHA
		if seen[k] {
			t.Fatalf("duplicate cross-connection admission: %s", k)
		}
		seen[k] = true
		total += it.Tokens
	}
	if total > 600 {
		t.Fatalf("cross-connection total tokens %d > 600", total)
	}
}

func TestUsageStoreDeliveredMapOrderByRowIDAndFixedNanoTimestamp(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	store, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Verify ReserveAndRecord writes fixed-width 9-digit UTC nano timestamps.
	if _, err := store.ReserveAndRecord(ctx, "sess-ts", "turn-1", []DeliveredItem{
		{RecordID: "rec-ts", RecordSHA: "sha-1", Tokens: 50},
	}, 600); err != nil {
		t.Fatalf("ReserveAndRecord: %v", err)
	}
	var createdAt string
	if err := store.db.QueryRowContext(ctx, `SELECT created_at FROM deliveries WHERE session_id = 'sess-ts'`).Scan(&createdAt); err != nil {
		t.Fatalf("query created_at: %v", err)
	}
	if len(createdAt) != len(utcNanoLayout) || !strings.HasSuffix(createdAt, "Z") || createdAt[19] != '.' {
		t.Fatalf("created_at = %q, want fixed-width %q", createdAt, utcNanoLayout)
	}

	// Regression: earlier row with "...00Z" sorts lexicographically AFTER "...00.5Z" ('Z' > '.'),
	// so ORDER BY rowid ASC must return the later committed row ("sha-later").
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, created_at) VALUES
		('sess-ord', 'rec-1', 'sha-earlier', 't1', 50, 0, '2026-01-01T00:00:00Z'),
		('sess-ord', 'rec-1', 'sha-later',   't2', 50, 0, '2026-01-01T00:00:00.5Z')`); err != nil {
		t.Fatalf("seed deliveries: %v", err)
	}
	deliv, err := store.DeliveredMap(ctx, "sess-ord")
	if err != nil {
		t.Fatalf("DeliveredMap: %v", err)
	}
	if deliv["rec-1"] != "sha-later" {
		t.Fatalf("DeliveredMap[rec-1] = %q, want sha-later (rowid order)", deliv["rec-1"])
	}
}

func TestUsageStoreOversizedSkipAndAllOversizedAbstain(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Turn 1: skip oversized 250-token candidate, admit 150-token candidate under cap 200.
	got1, err := store.ReserveAndRecord(ctx, "sess-cap", "turn-1", []DeliveredItem{
		{RecordID: "big-1", RecordSHA: "s1", Tokens: 250},
		{RecordID: "fit-1", RecordSHA: "s1", Tokens: 150},
	}, 200)
	if err != nil {
		t.Fatalf("turn-1: %v", err)
	}
	if len(got1) != 1 || got1[0].RecordID != "fit-1" {
		t.Fatalf("turn-1 admitted = %+v, want only fit-1", got1)
	}

	// Turn 2: remaining budget is 50; all candidates exceed 50 -> abstain cleanly.
	got2, err := store.ReserveAndRecord(ctx, "sess-cap", "turn-2", []DeliveredItem{
		{RecordID: "big-2", RecordSHA: "s2", Tokens: 100},
		{RecordID: "big-3", RecordSHA: "s3", Tokens: 60},
	}, 200)
	if err != nil {
		t.Fatalf("turn-2: %v", err)
	}
	if len(got2) != 0 {
		t.Fatalf("turn-2 admitted = %+v, want empty", got2)
	}

	rem, err := store.RemainingBudget(ctx, "sess-cap", 200)
	if err != nil || rem != 50 {
		t.Fatalf("RemainingBudget = %d, err = %v; want 50", rem, err)
	}
	sum, err := store.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.TurnsInjected != 1 || sum.TurnsAbstained != 1 || sum.TotalTokens != 150 || sum.UniqueDelivered != 1 {
		t.Fatalf("Summary = %+v, want injected=1 abstained=1 tokens=150 delivered=1", sum)
	}
}

func TestUsageStoreOpenFastReadCheckUnderWriteLock(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	initStore, err := Open(stateDir)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	_ = initStore.Close()

	locker, err := index.OpenSQLite(filepath.Join(stateDir, "usage.sqlite3"))
	if err != nil {
		t.Fatalf("open locker: %v", err)
	}
	defer locker.Close()
	lockConn, err := locker.Conn(ctx)
	if err != nil {
		t.Fatalf("locker conn: %v", err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	defer func() { _, _ = lockConn.ExecContext(ctx, `ROLLBACK`) }()

	// Open on an already-initialized DB must skip DDL and succeed without SQLITE_BUSY.
	reopened, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open under write lock failed: %v", err)
	}
	_ = reopened.Close()
}

func TestUsageStoreSessionSnapshot(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Fresh session: full cap and empty delivered map.
	rem, deliv, err := store.SessionSnapshot(ctx, "sess-fresh", 300)
	if err != nil {
		t.Fatalf("SessionSnapshot fresh: %v", err)
	}
	if rem != 300 || len(deliv) != 0 {
		t.Fatalf("fresh snapshot = (%d, %v), want (300, empty)", rem, deliv)
	}

	// Default cap when <= 0 and empty sessionID.
	rem, deliv, err = store.SessionSnapshot(ctx, "", 0)
	if err != nil || rem != defaultSessionCap || len(deliv) != 0 {
		t.Fatalf("empty session snapshot = (%d, %v, %v), want (%d, empty, nil)", rem, deliv, err, defaultSessionCap)
	}

	// Deliver rec-1@sha1 (120) and rec-2@shaA (80), then rec-1@sha2 (100) to exhaust cap 300.
	if _, err := store.ReserveAndRecord(ctx, "sess-snap", "t1", []DeliveredItem{
		{RecordID: "rec-1", RecordSHA: "sha1", Tokens: 120},
		{RecordID: "rec-2", RecordSHA: "shaA", Tokens: 80},
	}, 300); err != nil {
		t.Fatalf("t1: %v", err)
	}
	rem, deliv, err = store.SessionSnapshot(ctx, "sess-snap", 300)
	if err != nil {
		t.Fatalf("SessionSnapshot after t1: %v", err)
	}
	if rem != 100 || deliv["rec-1"] != "sha1" || deliv["rec-2"] != "shaA" {
		t.Fatalf("after t1 snapshot = (%d, %v), want (100, rec-1=sha1 rec-2=shaA)", rem, deliv)
	}

	if _, err := store.ReserveAndRecord(ctx, "sess-snap", "t2", []DeliveredItem{
		{RecordID: "rec-1", RecordSHA: "sha2", Tokens: 100},
	}, 300); err != nil {
		t.Fatalf("t2: %v", err)
	}
	rem, deliv, err = store.SessionSnapshot(ctx, "sess-snap", 300)
	if err != nil {
		t.Fatalf("SessionSnapshot after t2: %v", err)
	}
	if rem != 0 || deliv["rec-1"] != "sha2" || deliv["rec-2"] != "shaA" {
		t.Fatalf("after t2 snapshot = (%d, %v), want (0, rec-1=sha2 rec-2=shaA)", rem, deliv)
	}
}

func TestUsageStorePersistsWALAcrossClose(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	store, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.ReserveAndRecord(ctx, "sess-wal", "t1", []DeliveredItem{
		{RecordID: "rec-wal", RecordSHA: "sha1", Tokens: 42},
	}, 600); err != nil {
		t.Fatalf("ReserveAndRecord: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	walPath := filepath.Join(stateDir, "usage.sqlite3-wal")
	if _, err := os.Stat(walPath); err != nil {
		t.Fatalf("expected persisted WAL file %s after Close (FileControlPersistWAL), stat err: %v", walPath, err)
	}
	// Reopen and confirm persisted data is intact.
	store2, err := Open(stateDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	sum, err := store2.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary after reopen: %v", err)
	}
	if sum.TurnsInjected != 1 || sum.TotalTokens != 42 {
		t.Fatalf("unexpected Summary after reopen: %+v", sum)
	}
}

func TestUsageStoreRecentDeliveriesSanitizationAndLegacyMigration(t *testing.T) {
	ctx := context.Background()
	stateDir := testutil.TempDir(t)
	// Simulate a legacy v2.0 usage.sqlite3 lacking path/line_start/line_end columns.
	store, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TABLE deliveries; CREATE TABLE deliveries (session_id TEXT NOT NULL, record_id TEXT NOT NULL, record_sha TEXT NOT NULL, turn_key TEXT NOT NULL, tokens INTEGER NOT NULL, applied INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, PRIMARY KEY(session_id, record_id, record_sha));`); err != nil {
		t.Fatalf("simulate v2.0 schema: %v", err)
	}
	// ReserveAndRecord must auto-migrate legacy table and sanitize suspect paths.
	admitted, err := store.ReserveAndRecord(ctx, "sess-mig", "turn-1", []DeliveredItem{
		{RecordID: "dec-ok", RecordSHA: "sha1", Tokens: 55, Path: "docs/adr-001.md", LineStart: 5, LineEnd: 18},
		{RecordID: "dec-abs", RecordSHA: "sha2", Tokens: 40, Path: `C:\Users\secret\file.md`, LineStart: 1, LineEnd: 5},
		{RecordID: "dec-trav", RecordSHA: "sha3", Tokens: 40, Path: "../outside/secret.md", LineStart: 1, LineEnd: 5},
	}, 900)
	if err != nil || len(admitted) != 3 {
		t.Fatalf("ReserveAndRecord on legacy DB failed: admitted=%d err=%v", len(admitted), err)
	}
	recs, err := store.RecentDeliveries(ctx, 10)
	if err != nil || len(recs) != 3 {
		t.Fatalf("RecentDeliveries failed: len=%d err=%v", len(recs), err)
	}
	byID := map[string]DeliveryRecord{}
	for _, r := range recs {
		byID[r.RecordID] = r
	}
	if byID["dec-ok"].Path != "docs/adr-001.md" || byID["dec-ok"].LineStart != 5 || byID["dec-ok"].LineEnd != 18 {
		t.Fatalf("expected preserved repo-relative path/lines for dec-ok, got %+v", byID["dec-ok"])
	}
	if byID["dec-abs"].Path != "" || byID["dec-abs"].LineStart != 0 {
		t.Fatalf("absolute path must be stripped from delivery metadata, got %+v", byID["dec-abs"])
	}
	if byID["dec-trav"].Path != "" || byID["dec-trav"].LineStart != 0 {
		t.Fatalf("traversal path must be stripped from delivery metadata, got %+v", byID["dec-trav"])
	}
	_ = store.Close()
}

func TestUsageStoreReserveWithOverheadAtomicCapAndRecordIDSanitization(t *testing.T) {
	ctx := context.Background()
	store, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Seed 55 tokens used out of 100 cap -> 45 remaining.
	if _, err := store.ReserveAndRecord(ctx, "sess-ov", "t0", []DeliveredItem{
		{RecordID: "seed-1", RecordSHA: "s0", Tokens: 55},
	}, 100); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// With envelopeOverhead=29 and 45 remaining:
	// cand-1 (30+29=59 > 45) skipped; cand-2 (20+29=49 > 45) MUST also be skipped (overhead shifts to first admitted!);
	// cand-3 (15+29=44 <= 45) MUST be admitted with 44 recorded tokens!
	admitted, err := store.ReserveAndRecordWithOverhead(ctx, "sess-ov", "t1", []DeliveredItem{
		{RecordID: "cand-1", RecordSHA: "s1", Tokens: 30},
		{RecordID: "cand-2", RecordSHA: "s2", Tokens: 20},
		{RecordID: "cand-3", RecordSHA: "s3", Tokens: 15},
	}, 29, 100)
	if err != nil {
		t.Fatalf("ReserveAndRecordWithOverhead: %v", err)
	}
	if len(admitted) != 1 || admitted[0].RecordID != "cand-3" || admitted[0].Tokens != 44 {
		t.Fatalf("expected only cand-3 charged 44 tokens, got %+v", admitted)
	}
	rem, err := store.RemainingBudget(ctx, "sess-ov", 100)
	if err != nil || rem != 1 {
		t.Fatalf("RemainingBudget = %d (err=%v), want 1", rem, err)
	}

	// Absolute/drive-letter record_id must be stripped on read in RecentDeliveries.
	if _, err := store.ReserveAndRecord(ctx, "sess-rid", "t1", []DeliveredItem{
		{RecordID: `C:\Users\secret\note.md`, RecordSHA: "s1", Tokens: 10, Path: "docs/ok.md", LineStart: 1, LineEnd: 2},
		{RecordID: `/etc/passwd`, RecordSHA: "s2", Tokens: 10, Path: "docs/ok2.md", LineStart: 1, LineEnd: 2},
		{RecordID: "docs/ok.md:L1-L2", RecordSHA: "s3", Tokens: 10, Path: "docs/ok.md", LineStart: 1, LineEnd: 2},
	}, 900); err != nil {
		t.Fatalf("seed rid: %v", err)
	}
	recs, err := store.RecentDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("RecentDeliveries: %v", err)
	}
	foundSafe := false
	for _, r := range recs {
		if strings.Contains(r.RecordID, "Users") || strings.Contains(r.RecordID, "/etc/") {
			t.Fatalf("absolute path leaked via RecentDeliveries.RecordID: %+v", r)
		}
		if r.RecordID == "docs/ok.md:L1-L2" {
			foundSafe = true
		}
	}
	if !foundSafe {
		t.Fatalf("expected safe repo-relative record_id to be preserved, got %+v", recs)
	}
}

func TestUsageOpenRecoversCorruptAndPartialInitDB(t *testing.T) {
	t.Run("corrupt_garbage_file", func(t *testing.T) {
		stateDir := testutil.TempDir(t)
		dbPath := filepath.Join(stateDir, "usage.sqlite3")
		if err := os.WriteFile(dbPath, []byte("corrupt sqlite header garbage bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := Open(stateDir)
		if err != nil {
			t.Fatalf("Open should quarantine corrupt usage.sqlite3 and rebuild, got: %v", err)
		}
		defer st.Close()
		if _, err := st.Summary(context.Background()); err != nil {
			t.Fatalf("Summary after recovery failed: %v", err)
		}
		entries, _ := os.ReadDir(stateDir)
		found := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "usage.sqlite3.corrupt-") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected quarantined usage.sqlite3.corrupt-* file")
		}
	})

	t.Run("partial_init_missing_tables", func(t *testing.T) {
		stateDir := testutil.TempDir(t)
		dbPath := filepath.Join(stateDir, "usage.sqlite3")
		raw, err := index.OpenSQLite(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TABLE dummy(x INT)`); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		st, err := Open(stateDir)
		if err != nil {
			t.Fatalf("Open should recover partial-init usage.sqlite3 missing schema tables, got: %v", err)
		}
		defer st.Close()
		if _, err := st.Summary(context.Background()); err != nil {
			t.Fatalf("Summary after partial-init recovery failed: %v", err)
		}
	})
}

func TestUsageStorePrunesOldSessions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(testutil.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ReserveAndRecord(ctx, "old-sess", "t1", []DeliveredItem{{RecordID: "r1", RecordSHA: "s1", Tokens: 40}}, 900); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveAndRecord(ctx, "fresh-sess", "t1", []DeliveredItem{{RecordID: "r2", RecordSHA: "s2", Tokens: 50}}, 900); err != nil {
		t.Fatal(err)
	}
	oldTS := time.Now().Add(-120 * 24 * time.Hour).UTC().Format(utcNanoLayout)
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE session_id = 'old-sess'`, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE turns SET created_at = ? WHERE session_id = 'old-sess'`, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE deliveries SET created_at = ? WHERE session_id = 'old-sess'`, oldTS); err != nil {
		t.Fatal(err)
	}
	pruned, err := st.PruneOldSessions(ctx, 90*24*time.Hour)
	if err != nil {
		t.Fatalf("PruneOldSessions: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected 1 old session pruned, got %d", pruned)
	}
	sum, err := st.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sessions != 1 || sum.TotalTokens != 50 {
		t.Fatalf("expected only fresh-sess remaining (sessions=1 tokens=50), got %+v", sum)
	}
}
