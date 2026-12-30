package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	defaultSessionCap = 900
	utcNanoLayout     = "2006-01-02T15:04:05.000000000Z"
	usageSchemaDDL    = `
CREATE TABLE IF NOT EXISTS sessions (session_id TEXT PRIMARY KEY, tokens_used INTEGER NOT NULL DEFAULT 0, turns_injected INTEGER NOT NULL DEFAULT 0, turns_abstained INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS turns (session_id TEXT NOT NULL, turn_key TEXT NOT NULL, tokens_used INTEGER NOT NULL, admitted_count INTEGER NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY(session_id, turn_key));
CREATE TABLE IF NOT EXISTS deliveries (session_id TEXT NOT NULL, record_id TEXT NOT NULL, record_sha TEXT NOT NULL, turn_key TEXT NOT NULL, tokens INTEGER NOT NULL, applied INTEGER NOT NULL DEFAULT 0, path TEXT NOT NULL DEFAULT '', line_start INTEGER NOT NULL DEFAULT 0, line_end INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, PRIMARY KEY(session_id, record_id, record_sha));
CREATE TABLE IF NOT EXISTS abstain_reasons (reason TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS idx_deliveries_session_record ON deliveries(session_id, record_id);`
)

// DeliveredItem identifies a memory record version, sanitized source location, and its token cost.
type DeliveredItem struct {
	RecordID  string `json:"record_id"`
	RecordSHA string `json:"record_sha"`
	Tokens    int    `json:"tokens"`
	Path      string `json:"path,omitempty"`
	LineStart int    `json:"line_start,omitempty"`
	LineEnd   int    `json:"line_end,omitempty"`
}

// DeliveryRecord is a privacy-safe metadata record exposed by `kn doctor --json`.
// It never stores prompt text, snippets, secrets, or absolute host paths.
type DeliveryRecord struct {
	RecordID  string `json:"record_id"`
	Path      string `json:"path,omitempty"`
	LineStart int    `json:"line_start,omitempty"`
	LineEnd   int    `json:"line_end,omitempty"`
	Tokens    int    `json:"tokens"`
	CreatedAt string `json:"created_at"`
}

// UsageSummary aggregates metadata-only counters across all sessions.
type UsageSummary struct {
	Sessions         int            `json:"sessions"`
	TotalTokens      int            `json:"total_tokens"`
	TurnsInjected    int            `json:"turns_injected"`
	TurnsAbstained   int            `json:"turns_abstained"`
	UniqueDelivered  int            `json:"unique_delivered"`
	AppliedCount     int            `json:"applied_count"`
	AbstainReasons   map[string]int `json:"abstain_reasons,omitempty"`
	QueueUnconfirmed int            `json:"queue_unconfirmed,omitempty"`
}

// UsageStore manages <stateDir>/usage.sqlite3 with atomic session quotas and zero prompt storage.
type UsageStore struct{ db *sql.DB }

// Open opens or initializes <stateDir>/usage.sqlite3 in WAL mode with 20 ms busy_timeout.
// For in-repo .brain/.local/ state directories, enforces OS file-identity & trust binding BEFORE sql.Open.
func Open(stateDir string) (*UsageStore, error) {
	return OpenContext(context.Background(), stateDir)
}

// OpenForInit opens or creates <stateDir>/usage.sqlite3 during trusted initialization (caller holds
// lifecycle.lock and cleared untrusted runtime artifacts). Rejects symlinks and -journal sidecars.
func OpenForInit(stateDir string) (*UsageStore, error) {
	return openUsageContext(context.Background(), stateDir, false)
}

// OpenContext opens or initializes <stateDir>/usage.sqlite3 respecting ctx cancellation/deadline
// during busy retries, schema initialization, and health probes.
func OpenContext(ctx context.Context, stateDir string) (*UsageStore, error) {
	return openUsageContext(ctx, stateDir, true)
}

func openUsageContext(ctx context.Context, stateDir string, requireBinding bool) (*UsageStore, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, 0) {
		return nil, errors.New("stateDir must be a non-empty valid path")
	}
	cleanState := filepath.Clean(stateDir)
	if requireBinding {
		if err := workspace.VerifySQLiteBeforeOpenContext(ctx, cleanState, "", "usage.sqlite3", true); err != nil {
			return nil, err
		}
	} else {
		if infRoot, infBrain, ok := workspace.InferProjectLocalRoot(cleanState); ok {
			if _, err := workspace.EnsureProjectLocalDir(infRoot, infBrain); err != nil {
				return nil, err
			}
			if _, jerr := os.Lstat(filepath.Join(cleanState, "usage.sqlite3-journal")); jerr == nil {
				return nil, fmt.Errorf("%w: unexpected rollback journal usage.sqlite3-journal", workspace.ErrUntrustedState)
			}
		}
		for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
			p := filepath.Join(cleanState, "usage.sqlite3"+ext)
			if lfi, lerr := os.Lstat(p); lerr == nil {
				if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
					return nil, fmt.Errorf("%w: unsafe sqlite path %q", workspace.ErrUntrustedState, p)
				}
			}
		}
	}
	dbPath := filepath.Join(cleanState, "usage.sqlite3")
	if _, err := os.Stat(dbPath); err != nil {
		if _, _, inRepo := workspace.InferProjectLocalRoot(cleanState); !inRepo {
			if merr := os.MkdirAll(cleanState, 0o700); merr != nil {
				return nil, fmt.Errorf("create state dir: %w", merr)
			}
		}
	}
	return openOrRecoverUsage(ctx, dbPath, false, requireBinding)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func openOrRecoverUsage(ctx context.Context, dbPath string, recovered, requireBinding bool) (*UsageStore, error) {
	fi, existedErr := os.Stat(dbPath)
	needsInit := existedErr != nil || fi.Size() == 0
	var (
		db  *sql.DB
		err error
	)
	for attempt := 0; attempt < 15; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		db, err = index.OpenSQLiteFastContext(ctx, dbPath, needsInit)
		if err == nil || !isSQLiteBusyErr(err) {
			break
		}
		if serr := sleepCtx(ctx, time.Duration(10+attempt*5)*time.Millisecond); serr != nil {
			return nil, serr
		}
	}
	if err != nil {
		if !recovered && index.IsSQLiteCorruptErr(err) {
			if rerr := recoverCorruptUsageDB(dbPath, requireBinding); rerr == nil {
				return openOrRecoverUsage(ctx, dbPath, true, requireBinding)
			}
		}
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if existedErr != nil && runtime.GOOS != "windows" {
		_ = os.Chmod(dbPath, 0o600)
	}
	if needsInit {
		if err := initUsageSchemaWithRetry(ctx, db); err != nil {
			_ = db.Close()
			if !recovered && index.IsSQLiteCorruptErr(err) {
				if rerr := recoverCorruptUsageDB(dbPath, requireBinding); rerr == nil {
					return openOrRecoverUsage(ctx, dbPath, true, requireBinding)
				}
			}
			return nil, fmt.Errorf("init usage schema: %w", err)
		}
		if requireBinding {
			if berr := workspace.BindSQLiteFileIDs(filepath.Dir(dbPath), "", "usage.sqlite3"); berr != nil {
				_ = db.Close()
				return nil, fmt.Errorf("bind usage file identity: %w", berr)
			}
		}
	} else {
		// Fast schema existence probe to detect corrupt or partial-init DBs cleanly.
		var probe int
		var perr error
		for attempt := 0; attempt < 10; attempt++ {
			if cerr := ctx.Err(); cerr != nil {
				_ = db.Close()
				return nil, cerr
			}
			perr = db.QueryRowContext(ctx, `SELECT 1 FROM sessions LIMIT 1`).Scan(&probe)
			if perr == nil || !isSQLiteBusyErr(perr) {
				break
			}
			if serr := sleepCtx(ctx, time.Duration(10+attempt*5)*time.Millisecond); serr != nil {
				_ = db.Close()
				return nil, serr
			}
		}
		if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
			low := strings.ToLower(perr.Error())
			switch {
			case strings.Contains(low, "no such table"):
				// Concurrent first-open or interrupted init: apply idempotent DDL without quarantining.
				if ierr := initUsageSchemaWithRetry(ctx, db); ierr != nil {
					_ = db.Close()
					if !recovered && index.IsSQLiteCorruptErr(ierr) {
						if rerr := recoverCorruptUsageDB(dbPath, requireBinding); rerr == nil {
							return openOrRecoverUsage(ctx, dbPath, true, requireBinding)
						}
					}
					return nil, fmt.Errorf("repair usage schema: %w", ierr)
				}
				if requireBinding {
					if berr := workspace.BindSQLiteFileIDs(filepath.Dir(dbPath), "", "usage.sqlite3"); berr != nil {
						_ = db.Close()
						return nil, fmt.Errorf("bind repaired usage file identity: %w", berr)
					}
				}
			case !recovered && index.IsSQLiteCorruptErr(perr):
				_ = db.Close()
				if rerr := recoverCorruptUsageDB(dbPath, requireBinding); rerr == nil {
					return openOrRecoverUsage(ctx, dbPath, true, requireBinding)
				}
				return nil, fmt.Errorf("probe usage db: %w", perr)
			default:
				_ = db.Close()
				return nil, fmt.Errorf("probe usage db: %w", perr)
			}
		}
	}
	return &UsageStore{db: db}, nil
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "sqlite_busy") ||
		strings.Contains(low, "database is locked") ||
		strings.Contains(low, "database table is locked")
}

func initUsageSchemaWithRetry(ctx context.Context, db *sql.DB) error {
	var err error
	for attempt := 0; attempt < 15; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		err = withImmediateTx(ctx, db, func(c *sql.Conn) error {
			_, e := c.ExecContext(ctx, usageSchemaDDL)
			return e
		})
		if err == nil || !isSQLiteBusyErr(err) {
			return err
		}
		if serr := sleepCtx(ctx, time.Duration(10+attempt*5)*time.Millisecond); serr != nil {
			return serr
		}
	}
	return err
}

// recoverCorruptUsageDB acquires a brief recovery lock, re-checks whether another process
// already repaired dbPath while waiting, and quarantines only when corruption is confirmed.
func recoverCorruptUsageDB(dbPath string, requireBinding bool) error {
	dir := filepath.Dir(dbPath)
	lockPath := filepath.Join(dir, "usage-recover.lock")
	unlock, err := workspace.AcquireLock(lockPath, 50*time.Millisecond)
	if err != nil {
		return err
	}
	defer unlock()
	if requireBinding {
		if verr := workspace.VerifySQLiteBeforeOpen(dir, "", "usage.sqlite3", true); verr != nil {
			return verr
		}
	}
	if fi, serr := os.Stat(dbPath); errors.Is(serr, os.ErrNotExist) || (serr == nil && fi.Size() == 0) {
		return nil
	}
	if probeDB, perr := index.OpenSQLiteFast(dbPath, false); perr == nil {
		var ok int
		qerr := probeDB.QueryRow(`SELECT 1 FROM sessions LIMIT 1`).Scan(&ok)
		_ = probeDB.Close()
		if qerr == nil || errors.Is(qerr, sql.ErrNoRows) || strings.Contains(strings.ToLower(qerr.Error()), "no such table") {
			// Another process already recreated a healthy DB; do not quarantine it.
			return nil
		}
	}
	return index.QuarantineSQLiteFiles(dbPath)
}

func openReadOnly(stateDir string) (*UsageStore, error) {
	cleanState := filepath.Clean(stateDir)
	if err := workspace.VerifySQLiteBeforeOpen(cleanState, "", "usage.sqlite3", false); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(cleanState, "usage.sqlite3")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	db, err := index.OpenSQLiteReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	return &UsageStore{db: db}, nil
}

// MigrateUsageSnapshot copies an existing legacy external usage.sqlite3 into dstStateDir
// inside an exclusive SQLite write transaction (BEGIN EXCLUSIVE) that remains held until the
// returned finalize callback runs.
//
// Holding BEGIN EXCLUSIVE across the table copy, trusted.json commit, and legacy trust.json
// removal prevents any concurrent legacy hook from committing telemetry after the snapshot is
// read. Calling finalize(true) installs BEFORE INSERT/UPDATE RAISE(ABORT) fence triggers inside
// that same exclusive transaction before committing and closing src, preventing already-open
// lingering handles from committing lost rows; calling finalize(false) rolls back cleanly,
// leaving the legacy DB untouched.
func MigrateUsageSnapshot(ctx context.Context, srcStateDir, dstStateDir string) (func(committed bool) error, error) {
	noop := func(bool) error { return nil }
	dstClean := filepath.Clean(dstStateDir)
	dstPath := filepath.Join(dstClean, "usage.sqlite3")
	for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
		p := dstPath + ext
		lfi, lerr := os.Lstat(p)
		if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return nil, fmt.Errorf("stat destination usage path %q: %w", p, lerr)
		}
		if lfi.IsDir() {
			return nil, fmt.Errorf("refusing to delete unexpected directory at usage path %q", p)
		}
		if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return nil, fmt.Errorf("clear destination usage path %q: %w", p, rerr)
		}
	}

	srcPath := filepath.Join(filepath.Clean(srcStateDir), "usage.sqlite3")
	lfi, err := os.Lstat(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		if ierr := initFreshProjectUsageDB(ctx, dstPath); ierr != nil {
			return nil, ierr
		}
		return noop, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat legacy usage db: %w", err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: legacy usage.sqlite3 must be a regular non-symlink file", workspace.ErrUntrustedState)
	}

	srcDB, err := index.OpenSQLiteFastContext(ctx, srcPath, false)
	if err != nil {
		return nil, fmt.Errorf("open legacy usage db for migration: %w", err)
	}
	srcDB.SetMaxOpenConns(1)
	srcConn, err := srcDB.Conn(ctx)
	if err != nil {
		_ = srcDB.Close()
		return nil, fmt.Errorf("connect legacy usage db for migration: %w", err)
	}
	cleanupSrc := func() {
		rbCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, _ = srcConn.ExecContext(rbCtx, `ROLLBACK`)
		cancel()
		_ = srcConn.Close()
		_ = srcDB.Close()
	}

	// Acquire exclusive SQLite write lock so no legacy hook can commit telemetry after we snapshot.
	lockDeadline := time.Now().Add(5 * time.Second)
	for {
		_, err = srcConn.ExecContext(ctx, `BEGIN EXCLUSIVE`)
		if err == nil {
			break
		}
		if !isSQLiteBusyErr(err) || time.Now().After(lockDeadline) {
			_ = srcConn.Close()
			_ = srcDB.Close()
			return nil, fmt.Errorf("lock legacy usage db exclusively: %w", err)
		}
		if serr := sleepCtx(ctx, 15*time.Millisecond); serr != nil {
			_ = srcConn.Close()
			_ = srcDB.Close()
			return nil, serr
		}
	}

	existingTables, err := listSQLiteTables(ctx, srcConn)
	if err != nil {
		cleanupSrc()
		return nil, fmt.Errorf("inspect legacy usage tables: %w", err)
	}

	dstDB, err := index.OpenSQLiteFastContext(ctx, dstPath, true)
	if err != nil {
		cleanupSrc()
		return nil, fmt.Errorf("create project usage db: %w", err)
	}
	dstDB.SetMaxOpenConns(1)
	if err := initUsageSchemaWithRetry(ctx, dstDB); err != nil {
		_ = dstDB.Close()
		cleanupSrc()
		return nil, fmt.Errorf("init project usage schema: %w", err)
	}
	if err := copyUsageTablesTx(ctx, srcConn, dstDB, existingTables); err != nil {
		_ = dstDB.Close()
		cleanupSrc()
		for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(dstPath + ext)
		}
		return nil, err
	}
	if cerr := dstDB.Close(); cerr != nil {
		cleanupSrc()
		return nil, fmt.Errorf("close migrated usage db: %w", cerr)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dstPath, 0o600)
	}

	var once sync.Once
	var finErr error
	finalize := func(committed bool) error {
		once.Do(func() {
			defer func() {
				finErr = errors.Join(finErr, srcConn.Close(), srcDB.Close())
			}()
			fctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if !committed {
				_, _ = srcConn.ExecContext(fctx, `ROLLBACK`)
				return
			}
			// Fence any lingering legacy handle waiting on BEGIN IMMEDIATE so it aborts cleanly
			// rather than committing lost rows after we close srcConn. If any trigger installation
			// fails, roll back instead of committing a partial fence and return the error so the
			// caller preserves legacy usage.sqlite3 instead of deleting an unfenced DB.
			var triggerErr error
			for _, tbl := range []string{"sessions", "turns", "deliveries", "abstain_reasons"} {
				if !existingTables[tbl] {
					continue
				}
				if _, terr := srcConn.ExecContext(fctx, fmt.Sprintf(
					`CREATE TRIGGER IF NOT EXISTS kn_migrated_ins_%s BEFORE INSERT ON %s BEGIN SELECT RAISE(ABORT, 'keepneuro migrated to project mode'); END`, tbl, tbl)); terr != nil {
					triggerErr = errors.Join(triggerErr, terr)
				}
				if _, terr := srcConn.ExecContext(fctx, fmt.Sprintf(
					`CREATE TRIGGER IF NOT EXISTS kn_migrated_upd_%s BEFORE UPDATE ON %s BEGIN SELECT RAISE(ABORT, 'keepneuro migrated to project mode'); END`, tbl, tbl)); terr != nil {
					triggerErr = errors.Join(triggerErr, terr)
				}
			}
			if triggerErr != nil {
				_, _ = srcConn.ExecContext(fctx, `ROLLBACK`)
				finErr = errors.Join(finErr, fmt.Errorf("install legacy usage fence triggers: %w", triggerErr))
				return
			}
			if _, cerr := srcConn.ExecContext(fctx, `COMMIT`); cerr != nil {
				_, _ = srcConn.ExecContext(fctx, `ROLLBACK`)
				finErr = errors.Join(finErr, fmt.Errorf("commit legacy usage fence triggers: %w", cerr))
			}
		})
		return finErr
	}
	return finalize, nil
}

func initFreshProjectUsageDB(ctx context.Context, dstPath string) error {
	db, err := index.OpenSQLiteFastContext(ctx, dstPath, true)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if err := initUsageSchemaWithRetry(ctx, db); err != nil {
		_ = db.Close()
		return err
	}
	if cerr := db.Close(); cerr != nil {
		return cerr
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dstPath, 0o600)
	}
	return nil
}

func listSQLiteTables(ctx context.Context, conn *sql.Conn) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[strings.ToLower(name)] = true
	}
	return out, rows.Err()
}

func listSQLiteColumns(ctx context.Context, conn *sql.Conn, table string) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, rows.Err()
}

func copyUsageTablesTx(ctx context.Context, srcConn *sql.Conn, dstDB *sql.DB, tables map[string]bool) error {
	return withImmediateTx(ctx, dstDB, func(dstConn *sql.Conn) error {
		if tables["sessions"] {
			rows, err := srcConn.QueryContext(ctx, `SELECT session_id, tokens_used, turns_injected, turns_abstained, updated_at FROM sessions`)
			if err != nil {
				return fmt.Errorf("read legacy sessions: %w", err)
			}
			for rows.Next() {
				var sid, updatedAt string
				var tokensUsed, turnsInjected, turnsAbstained int
				if err := rows.Scan(&sid, &tokensUsed, &turnsInjected, &turnsAbstained, &updatedAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan legacy sessions: %w", err)
				}
				if _, err := dstConn.ExecContext(ctx,
					`INSERT OR REPLACE INTO sessions(session_id, tokens_used, turns_injected, turns_abstained, updated_at) VALUES (?, ?, ?, ?, ?)`,
					sid, tokensUsed, turnsInjected, turnsAbstained, updatedAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("insert migrated session: %w", err)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate legacy sessions: %w", err)
			}
			_ = rows.Close()
		}
		if tables["turns"] {
			rows, err := srcConn.QueryContext(ctx, `SELECT session_id, turn_key, tokens_used, admitted_count, created_at FROM turns`)
			if err != nil {
				return fmt.Errorf("read legacy turns: %w", err)
			}
			for rows.Next() {
				var sid, turnKey, createdAt string
				var tokensUsed, admittedCount int
				if err := rows.Scan(&sid, &turnKey, &tokensUsed, &admittedCount, &createdAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan legacy turns: %w", err)
				}
				if _, err := dstConn.ExecContext(ctx,
					`INSERT OR REPLACE INTO turns(session_id, turn_key, tokens_used, admitted_count, created_at) VALUES (?, ?, ?, ?, ?)`,
					sid, turnKey, tokensUsed, admittedCount, createdAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("insert migrated turn: %w", err)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate legacy turns: %w", err)
			}
			_ = rows.Close()
		}
		if tables["deliveries"] {
			cols, cerr := listSQLiteColumns(ctx, srcConn, "deliveries")
			if cerr != nil {
				return fmt.Errorf("inspect legacy deliveries columns: %w", cerr)
			}
			query := `SELECT session_id, record_id, record_sha, turn_key, tokens, applied, '', 0, 0, created_at FROM deliveries`
			if cols["path"] && cols["line_start"] && cols["line_end"] {
				query = `SELECT session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at FROM deliveries`
			}
			rows, err := srcConn.QueryContext(ctx, query)
			if err != nil {
				return fmt.Errorf("read legacy deliveries: %w", err)
			}
			for rows.Next() {
				var sid, recID, recSHA, turnKey, path, createdAt string
				var tokens, applied, lineStart, lineEnd int
				if err := rows.Scan(&sid, &recID, &recSHA, &turnKey, &tokens, &applied, &path, &lineStart, &lineEnd, &createdAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan legacy deliveries: %w", err)
				}
				if _, err := dstConn.ExecContext(ctx,
					`INSERT OR REPLACE INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					sid, recID, recSHA, turnKey, tokens, applied, path, lineStart, lineEnd, createdAt); err != nil {
					_ = rows.Close()
					return fmt.Errorf("insert migrated delivery: %w", err)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate legacy deliveries: %w", err)
			}
			_ = rows.Close()
		}
		if tables["abstain_reasons"] {
			rows, err := srcConn.QueryContext(ctx, `SELECT reason, count FROM abstain_reasons`)
			if err != nil {
				return fmt.Errorf("read legacy abstain_reasons: %w", err)
			}
			for rows.Next() {
				var reason string
				var count int
				if err := rows.Scan(&reason, &count); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan legacy abstain_reasons: %w", err)
				}
				if _, err := dstConn.ExecContext(ctx,
					`INSERT OR REPLACE INTO abstain_reasons(reason, count) VALUES (?, ?)`,
					reason, count); err != nil {
					_ = rows.Close()
					return fmt.Errorf("insert migrated abstain_reason: %w", err)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate legacy abstain_reasons: %w", err)
			}
			_ = rows.Close()
		}
		return nil
	})
}

func (s *UsageStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

type queryable interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanSessionDeliveries(ctx context.Context, q queryable, sessionID string) (map[string]string, map[[2]string]bool, error) {
	latest, seen := map[string]string{}, map[[2]string]bool{}
	if strings.TrimSpace(sessionID) == "" {
		return latest, seen, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT record_id, record_sha FROM deliveries WHERE session_id = ? ORDER BY rowid ASC`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sha string
		if err := rows.Scan(&id, &sha); err != nil {
			return nil, nil, err
		}
		latest[id], seen[[2]string{id, sha}] = sha, true
	}
	return latest, seen, rows.Err()
}

// DeliveredMap returns record_id -> latest record_sha already delivered in sessionID.
func (s *UsageStore) DeliveredMap(ctx context.Context, sessionID string) (map[string]string, error) {
	latest, _, err := scanSessionDeliveries(ctx, s.db, sessionID)
	return latest, err
}

// RemainingBudget returns max(0, sessionCap - tokens_used) for sessionID.
func (s *UsageStore) RemainingBudget(ctx context.Context, sessionID string, sessionCap int) (int, error) {
	if sessionCap <= 0 {
		sessionCap = defaultSessionCap
	}
	var used int
	if err := s.db.QueryRowContext(ctx, `SELECT tokens_used FROM sessions WHERE session_id = ?`, sessionID).Scan(&used); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("query remaining budget: %w", err)
	}
	return max(0, sessionCap-used), nil
}

// SessionSnapshot returns remaining budget and record_id -> latest record_sha delivered
// in sessionID using a single SQLite query.
func (s *UsageStore) SessionSnapshot(ctx context.Context, sessionID string, sessionCap int) (int, map[string]string, error) {
	rem, deliv, _, err := s.SessionSnapshotWithTurn(ctx, sessionID, "", sessionCap)
	return rem, deliv, err
}

// SessionSnapshotWithTurn returns remaining budget, record_id -> latest record_sha delivered in
// sessionID, and whether (sessionID, turnKey) was already recorded, all in a single SQLite query.
func (s *UsageStore) SessionSnapshotWithTurn(ctx context.Context, sessionID, turnKey string, sessionCap int) (int, map[string]string, bool, error) {
	rem, latest, _, turnSeen, err := s.SessionSnapshotFull(ctx, sessionID, turnKey, sessionCap)
	return rem, latest, turnSeen, err
}

// SessionSnapshotFull returns remaining budget, record_id -> latest record_sha, the full set of
// historical (record_id, record_sha) pairs delivered in sessionID (so A->B->A reverts stay deduped),
// and whether (sessionID, turnKey) was already recorded, all in a single SQLite query.
func (s *UsageStore) SessionSnapshotFull(ctx context.Context, sessionID, turnKey string, sessionCap int) (int, map[string]string, map[[2]string]bool, bool, error) {
	if sessionCap <= 0 {
		sessionCap = defaultSessionCap
	}
	delivered := map[string]string{}
	seenPairs := map[[2]string]bool{}
	if strings.TrimSpace(sessionID) == "" {
		return sessionCap, delivered, seenPairs, false, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT 0 AS kind, tokens_used AS val, '' AS k, '' AS v
		FROM sessions WHERE session_id = ?
		UNION ALL
		SELECT 1 AS kind, rowid AS val, record_id AS k, record_sha AS v
		FROM deliveries WHERE session_id = ?
		UNION ALL
		SELECT 2 AS kind, 1 AS val, '' AS k, '' AS v
		FROM turns WHERE session_id = ? AND turn_key = ?
		ORDER BY kind ASC, val ASC`, sessionID, sessionID, sessionID, turnKey)
	if err != nil {
		return 0, nil, nil, false, fmt.Errorf("query session snapshot: %w", err)
	}
	defer rows.Close()
	used := 0
	turnSeen := false
	for rows.Next() {
		var kind int
		var val int64
		var k, v string
		if err := rows.Scan(&kind, &val, &k, &v); err != nil {
			return 0, nil, nil, false, fmt.Errorf("scan session snapshot: %w", err)
		}
		switch kind {
		case 0:
			used = int(val)
		case 1:
			delivered[k] = v
			seenPairs[[2]string{k, v}] = true
		case 2:
			turnSeen = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, nil, false, fmt.Errorf("iterate session snapshot: %w", err)
	}
	return max(0, sessionCap-used), delivered, seenPairs, turnSeen, nil
}

// PreparedCommit holds an open SQLite BEGIN IMMEDIATE transaction with staged delivery
// rows and session token accounting. Holding the write lock across stdout.Write serializes
// concurrent hooks atomically, guarantees COMMIT never fails with SQLITE_BUSY, and allows
// instantaneous local ROLLBACK on broken pipe or watchdog timeout with zero phantom rows.
type PreparedCommit struct {
	mu        sync.Mutex
	conn      *sql.Conn
	committed bool
	closed    bool
}

// Commit persists the staged delivery transaction and releases the SQLite connection.
func (p *PreparedCommit) Commit(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.conn == nil {
		return errors.New("prepared commit already closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := p.conn.ExecContext(ctx, `COMMIT`)
	if err != nil {
		rbCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, _ = p.conn.ExecContext(rbCtx, `ROLLBACK`)
		cancel()
		_ = p.conn.Close()
		p.conn = nil
		p.closed = true
		return err
	}
	p.committed = true
	_ = p.conn.Close()
	p.conn = nil
	p.closed = true
	return nil
}

// Rollback aborts the staged transaction (no-op if already committed) and closes the connection.
func (p *PreparedCommit) Rollback() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.conn == nil {
		return
	}
	if !p.committed {
		rbCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, _ = p.conn.ExecContext(rbCtx, `ROLLBACK`)
		cancel()
	}
	_ = p.conn.Close()
	p.conn = nil
	p.closed = true
}

// PrepareReserveWithOverhead opens a BEGIN IMMEDIATE transaction, atomically enforces turn
// idempotency, full historical (record_id, record_sha) deduplication, and sessionCap budget,
// and stages the rows without committing yet. Returns (nil, nil, nil) on replay, zero admitted
// items, SQLITE_BUSY, or ctx cancellation so hooks fail open with zero stdout output.
func (s *UsageStore) PrepareReserveWithOverhead(ctx context.Context, sessionID, turnKey string, candidates []DeliveredItem, envelopeOverhead, sessionCap int) ([]DeliveredItem, *PreparedCommit, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(turnKey) == "" {
		return nil, nil, errors.New("sessionID and turnKey must not be empty")
	}
	if sessionCap <= 0 {
		sessionCap = defaultSessionCap
	}
	if envelopeOverhead < 0 {
		envelopeOverhead = 0
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("acquire usage conn: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		_ = conn.Close()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("begin reserve tx: %w", err)
	}
	rollbackConn := func() {
		rbCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, _ = conn.ExecContext(rbCtx, `ROLLBACK`)
		cancel()
		_ = conn.Close()
	}

	var exists, used int
	if err := conn.QueryRowContext(ctx, `SELECT 1 FROM turns WHERE session_id = ? AND turn_key = ?`, sessionID, turnKey).Scan(&exists); err == nil {
		rollbackConn()
		return nil, nil, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		rollbackConn()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("check turn idempotency: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT tokens_used FROM sessions WHERE session_id = ?`, sessionID).Scan(&used); err != nil && !errors.Is(err, sql.ErrNoRows) {
		rollbackConn()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("query session tokens: %w", err)
	}
	_, seen, err := scanSessionDeliveries(ctx, conn, sessionID)
	if err != nil {
		rollbackConn()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("scan session deliveries: %w", err)
	}
	var admitted []DeliveredItem
	added := 0
	headerCharged := false
	for _, c := range candidates {
		key := [2]string{c.RecordID, c.RecordSHA}
		if strings.TrimSpace(c.RecordID) == "" || strings.TrimSpace(c.RecordSHA) == "" || c.Tokens <= 0 || seen[key] {
			continue
		}
		charge := c.Tokens
		if !headerCharged && envelopeOverhead > 0 {
			charge += envelopeOverhead
		}
		if used+charge > sessionCap {
			continue
		}
		seen[key], used, added = true, used+charge, added+charge
		headerCharged = true
		rec := c
		rec.Tokens = charge
		admitted = append(admitted, rec)
	}
	if len(admitted) == 0 {
		rollbackConn()
		return nil, nil, nil
	}
	now := time.Now().UTC().Format(utcNanoLayout)
	if _, err := conn.ExecContext(ctx, `INSERT INTO turns(session_id, turn_key, tokens_used, admitted_count, created_at) VALUES (?, ?, ?, ?, ?)`, sessionID, turnKey, added, len(admitted), now); err != nil {
		rollbackConn()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stage turn: %w", err)
	}
	for _, it := range admitted {
		safePath := sanitizeDeliveryPath(it.Path)
		ls, le := it.LineStart, it.LineEnd
		if safePath == "" || ls < 0 || le < ls {
			ls, le = 0, 0
		}
		_, insErr := conn.ExecContext(ctx,
			`INSERT INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
			sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
		if insErr != nil && strings.Contains(strings.ToLower(insErr.Error()), "no column named") {
			if migErr := ensureDeliveryColumns(ctx, conn); migErr != nil {
				rollbackConn()
				return nil, nil, fmt.Errorf("migrate deliveries columns: %w", migErr)
			}
			_, insErr = conn.ExecContext(ctx,
				`INSERT INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
				sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
		}
		if insErr != nil {
			rollbackConn()
			if isSQLiteBusy(insErr) || errors.Is(insErr, context.Canceled) || errors.Is(insErr, context.DeadlineExceeded) {
				return nil, nil, nil
			}
			return nil, nil, fmt.Errorf("stage delivery: %w", insErr)
		}
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO sessions(session_id, tokens_used, turns_injected, turns_abstained, updated_at) VALUES (?, ?, 1, 0, ?) ON CONFLICT(session_id) DO UPDATE SET tokens_used = sessions.tokens_used + excluded.tokens_used, turns_injected = sessions.turns_injected + 1, updated_at = excluded.updated_at`,
		sessionID, added, now); err != nil {
		rollbackConn()
		if isSQLiteBusy(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stage session usage: %w", err)
	}
	return admitted, &PreparedCommit{conn: conn}, nil
}

// RecordLateDelivery reconciles accounting for an already-emitted payload when a non-deadline
// stdout write unblocks and succeeds after a watchdog rollback in a long-lived process.
// It retries across transient SQLITE_BUSY lock contention, is idempotent on (sessionID, turnKey),
// and always charges the emitted tokens even if another concurrent turn already delivered the same
// (record_id, record_sha) after rollback.
func (s *UsageStore) RecordLateDelivery(ctx context.Context, sessionID, turnKey string, admitted []DeliveredItem) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(turnKey) == "" || len(admitted) == 0 {
		return nil
	}
	var err error
	for attempt := 0; attempt < 15; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		err = withImmediateTx(ctx, s.db, func(conn *sql.Conn) error {
			var exists int
			if qerr := conn.QueryRowContext(ctx, `SELECT 1 FROM turns WHERE session_id = ? AND turn_key = ?`, sessionID, turnKey).Scan(&exists); qerr == nil {
				return nil
			} else if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			now := time.Now().UTC().Format(utcNanoLayout)
			totalAdded := 0
			validCount := 0
			for _, it := range admitted {
				if strings.TrimSpace(it.RecordID) == "" || strings.TrimSpace(it.RecordSHA) == "" || it.Tokens <= 0 {
					continue
				}
				safePath := sanitizeDeliveryPath(it.Path)
				ls, le := it.LineStart, it.LineEnd
				if safePath == "" || ls < 0 || le < ls {
					ls, le = 0, 0
				}
				_, insErr := conn.ExecContext(ctx,
					`INSERT OR IGNORE INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
					sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
				if insErr != nil && strings.Contains(strings.ToLower(insErr.Error()), "no column named") {
					if migErr := ensureDeliveryColumns(ctx, conn); migErr != nil {
						return migErr
					}
					_, insErr = conn.ExecContext(ctx,
						`INSERT OR IGNORE INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
						sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
				}
				if insErr != nil {
					return insErr
				}
				totalAdded += it.Tokens
				validCount++
			}
			if _, terr := conn.ExecContext(ctx, `INSERT INTO turns(session_id, turn_key, tokens_used, admitted_count, created_at) VALUES (?, ?, ?, ?, ?)`, sessionID, turnKey, totalAdded, validCount, now); terr != nil {
				return terr
			}
			if validCount > 0 {
				_, serr := conn.ExecContext(ctx,
					`INSERT INTO sessions(session_id, tokens_used, turns_injected, turns_abstained, updated_at) VALUES (?, ?, 1, 0, ?) ON CONFLICT(session_id) DO UPDATE SET tokens_used = sessions.tokens_used + excluded.tokens_used, turns_injected = sessions.turns_injected + 1, updated_at = excluded.updated_at`,
					sessionID, totalAdded, now)
				return serr
			}
			return nil
		})
		if err == nil || !isSQLiteBusyErr(err) {
			return err
		}
		if serr := sleepCtx(ctx, time.Duration(10+attempt*5)*time.Millisecond); serr != nil {
			return serr
		}
	}
	return err
}

// ReserveAndRecord atomically reserves budget and records deliveries for (sessionID, turnKey).
// Replaying an existing (sessionID, turnKey) or hitting SQLITE_BUSY fails open with (nil, nil).
func (s *UsageStore) ReserveAndRecord(ctx context.Context, sessionID, turnKey string, candidates []DeliveredItem, sessionCap int) ([]DeliveredItem, error) {
	return s.ReserveAndRecordWithOverhead(ctx, sessionID, turnKey, candidates, 0, sessionCap)
}

// ReserveAndRecordWithOverhead atomically reserves budget and records deliveries for (sessionID, turnKey),
// charging envelopeOverhead once to whichever candidate is first admitted inside the SQLite write lock.
func (s *UsageStore) ReserveAndRecordWithOverhead(ctx context.Context, sessionID, turnKey string, candidates []DeliveredItem, envelopeOverhead, sessionCap int) ([]DeliveredItem, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(turnKey) == "" {
		return nil, errors.New("sessionID and turnKey must not be empty")
	}
	if sessionCap <= 0 {
		sessionCap = defaultSessionCap
	}
	if envelopeOverhead < 0 {
		envelopeOverhead = 0
	}
	var admitted []DeliveredItem
	err := withImmediateTx(ctx, s.db, func(conn *sql.Conn) error {
		var exists, used int
		if err := conn.QueryRowContext(ctx, `SELECT 1 FROM turns WHERE session_id = ? AND turn_key = ?`, sessionID, turnKey).Scan(&exists); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := conn.QueryRowContext(ctx, `SELECT tokens_used FROM sessions WHERE session_id = ?`, sessionID).Scan(&used); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, seen, err := scanSessionDeliveries(ctx, conn, sessionID)
		if err != nil {
			return err
		}
		added := 0
		headerCharged := false
		for _, c := range candidates {
			key := [2]string{c.RecordID, c.RecordSHA}
			if strings.TrimSpace(c.RecordID) == "" || strings.TrimSpace(c.RecordSHA) == "" || c.Tokens <= 0 || seen[key] {
				continue
			}
			charge := c.Tokens
			if !headerCharged && envelopeOverhead > 0 {
				charge += envelopeOverhead
			}
			if used+charge > sessionCap {
				continue
			}
			seen[key], used, added = true, used+charge, added+charge
			headerCharged = true
			rec := c
			rec.Tokens = charge
			admitted = append(admitted, rec)
		}
		now := time.Now().UTC().Format(utcNanoLayout)
		if _, err := conn.ExecContext(ctx, `INSERT INTO turns(session_id, turn_key, tokens_used, admitted_count, created_at) VALUES (?, ?, ?, ?, ?)`, sessionID, turnKey, added, len(admitted), now); err != nil {
			return err
		}
		for _, it := range admitted {
			safePath := sanitizeDeliveryPath(it.Path)
			ls, le := it.LineStart, it.LineEnd
			if safePath == "" || ls < 0 || le < ls {
				ls, le = 0, 0
			}
			_, insErr := conn.ExecContext(ctx,
				`INSERT INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
				sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
			if insErr != nil && strings.Contains(strings.ToLower(insErr.Error()), "no column named") {
				if migErr := ensureDeliveryColumns(ctx, conn); migErr != nil {
					return migErr
				}
				_, insErr = conn.ExecContext(ctx,
					`INSERT INTO deliveries(session_id, record_id, record_sha, turn_key, tokens, applied, path, line_start, line_end, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
					sessionID, it.RecordID, it.RecordSHA, turnKey, it.Tokens, safePath, ls, le, now)
			}
			if insErr != nil {
				return insErr
			}
		}
		incInj, incAbs := 0, 1
		if len(admitted) > 0 {
			incInj, incAbs = 1, 0
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO sessions(session_id, tokens_used, turns_injected, turns_abstained, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(session_id) DO UPDATE SET tokens_used = sessions.tokens_used + excluded.tokens_used, turns_injected = sessions.turns_injected + excluded.turns_injected, turns_abstained = sessions.turns_abstained + excluded.turns_abstained, updated_at = excluded.updated_at`, sessionID, added, incInj, incAbs, now)
		return err
	})
	if isSQLiteBusy(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reserve usage: %w", err)
	}
	return admitted, nil
}

// RecordAbstain records an abstained turn idempotently on (sessionID, turnKey), failing open on busy.
func (s *UsageStore) RecordAbstain(ctx context.Context, sessionID, turnKey string) error {
	_, err := s.ReserveAndRecord(ctx, sessionID, turnKey, nil, defaultSessionCap)
	return err
}

// Reserve one key in the existing zero-content counter table. Migration and
// fencing already cover this table. Never charge these to recall abstentions.
const queueUnconfirmed = "queue_unconfirmed"

func (s *UsageStore) RecordQueueUnconfirmed(ctx context.Context) error {
	return s.incrementCounter(ctx, queueUnconfirmed)
}

// RecordAbstainReason increments a zero-content abstention reason counter (strictly validated enum token).
func (s *UsageStore) RecordAbstainReason(ctx context.Context, reason string) error {
	r := sanitizeReasonToken(reason)
	if r == "" || r == queueUnconfirmed {
		return nil
	}
	return s.incrementCounter(ctx, r)
}

func (s *UsageStore) incrementCounter(ctx context.Context, r string) error {
	err := withImmediateTx(ctx, s.db, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS abstain_reasons (reason TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 0)`); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO abstain_reasons(reason, count) VALUES (?, 1) ON CONFLICT(reason) DO UPDATE SET count = count + 1`, r)
		return err
	})
	if isSQLiteBusy(err) {
		return nil
	}
	return err
}

func sanitizeReasonToken(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > 40 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return ""
		}
	}
	return s
}

// MarkApplied marks matching delivered records in sessionID as applied.
func (s *UsageStore) MarkApplied(ctx context.Context, sessionID string, recordIDs []string) error {
	if strings.TrimSpace(sessionID) == "" || len(recordIDs) == 0 {
		return nil
	}
	err := withImmediateTx(ctx, s.db, func(conn *sql.Conn) error {
		for _, id := range recordIDs {
			if strings.TrimSpace(id) != "" {
				if _, err := conn.ExecContext(ctx, `UPDATE deliveries SET applied = 1 WHERE session_id = ? AND record_id = ?`, sessionID, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if isSQLiteBusy(err) {
		return nil
	}
	return err
}

// Summary returns aggregate metadata counts across all sessions and deliveries.
func (s *UsageStore) Summary(ctx context.Context) (UsageSummary, error) {
	var sum UsageSummary
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sessions), (SELECT COALESCE(SUM(tokens_used), 0) FROM sessions), (SELECT COALESCE(SUM(turns_injected), 0) FROM sessions), (SELECT COALESCE(SUM(turns_abstained), 0) FROM sessions), (SELECT COUNT(*) FROM deliveries), (SELECT COALESCE(SUM(CASE WHEN applied != 0 THEN 1 ELSE 0 END), 0) FROM deliveries)`).
		Scan(&sum.Sessions, &sum.TotalTokens, &sum.TurnsInjected, &sum.TurnsAbstained, &sum.UniqueDelivered, &sum.AppliedCount)
	if err != nil {
		return sum, err
	}
	rows, rerr := s.db.QueryContext(ctx, `SELECT reason, count FROM abstain_reasons WHERE count > 0 ORDER BY reason ASC`)
	if rerr == nil {
		defer rows.Close()
		reasons := map[string]int{}
		for rows.Next() {
			var k string
			var c int
			if rows.Scan(&k, &c) == nil && sanitizeReasonToken(k) != "" && c > 0 {
				if k == queueUnconfirmed {
					sum.QueueUnconfirmed = c
					continue
				}
				reasons[k] = c
			}
		}
		if len(reasons) > 0 {
			sum.AbstainReasons = reasons
		}
	}
	return sum, nil
}

// RecentDeliveries returns up to limit newest privacy-safe delivery metadata records.
// On legacy v2.0 read-only DBs lacking path/line columns, it falls back cleanly with empty path/lines.
func (s *UsageStore) RecentDeliveries(ctx context.Context, limit int) ([]DeliveryRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT record_id, path, line_start, line_end, tokens, created_at FROM deliveries ORDER BY rowid DESC LIMIT ?`, limit)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such column") {
			rows, err = s.db.QueryContext(ctx, `SELECT record_id, '', 0, 0, tokens, created_at FROM deliveries ORDER BY rowid DESC LIMIT ?`, limit)
		}
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	var out []DeliveryRecord
	for rows.Next() {
		var r DeliveryRecord
		if err := rows.Scan(&r.RecordID, &r.Path, &r.LineStart, &r.LineEnd, &r.Tokens, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.RecordID = sanitizeDeliveryRecordID(r.RecordID)
		r.Path = sanitizeDeliveryPath(r.Path)
		if r.Path == "" || r.LineStart < 0 || r.LineEnd < r.LineStart {
			r.LineStart, r.LineEnd = 0, 0
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneOldSessions removes session, turn, and delivery rows older than maxAge so usage.sqlite3
// never grows without bound. Intended for out-of-band sync/maintenance (never hook hot path).
func (s *UsageStore) PruneOldSessions(ctx context.Context, maxAge time.Duration) (int64, error) {
	if s == nil || s.db == nil || maxAge <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-maxAge).UTC().Format(utcNanoLayout)
	var pruned int64
	err := withImmediateTx(ctx, s.db, func(c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `DELETE FROM deliveries WHERE session_id IN (SELECT session_id FROM sessions WHERE updated_at < ?)`, cutoff); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM turns WHERE session_id IN (SELECT session_id FROM sessions WHERE updated_at < ?)`, cutoff); err != nil {
			return err
		}
		res, err := c.ExecContext(ctx, `DELETE FROM sessions WHERE updated_at < ?`, cutoff)
		if err != nil {
			return err
		}
		pruned, _ = res.RowsAffected()
		return nil
	})
	return pruned, err
}

func sanitizeDeliveryRecordID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || filepath.IsAbs(id) || strings.HasPrefix(id, "/") || strings.HasPrefix(id, "~") ||
		strings.Contains(id, "..") || strings.ContainsRune(id, '\\') {
		return ""
	}
	low := strings.ToLower(id)
	if strings.HasPrefix(low, "file://") || strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return ""
	}
	// Reject Windows drive-letter prefixes (e.g. "C:/secret" or "D:foo") while allowing safe "path:L1-L5".
	if len(id) >= 2 && ((id[0] >= 'A' && id[0] <= 'Z') || (id[0] >= 'a' && id[0] <= 'z')) && id[1] == ':' {
		return ""
	}
	clean, blocked, _ := security.SanitizeText(id)
	if blocked || clean != id {
		return ""
	}
	return clean
}

func ensureDeliveryColumns(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(deliveries)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		cols[strings.ToLower(name)] = true
	}
	_ = rows.Close()
	for _, spec := range [][2]string{
		{"path", "TEXT NOT NULL DEFAULT ''"},
		{"line_start", "INTEGER NOT NULL DEFAULT 0"},
		{"line_end", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if !cols[spec[0]] {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE deliveries ADD COLUMN `+spec[0]+` `+spec[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

func sanitizeDeliveryPath(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	p := filepath.ToSlash(strings.Trim(raw, "\r\n"))
	if p == "" || filepath.IsAbs(raw) || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.ContainsRune(p, ':') {
		return ""
	}
	clean, blocked, _ := security.SanitizeText(p)
	if blocked || clean != p {
		return ""
	}
	return clean
}

func withImmediateTx(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	return nil
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "sqlite_busy") || strings.Contains(m, "database is locked") || strings.Contains(m, "sqlite_locked") || strings.Contains(m, "database table is locked")
}
