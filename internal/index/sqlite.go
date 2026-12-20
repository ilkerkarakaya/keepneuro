package index

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	sqlite "modernc.org/sqlite"
)

// OpenSQLite opens a pure-Go SQLite database with connection-scoped WAL mode and 20 ms busy_timeout.
func OpenSQLite(path string) (*sql.DB, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path %q: %w", path, err)
	}
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	dsnURL := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: "_pragma=busy_timeout(20)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)",
	}

	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode;`).Scan(&mode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verify journal_mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		_ = db.Close()
		return nil, fmt.Errorf("expected SQLite journal_mode=wal, got %q", mode)
	}
	return db, nil
}

// OpenSQLitePersistWAL opens a WAL SQLite database and enables SQLITE_FCNTL_PERSIST_WAL so
// truncated 0-byte -wal and -shm sidecars retain stable OS FileIDs across short-lived read-only hooks
// in in-repo project mode (.brain/.local/).
func OpenSQLitePersistWAL(path string) (*sql.DB, error) {
	db, err := OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	conn, cerr := db.Conn(context.Background())
	if cerr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect sqlite %q: %w", path, cerr)
	}
	var persistErr error
	_ = conn.Raw(func(driverConn any) error {
		if fc, ok := driverConn.(sqlite.FileControl); ok {
			_, persistErr = fc.FileControlPersistWAL("main", 1)
		}
		return nil
	})
	_ = conn.Close()
	if persistErr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable persist_wal on %q: %w", path, persistErr)
	}
	return db, nil
}

// OpenSQLiteReadOnly opens an existing SQLite database in read-only mode with 20 ms busy_timeout.
func OpenSQLiteReadOnly(path string) (*sql.DB, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path %q: %w", path, err)
	}
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	dsnURL := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: "mode=ro&_pragma=busy_timeout(20)&_pragma=query_only(ON)",
	}
	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite ro %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// OpenSQLiteFast opens a rebuildable local telemetry SQLite database with busy_timeout=20
// and synchronous=OFF. When initWAL is true (new DB), enables WAL mode.
// Enables SQLITE_FCNTL_PERSIST_WAL so -wal/-shm persist cleanly across short-lived hook exits.
// OpenSQLiteFast opens a single-connection SQLite database for hook telemetry with minimal pragmas.
func OpenSQLiteFast(path string, initWAL bool) (*sql.DB, error) {
	return OpenSQLiteFastContext(context.Background(), path, initWAL)
}

// OpenSQLiteFastContext opens a single-connection SQLite database honoring ctx during initial connect.
func OpenSQLiteFastContext(ctx context.Context, path string, initWAL bool) (*sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path %q: %w", path, err)
	}
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	q := "_pragma=busy_timeout(20)&_pragma=synchronous(OFF)"
	if initWAL {
		q = "_pragma=busy_timeout(20)&_pragma=journal_mode(WAL)&_pragma=synchronous(OFF)"
	}
	dsnURL := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: q,
	}
	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite fast %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	conn, cerr := db.Conn(ctx)
	if cerr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect sqlite fast %q: %w", path, cerr)
	}
	var persistErr error
	_ = conn.Raw(func(driverConn any) error {
		if fc, ok := driverConn.(sqlite.FileControl); ok {
			_, persistErr = fc.FileControlPersistWAL("main", 1)
		}
		return nil
	})
	_ = conn.Close()
	if persistErr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable persist_wal on %q: %w", path, persistErr)
	}
	return db, nil
}

// CheckpointWALTruncate runs PRAGMA wal_checkpoint(TRUNCATE) and explicitly inspects the
// returned (busy, log, checkpointed) tuple so callers never assume a blocked checkpoint succeeded.
func CheckpointWALTruncate(ctx context.Context, db *sql.DB) (busy bool, err error) {
	if db == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var busyFlag, logFrames, cpFrames int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busyFlag, &logFrames, &cpFrames); err != nil {
		return true, err
	}
	return busyFlag != 0, nil
}
