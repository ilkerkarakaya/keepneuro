package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// ErrVaultMismatch is returned when an index database belongs to a different project_root.
var ErrVaultMismatch = errors.New("index vault project_root mismatch")

// ErrSchemaTooNew is returned when index.sqlite3 has a schema_version newer than this binary supports.
var ErrSchemaTooNew = errors.New("index schema version is newer than this keepneuro binary; please upgrade")

const schemaVersion = "2.5"

// builtByKey records which kn version extracted the whole index. File hashes do
// not change when the extractors improve, so an upgrade needs this to know that
// every file must be read again.
const builtByKey = "indexed_by_version"

func builtByOlderVersion(builtBy string) bool {
	return builtBy == "" || schema.CompareVersions(builtBy, schema.AppVersion) < 0
}

// NeedsRebuild reports whether an older kn built this read-only index. Its
// results stay verified against the files on disk, and the next sync reads
// every file again.
func (s *Store) NeedsRebuild() bool { return s.readOnly && builtByOlderVersion(s.builtBy) }

// rebuildDue reports whether the next sync must read every file again.
func (s *Store) rebuildDue(ctx context.Context) bool {
	var flag, builtBy string
	if s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'needs_full_reindex'`).Scan(&flag) == nil && flag == "1" {
		return true
	}
	err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = ?`, builtByKey).Scan(&builtBy)
	return (err == nil || errors.Is(err, sql.ErrNoRows)) && builtByOlderVersion(builtBy)
}

// CompareSchemaVersion compares dotted major.minor version strings numerically.
// Returns -1 if a < b, 0 if a == b, +1 if a > b. Unparseable versions compare less than valid versions.
func CompareSchemaVersion(a, b string) int {
	aMaj, aMin, aOK := parseSchemaVersion(a)
	bMaj, bMin, bOK := parseSchemaVersion(b)
	if !aOK && !bOK {
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	if !aOK {
		return -1
	}
	if !bOK {
		return 1
	}
	if aMaj != bMaj {
		if aMaj < bMaj {
			return -1
		}
		return 1
	}
	if aMin != bMin {
		if aMin < bMin {
			return -1
		}
		return 1
	}
	return 0
}

// SchemaAtLeast reports whether ver is >= major.minor numerically.
func SchemaAtLeast(ver string, major, minor int) bool {
	maj, min, ok := parseSchemaVersion(ver)
	if !ok {
		return false
	}
	return maj > major || (maj == major && min >= minor)
}

func parseSchemaVersion(raw string) (int, int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, false
	}
	parts := strings.Split(s, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return 0, 0, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < 0 {
		return 0, 0, false
	}
	min := 0
	if len(parts) >= 2 {
		min, err = strconv.Atoi(parts[1])
		if err != nil || min < 0 {
			return 0, 0, false
		}
	}
	return maj, min, true
}

// IsSQLiteCorruptErr reports whether err indicates a corrupted or non-SQLite database file.
func IsSQLiteCorruptErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "file is not a database") ||
		strings.Contains(low, "database disk image is malformed") ||
		strings.Contains(low, "malformed") ||
		strings.Contains(low, "notadb") ||
		strings.Contains(low, "sqlite_corrupt")
}

// QuarantineSQLiteFiles renames dbPath (and any -wal/-shm sidecars) to *.corrupt-<ts>
// so a fresh rebuild can proceed without deleting forensic evidence.
// If any sidecar rename fails, previously moved files are rolled back in reverse order.
func QuarantineSQLiteFiles(dbPath string) error {
	suffix := fmt.Sprintf(".corrupt-%d", time.Now().UTC().UnixNano())
	type movedPair struct{ src, dst string }
	var moved []movedPair
	for _, ext := range []string{"", "-wal", "-shm"} {
		src := dbPath + ext
		if _, err := os.Stat(src); err == nil {
			dst := src + suffix
			if rerr := os.Rename(src, dst); rerr != nil {
				var errs []error
				errs = append(errs, fmt.Errorf("quarantine %s: %w", src, rerr))
				for i := len(moved) - 1; i >= 0; i-- {
					if rbErr := os.Rename(moved[i].dst, moved[i].src); rbErr != nil {
						errs = append(errs, fmt.Errorf("rollback quarantine %s: %w", moved[i].src, rbErr))
					}
				}
				return errors.Join(errs...)
			}
			moved = append(moved, movedPair{src: src, dst: dst})
		}
	}
	return nil
}

const schemaDDL = `
CREATE TABLE IF NOT EXISTS metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS files (
	path TEXT PRIMARY KEY, sha256 TEXT NOT NULL, mtime_ns INTEGER NOT NULL, size_bytes INTEGER NOT NULL,
	kind TEXT NOT NULL, status TEXT NOT NULL, derived INTEGER NOT NULL DEFAULT 0,
	record_id TEXT NOT NULL DEFAULT '', record_status TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT '',
	error_signatures TEXT NOT NULL DEFAULT '', evidence_paths TEXT NOT NULL DEFAULT '',
	evidence_hashes TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS passages (
	id INTEGER PRIMARY KEY AUTOINCREMENT, file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
	heading TEXT NOT NULL, body TEXT NOT NULL, line_start INTEGER NOT NULL, line_end INTEGER NOT NULL,
	page INTEGER NOT NULL DEFAULT 0, file_sha TEXT NOT NULL, derived INTEGER NOT NULL DEFAULT 0
);
CREATE VIRTUAL TABLE IF NOT EXISTS passages_fts USING fts5(
	path_tokens, heading_tokens, body_tokens, id_tokens,
	content='', contentless_delete=1, tokenize='unicode61'
);
CREATE TABLE IF NOT EXISTS file_anchors (
	kind TEXT NOT NULL,
	key TEXT NOT NULL,
	file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
	PRIMARY KEY(kind, key, file_path)
);
CREATE TABLE IF NOT EXISTS extract_pages (
	file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
	page_num INTEGER NOT NULL, status TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(file_path, page_num)
);
CREATE TABLE IF NOT EXISTS symbols (
	id INTEGER PRIMARY KEY AUTOINCREMENT, file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
	name TEXT NOT NULL, kind TEXT NOT NULL, signature TEXT NOT NULL, line INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS claims (
	id INTEGER PRIMARY KEY AUTOINCREMENT, file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
	entity TEXT NOT NULL, attribute TEXT NOT NULL, scope TEXT NOT NULL, value_raw TEXT NOT NULL,
	unit_raw TEXT NOT NULL, source_kind TEXT NOT NULL, line_start INTEGER NOT NULL, line_end INTEGER NOT NULL, file_sha TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_passages_file_path ON passages(file_path);
CREATE INDEX IF NOT EXISTS idx_file_anchors_lookup ON file_anchors(kind, key);
CREATE INDEX IF NOT EXISTS idx_file_anchors_file ON file_anchors(file_path);
CREATE INDEX IF NOT EXISTS idx_symbols_name ON symbols(name);
CREATE INDEX IF NOT EXISTS idx_symbols_name_nocase ON symbols(name COLLATE NOCASE);
CREATE INDEX IF NOT EXISTS idx_symbols_file_path ON symbols(file_path);
CREATE INDEX IF NOT EXISTS idx_claims_entity_attr ON claims(entity, attribute);
CREATE INDEX IF NOT EXISTS idx_claims_attr_nocase ON claims(attribute COLLATE NOCASE);
CREATE INDEX IF NOT EXISTS idx_claims_file_path ON claims(file_path);`

// Store wraps the per-project SQLite WAL + FTS5 index bound to a single canonicalRoot.
type Store struct {
	db                              *sql.DB
	stateDir, canonicalRoot, dbPath string
	schemaVer                       string
	builtBy                         string // kn version of the last full index, read-only stores only
	readOnly                        bool
	hasCachedPassages               bool
	cachedPassages                  int
	beforeCommitHook                func() error // nil in production; test hook for simulated crash before COMMIT
}

// StoreStats summarizes row counts and sync freshness for a Store.
type StoreStats struct {
	Files, Passages, Symbols, Claims, ExtractPages, DerivedFiles int
	LastSyncAt                                                   string
}

// Open opens or initializes <stateDir>/index.sqlite3 in WAL mode and enforces vault root binding.
// For in-repo .brain/.local/ state directories, verifies machine-local trust & OS file-identity
// binding BEFORE calling sql.Open.
func Open(stateDir, canonicalRoot string) (*Store, error) {
	return openIndexStore(stateDir, canonicalRoot, true)
}

// OpenForInit opens or creates <stateDir>/index.sqlite3 during trusted initialization or worktree
// bootstrap (caller must already hold lifecycle.lock and have cleared any untrusted runtime files).
// Still strictly rejects symlinks and rollback -journal files before calling sql.Open.
func OpenForInit(stateDir, canonicalRoot string) (*Store, error) {
	return openIndexStore(stateDir, canonicalRoot, false)
}

func openIndexStore(stateDir, canonicalRoot string, requireBinding bool) (*Store, error) {
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, 0) ||
		strings.TrimSpace(canonicalRoot) == "" || strings.ContainsRune(canonicalRoot, 0) {
		return nil, errors.New("stateDir and canonicalRoot must be non-empty valid paths")
	}
	cleanState, cleanRoot := filepath.Clean(stateDir), filepath.Clean(strings.TrimSpace(canonicalRoot))
	if resolved, err := workspace.ResolveRoot(cleanRoot); err == nil {
		cleanRoot = resolved
	}
	if requireBinding {
		if err := workspace.VerifySQLiteBeforeOpen(cleanState, cleanRoot, "index.sqlite3", true); err != nil {
			return nil, err
		}
	} else {
		if workspace.IsProjectLocalStateDir(cleanState, cleanRoot) {
			infRoot, infBrain, ok := workspace.InferProjectLocalRoot(cleanState)
			if !ok || !workspace.SameCanonicalRoot(infRoot, cleanRoot) {
				return nil, fmt.Errorf("%w: invalid in-repo state directory %q", workspace.ErrUntrustedState, cleanState)
			}
			if _, err := workspace.EnsureProjectLocalDir(cleanRoot, infBrain); err != nil {
				return nil, err
			}
			if _, jerr := os.Lstat(filepath.Join(cleanState, "index.sqlite3-journal")); jerr == nil {
				return nil, fmt.Errorf("%w: unexpected rollback journal index.sqlite3-journal", workspace.ErrUntrustedState)
			}
		} else if err := os.MkdirAll(cleanState, 0o700); err != nil {
			return nil, fmt.Errorf("create state dir: %w", err)
		}
		for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
			p := filepath.Join(cleanState, "index.sqlite3"+ext)
			if lfi, lerr := os.Lstat(p); lerr == nil {
				if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
					return nil, fmt.Errorf("%w: unsafe sqlite path %q", workspace.ErrUntrustedState, p)
				}
			}
		}
	}
	if !workspace.IsProjectLocalStateDir(cleanState, cleanRoot) {
		if err := os.MkdirAll(cleanState, 0o700); err != nil {
			return nil, fmt.Errorf("create state dir: %w", err)
		}
	}
	dbPath := filepath.Join(cleanState, "index.sqlite3")
	return openOrRecoverIndex(cleanState, cleanRoot, dbPath, false, requireBinding)
}

func openOrRecoverIndex(cleanState, cleanRoot, dbPath string, recovered, requireBinding bool) (*Store, error) {
	_, existedErr := os.Stat(dbPath)
	inRepo := workspace.IsProjectLocalStateDir(cleanState, cleanRoot)
	var (
		db  *sql.DB
		err error
	)
	if inRepo {
		db, err = OpenSQLitePersistWAL(dbPath)
	} else {
		db, err = OpenSQLite(dbPath)
	}
	if err != nil {
		if !recovered && IsSQLiteCorruptErr(err) {
			if qerr := recoverCorruptIndexDB(cleanState, cleanRoot, dbPath, requireBinding); qerr == nil {
				return openOrRecoverIndex(cleanState, cleanRoot, dbPath, true, requireBinding)
			}
		}
		return nil, err
	}
	if existedErr != nil && runtime.GOOS != "windows" {
		_ = os.Chmod(dbPath, 0o600)
	}

	var storedRoot, storedVer string
	errRoot := db.QueryRow(`SELECT value FROM metadata WHERE key = 'project_root'`).Scan(&storedRoot)
	errVer := db.QueryRow(`SELECT value FROM metadata WHERE key = 'schema_version'`).Scan(&storedVer)
	if !recovered && (IsSQLiteCorruptErr(errRoot) || IsSQLiteCorruptErr(errVer)) {
		_ = db.Close()
		if qerr := recoverCorruptIndexDB(cleanState, cleanRoot, dbPath, requireBinding); qerr == nil {
			return openOrRecoverIndex(cleanState, cleanRoot, dbPath, true, requireBinding)
		}
		if errRoot != nil {
			return nil, errRoot
		}
		return nil, errVer
	}
	if errRoot == nil && !workspace.SameCanonicalRoot(storedRoot, cleanRoot) {
		_ = db.Close()
		return nil, fmt.Errorf("%w: vault bound to %q, got %q", ErrVaultMismatch, storedRoot, cleanRoot)
	}
	if errVer == nil && storedVer != "" && CompareSchemaVersion(storedVer, schemaVersion) > 0 {
		_ = db.Close()
		return nil, fmt.Errorf("%w: database has %s, binary supports %s", ErrSchemaTooNew, storedVer, schemaVersion)
	}
	if errRoot != nil || errVer != nil || storedVer != schemaVersion {
		if err := initSchema(context.Background(), db, cleanRoot, recovered); err != nil {
			_ = db.Close()
			if !recovered && IsSQLiteCorruptErr(err) {
				if qerr := recoverCorruptIndexDB(cleanState, cleanRoot, dbPath, requireBinding); qerr == nil {
					return openOrRecoverIndex(cleanState, cleanRoot, dbPath, true, requireBinding)
				}
			}
			return nil, err
		}
		storedVer = schemaVersion
	}
	if requireBinding {
		if berr := workspace.BindSQLiteFileIDs(cleanState, cleanRoot, "index.sqlite3"); berr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("bind index file identity: %w", berr)
		}
	}
	return &Store{db: db, stateDir: cleanState, canonicalRoot: cleanRoot, dbPath: dbPath, schemaVer: storedVer}, nil
}

// recoverCorruptIndexDB serializes corruption quarantine under a short recovery lock and
// re-checks DB health before moving files so concurrent writers cannot quarantine a fresh DB.
func recoverCorruptIndexDB(cleanState, cleanRoot, dbPath string, requireBinding bool) error {
	lockPath := filepath.Join(cleanState, "index-recover.lock")
	unlock, err := workspace.AcquireLock(lockPath, 250*time.Millisecond)
	if err != nil {
		return err
	}
	defer unlock()
	if requireBinding {
		if verr := workspace.VerifySQLiteBeforeOpen(cleanState, cleanRoot, "index.sqlite3", true); verr != nil {
			return verr
		}
	}
	if fi, serr := os.Stat(dbPath); errors.Is(serr, os.ErrNotExist) || (serr == nil && fi.Size() == 0) {
		return nil
	}
	if probeDB, perr := OpenSQLite(dbPath); perr == nil {
		var v string
		q1 := probeDB.QueryRow(`SELECT value FROM metadata WHERE key = 'project_root'`).Scan(&v)
		q2 := probeDB.QueryRow(`SELECT value FROM metadata WHERE key = 'schema_version'`).Scan(&v)
		_ = probeDB.Close()
		if !IsSQLiteCorruptErr(q1) && !IsSQLiteCorruptErr(q2) {
			return nil
		}
	}
	return QuarantineSQLiteFiles(dbPath)
}

// OpenReadOnly opens an existing <stateDir>/index.sqlite3 in read-only mode (zero DDL, zero write tx)
// and verifies machine-local OS file-identity binding (in project mode) BEFORE sql.Open, then
// verifies metadata['project_root'] against canonicalRoot. Returns os.ErrNotExist if the DB is absent.
func OpenReadOnly(stateDir, canonicalRoot string) (*Store, error) {
	return OpenReadOnlyContext(context.Background(), stateDir, canonicalRoot)
}

// OpenReadOnlyContext is like OpenReadOnly and uses ctx for request-scoped hook trust metadata
// while still performing live OS FileIdentity verification on index.sqlite3 and sidecars before sql.Open.
func OpenReadOnlyContext(ctx context.Context, stateDir, canonicalRoot string) (*Store, error) {
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, 0) ||
		strings.TrimSpace(canonicalRoot) == "" || strings.ContainsRune(canonicalRoot, 0) {
		return nil, errors.New("stateDir and canonicalRoot must be non-empty valid paths")
	}
	cleanState, cleanRoot := filepath.Clean(stateDir), filepath.Clean(strings.TrimSpace(canonicalRoot))
	if ht := workspace.HookTrustFromContext(ctx); ht != nil && workspace.SameCanonicalRoot(ht.ProjectRoot, cleanRoot) {
		cleanRoot = ht.ProjectRoot
	} else if resolved, err := workspace.ResolveRoot(cleanRoot); err == nil {
		cleanRoot = resolved
	}
	if err := workspace.VerifySQLiteBeforeOpenContext(ctx, cleanState, cleanRoot, "index.sqlite3", false); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(cleanState, "index.sqlite3")
	db, err := OpenSQLiteReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	var storedRoot, storedVer, totalPassagesRaw, builtBy string
	var sawRoot bool
	rows, err := db.Query(`SELECT key, value FROM metadata WHERE key IN ('project_root','schema_version','total_passages', ?)`, builtByKey)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read vault metadata: %w", err)
	}
	for rows.Next() {
		var k, v string
		if serr := rows.Scan(&k, &v); serr != nil {
			_ = rows.Close()
			_ = db.Close()
			return nil, fmt.Errorf("scan vault metadata: %w", serr)
		}
		switch k {
		case "project_root":
			storedRoot, sawRoot = v, true
		case "schema_version":
			storedVer = v
		case "total_passages":
			totalPassagesRaw = v
		case builtByKey:
			builtBy = v
		}
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		_ = db.Close()
		return nil, fmt.Errorf("iterate vault metadata: %w", rerr)
	}
	_ = rows.Close()
	if !sawRoot {
		_ = db.Close()
		return nil, fmt.Errorf("read vault project_root: %w", sql.ErrNoRows)
	}
	if !workspace.SameCanonicalRoot(storedRoot, cleanRoot) {
		_ = db.Close()
		return nil, fmt.Errorf("%w: vault bound to %q, got %q", ErrVaultMismatch, storedRoot, cleanRoot)
	}
	if storedVer != "" && CompareSchemaVersion(storedVer, schemaVersion) > 0 {
		_ = db.Close()
		return nil, fmt.Errorf("%w: database has %s, binary supports %s", ErrSchemaTooNew, storedVer, schemaVersion)
	}
	st := &Store{db: db, stateDir: cleanState, canonicalRoot: cleanRoot, dbPath: dbPath, schemaVer: storedVer, builtBy: builtBy, readOnly: true}
	if totalPassagesRaw != "" {
		if n, perr := strconv.Atoi(strings.TrimSpace(totalPassagesRaw)); perr == nil && n >= 0 {
			st.hasCachedPassages, st.cachedPassages = true, n
		}
	}
	return st, nil
}

func initSchema(ctx context.Context, db *sql.DB, canonicalRoot string, forceReindex bool) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin schema tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var prevVer string
	_ = conn.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'schema_version'`).Scan(&prevVer)
	if prevVer != "" && CompareSchemaVersion(prevVer, schemaVersion) > 0 {
		return fmt.Errorf("%w: database has %s, binary supports %s", ErrSchemaTooNew, prevVer, schemaVersion)
	}
	needsFTSRebuild := prevVer != "" && CompareSchemaVersion(prevVer, "2.3") < 0
	if !needsFTSRebuild && prevVer == "" {
		// Detect legacy/unversioned passages_fts lacking multi-column BM25F schema.
		var ftsSQL string
		if conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'passages_fts'`).Scan(&ftsSQL) == nil &&
			ftsSQL != "" && !strings.Contains(strings.ToLower(ftsSQL), "path_tokens") {
			needsFTSRebuild = true
		}
	}
	if needsFTSRebuild {
		// Upgrading from schema <= 2.2 (or unversioned legacy FTS) to contentless multi-column BM25F requires recreating passages_fts.
		if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS passages_fts`); err != nil {
			return fmt.Errorf("drop legacy passages_fts: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, schemaDDL); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if err := ensureFileColumns(ctx, conn); err != nil {
		return err
	}
	var storedRoot string
	err = conn.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'project_root'`).Scan(&storedRoot)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('project_root', ?), ('schema_version', ?)`, canonicalRoot, schemaVersion)
		if err == nil && forceReindex {
			_, err = conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('needs_full_reindex', '1') ON CONFLICT(key) DO UPDATE SET value = '1'`)
		}
	case err == nil && !workspace.SameCanonicalRoot(storedRoot, canonicalRoot):
		return fmt.Errorf("%w: vault bound to %q, got %q", ErrVaultMismatch, storedRoot, canonicalRoot)
	case err == nil:
		_, err = conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('schema_version', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, schemaVersion)
		needsLegacyInvalidation := prevVer == "" || CompareSchemaVersion(prevVer, schemaVersion) < 0
		if err == nil && (needsFTSRebuild || forceReindex || needsLegacyInvalidation) {
			// Invalidate ALL files and passages on unversioned or <2.5 upgrades so neither strict
			// nor open recall can serve legacy unredacted code, structured, Markdown, or split
			// rules.md passages before re-sync, and force full reindex on the next Sync / SyncPaths.
			if _, err = conn.ExecContext(ctx, `UPDATE files SET mtime_ns = 0, sha256 = ''`); err == nil {
				if _, err = conn.ExecContext(ctx, `UPDATE passages SET file_sha = ''`); err == nil {
					_, err = conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('needs_full_reindex', '1') ON CONFLICT(key) DO UPDATE SET value = '1'`)
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("init metadata: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit schema tx: %w", err)
	}
	committed = true
	return nil
}

func ensureFileColumns(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(files)`)
	if err != nil {
		return fmt.Errorf("inspect files columns: %w", err)
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table_info: %w", err)
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, col := range []string{"error_signatures", "evidence_paths", "evidence_hashes"} {
		if !cols[col] {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE files ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add files.%s: %w", col, err)
			}
		}
	}
	return nil
}

func (s *Store) DB() *sql.DB           { return s.db }
func (s *Store) CanonicalRoot() string { return s.canonicalRoot }
func (s *Store) SchemaVersion() string { return s.schemaVer }
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	inRepo := !s.readOnly && workspace.IsProjectLocalStateDir(s.stateDir, s.canonicalRoot)
	var cpBusy bool
	var cpErr error
	if inRepo {
		cpCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cpBusy, cpErr = CheckpointWALTruncate(cpCtx, s.db)
		cancel()
	}
	err := s.db.Close()
	if inRepo && err == nil {
		var bindErr error
		_, werr := os.Lstat(s.dbPath + "-wal")
		switch {
		case werr == nil:
			bindErr = workspace.BindSQLiteFileIDs(s.stateDir, s.canonicalRoot, "index.sqlite3")
		case errors.Is(werr, os.ErrNotExist) && cpErr == nil && !cpBusy:
			bindErr = workspace.ClearIndexWALBinding(s.stateDir, s.canonicalRoot)
		case errors.Is(werr, os.ErrNotExist):
			bindErr = workspace.BindSQLiteFileIDs(s.stateDir, s.canonicalRoot, "index.sqlite3")
		default:
			bindErr = fmt.Errorf("stat index.sqlite3-wal: %w", werr)
		}
		if bindErr != nil {
			bindErr = fmt.Errorf("bind index file identity on close: %w", bindErr)
		}
		return errors.Join(cpErr, bindErr)
	}
	return errors.Join(err, cpErr)
}

// CachedPassageCount returns metadata['total_passages'] in O(1), falling back to COUNT(*) if absent.
func (s *Store) CachedPassageCount(ctx context.Context) (int, error) {
	if s.readOnly && s.hasCachedPassages {
		return s.cachedPassages, nil
	}
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'total_passages'`).Scan(&raw); err == nil {
		if n, perr := strconv.Atoi(strings.TrimSpace(raw)); perr == nil && n >= 0 {
			return n, nil
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM passages`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count passages: %w", err)
	}
	return count, nil
}

// Stats returns a consistent snapshot of index row counts and last sync timestamp.
func (s *Store) Stats(ctx context.Context) (StoreStats, error) {
	var st StoreStats
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM files), (SELECT COUNT(*) FROM files WHERE derived = 1),
		(SELECT COUNT(*) FROM passages), (SELECT COUNT(*) FROM symbols),
		(SELECT COUNT(*) FROM claims), (SELECT COUNT(*) FROM extract_pages),
		COALESCE((SELECT value FROM metadata WHERE key = 'last_sync_at'), '')`,
	).Scan(&st.Files, &st.DerivedFiles, &st.Passages, &st.Symbols, &st.Claims, &st.ExtractPages, &st.LastSyncAt)
	if err != nil {
		return StoreStats{}, fmt.Errorf("query store stats: %w", err)
	}
	return st, nil
}

// VerifyIndexedPathHashes verifies that every normalized relative path in expectedSHA exists in
// the files table AND its indexed sha256 matches the expected SHA-256 digest (when non-empty).
func (s *Store) VerifyIndexedPathHashes(ctx context.Context, expectedSHA map[string]string) ([]string, error) {
	var bad []string
	for raw, wantSHA := range expectedSHA {
		norm := normalizeRelPath(raw)
		if norm == "" {
			continue
		}
		var gotSHA string
		err := s.db.QueryRowContext(ctx, `SELECT sha256 FROM files WHERE path = ? LIMIT 1`, norm).Scan(&gotSHA)
		if errors.Is(err, sql.ErrNoRows) {
			bad = append(bad, norm+" (missing)")
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("verify indexed path %q: %w", norm, err)
		}
		if want := strings.ToLower(strings.TrimSpace(wantSHA)); want != "" && strings.ToLower(strings.TrimSpace(gotSHA)) != want {
			bad = append(bad, norm+" (sha mismatch)")
		}
	}
	sort.Strings(bad)
	return bad, nil
}
