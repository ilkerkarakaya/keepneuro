package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

// ErrSecurityBlocked is returned when a memory write fails the fail-closed security filter.
var ErrSecurityBlocked = errors.New("memory write blocked by security filter")

var (
	rulesMu        sync.Mutex
	writeRecMu     sync.Mutex
	storeRegexOnce sync.Once
	nonSlugRe      *regexp.Regexp
	ruleBlockRe    *regexp.Regexp
)

func kindSubdirForBrain(brainDir, kind string) string {
	switch kind {
	case "decision":
		return schema.BrainDecisionsRel(brainDir)
	case "solved":
		return schema.BrainSolvedRel(brainDir)
	default:
		return ""
	}
}

func initStoreRegexes() {
	storeRegexOnce.Do(func() {
		nonSlugRe = regexp.MustCompile(`[^a-z0-9]+`)
		ruleBlockRe = regexp.MustCompile(`(?s)<!-- kn-rule:start (\{[^\r\n]*\}) -->\r?\n(.*?)\r?\n<!-- kn-rule:end -->`)
	})
}

// StoredRecord pairs a persisted MemoryRecordV2 with its repo-relative path and markdown body.
type StoredRecord struct {
	RelPath string
	Record  schema.MemoryRecordV2
	Body    string
}

type ruleBlock struct {
	start, end         int
	metaStart, metaEnd int
	rec                schema.MemoryRecordV2
	body               string
}

// WriteRecord validates, sanitizes fail-closed, checks idempotency, and atomically writes
// a decision, solved, or rule record under brain/memory/.
func WriteRecord(projectRoot string, rec schema.MemoryRecordV2, body string) (string, error) {
	rel, _, _, err := WriteRecordWithStatus(projectRoot, rec, body)
	return rel, err
}

// WriteRecordWithID behaves like WriteRecord and also returns the canonical record ID.
func WriteRecordWithID(projectRoot string, rec schema.MemoryRecordV2, body string) (string, string, error) {
	rel, id, _, err := WriteRecordWithStatus(projectRoot, rec, body)
	return rel, id, err
}

// WriteRecordWithStatus behaves like WriteRecordWithID and also reports created=true
// when a new record/rule block was written (false when an existing idempotency match was reused).
func WriteRecordWithStatus(projectRoot string, rec schema.MemoryRecordV2, body string) (string, string, bool, error) {
	rel, id, _, created, err := WriteRecordWithDigest(projectRoot, rec, body)
	return rel, id, created, err
}

// WriteRecordWithDigest behaves like WriteRecordWithStatus and also returns the SHA-256 hex digest
// of the exact bytes rendered and written (for rules, the exact formatted rule block digest) so
// rollback callers can verify intervening edits before removing a newly created record.
func WriteRecordWithDigest(projectRoot string, rec schema.MemoryRecordV2, body string) (string, string, string, bool, error) {
	initStoreRegexes()
	if strings.TrimSpace(projectRoot) == "" {
		return "", "", "", false, errors.New("project root must not be empty")
	}
	rec.Kind = strings.ToLower(strings.TrimSpace(rec.Kind))
	brainDir, berr := schema.ResolveBrainDir(projectRoot)
	if berr != nil {
		return "", "", "", false, berr
	}
	kindDir := kindSubdirForBrain(brainDir, rec.Kind)
	if rec.Kind != "rule" && kindDir == "" {
		return "", "", "", false, fmt.Errorf("invalid memory kind %q", rec.Kind)
	}
	if err := sanitizeRecord(&rec, &body); err != nil {
		return "", "", "", false, err
	}
	populateEvidenceHashes(projectRoot, &rec)
	now := time.Now().UTC().Format(time.RFC3339)
	rec.SchemaVersion = schema.SchemaVersion
	rec.Status = defaultStr(rec.Status, "active")
	rec.Autonomy = defaultStr(rec.Autonomy, "manual")
	rec.CreatedAt = defaultStr(rec.CreatedAt, now)
	rec.UpdatedAt = defaultStr(rec.UpdatedAt, rec.CreatedAt)
	if rec.Kind == "rule" {
		return writeRuleRecordWithDigest(projectRoot, rec, body)
	}
	if rec.IdempotencyKey != "" {
		existing, err := LoadRecords(projectRoot)
		if err != nil {
			return "", "", "", false, err
		}
		for _, ex := range existing {
			if ex.Record.IdempotencyKey == rec.IdempotencyKey {
				return ex.RelPath, ex.Record.ID, "", false, nil
			}
		}
	}
	writeRecMu.Lock()
	defer writeRecMu.Unlock()
	slug := slugify(rec.Title)
	autoGenID := strings.TrimSpace(rec.ID) == ""
	baseID := defaultStr(rec.ID, rec.Kind+"-"+slug)
	baseHash := sha256Hex(baseID + "\x00" + rec.IdempotencyKey + "\x00" + body + "\x00" + now)[:8]
	usedIDs := map[string]bool{}
	if autoGenID {
		if existingRecs, lerr := LoadRecords(projectRoot); lerr == nil {
			for _, ex := range existingRecs {
				if ex.Record.ID != "" {
					usedIDs[ex.Record.ID] = true
				}
			}
		}
	}
	for attempt := 0; attempt < 32; attempt++ {
		var rel, candID string
		switch attempt {
		case 0:
			rel = kindDir + "/" + slug + ".md"
			candID = baseID
		case 1:
			rel = kindDir + "/" + slug + "-" + baseHash + ".md"
			candID = baseID + "-" + baseHash
		default:
			rel = fmt.Sprintf("%s/%s-%s-%d.md", kindDir, slug, baseHash, attempt)
			candID = fmt.Sprintf("%s-%s-%d", baseID, baseHash, attempt)
		}
		if autoGenID {
			if usedIDs[candID] {
				continue
			}
			rec.ID = candID
		} else {
			rec.ID = baseID
		}
		content, err := renderMarkdownRecord(rec, body)
		if err != nil {
			return "", "", "", false, err
		}
		abs, err := safeMemoryPath(projectRoot, rel)
		if err != nil {
			return "", "", "", false, err
		}
		if err := writeFileExclusive(abs, []byte(content), 0o644); err == nil {
			return rel, rec.ID, sha256Hex(content), true, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", "", "", false, err
		}
	}
	return "", "", "", false, fmt.Errorf("failed to allocate unique memory file for %q", slug)
}

func renderMarkdownRecord(rec schema.MemoryRecordV2, body string) (string, error) {
	fm, err := yaml.Marshal(rec)
	if err != nil {
		return "", err
	}
	content := "---\n" + string(fm) + "---\n"
	if strings.TrimSpace(body) != "" {
		content += "\n" + strings.TrimRight(body, "\r\n") + "\n"
	}
	return content, nil
}

func writeFileExclusive(abs string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Write and fsync to a same-directory temp file first, then publish atomically without
	// overwriting via os.Link so an abrupt SIGKILL never leaves a partially written Markdown file.
	tmp, err := os.CreateTemp(dir, ".kn-mem-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Link(tmpName, abs); err == nil {
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	} else {
		return fmt.Errorf("atomic exclusive publish %q: %w", abs, err)
	}
}

// AppendRule applies fail-closed sanitization and idempotently appends a structured rule to rules.md.
func AppendRule(projectRoot, ruleText, scope, autonomy, idempotencyKey string) (string, error) {
	if strings.TrimSpace(ruleText) == "" {
		return "", errors.New("rule text must not be empty")
	}
	return WriteRecord(projectRoot, schema.MemoryRecordV2{
		Kind: "rule", Title: strings.TrimSpace(ruleText), Scope: strings.TrimSpace(scope),
		Autonomy: strings.TrimSpace(autonomy), IdempotencyKey: strings.TrimSpace(idempotencyKey),
	}, "")
}

// safeMemoryPath resolves a project-relative file path strictly under brain/memory/ while
// rejecting any symlink segment along brain/memory/... -> target (even symlinks targeting
// another file inside projectRoot) so memory reads, writes, supersedes, and undos can never
// be redirected onto arbitrary repository files.
func safeMemoryPath(projectRoot, rel string) (string, error) {
	return safeMemoryNodePath(projectRoot, rel, false)
}

func safeMemoryDirPath(projectRoot, dirRel string) (string, error) {
	return safeMemoryNodePath(projectRoot, dirRel, true)
}

func safeMemoryNodePath(projectRoot, rel string, expectDir bool) (string, error) {
	canonRoot := projectRoot
	if resolved, err := workspace.ResolveRoot(projectRoot); err == nil {
		canonRoot = resolved
	} else if abs, aerr := filepath.Abs(projectRoot); aerr == nil {
		canonRoot = abs
	}
	clean, ok := normalizeRelPath(rel)
	brainDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		return "", berr
	}
	memPrefix := schema.BrainMemoryRel(brainDir)
	inActive := clean == memPrefix || strings.HasPrefix(clean, memPrefix+"/")
	inLegacy := brainDir == schema.DefaultBrainDir && (clean == "brain/memory" || strings.HasPrefix(clean, "brain/memory/"))
	if !ok || (!inActive && !inLegacy) {
		return "", fmt.Errorf("memory path must stay inside %s/: %q", memPrefix, rel)
	}
	if _, err := security.SafeJoin(canonRoot, clean); err != nil {
		return "", err
	}
	segs := strings.Split(clean, "/")
	cur := canonRoot
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			for j := i + 1; j < len(segs); j++ {
				cur = filepath.Join(cur, segs[j])
			}
			return cur, nil
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symlink in memory path %q", clean)
		}
		isLeaf := i == len(segs)-1
		if !isLeaf || expectDir {
			if !fi.IsDir() {
				return "", fmt.Errorf("expected directory in memory path %q", clean)
			}
		} else if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("expected regular file in memory path %q", clean)
		}
	}
	return cur, nil
}

// LoadRecords reads all non-ignored, non-symlink records from brain/memory/{decisions,solved}/*.md
// and brain/memory/rules.md while honoring active .gitignore, brain/config.yaml, and brain/.brain-ignore rules.
func LoadRecords(projectRoot string) ([]StoredRecord, error) {
	initStoreRegexes()
	if strings.TrimSpace(projectRoot) == "" {
		return nil, errors.New("project root must not be empty")
	}
	canonRoot := projectRoot
	if resolved, rerr := workspace.ResolveRoot(projectRoot); rerr == nil {
		canonRoot = resolved
	} else if abs, aerr := filepath.Abs(projectRoot); aerr == nil {
		canonRoot = abs
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, err
	}
	defer rh.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		return nil, err
	}
	brainDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		return nil, berr
	}
	var out []StoredRecord
	for _, dirRel := range []string{schema.BrainDecisionsRel(brainDir), schema.BrainSolvedRel(brainDir)} {
		if matcher.EnsurePath(dirRel+"/.probe") != nil || matcher.Match(dirRel, true) {
			continue
		}
		dirAbs, err := safeMemoryDirPath(canonRoot, dirRel)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(dirAbs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			if ent.IsDir() || ent.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
				continue
			}
			rel := dirRel + "/" + ent.Name()
			if matcher.EnsurePath(rel) != nil || matcher.Match(rel, false) {
				continue
			}
			abs, err := safeMemoryPath(canonRoot, rel)
			if err != nil {
				continue
			}
			if raw, rerr := os.ReadFile(abs); rerr != nil {
				return nil, rerr
			} else if extract.HasMergeConflict(raw) {
				continue
			} else if rec, body, perr := parseFrontmatterRecord(raw); perr == nil {
				out = append(out, StoredRecord{rel, rec, body})
			}
		}
	}
	rulesRel := schema.BrainRulesRel(brainDir)
	if matcher.EnsurePath(rulesRel) == nil && !matcher.Match(rulesRel, false) {
		if abs, err := safeMemoryPath(canonRoot, rulesRel); err == nil {
			if raw, rerr := readFileRetry(abs); rerr == nil {
				if extract.HasMergeConflict(raw) {
					return out, nil
				}
				for _, b := range parseRuleBlocks(string(raw)) {
					out = append(out, StoredRecord{rulesRel, b.rec, b.body})
				}
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return nil, rerr
			}
		}
	}
	return out, nil
}

func readFileRetry(abs string) ([]byte, error) {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 6
	}
	var (
		raw []byte
		err error
	)
	for i := 0; i < attempts; i++ {
		raw, err = os.ReadFile(abs)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return raw, err
		}
		if i+1 < attempts {
			time.Sleep(time.Duration(i+1) * 5 * time.Millisecond)
		}
	}
	return nil, err
}

func acquireMemoryFileLock(projectRoot string) (func(), error) {
	canon, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		canon = filepath.Clean(projectRoot)
	}
	var lockPath string
	if cfg, cerr := schema.LoadConfig(canon); cerr == nil {
		if ps, serr := workspace.ResolveProjectState(canon, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: false}); serr == nil {
			// Place memory.lock inside an ALREADY-initialized project StateDir (.brain/.local or external projects/<id>)
			// so unit tests and uninitialized directories never create orphan folders.
			if fi, stErr := os.Stat(ps.StateDir); stErr == nil && fi.IsDir() {
				lockPath = filepath.Join(ps.StateDir, "memory.lock")
			}
		}
	}
	if lockPath == "" {
		lockPath = filepath.Join(os.TempDir(), "keepneuro-mem-"+workspace.ProjectID(canon)+".lock")
	}
	return workspace.AcquireLock(lockPath, 3*time.Second)
}

// withMemoryLock serializes all brain/memory/rules.md and supersede mutations under
// a single canonical lock order: process-local rulesMu first, then cross-process memory.lock.
// Callers MUST NOT re-enter withMemoryLock or acquire rulesMu/memory.lock inside fn.
func withMemoryLock(projectRoot string, fn func() error) error {
	rulesMu.Lock()
	defer rulesMu.Unlock()
	unlockFile, lockErr := acquireMemoryFileLock(projectRoot)
	if lockErr != nil {
		return fmt.Errorf("acquire memory lock: %w", lockErr)
	}
	defer unlockFile()
	return fn()
}

// RemoveRuleByID surgically removes a single rule block from brain/memory/rules.md under
// the canonical cross-process memory lock without overwriting concurrent rules.
// If expectedContentSHA is non-empty, removal is refused when the block bytes changed.
func RemoveRuleByID(projectRoot, recordID, expectedContentSHA string) (bool, error) {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(recordID) == "" {
		return false, errors.New("projectRoot and recordID must not be empty")
	}
	brainDir, berr := schema.ResolveBrainDir(projectRoot)
	if berr != nil {
		return false, berr
	}
	abs, err := safeMemoryPath(projectRoot, schema.BrainRulesRel(brainDir))
	if err != nil {
		return false, err
	}
	var removed bool
	err = withMemoryLock(projectRoot, func() error {
		var rerr error
		removed, rerr = removeRuleBlockLocked(abs, recordID, "", expectedContentSHA, false)
		return rerr
	})
	return removed, err
}

// removeRuleBlockLocked removes a single matching rule block from absPath.
// Caller MUST hold withMemoryLock.
func removeRuleBlockLocked(absPath, recordID, idempotencyKey, expectedContentSHA string, requireAuto bool) (bool, error) {
	raw, err := os.ReadFile(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	content := string(raw)
	blocks := parseRuleBlocks(content)
	for i := len(blocks) - 1; i >= 0; i-- {
		b := blocks[i]
		if (recordID == "" || b.rec.ID != recordID) &&
			(idempotencyKey == "" || b.rec.IdempotencyKey != idempotencyKey) {
			continue
		}
		if (requireAuto && b.rec.Autonomy != "auto") ||
			(recordID != "" && b.rec.ID != recordID) ||
			(expectedContentSHA != "" && sha256Hex(content[b.start:b.end]) != expectedContentSHA) {
			return false, fmt.Errorf("refusing to remove modified or mismatched rule %q", b.rec.ID)
		}
		before, after := strings.TrimRight(content[:b.start], "\r\n"), strings.TrimLeft(content[b.end:], "\r\n")
		updated := before + "\n\n" + after
		if before == "" {
			updated = after
		} else if after == "" {
			updated = before + "\n"
		}
		return true, workspace.WriteFileAtomic(absPath, []byte(updated), existingFilePerm(absPath))
	}
	if (recordID != "" && strings.Contains(content, recordID)) ||
		(idempotencyKey != "" && strings.Contains(content, idempotencyKey)) {
		return false, fmt.Errorf("refusing to remove corrupted or unparseable rule %q", defaultStr(recordID, idempotencyKey))
	}
	return false, nil
}

// RemoveRecordSafe removes a frontmatter memory file strictly inside brain/memory/ under
// the canonical cross-process memory lock after verifying non-symlink ancestors/leaf and
// matching expectedContentSHA. It uses a same-directory quarantine rename and re-verifies
// regular non-symlink status and exact SHA-256 before unlinking, restoring non-destructively
// if an intervening atomic-replace edit occurred. (Like git, memory.lock is advisory across
// KeepNeuro processes; uncooperative external writers holding pre-opened POSIX fds are outside
// userspace advisory-lock guarantees.)
func RemoveRecordSafe(projectRoot, relPath, expectedContentSHA string) error {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(relPath) == "" {
		return errors.New("projectRoot and relPath must not be empty")
	}
	if strings.TrimSpace(expectedContentSHA) == "" {
		return fmt.Errorf("rollback refused without content digest for %q", relPath)
	}
	return withMemoryLock(projectRoot, func() error {
		return removeRecordFileLocked(projectRoot, relPath, expectedContentSHA)
	})
}

// removeRecordFileLocked removes a verified frontmatter memory file while caller holds memory.lock.
// It uses a same-directory quarantine rename and re-verifies regular non-symlink status and exact
// expectedContentSHA before unlinking, restoring non-destructively if an intervening edit occurred.
func removeRecordFileLocked(projectRoot, relPath, expectedContentSHA string) error {
	abs, err := safeMemoryPath(projectRoot, relPath)
	if err != nil {
		return err
	}
	cur, rerr := os.ReadFile(abs)
	if errors.Is(rerr, os.ErrNotExist) {
		return nil
	}
	if rerr != nil {
		return fmt.Errorf("rollback cannot verify hash for %q: %w", relPath, rerr)
	}
	if expectedContentSHA != "" && sha256Hex(string(cur)) != expectedContentSHA {
		return fmt.Errorf("rollback preserved intervening edit at %q", relPath)
	}
	// Re-verify non-symlink chain right before atomic quarantine rename.
	if _, serr := safeMemoryPath(projectRoot, relPath); serr != nil {
		return serr
	}
	quarantine := filepath.Join(filepath.Dir(abs), fmt.Sprintf(".kn-rb-%d-%s.tmp", os.Getpid(), sha256Hex(abs + "\x00" + time.Now().UTC().Format(time.RFC3339Nano))[:10]))
	if renErr := os.Rename(abs, quarantine); renErr != nil {
		if errors.Is(renErr, os.ErrNotExist) {
			return nil
		}
		return renErr
	}
	restoreQuarantine := func() {
		if linkErr := os.Link(quarantine, abs); linkErr == nil {
			_ = os.Remove(quarantine)
			return
		}
		if _, stErr := os.Lstat(abs); errors.Is(stErr, os.ErrNotExist) {
			_ = os.Rename(quarantine, abs)
		}
	}
	qfi, lerr := os.Lstat(quarantine)
	if lerr != nil || qfi.Mode()&os.ModeSymlink != 0 || !qfi.Mode().IsRegular() {
		restoreQuarantine()
		return fmt.Errorf("rollback refused non-regular or symlinked target at %q", relPath)
	}
	qBytes, qerr := os.ReadFile(quarantine)
	if qerr != nil {
		restoreQuarantine()
		return fmt.Errorf("rollback cannot verify isolated hash for %q: %w", relPath, qerr)
	}
	if expectedContentSHA != "" && sha256Hex(string(qBytes)) != expectedContentSHA {
		restoreQuarantine()
		return fmt.Errorf("rollback preserved intervening edit at %q", relPath)
	}
	if rmErr := os.Remove(quarantine); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return rmErr
	}
	return nil
}

func writeRuleRecordWithDigest(projectRoot string, rec schema.MemoryRecordV2, body string) (string, string, string, bool, error) {
	var (
		outRel, outID, outSHA string
		created               bool
	)
	err := withMemoryLock(projectRoot, func() error {
		text := strings.Join(strings.Fields(defaultStr(body, rec.Title)), " ")
		if text == "" {
			return errors.New("rule text must not be empty")
		}
		rec.Scope = strings.Join(strings.Fields(rec.Scope), " ")
		if hasRuleDelimiter(rec.Scope) || hasRuleDelimiter(text) {
			return fmt.Errorf("%w: rule delimiter injection", ErrSecurityBlocked)
		}
		rec.Title = strings.Join(strings.Fields(defaultStr(rec.Title, text)), " ")
		rec.ID = defaultStr(rec.ID, "rule-"+sha256Hex(defaultStr(rec.IdempotencyKey, text+"\x00"+rec.CreatedAt))[:8])
		brainDir, berr := schema.ResolveBrainDir(projectRoot)
		if berr != nil {
			return berr
		}
		rulesRel := schema.BrainRulesRel(brainDir)
		abs, err := safeMemoryPath(projectRoot, rulesRel)
		if err != nil {
			return err
		}
		var existing, preHash string
		if raw, rerr := os.ReadFile(abs); rerr == nil {
			records, verifyErr := InspectRecords(rulesRel, raw)
			if verifyErr != nil {
				return fmt.Errorf("repair rules.md before adding rules: %w", verifyErr)
			}
			existing = string(raw)
			preHash = sha256Hex(existing)
			for _, prior := range records {
				if rec.IdempotencyKey != "" && prior.IdempotencyKey == rec.IdempotencyKey {
					outRel, outID, outSHA, created = rulesRel, prior.ID, "", false
					return nil
				}
			}
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		block, err := formatRuleBlock(rec, text)
		if err != nil {
			return err
		}
		next := "# Project Rules\n\n" + block + "\n"
		if strings.TrimSpace(existing) != "" {
			next = strings.TrimRight(existing, "\r\n") + "\n\n" + block + "\n"
		}
		if err := publishMemoryEdit(projectRoot, rulesRel, []byte(next), existingFilePerm(abs), preHash); err != nil {
			return err
		}
		outRel, outID, outSHA, created = rulesRel, rec.ID, sha256Hex(block), true
		return nil
	})
	return outRel, outID, outSHA, created, err
}

// An editor may change the file while a memory operation holds its own lock.
// Check the exact bytes again at publication, including comments and CRLF.
func publishMemoryEdit(projectRoot, rel string, data []byte, perm os.FileMode, preHash string) error {
	canon, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(canon)
	if err != nil {
		return err
	}
	defer root.Close()
	return workspace.WriteFileAtomicInRoot(root, canon, rel, data, perm, preHash == "", preHash)
}

func existingFilePerm(abs string) os.FileMode {
	if fi, err := os.Stat(abs); err == nil {
		if p := fi.Mode().Perm(); p != 0 {
			return p
		}
	}
	return 0o644
}

func parseRuleBlocks(content string) []ruleBlock {
	var blocks []ruleBlock
	const startPrefix = "<!-- kn-rule:start "
	const startSuffix = " -->"
	const endMarker = "<!-- kn-rule:end -->"

	type lineSpan struct {
		start, end int // [start:end] excludes trailing \r?\n
		next       int // byte offset of next line
	}
	var lines []lineSpan
	for pos := 0; pos < len(content); {
		nl := strings.IndexByte(content[pos:], '\n')
		var end, next int
		if nl < 0 {
			end, next = len(content), len(content)
		} else {
			end, next = pos+nl, pos+nl+1
		}
		if end > pos && content[end-1] == '\r' {
			end--
		}
		lines = append(lines, lineSpan{start: pos, end: end, next: next})
		pos = next
	}

	for i := 0; i < len(lines); i++ {
		startIdx := i
		rawLine := content[lines[startIdx].start:lines[startIdx].end]
		trim := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(trim, startPrefix) || !strings.HasSuffix(trim, startSuffix) {
			continue
		}
		pfxIdx := strings.Index(rawLine, startPrefix)
		sfxIdx := strings.LastIndex(rawLine, startSuffix)
		if pfxIdx < 0 || sfxIdx <= pfxIdx+len(startPrefix) {
			continue
		}
		metaStart := lines[startIdx].start + pfxIdx + len(startPrefix)
		metaEnd := lines[startIdx].start + sfxIdx
		bodyStart := lines[startIdx].next

		// Scan forward until matching <!-- kn-rule:end -->; never absorb a subsequent <!-- kn-rule:start.
		closedIdx := -1
		for j := startIdx + 1; j < len(lines); j++ {
			nextTrim := strings.TrimSpace(content[lines[j].start:lines[j].end])
			if strings.HasPrefix(nextTrim, startPrefix) {
				i = j - 1
				break
			}
			if nextTrim == endMarker {
				closedIdx = j
				i = j
				break
			}
		}
		if closedIdx < 0 {
			continue
		}
		var rec schema.MemoryRecordV2
		if json.Unmarshal([]byte(content[metaStart:metaEnd]), &rec) != nil {
			continue
		}
		bodyEnd := lines[closedIdx].start
		if bodyEnd > bodyStart && content[bodyEnd-1] == '\n' {
			bodyEnd--
		}
		if bodyEnd > bodyStart && content[bodyEnd-1] == '\r' {
			bodyEnd--
		}
		bodyText := ""
		if bodyEnd >= bodyStart {
			bodyText = strings.TrimSpace(content[bodyStart:bodyEnd])
		}
		blocks = append(blocks, ruleBlock{
			start:     lines[startIdx].start,
			end:       lines[closedIdx].end,
			metaStart: metaStart,
			metaEnd:   metaEnd,
			rec:       rec,
			body:      bodyText,
		})
	}
	return blocks
}

func formatRuleBlock(rec schema.MemoryRecordV2, text string) (string, error) {
	rec.Scope = strings.Join(strings.Fields(rec.Scope), " ")
	line := strings.Join(strings.Fields(text), " ")
	if hasRuleDelimiter(rec.Scope) || hasRuleDelimiter(line) {
		return "", fmt.Errorf("%w: rule delimiter injection", ErrSecurityBlocked)
	}
	meta, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	if rec.Scope != "" {
		line = fmt.Sprintf("[%s] %s", rec.Scope, line)
	}
	return fmt.Sprintf("<!-- kn-rule:start %s -->\n- %s\n<!-- kn-rule:end -->", meta, line), nil
}

func hasRuleDelimiter(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "<!--") || strings.Contains(low, "-->") || strings.Contains(low, "kn-rule:")
}

func sanitizeRecord(rec *schema.MemoryRecordV2, body *string) error {
	ptrs := []*string{
		&rec.ID, &rec.Kind, &rec.Title, &rec.Status, &rec.Confidence, &rec.Autonomy,
		&rec.CreatedBy, &rec.Scope, &rec.RootCause, &rec.SupersededBy,
		&rec.IdempotencyKey, &rec.CreatedAt, &rec.UpdatedAt, body,
	}
	for _, sl := range [][]string{rec.Tags, rec.ErrorSignatures, rec.FixRef} {
		for i := range sl {
			ptrs = append(ptrs, &sl[i])
		}
	}
	for i := range rec.Evidence {
		ptrs = append(ptrs, &rec.Evidence[i].Path, &rec.Evidence[i].SHA256, &rec.Evidence[i].Excerpt)
	}
	for k, v := range rec.EvidenceHashes {
		if _, blk, reason := security.SanitizeText(k); blk {
			return fmt.Errorf("%w: %s", ErrSecurityBlocked, reason)
		}
		if _, blk, reason := security.SanitizeText(v); blk {
			return fmt.Errorf("%w: %s", ErrSecurityBlocked, reason)
		}
	}
	for _, p := range []*string{&rec.Title, body} {
		if *p == "" || !strings.Contains(*p, "|") {
			continue
		}
		norm := strings.ReplaceAll(strings.ReplaceAll(*p, "\r\n", "\n"), "\r", "\n")
		*p = strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(norm, "\n")), "\n")
	}
	for _, p := range ptrs {
		if *p == "" {
			continue
		}
		clean, blocked, reason := security.SanitizeText(*p)
		if blocked {
			return fmt.Errorf("%w: %s", ErrSecurityBlocked, reason)
		}
		*p = clean
	}
	// Defense-in-depth: also apply line/multiline/YAML secret redaction to free-text fields
	// (Title, body, Evidence excerpts) so short or indented secrets never persist to brain/memory/.
	textFields := make([]*string, 0, 2+len(rec.Evidence))
	textFields = append(textFields, &rec.Title, body)
	for i := range rec.Evidence {
		textFields = append(textFields, &rec.Evidence[i].Excerpt)
	}
	for _, p := range textFields {
		if *p == "" {
			continue
		}
		norm := strings.ReplaceAll(strings.ReplaceAll(*p, "\r\n", "\n"), "\r", "\n")
		*p = strings.Join(extract.SanitizeLines(strings.Split(norm, "\n")), "\n")
	}
	if strings.EqualFold(strings.TrimSpace(rec.Kind), "rule") {
		if hasRuleDelimiter(rec.Scope) || hasRuleDelimiter(rec.Title) || hasRuleDelimiter(*body) {
			return fmt.Errorf("%w: rule delimiter injection", ErrSecurityBlocked)
		}
	}
	return nil
}

func startsWithFrontmatterOpen(raw []byte) bool {
	s := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	nl := strings.IndexByte(s, '\n')
	first := s
	if nl >= 0 {
		first = s[:nl]
	}
	return strings.TrimRight(first, " \t\r") == "---"
}

func splitFrontmatter(raw []byte) ([]byte, []byte, bool) {
	s := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	nl := strings.IndexByte(s, '\n')
	if nl < 0 {
		return nil, nil, false
	}
	if strings.TrimRight(s[:nl], " \t\r") != "---" {
		return nil, nil, false
	}
	open := nl + 1
	pos := open
	for pos < len(s) {
		lineNL := strings.IndexByte(s[pos:], '\n')
		lineEnd := len(s)
		nextPos := len(s)
		if lineNL >= 0 {
			lineEnd = pos + lineNL
			nextPos = lineEnd + 1
		}
		line := strings.TrimRight(s[pos:lineEnd], " \t\r")
		if line == "---" || line == "..." {
			return []byte(s[open:pos]), []byte(s[pos:]), true
		}
		pos = nextPos
	}
	return nil, nil, false
}

// InspectRecords decodes a single managed Markdown file without reading or
// writing state. Unstructured wiki notes are not counted as memory records.
func InspectRecords(rel string, raw []byte) ([]schema.MemoryRecordV2, error) {
	if extract.HasMergeConflict(raw) {
		return nil, errors.New("unresolved merge conflict")
	}
	if schema.IsAnyBrainRulesPath(rel) {
		content := string(raw)
		blocks := parseRuleBlocks(content)
		if len(blocks) != strings.Count(content, "<!-- kn-rule:start ") || len(blocks) != strings.Count(content, "<!-- kn-rule:end -->") {
			return nil, errors.New("malformed rule block")
		}
		out := make([]schema.MemoryRecordV2, 0, len(blocks))
		for _, b := range blocks {
			out = append(out, b.rec)
		}
		return out, nil
	}
	if !startsWithFrontmatterOpen(raw) {
		return nil, nil
	}
	rec, _, err := parseFrontmatterRecord(raw)
	if err != nil {
		return nil, err
	}
	return []schema.MemoryRecordV2{rec}, nil
}

func parseFrontmatterRecord(raw []byte) (schema.MemoryRecordV2, string, error) {
	fm, tail, ok := splitFrontmatter(raw)
	if !ok {
		return schema.MemoryRecordV2{}, "", errors.New("missing YAML frontmatter")
	}
	var rec schema.MemoryRecordV2
	if err := yaml.Unmarshal(fm, &rec); err != nil {
		return schema.MemoryRecordV2{}, "", err
	}
	return rec, strings.Trim(strings.TrimPrefix(string(tail), "---"), "\r\n"), nil
}

func slugify(s string) string {
	initStoreRegexes()
	out := strings.Trim(nonSlugRe.ReplaceAllString(foldRuleText(strings.TrimSpace(s)), "-"), "-")
	if len(out) > 48 {
		out = strings.TrimRight(out[:48], "-")
	}
	return defaultStr(out, "record")
}

func sha256Hex(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func defaultStr(v, fb string) string {
	if t := strings.TrimSpace(v); t != "" {
		return t
	}
	return fb
}

func normalizeRelPath(p string) (string, bool) {
	s := filepath.ToSlash(p)
	if s == "" || strings.ContainsRune(s, 0) || strings.HasPrefix(s, "/") {
		return "", false
	}
	if len(s) >= 2 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' {
		return "", false
	}
	clean := path.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	return clean, true
}

func isBrainPath(p string) bool {
	return schema.IsAnyBrainPath(p)
}

func isActiveBrainPath(projectRoot, p string) bool {
	return schema.IsBrainPathFor(p, schema.ActiveBrainDirOrDefault(projectRoot))
}

const maxEvidenceHashBytes = 4 * 1024 * 1024

// ValidateEvidencePaths strictly verifies every explicitly cited evidence file exists as a
// regular, non-symlink, non-ignored in-root file <= 4 MiB and returns SHA-256-pinned EvidenceV2 entries.
func ValidateEvidencePaths(projectRoot string, paths []string) ([]schema.EvidenceV2, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	canonRoot := projectRoot
	if resolved, rerr := workspace.ResolveRoot(projectRoot); rerr == nil {
		canonRoot = resolved
	}
	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, fmt.Errorf("open project root for evidence: %w", err)
	}
	defer rootHandle.Close()
	matcher, err := workspace.NewIgnoreMatcherForRoot(rootHandle, canonRoot, nil)
	if err != nil {
		return nil, fmt.Errorf("load ignore rules for evidence: %w", err)
	}
	out := make([]schema.EvidenceV2, 0, len(paths))
	seen := map[string]bool{}
	for _, raw := range paths {
		if security.ContainsSecret(raw) {
			return nil, errors.New("invalid evidence path: secret material rejected")
		}
		clean, ok := normalizeRelPath(raw)
		if !ok || isActiveBrainPath(canonRoot, clean) {
			return nil, fmt.Errorf("invalid evidence path %q (must be a non-brain project-relative path)", raw)
		}
		if security.ContainsSecret(clean) {
			return nil, errors.New("invalid evidence path: secret material rejected")
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if _, serr := security.SafeJoin(canonRoot, clean); serr != nil {
			return nil, fmt.Errorf("evidence path %q escapes root: %w", clean, serr)
		}
		canonicalSHA, _, _, herr := workspace.HashEvidenceFileWithMatcher(rootHandle, canonRoot, clean, maxEvidenceHashBytes, matcher)
		if herr != nil {
			if cleanErr, blk, _ := security.SanitizeText(herr.Error()); blk {
				return nil, fmt.Errorf("hash evidence file %q: [REDACTED]", clean)
			} else if cleanErr != herr.Error() {
				return nil, fmt.Errorf("hash evidence file %q: %s", clean, cleanErr)
			}
			return nil, fmt.Errorf("hash evidence file %q: %w", clean, herr)
		}
		out = append(out, schema.EvidenceV2{Path: clean, SHA256: canonicalSHA})
	}
	return out, nil
}

func populateEvidenceHashes(projectRoot string, rec *schema.MemoryRecordV2) {
	if rec == nil || (len(rec.Evidence) == 0 && len(rec.FixRef) == 0 && len(rec.EvidenceHashes) == 0) {
		return
	}
	canonRoot := projectRoot
	if resolved, rerr := workspace.ResolveRoot(projectRoot); rerr == nil {
		canonRoot = resolved
	}
	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return
	}
	defer rootHandle.Close()
	matcher, merr := workspace.NewIgnoreMatcherForRoot(rootHandle, canonRoot, nil)
	if merr != nil {
		return
	}

	isIgnored := func(cleanRel string) bool {
		return matcher.EnsurePath(cleanRel) != nil || matcher.Match(cleanRel, false)
	}
	hashes := make(map[string]string, len(rec.EvidenceHashes)+len(rec.Evidence)+len(rec.FixRef))
	for k, v := range rec.EvidenceHashes {
		if clean, ok := normalizeRelPath(k); ok && !isActiveBrainPath(canonRoot, clean) && isHexSHA256(v) && !isIgnored(clean) {
			hashes[clean] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	hashFile := func(cleanRel string) string {
		if isIgnored(cleanRel) {
			return ""
		}
		if existing, ok := hashes[cleanRel]; ok {
			return existing
		}
		exactRel, f, _, oerr := workspace.OpenNonIgnoredRegularFile(rootHandle, canonRoot, cleanRel, maxEvidenceHashBytes, matcher)
		if oerr != nil {
			return ""
		}
		sum, _, _, herr := workspace.HashEvidenceReader(exactRel, f, maxEvidenceHashBytes)
		_ = f.Close()
		if herr != nil || sum == "" {
			return ""
		}
		hashes[cleanRel] = sum
		return sum
	}
	for i := range rec.Evidence {
		clean, ok := normalizeRelPath(rec.Evidence[i].Path)
		if !ok || isActiveBrainPath(canonRoot, clean) || isIgnored(clean) {
			continue
		}
		rec.Evidence[i].Path = clean
		if isHexSHA256(rec.Evidence[i].SHA256) {
			if _, ok := hashes[clean]; !ok {
				hashes[clean] = strings.ToLower(strings.TrimSpace(rec.Evidence[i].SHA256))
			}
		} else if sum := hashFile(clean); sum != "" {
			rec.Evidence[i].SHA256 = sum
		}
	}
	for _, ref := range rec.FixRef {
		if clean, ok := normalizeRelPath(ref); ok && !isActiveBrainPath(canonRoot, clean) {
			_ = hashFile(clean)
		}
	}
	if len(hashes) > 0 {
		rec.EvidenceHashes = hashes
	}
}

func isHexSHA256(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
