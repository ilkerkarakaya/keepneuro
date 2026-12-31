package index

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// ErrLockLost is returned when sync detects its lock was reclaimed before COMMIT.
var ErrLockLost = workspace.ErrLockLost

const syncChunkSize = 250

var (
	anchorRegexOnce sync.Once
	recordIDIdxRe   *regexp.Regexp
	derivedPathRe   *regexp.Regexp
	nonRecordPrefix = map[string]bool{
		"utf": true, "sha": true, "md": true, "iso": true, "rfc2822": true,
		"http": true, "https": true, "tls": true, "ssl": true, "aes": true,
		"rsa": true, "ecdsa": true, "hmac": true, "base": true, "win": true,
		"arm": true, "amd": true, "x86": true, "i18n": true, "l10n": true,
	}
)

func initAnchorRegexes() {
	anchorRegexOnce.Do(func() {
		recordIDIdxRe = regexp.MustCompile(`\b([A-Za-z]{2,10})-(\d{1,6}(?:-\d{1,6})?)\b`)
		derivedPathRe = regexp.MustCompile(`(?i)\b(?:[a-z0-9_.-]+/)+[a-z0-9_.-]+\.(?:go|ts|tsx|js|jsx|mjs|cjs|py|ps1|psm1|rs|java|kt|cs|c|cc|cpp|h|hpp|sql|sh|bash|zsh|tf|md|markdown|mdx|yaml|yml|json|toml|pdf|docx|txt|rst|adoc)\b`)
	})
}

// SyncStats reports the work performed by Sync or SyncPaths.
type SyncStats struct {
	Scanned, Indexed, Skipped, Removed, Errors int
	DurationMs                                 int64
}

type fileMeta struct {
	sha256             string
	mtimeNs, sizeBytes int64
}

type fileUpsert struct {
	relPath, sha256    string
	mtimeNs, sizeBytes int64
	derived            int
	extract            extract.FileExtract
}

type syncBatch struct {
	upserts, mtimeUpdates []fileUpsert
	removes, retries      []string
	autoJournalSig        *string
	gitExcludeSig         *string
}

type fileWorkResult struct {
	upsert      *fileUpsert
	mtimeUpdate *fileUpsert
	scanned     int
	indexed     int
	skipped     int
	errs        int
	missing     bool
	relPath     string
}

// Sync walks projectRoot using a bounded parallel extraction pool and commits in chunked
// BEGIN IMMEDIATE transactions (250 files/chunk) to keep peak RSS low and WAL readers unblocked.
func (s *Store) Sync(ctx context.Context, projectRoot string, full bool) (SyncStats, error) {
	start := time.Now()
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return SyncStats{}, fmt.Errorf("resolve project root: %w", err)
	}
	if !workspace.SameCanonicalRoot(canonRoot, s.canonicalRoot) {
		return SyncStats{}, fmt.Errorf("%w: store bound to %q, got %q", ErrVaultMismatch, s.canonicalRoot, canonRoot)
	}
	lock, err := workspace.AcquireManagedLock(filepath.Join(s.stateDir, "sync.lock"), 5*time.Second)
	if err != nil {
		return SyncStats{}, fmt.Errorf("acquire sync lock: %w", err)
	}
	defer lock.Release()
	// Checked under the lock, so syncs that waited for a rebuild do not repeat it.
	full = full || s.rebuildDue(ctx)

	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return SyncStats{}, fmt.Errorf("open project root: %w", err)
	}
	defer rootHandle.Close()

	// Snapshot auto-journal.json digest BEFORE walking so any concurrent post-snapshot mutation
	// is caught on the next incremental sync (and never advance auto_journal_sig while an
	// in-flight pending/pending_undo WAL intent exists).
	journalSig, journalChanged, journalPending, journalSigErr := s.autoJournalState(ctx)

	matcher, err := workspace.NewIgnoreMatcher(canonRoot)
	if err != nil {
		return SyncStats{}, fmt.Errorf("load ignore rules: %w", err)
	}
	// Derive git_exclude_sig from the EXACT bytes loaded into matcher (single read, zero TOCTOU).
	gitExcludeSig := matcher.GitInfoExcludeSignature()
	existing, err := s.loadFileMeta(ctx)
	if err != nil {
		return SyncStats{}, err
	}

	syncCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := min(max(runtime.NumCPU(), 2), 8)
	jobs := make(chan string, 64)
	results := make(chan fileWorkResult, 64)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for relSlash := range jobs {
				if syncCtx.Err() != nil {
					return
				}
				forceItem := full || (journalChanged && isMemoryPath(relSlash))
				res := extractOneFile(rootHandle, canonRoot, relSlash, existing, forceItem, nil)
				select {
				case results <- res:
				case <-syncCtx.Done():
					return
				}
			}
		}()
	}

	var (
		colStats   SyncStats
		batch      syncBatch
		commitErr  error
		missingSet = make(map[string]bool)
	)
	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		for r := range results {
			colStats.Scanned += r.scanned
			colStats.Indexed += r.indexed
			colStats.Skipped += r.skipped
			colStats.Errors += r.errs
			if r.missing {
				missingSet[r.relPath] = true
			}
			if r.errs > 0 && r.upsert == nil {
				batch.retries = append(batch.retries, r.relPath)
			}
			if r.mtimeUpdate != nil {
				batch.mtimeUpdates = append(batch.mtimeUpdates, *r.mtimeUpdate)
			}
			if r.upsert != nil {
				batch.upserts = append(batch.upserts, *r.upsert)
				if len(batch.upserts) >= syncChunkSize {
					lock.Touch()
					if err := s.applyBatch(syncCtx, &batch, lock, false, false); err != nil {
						commitErr = err
						cancel()
						// Drain remaining results non-blockingly after cancel.
						continue
					}
					batch.upserts = batch.upserts[:0]
					batch.mtimeUpdates = batch.mtimeUpdates[:0]
				}
			}
		}
	}()

	seen := make(map[string]struct{}, len(existing))
	var walkStats SyncStats
	lastTouch := time.Now()
	walkVisited := 0
	walkErr := filepath.WalkDir(canonRoot, func(p string, d fs.DirEntry, werr error) error {
		if syncCtx.Err() != nil {
			return syncCtx.Err()
		}
		walkVisited++
		if walkVisited%250 == 0 && time.Since(lastTouch) >= 30*time.Second {
			lock.Touch()
			lastTouch = time.Now()
		}
		if werr != nil {
			walkStats.Errors++
			return nil
		}
		rel, err := filepath.Rel(canonRoot, p)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Type()&os.ModeSymlink != 0 || isCachePath(relSlash) || matcher.Match(relSlash, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || isSkippedPath(relSlash, matcher) {
			return nil
		}
		if !full && !(journalChanged && isMemoryPath(relSlash)) {
			if prev, hasPrev := existing[relSlash]; hasPrev {
				if fi, ierr := d.Info(); ierr == nil && fi.Mode().IsRegular() &&
					fi.ModTime().UnixNano() == prev.mtimeNs && fi.Size() == prev.sizeBytes {
					walkStats.Scanned++
					walkStats.Skipped++
					seen[relSlash] = struct{}{}
					return nil
				}
			}
		}
		seen[relSlash] = struct{}{}
		select {
		case jobs <- relSlash:
		case <-syncCtx.Done():
			return syncCtx.Err()
		}
		return nil
	})
	close(jobs)
	wg.Wait()
	close(results)
	<-collectorDone

	stats := SyncStats{
		Scanned: walkStats.Scanned + colStats.Scanned,
		Indexed: colStats.Indexed,
		Skipped: walkStats.Skipped + colStats.Skipped,
		Errors:  walkStats.Errors + colStats.Errors,
	}
	if commitErr != nil {
		return stats, commitErr
	}
	if walkErr != nil {
		return stats, fmt.Errorf("walk project: %w", walkErr)
	}
	for p := range existing {
		if _, ok := seen[p]; !ok || missingSet[p] {
			batch.removes = append(batch.removes, p)
		}
	}
	sort.Strings(batch.removes)

	cleanFull := stats.Errors == 0
	if cleanFull {
		geCopy := gitExcludeSig
		batch.gitExcludeSig = &geCopy
	}
	if cleanFull && journalSigErr == nil && !journalPending {
		sigCopy := journalSig
		batch.autoJournalSig = &sigCopy
	}
	if err := s.applyBatch(ctx, &batch, lock, cleanFull, full); err != nil {
		return stats, err
	}
	stats.Removed = len(batch.removes)
	stats.DurationMs = time.Since(start).Milliseconds()
	return stats, nil
}

func (s *Store) gitExcludeChanged(ctx context.Context, canonRoot string) bool {
	curSig := workspace.GitInfoExcludeSignature(canonRoot)
	var prevSig string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'git_exclude_sig'`).Scan(&prevSig)
	if err != nil {
		// Pre-v2.4.1 index without stored signature: only force full sync if an exclude file actually exists.
		return curSig != ""
	}
	return prevSig != curSig
}

func (s *Store) autoJournalSignature() (sig string, hasPending bool, err error) {
	if s.stateDir == "" {
		return "", false, nil
	}
	jPath := filepath.Join(s.stateDir, "auto-journal.json")
	if lfi, lerr := os.Lstat(jPath); errors.Is(lerr, os.ErrNotExist) {
		return "", false, nil
	} else if lerr != nil {
		return "", true, lerr
	} else if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return "", true, fmt.Errorf("%w: auto-journal.json must be a regular non-symlink file", workspace.ErrUntrustedState)
	}
	raw, err := os.ReadFile(jPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	sum := sha256.Sum256(raw)
	sig = hex.EncodeToString(sum[:])

	hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(s.stateDir, s.canonicalRoot)
	if hmacRequired && kerr != nil {
		return "", true, kerr
	}
	payload := raw
	var env struct {
		AuthVersion int             `json:"auth_version"`
		MAC         string          `json:"mac"`
		Payload     json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(raw, &env) == nil && env.AuthVersion == 1 && len(env.Payload) > 0 {
		if hmacRequired {
			if !workspace.VerifyHMAC(hmacKey, "auto-journal-v1", projID, env.Payload, env.MAC) {
				return "", true, fmt.Errorf("%w: auto-journal.json HMAC verification failed", workspace.ErrUntrustedState)
			}
		}
		payload = env.Payload
	} else if hmacRequired {
		return "", true, fmt.Errorf("%w: unsigned auto-journal.json rejected in project mode", workspace.ErrUntrustedState)
	}

	var hdr struct {
		Revision    uint64           `json:"revision"`
		Pending     *json.RawMessage `json:"pending"`
		PendingUndo *json.RawMessage `json:"pending_undo"`
	}
	if jerr := json.Unmarshal(payload, &hdr); jerr != nil {
		// Fail-safe on malformed/partially written journal: keep sweeping without advancing sig.
		return sig, true, nil
	}
	if hmacRequired {
		if minRev, merr := workspace.ProjectJournalMinRev(s.stateDir, s.canonicalRoot); merr != nil {
			return "", true, merr
		} else if hdr.Revision < minRev {
			return "", true, fmt.Errorf("%w: auto-journal.json revision rollback detected (%d < %d)", workspace.ErrUntrustedState, hdr.Revision, minRev)
		}
	}
	isNonNull := func(m *json.RawMessage) bool {
		if m == nil {
			return false
		}
		t := strings.TrimSpace(string(*m))
		return t != "" && t != "null"
	}
	return sig, isNonNull(hdr.Pending) || isNonNull(hdr.PendingUndo), nil
}

func (s *Store) autoJournalState(ctx context.Context) (sig string, changed, hasPending bool, sigErr error) {
	sig, hasPending, sigErr = s.autoJournalSignature()
	if sigErr != nil {
		return "", true, true, sigErr
	}
	var prevSig string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'auto_journal_sig'`).Scan(&prevSig); err != nil {
		return sig, sig != "" || hasPending, hasPending, nil
	}
	return sig, hasPending || prevSig != sig, hasPending, nil
}

func (s *Store) listMemorySyncPaths(ctx context.Context, canonRoot string, matcher *workspace.IgnoreMatcher) ([]string, int, error) {
	var paths []string
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM files WHERE LOWER(path) LIKE '.brain/memory/%' OR LOWER(path) LIKE 'brain/memory/%'`)
	if err != nil {
		return nil, 0, fmt.Errorf("list indexed memory paths: %w", err)
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	_ = rows.Close()

	activeDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		return paths, 1, nil
	}
	brainDir := filepath.Join(canonRoot, activeDir)
	if fi, lerr := os.Lstat(brainDir); lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return paths, 0, nil
	}
	if matcher != nil && matcher.Match(activeDir, true) {
		return paths, 0, nil
	}
	if matcher != nil {
		if eerr := matcher.EnsurePath(activeDir + "/_"); eerr != nil {
			return paths, 1, nil
		}
	}
	memRel := schema.BrainMemoryRel(activeDir)
	memDir := filepath.Join(brainDir, "memory")
	if fi, lerr := os.Lstat(memDir); lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return paths, 0, nil
	}
	if matcher != nil && matcher.Match(memRel, true) {
		return paths, 0, nil
	}
	if matcher != nil {
		if eerr := matcher.EnsurePath(memRel + "/_"); eerr != nil {
			return paths, 1, nil
		}
	}
	walkErrs := 0
	_ = filepath.WalkDir(memDir, func(p string, d os.DirEntry, werr error) error {
		rel, rerr := filepath.Rel(canonRoot, p)
		relSlash := ""
		if rerr == nil {
			relSlash = filepath.ToSlash(rel)
		}
		if werr != nil {
			if errors.Is(werr, os.ErrNotExist) {
				return nil
			}
			if relSlash != "" && (isCachePath(relSlash) || (matcher != nil && matcher.Match(relSlash, true))) {
				return nil
			}
			walkErrs++
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if relSlash != "" && relSlash != memRel {
				// Skip ignored subdirectories BEFORE WalkDir opens them so an ignored unreadable
				// directory never triggers POSIX EACCES or blocks unrelated incremental syncs.
				if isCachePath(relSlash) || (matcher != nil && matcher.Match(relSlash, true)) {
					return filepath.SkipDir
				}
				if matcher != nil {
					if eerr := matcher.EnsurePath(relSlash + "/_"); eerr != nil {
						walkErrs++
						return filepath.SkipDir
					}
				}
			}
			return nil
		}
		if relSlash == "" {
			return nil
		}
		if !isSupportedFile(relSlash) || (matcher != nil && isSkippedPath(relSlash, matcher)) {
			return nil
		}
		paths = append(paths, relSlash)
		return nil
	})
	return paths, walkErrs, nil
}

// SyncPaths incrementally updates or removes only the specified project-relative paths in O(len(relPaths)).
// If a schema upgrade requires a full reindex (needs_full_reindex='1') or .git/info/exclude changed,
// it transparently executes a full Sync so ignore/schema state stays exact.
func (s *Store) SyncPaths(ctx context.Context, projectRoot string, relPaths []string) (SyncStats, error) {
	return s.syncPaths(ctx, projectRoot, relPaths, false)
}

// SyncPathsStrict behaves like SyncPaths but bypasses the mtime+size skip fast path so same-tick
// same-size overwrites are always re-hashed and re-indexed before hash verification.
func (s *Store) SyncPathsStrict(ctx context.Context, projectRoot string, relPaths []string) (SyncStats, error) {
	return s.syncPaths(ctx, projectRoot, relPaths, true)
}

func (s *Store) syncPaths(ctx context.Context, projectRoot string, relPaths []string, forceHash bool) (SyncStats, error) {
	if s.rebuildDue(ctx) {
		return s.Sync(ctx, projectRoot, forceHash)
	}
	start := time.Now()
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return SyncStats{}, fmt.Errorf("resolve project root: %w", err)
	}
	if !workspace.SameCanonicalRoot(canonRoot, s.canonicalRoot) {
		return SyncStats{}, fmt.Errorf("%w: store bound to %q, got %q", ErrVaultMismatch, s.canonicalRoot, canonRoot)
	}
	if s.gitExcludeChanged(ctx, canonRoot) {
		return s.Sync(ctx, projectRoot, forceHash)
	}
	lock, err := workspace.AcquireManagedLock(filepath.Join(s.stateDir, "sync.lock"), 5*time.Second)
	if err != nil {
		return SyncStats{}, fmt.Errorf("acquire sync lock: %w", err)
	}
	defer lock.Release()

	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return SyncStats{}, fmt.Errorf("open project root: %w", err)
	}
	defer rootHandle.Close()

	// Snapshot auto-journal.json digest BEFORE collecting paths; if autonomous memory or undo
	// mutated auto-journal.json since the last committed index sync (or left an active pending /
	// pending_undo WAL intent), sweep all brain/memory/ paths automatically.
	journalSig, journalChanged, journalPending, journalSigErr := s.autoJournalState(ctx)

	// Normalize & deduplicate requested paths up front so we know whether ignore control files changed.
	cleanPaths := make([]string, 0, len(relPaths))
	dedup := make(map[string]bool, len(relPaths))
	ignoreChanged := false
	addCleanPath := func(raw string) {
		if raw == "" {
			return
		}
		cand := raw
		if filepath.IsAbs(cand) {
			if resolvedCand, rerr := workspace.ResolveRoot(cand); rerr == nil {
				cand = resolvedCand
			} else if resolvedDir, derr := workspace.ResolveRoot(filepath.Dir(cand)); derr == nil {
				cand = filepath.Join(resolvedDir, filepath.Base(cand))
			}
			if rel, rerr := filepath.Rel(canonRoot, cand); rerr == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				cand = filepath.ToSlash(rel)
			}
		}
		relSlash := normalizeRelPath(cand)
		if relSlash == "" || dedup[relSlash] {
			return
		}
		dedup[relSlash] = true
		cleanPaths = append(cleanPaths, relSlash)
		if isIgnoreControlFile(relSlash) {
			ignoreChanged = true
		}
	}
	for _, raw := range relPaths {
		addCleanPath(raw)
	}

	var matcher *workspace.IgnoreMatcher
	if ignoreChanged {
		matcher, err = workspace.NewIgnoreMatcher(canonRoot)
		if err != nil {
			return SyncStats{}, fmt.Errorf("load ignore rules: %w", err)
		}
	} else {
		matcher, err = workspace.NewIgnoreMatcherForRoot(rootHandle, canonRoot, cleanPaths)
		if err != nil {
			return SyncStats{}, fmt.Errorf("load ignore rules: %w", err)
		}
	}

	var stats SyncStats
	memErrors := 0
	if journalChanged {
		memPaths, memWalkErrs, merr := s.listMemorySyncPaths(ctx, canonRoot, matcher)
		if merr != nil {
			return SyncStats{}, merr
		}
		stats.Errors += memWalkErrs
		memErrors += memWalkErrs
		for _, mp := range memPaths {
			addCleanPath(mp)
		}
	}

	var existing map[string]fileMeta
	if ignoreChanged {
		existing, err = s.loadFileMeta(ctx)
		if err != nil {
			return SyncStats{}, err
		}
	} else {
		existing, err = s.loadFileMetaForPaths(ctx, cleanPaths)
		if err != nil {
			return SyncStats{}, err
		}
	}

	var batch syncBatch
	removedSet := make(map[string]bool)
	markRemove := func(p string) {
		if _, ok := existing[p]; ok && !removedSet[p] {
			removedSet[p] = true
			batch.removes = append(batch.removes, p)
		}
	}
	for _, relSlash := range cleanPaths {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if _, err := security.SafeJoin(canonRoot, relSlash); err != nil {
			markRemove(relSlash)
			stats.Errors++
			if isMemoryPath(relSlash) {
				memErrors++
			}
			continue
		}
		if isSkippedPath(relSlash, matcher) {
			markRemove(relSlash)
			continue
		}
		forceItem := forceHash || (journalChanged && isMemoryPath(relSlash))
		res := extractOneFile(rootHandle, canonRoot, relSlash, existing, forceItem, matcher)
		stats.Scanned += res.scanned
		stats.Indexed += res.indexed
		stats.Skipped += res.skipped
		stats.Errors += res.errs
		if res.errs > 0 && isMemoryPath(relSlash) {
			memErrors += res.errs
		}
		if res.missing {
			markRemove(relSlash)
			continue
		}
		if res.relPath != "" && res.relPath != relSlash {
			markRemove(relSlash)
		}
		if res.mtimeUpdate != nil {
			batch.mtimeUpdates = append(batch.mtimeUpdates, *res.mtimeUpdate)
		}
		if res.upsert != nil {
			batch.upserts = append(batch.upserts, *res.upsert)
		}
	}
	if ignoreChanged {
		for p := range existing {
			if isSkippedPath(p, matcher) {
				markRemove(p)
			}
		}
	}
	sort.Strings(batch.removes)
	if memErrors == 0 && journalSigErr == nil && journalChanged && !journalPending {
		sigCopy := journalSig
		batch.autoJournalSig = &sigCopy
	}
	if err := s.applyBatch(ctx, &batch, lock, false, false); err != nil {
		return stats, err
	}
	stats.Removed = len(batch.removes)
	stats.DurationMs = time.Since(start).Milliseconds()
	return stats, nil
}

// SyncBlobs updates or removes specific repo-relative paths directly from in-memory bytes
// (for example, Git stage-0 blobs checked against a temporary index copy during `kn check --staged`).
// A nil matcher uses the ignore rules of the working tree.
func (s *Store) SyncBlobs(ctx context.Context, blobs map[string][]byte, deletes []string, matcher *workspace.IgnoreMatcher) error {
	var batch syncBatch
	nowNs := time.Now().UnixNano()
	removed := map[string]bool{}
	markRemove := func(p string) {
		if p != "" && !removed[p] {
			removed[p] = true
			batch.removes = append(batch.removes, p)
		}
	}
	if matcher == nil {
		var err error
		matcher, err = workspace.NewIgnoreMatcher(s.canonicalRoot)
		if err != nil {
			return fmt.Errorf("load ignore matcher for staged sync: %w", err)
		}
	}
	for _, rawDel := range deletes {
		if rel := normalizeGitBlobPath(rawDel); rel != "" {
			markRemove(rel)
		}
	}
	for rawPath, data := range blobs {
		rel := normalizeGitBlobPath(rawPath)
		if rel == "" {
			continue
		}
		if (matcher != nil && isSkippedPath(rel, matcher)) || !isSupportedFile(rel) || int64(len(data)) > extract.MaxDecompressedBytes {
			markRemove(rel)
			continue
		}
		sum := sha256.Sum256(data)
		shaHex := hex.EncodeToString(sum[:])
		fe, extErr := extract.ExtractBytes(rel, data)
		if extErr != nil && (fe.Kind == "" || fe.Kind == "unsupported") {
			return fmt.Errorf("extract staged blob %q: %w", rel, extErr)
		}
		derived := 0
		if isDerivedPath(rel) {
			derived = 1
		}
		batch.upserts = append(batch.upserts, fileUpsert{
			relPath:   rel,
			sha256:    shaHex,
			mtimeNs:   nowNs,
			sizeBytes: int64(len(data)),
			derived:   derived,
			extract:   fe,
		})
	}
	sort.Strings(batch.removes)
	if len(batch.upserts) == 0 && len(batch.removes) == 0 {
		return nil
	}
	return s.applyBatch(ctx, &batch, nil, false, false)
}

func (s *Store) loadFileMetaForPaths(ctx context.Context, relPaths []string) (map[string]fileMeta, error) {
	out := make(map[string]fileMeta, len(relPaths))
	if len(relPaths) == 0 {
		return out, nil
	}
	const chunk = 200
	for start := 0; start < len(relPaths); start += chunk {
		end := min(start+chunk, len(relPaths))
		part := relPaths[start:end]
		ph := make([]string, len(part))
		args := make([]any, len(part))
		for i, p := range part {
			ph[i] = "?"
			args[i] = p
		}
		rows, err := s.db.QueryContext(ctx, `SELECT path, sha256, mtime_ns, size_bytes FROM files WHERE path IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("load partial file metadata: %w", err)
		}
		for rows.Next() {
			var p string
			var m fileMeta
			if err := rows.Scan(&p, &m.sha256, &m.mtimeNs, &m.sizeBytes); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[p] = m
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (s *Store) loadFileMeta(ctx context.Context) (map[string]fileMeta, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, sha256, mtime_ns, size_bytes FROM files`)
	if err != nil {
		return nil, fmt.Errorf("load file metadata: %w", err)
	}
	defer rows.Close()
	out := map[string]fileMeta{}
	for rows.Next() {
		var p string
		var m fileMeta
		if err := rows.Scan(&p, &m.sha256, &m.mtimeNs, &m.sizeBytes); err != nil {
			return nil, err
		}
		out[p] = m
	}
	return out, rows.Err()
}

func extractOneFile(rootHandle *os.Root, canonRoot, relSlash string, existing map[string]fileMeta, full bool, matcher *workspace.IgnoreMatcher) fileWorkResult {
	exactRel, f, fi, err := workspace.OpenNonIgnoredRegularFile(rootHandle, canonRoot, relSlash, extract.MaxDecompressedBytes, matcher)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, workspace.ErrSymlinkPath) || errors.Is(err, workspace.ErrIgnoredPath) {
			return fileWorkResult{relPath: relSlash, missing: true}
		}
		return fileWorkResult{relPath: relSlash, errs: 1}
	}
	targetRel := exactRel
	if targetRel == "" {
		targetRel = relSlash
	}
	mtimeNs, sizeBytes := fi.ModTime().UnixNano(), fi.Size()
	prev, hasPrev := existing[targetRel]
	if !full && hasPrev && prev.mtimeNs == mtimeNs && prev.sizeBytes == sizeBytes {
		_ = f.Close()
		return fileWorkResult{relPath: targetRel, scanned: 1, skipped: 1}
	}
	data, readErr := io.ReadAll(io.LimitReader(f, extract.MaxDecompressedBytes+1))
	_ = f.Close()
	if readErr != nil || int64(len(data)) > extract.MaxDecompressedBytes {
		return fileWorkResult{relPath: targetRel, scanned: 1, errs: 1}
	}
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	if !full && hasPrev && prev.sha256 == shaHex {
		u := fileUpsert{relPath: targetRel, mtimeNs: mtimeNs, sizeBytes: sizeBytes}
		return fileWorkResult{relPath: targetRel, scanned: 1, skipped: 1, mtimeUpdate: &u}
	}
	fe, extErr := extract.ExtractBytes(targetRel, data)
	res := fileWorkResult{relPath: targetRel, scanned: 1}
	if extErr != nil {
		res.errs = 1
		if fe.Kind == "" || fe.Kind == "unsupported" {
			return res
		}
	} else {
		res.indexed = 1
	}
	derived := 0
	if isDerivedPath(targetRel) {
		derived = 1
	}
	u := fileUpsert{targetRel, shaHex, mtimeNs, sizeBytes, derived, fe}
	res.upsert = &u
	return res
}

func (s *Store) applyBatch(ctx context.Context, b *syncBatch, lock *workspace.FileLock, markFullSync, rebuilt bool) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin immediate tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	now := time.Now().UTC().Format(time.RFC3339)
	passageDelta := 0
	deleteFile := func(relPath string) error {
		var oldCount int
		_ = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM passages WHERE file_path = ?`, relPath).Scan(&oldCount)
		if _, err := conn.ExecContext(ctx, `DELETE FROM passages_fts WHERE rowid IN (SELECT id FROM passages WHERE file_path = ?)`, relPath); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM files WHERE path = ?`, relPath); err != nil {
			return err
		}
		passageDelta -= oldCount
		return nil
	}
	for _, relPath := range b.removes {
		if err := deleteFile(relPath); err != nil {
			return fmt.Errorf("remove %q: %w", relPath, err)
		}
	}
	for _, u := range b.mtimeUpdates {
		if _, err := conn.ExecContext(ctx, `UPDATE files SET mtime_ns = ?, size_bytes = ?, updated_at = ? WHERE path = ?`, u.mtimeNs, u.sizeBytes, now, u.relPath); err != nil {
			return fmt.Errorf("update mtime %q: %w", u.relPath, err)
		}
	}
	if len(b.upserts) > 0 {
		added, err := insertUpserts(ctx, conn, b.upserts, now, deleteFile)
		if err != nil {
			return err
		}
		passageDelta += added
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('last_sync_at', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, now); err != nil {
		return fmt.Errorf("update last_sync_at: %w", err)
	}
	var cachedTotal string
	if !markFullSync && conn.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key = 'total_passages'`).Scan(&cachedTotal) == nil {
		if _, err := conn.ExecContext(ctx, `UPDATE metadata SET value = CAST(MAX(0, CAST(value AS INTEGER) + ?) AS TEXT) WHERE key = 'total_passages'`, passageDelta); err != nil {
			return fmt.Errorf("update total_passages delta: %w", err)
		}
	} else {
		if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('total_passages', (SELECT CAST(COUNT(*) AS TEXT) FROM passages)) ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
			return fmt.Errorf("update total_passages: %w", err)
		}
	}
	if markFullSync {
		if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('last_full_sync_at', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, now); err != nil {
			return fmt.Errorf("update last_full_sync_at: %w", err)
		}
	}
	if rebuilt {
		// Files that could not be read keep their old rows. Forget their hashes,
		// so later syncs retry only them instead of the whole project.
		for _, relPath := range b.retries {
			if _, err := conn.ExecContext(ctx, `UPDATE files SET mtime_ns = 0, sha256 = '' WHERE path = ?`, relPath); err != nil {
				return fmt.Errorf("mark %q for retry: %w", relPath, err)
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, builtByKey, schema.AppVersion); err != nil {
			return fmt.Errorf("record index version: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM metadata WHERE key = 'needs_full_reindex'`); err != nil {
			return fmt.Errorf("clear needs_full_reindex: %w", err)
		}
	}
	if b.autoJournalSig != nil {
		if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('auto_journal_sig', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, *b.autoJournalSig); err != nil {
			return fmt.Errorf("update auto_journal_sig: %w", err)
		}
	}
	if b.gitExcludeSig != nil {
		if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('git_exclude_sig', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, *b.gitExcludeSig); err != nil {
			return fmt.Errorf("update git_exclude_sig: %w", err)
		}
	}
	if s.beforeCommitHook != nil {
		if err := s.beforeCommitHook(); err != nil {
			return err
		}
	}
	if lock != nil && !lock.StillOwned() {
		return ErrLockLost
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit sync tx: %w", err)
	}
	committed = true
	if berr := workspace.BindSQLiteFileIDs(s.stateDir, s.canonicalRoot, "index.sqlite3"); berr != nil {
		return fmt.Errorf("bind index file identity after commit: %w", berr)
	}
	return nil
}

func insertUpserts(ctx context.Context, conn *sql.Conn, upserts []fileUpsert, now string, deleteFile func(string) error) (int, error) {
	initAnchorRegexes()
	insertedPassages := 0
	sqls := []string{
		`INSERT INTO files(path, sha256, mtime_ns, size_bytes, kind, status, derived, record_id, record_status, scope, error_signatures, evidence_paths, evidence_hashes, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		`INSERT INTO passages(file_path, heading, body, line_start, line_end, page, file_sha, derived) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		`INSERT INTO passages_fts(rowid, path_tokens, heading_tokens, body_tokens, id_tokens) VALUES (?, ?, ?, ?, ?)`,
		`INSERT INTO extract_pages(file_path, page_num, status, body) VALUES (?, ?, ?, ?)`,
		`INSERT INTO symbols(file_path, name, kind, signature, line) VALUES (?, ?, ?, ?, ?)`,
		`INSERT INTO claims(file_path, entity, attribute, scope, value_raw, unit_raw, source_kind, line_start, line_end, file_sha) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		`INSERT OR IGNORE INTO file_anchors(kind, key, file_path) VALUES (?, ?, ?)`,
	}
	stmts := make([]*sql.Stmt, len(sqls))
	defer func() {
		for _, st := range stmts {
			if st != nil {
				_ = st.Close()
			}
		}
	}()
	for i, q := range sqls {
		var err error
		if stmts[i], err = conn.PrepareContext(ctx, q); err != nil {
			return 0, err
		}
	}
	for _, it := range upserts {
		if err := deleteFile(it.relPath); err != nil {
			return 0, fmt.Errorf("clear %q: %w", it.relPath, err)
		}
		fe := it.extract
		kind := fe.Kind
		if isMemoryPath(it.relPath) && fe.Kind == "markdown" {
			if fk := strings.ToLower(fmStringSafe(fe.Frontmatter, "kind")); fk != "" {
				kind = fk
			}
		}
		recID := fmStringSafe(fe.Frontmatter, "id")
		recStatus := extract.CanonicalStatus(fmStringSafe(fe.Frontmatter, "status"))
		docStatus := extract.CanonicalStatus(fe.DocStatus)
		if recStatus == "" && docStatus != "" {
			recStatus = docStatus
		} else if !isMemoryPath(it.relPath) && extract.StatusConflictSeverity(docStatus) > extract.StatusConflictSeverity(recStatus) {
			recStatus = docStatus
		}
		errSigList := fmStringListSafe(fe.Frontmatter, "error_signatures")
		errSigs := strings.Join(errSigList, "\n")
		evidList, evidHashes := fmEvidenceMetaSafe(fe.Frontmatter)
		evidPaths := strings.Join(evidList, "\n")
		if _, err := stmts[0].ExecContext(ctx, it.relPath, it.sha256, it.mtimeNs, it.sizeBytes, kind, fe.Status, it.derived,
			recID, recStatus, fmStringSafe(fe.Frontmatter, "scope"),
			errSigs, evidPaths, evidHashes, now); err != nil {
			return 0, fmt.Errorf("insert file %q: %w", it.relPath, err)
		}

		// Populate B-tree file_anchors for O(log N) direct anchor lookup (zero LIKE full scans).
		addAnchor := func(akind, key string) error {
			k := strings.ToLower(strings.Trim(key, "\r\n"))
			if akind != "path" {
				k = strings.TrimSpace(k)
			}
			if k == "" || security.ContainsSecret(k) {
				return nil
			}
			_, err := stmts[6].ExecContext(ctx, akind, k, it.relPath)
			return err
		}
		addPathAnchors := func(p string) error {
			p = strings.ToLower(strings.Trim(filepath.ToSlash(p), "/"))
			if p == "" {
				return nil
			}
			if err := addAnchor("path", p); err != nil {
				return err
			}
			segs := strings.Split(p, "/")
			if len(segs) >= 1 {
				if err := addAnchor("path", segs[len(segs)-1]); err != nil {
					return err
				}
			}
			if len(segs) >= 2 {
				if err := addAnchor("path", segs[len(segs)-2]+"/"+segs[len(segs)-1]); err != nil {
					return err
				}
			}
			return nil
		}
		addRecordAnchors := func(text string) error {
			for _, m := range recordIDIdxRe.FindAllStringSubmatch(text, -1) {
				pref := strings.ToLower(m[1])
				if nonRecordPrefix[pref] {
					continue
				}
				fullID := pref + "-" + strings.ToLower(m[2])
				if err := addAnchor("record", fullID); err != nil {
					return err
				}
				if err := addAnchor("record_prefix", pref); err != nil {
					return err
				}
			}
			return nil
		}

		if err := addPathAnchors(it.relPath); err != nil {
			return 0, fmt.Errorf("insert path anchors %q: %w", it.relPath, err)
		}
		for _, ep := range evidList {
			if err := addPathAnchors(ep); err != nil {
				return 0, fmt.Errorf("insert evidence path anchors %q: %w", it.relPath, err)
			}
		}
		if recID != "" {
			if err := addAnchor("record", recID); err != nil {
				return 0, fmt.Errorf("insert record_id anchor %q: %w", it.relPath, err)
			}
			if err := addRecordAnchors(recID); err != nil {
				return 0, err
			}
		}
		if err := addRecordAnchors(it.relPath); err != nil {
			return 0, err
		}
		for _, es := range errSigList {
			if err := addAnchor("error", es); err != nil {
				return 0, fmt.Errorf("insert error anchor %q: %w", it.relPath, err)
			}
			if normKey := ErrorSignatureAnchorKey(es); normKey != "" {
				if err := addAnchor("error", normKey); err != nil {
					return 0, fmt.Errorf("insert normalized error anchor %q: %w", it.relPath, err)
				}
			}
			for _, tok := range strings.Fields(es) {
				cleanTok := strings.Trim(tok, ".,:;()[]{}\"'`")
				if len(cleanTok) >= 4 {
					if err := addAnchor("error", cleanTok); err != nil {
						return 0, err
					}
				}
			}
		}

		for _, pg := range fe.Pages {
			pgText := pg.Text
			if security.ContainsSecret(pgText) {
				pgText = "[REDACTED]"
			}
			if _, err := stmts[3].ExecContext(ctx, it.relPath, pg.Page, pg.Status, pgText); err != nil {
				return 0, fmt.Errorf("insert extract_page %q#%d: %w", it.relPath, pg.Page, err)
			}
		}
		pathToks := foldIndexTokens(it.relPath + " " + evidPaths)
		idToks := foldIndexTokens(recID + " " + errSigs)
		for _, p := range fe.Passages {
			heading, body := p.HeadingPath, p.Text
			if security.ContainsSecret(heading) {
				heading = "[REDACTED]"
			}
			if security.ContainsSecret(body) {
				body = "[REDACTED]"
			}
			if err := addRecordAnchors(heading); err != nil {
				return 0, err
			}
			if it.derived == 1 {
				for _, refPath := range derivedPathRe.FindAllString(body, -1) {
					if err := addPathAnchors(refPath); err != nil {
						return 0, err
					}
				}
			}
			res, err := stmts[1].ExecContext(ctx, it.relPath, heading, body, p.LineStart, p.LineEnd, p.Page, it.sha256, it.derived)
			if err != nil {
				return 0, fmt.Errorf("insert passage %q: %w", it.relPath, err)
			}
			insertedPassages++
			pid, err := res.LastInsertId()
			if err != nil {
				return 0, err
			}
			headToks := foldIndexTokens(heading)
			bodyToks := foldIndexTokens(body)
			if _, err := stmts[2].ExecContext(ctx, pid, pathToks, headToks, bodyToks, idToks); err != nil {
				return 0, fmt.Errorf("insert fts %q: %w", it.relPath, err)
			}
		}
		for _, sym := range fe.Symbols {
			if security.ContainsSecret(sym.Name) || security.ContainsSecret(sym.Signature) {
				continue
			}
			if _, err := stmts[4].ExecContext(ctx, it.relPath, sym.Name, sym.Kind, sym.Signature, sym.Line); err != nil {
				return 0, fmt.Errorf("insert symbol %q: %w", it.relPath, err)
			}
		}
		for _, cl := range fe.Claims {
			if security.ContainsSecret(cl.Entity) || security.ContainsSecret(cl.Attribute) ||
				security.ContainsSecret(cl.Scope) || security.ContainsSecret(cl.ValueRaw) || security.ContainsSecret(cl.UnitRaw) {
				continue
			}
			if _, err := stmts[5].ExecContext(ctx, it.relPath, cl.Entity, cl.Attribute, cl.Scope, cl.ValueRaw, cl.UnitRaw, cl.SourceKind, cl.LineStart, cl.LineEnd, it.sha256); err != nil {
				return 0, fmt.Errorf("insert claim %q: %w", it.relPath, err)
			}
		}
	}
	return insertedPassages, nil
}

func foldPathForOS(relSlash string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(relSlash)
	}
	return relSlash
}

func isCachePath(relSlash string) bool {
	return schema.IsAnyBrainCachePath(relSlash) || schema.IsAnyBrainLocalPath(relSlash) ||
		schema.IsAnyBrainObsidianPath(relSlash) || schema.IsAnyBrainObsidianMapPath(relSlash)
}

func isDerivedPath(relSlash string) bool {
	return schema.IsAnyBrainMemoryPath(relSlash) || schema.IsAnyBrainWikiPath(relSlash)
}

func isMemoryPath(relSlash string) bool {
	return schema.IsAnyBrainMemoryPath(relSlash)
}

func isIgnoreControlFile(relSlash string) bool {
	folded := foldPathForOS(relSlash)
	return path.Base(strings.ToLower(relSlash)) == ".gitignore" ||
		schema.IsAnyBrainIgnorePath(relSlash) ||
		schema.IsAnyBrainConfigPath(relSlash) ||
		folded == ".git/info/exclude"
}

func isSkippedPath(relSlash string, matcher *workspace.IgnoreMatcher) bool {
	return isCachePath(relSlash) || matcher.Match(relSlash, false) || !isSupportedFile(relSlash)
}

// IsSupportedFile reports whether a repo-relative slash path has an extractable
// text/code/config/document extension supported by KeepNeuro's indexers.
func IsSupportedFile(relSlash string) bool {
	return isSupportedFile(relSlash)
}

func isSupportedFile(relSlash string) bool {
	base := path.Base(strings.ToLower(relSlash))
	if base == ".env.example" || base == ".env.sample" || base == ".env.template" {
		return true
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return false
	}
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || base == "makefile" || base == "gnumakefile" {
		return true
	}
	switch path.Ext(base) {
	case ".md", ".markdown", ".mdx",
		".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".ps1", ".psm1",
		".rs", ".java", ".kt", ".kts", ".cs", ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp",
		".sql", ".sh", ".bash", ".zsh", ".tf",
		".yaml", ".yml", ".json", ".toml",
		".docx", ".pdf", ".txt", ".rst", ".adoc":
		return true
	}
	return false
}

func normalizeRelPath(raw string) string {
	// Preserve leading/trailing whitespace and POSIX literal backslashes (filepath.ToSlash only
	// converts '\' on Windows) so distinct Git paths never collide in SQLite index.
	p := filepath.ToSlash(raw)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	if p = path.Clean(p); p == "" || p == "." {
		return ""
	}
	return p
}

// normalizeGitBlobPath normalizes a Git stage-0 path (always '/'-delimited across OSes) without
// converting literal '\' characters or trimming whitespace so distinct Git entries never collide.
func normalizeGitBlobPath(raw string) string {
	p := raw
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	if p = path.Clean(p); p == "" || p == "." {
		return ""
	}
	return p
}

func fmLookupCI(fm map[string]any, key string) (any, bool) {
	if fm == nil {
		return nil, false
	}
	if v, ok := fm[key]; ok && v != nil {
		if !strings.EqualFold(key, "status") {
			return v, true
		}
	}
	var keys []string
	for k := range fm {
		if strings.EqualFold(k, key) && fm[k] != nil {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, false
	}
	sort.Strings(keys)
	if strings.EqualFold(key, "status") {
		bestKey := keys[0]
		bestSev := extract.StatusConflictSeverity(fmt.Sprint(fm[bestKey]))
		for _, k := range keys[1:] {
			if sev := extract.StatusConflictSeverity(fmt.Sprint(fm[k])); sev > bestSev {
				bestSev = sev
				bestKey = k
			}
		}
		return fm[bestKey], true
	}
	return fm[keys[0]], true
}

func fmStringSafe(fm map[string]any, key string) string {
	val, ok := fmLookupCI(fm, key)
	if !ok || val == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(val))
	if security.ContainsSecret(s) {
		return ""
	}
	return s
}

func fmStringListSafe(fm map[string]any, key string) []string {
	val, ok := fmLookupCI(fm, key)
	if !ok || val == nil {
		return nil
	}
	var out []string
	add := func(raw string) {
		if s := strings.TrimSpace(raw); s != "" && !security.ContainsSecret(s) {
			out = append(out, s)
		}
	}
	switch v := val.(type) {
	case string:
		add(v)
	case []any:
		for _, item := range v {
			if item != nil {
				add(fmt.Sprint(item))
			}
		}
	}
	return out
}

func isValidHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ExtractEvidenceMeta extracts validated evidence paths and canonical evidence_hashes JSON
// from parsed frontmatter using the exact same fail-closed rules as index sync.
func ExtractEvidenceMeta(fm map[string]any) ([]string, string) {
	return fmEvidenceMetaSafe(fm)
}

func fmEvidenceMetaSafe(fm map[string]any) ([]string, string) {
	if fm == nil {
		return nil, ""
	}
	seen := map[string]bool{}
	var paths []string
	hashes := map[string]string{}

	markInvalid := func(key string) {
		if strings.TrimSpace(key) == "" {
			key = "__malformed__"
		}
		hashes[key] = "__invalid__"
	}

	addPath := func(raw string) (string, bool) {
		if raw == "" {
			return "", false
		}
		p := normalizeRelPath(raw)
		if p == "" || p == "." || strings.HasPrefix(p, "..") || strings.HasPrefix(p, "/") ||
			(len(p) >= 2 && p[1] == ':') || filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) ||
			security.ContainsSecret(raw) || security.ContainsSecret(p) {
			markInvalid("__invalid_path__")
			return "", false
		}
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
		return p, true
	}

	addHash := func(rawPath, rawSHA string) {
		p, ok := addPath(rawPath)
		if !ok {
			markInvalid("__invalid_path__")
			return
		}
		sha := strings.ToLower(strings.TrimSpace(rawSHA))
		if !isValidHex64(sha) {
			hashes[p] = "__invalid__"
			return
		}
		if prev, exists := hashes[p]; exists {
			if prev == "__invalid__" || prev != sha {
				hashes[p] = "__invalid__"
			}
			return
		}
		hashes[p] = sha
	}

	if rawEv, hasEv := fm["evidence"]; hasEv {
		ev, ok := rawEv.([]any)
		if !ok {
			markInvalid("__malformed_evidence__")
		} else {
			for _, item := range ev {
				switch m := item.(type) {
				case map[string]any:
					var (
						rawP, rawS       any
						pok, sok, dupKey bool
					)
					for k, v := range m {
						switch strings.ToLower(strings.TrimSpace(k)) {
						case "path":
							if pok {
								dupKey = true
							}
							rawP, pok = v, true
						case "sha256":
							if sok {
								dupKey = true
							}
							rawS, sok = v, true
						}
					}
					if dupKey || !pok || rawP == nil || strings.TrimSpace(fmt.Sprint(rawP)) == "" {
						markInvalid("__malformed_evidence__")
						continue
					}
					pStr := fmt.Sprint(rawP)
					p, pOK := addPath(pStr)
					if sok {
						if rawS == nil || strings.TrimSpace(fmt.Sprint(rawS)) == "" {
							if pOK {
								hashes[p] = "__invalid__"
							} else {
								markInvalid("__invalid_path__")
							}
						} else {
							addHash(pStr, fmt.Sprint(rawS))
						}
					} else if !pOK {
						markInvalid("__invalid_path__")
					}
					_ = p
				case string:
					if strings.TrimSpace(m) == "" {
						markInvalid("__malformed_evidence__")
						continue
					}
					addPath(m)
				default:
					markInvalid("__malformed_evidence__")
				}
			}
		}
	}

	if rawEH, hasEH := fm["evidence_hashes"]; hasEH {
		eh, ok := rawEH.(map[string]any)
		if !ok {
			markInvalid("__malformed_evidence_hashes__")
		} else {
			keys := make([]string, 0, len(eh))
			for k := range eh {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				v := eh[k]
				if v == nil || strings.TrimSpace(fmt.Sprint(v)) == "" {
					if p, pOK := addPath(k); pOK {
						hashes[p] = "__invalid__"
					} else {
						markInvalid("__invalid_path__")
					}
					continue
				}
				addHash(k, fmt.Sprint(v))
			}
		}
	}

	for _, k := range []string{"evidence_paths", "fix_ref"} {
		rawVal, exists := fm[k]
		if !exists || rawVal == nil {
			continue
		}
		switch v := rawVal.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				addPath(v)
			}
		case []any:
			for _, item := range v {
				if item == nil {
					markInvalid("__malformed_" + k + "__")
					continue
				}
				s, ok := item.(string)
				if !ok {
					markInvalid("__malformed_" + k + "__")
					continue
				}
				if strings.TrimSpace(s) != "" {
					addPath(s)
				}
			}
		default:
			markInvalid("__malformed_" + k + "__")
		}
	}

	if len(hashes) == 0 {
		return paths, ""
	}
	b, err := json.Marshal(hashes)
	if err != nil {
		return paths, `{"__malformed__":"__invalid__"}`
	}
	return paths, string(b)
}

// foldIndexTokens folds Turkish/Latin diacritics and emits both whole identifiers
// and camelCase/digit-letter split parts for bilingual FTS5 retrieval.
func foldIndexTokens(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		whole := foldRunesLower(run)
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(whole)
		start := 0
		for i := 1; i < len(run); i++ {
			prev, cur := run[i-1], run[i]
			split := (unicode.IsLower(prev) && unicode.IsUpper(cur)) ||
				(unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(run) && unicode.IsLower(run[i+1])) ||
				(unicode.IsDigit(prev) != unicode.IsDigit(cur))
			if split {
				out.WriteByte(' ')
				out.WriteString(foldRunesLower(run[start:i]))
				start = i
			}
		}
		if start > 0 {
			out.WriteByte(' ')
			out.WriteString(foldRunesLower(run[start:]))
		}
		run = run[:0]
	}
	for _, r := range text {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return out.String()
}

func foldRunesLower(rs []rune) string {
	var b strings.Builder
	b.Grow(len(rs))
	for _, r := range rs {
		switch r {
		case 'İ', 'I', 'ı':
			b.WriteByte('i')
		case 'Ğ', 'ğ':
			b.WriteByte('g')
		case 'Ü', 'ü':
			b.WriteByte('u')
		case 'Ş', 'ş':
			b.WriteByte('s')
		case 'Ö', 'ö':
			b.WriteByte('o')
		case 'Ç', 'ç':
			b.WriteByte('c')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}
